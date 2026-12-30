use std::{
    sync::{Arc, OnceLock},
    time::Duration,
};

use reqwest::{
    Client, Method, StatusCode, Url,
    header::{self, HeaderMap, HeaderValue},
};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt},
    task::{JoinHandle, JoinSet},
};
use tokio_util::sync::CancellationToken;
use zeroize::Zeroizing;

use super::{Base64, UrlSafe, prepare_url, strict_json, valid_base};
use crate::diagnostics::{Failure, Span, Stage};
use crate::network::{NetworkError, authenticated_http_client};

const HOST: &str = "matrix.invalid";
const PRIVATE_HEADER: &str = "evernet-local";
pub(super) const LIST_HEADER: &str = "evernet-local-room-list";
pub(super) const ATTACHMENT_HEADER: &str = "evernet-attachment-source-id";
const MAX_CONCURRENT_REQUESTS: usize = 32;
const HEADER_LIMIT: usize = 32 * 1024;
const BODY_LIMIT: usize = 8 * 1024 * 1024;
const RESPONSE_LIMIT: usize = 32 * 1024 * 1024;
const NAMED_PIPE: bool = cfg!(windows);

pub(crate) struct Gateway {
    worker: Option<JoinHandle<Option<Failure>>>,
    stop_accepting: CancellationToken,
    account: Arc<OnceLock<matrix_sdk::WeakClient>>,
    #[cfg(unix)]
    _directory: tempfile::TempDir,
}

impl Drop for Gateway {
    fn drop(&mut self) {
        if let Some(worker) = self.worker.take() {
            worker.abort();
        }
    }
}

struct Upstream {
    client: Client,
    account: Arc<OnceLock<matrix_sdk::WeakClient>>,
    base: Url,
    secret: HeaderValue,
}

// A failed request may be reaped to free capacity long before probe shutdown.
// Keep only its sanitized classification and let the other replies finish.
#[derive(Default)]
struct AcceptedRequests {
    tasks: JoinSet<()>,
    failure: Option<Failure>,
}

impl AcceptedRequests {
    fn reap_finished(&mut self) -> &mut JoinSet<()> {
        while let Some(result) = self.tasks.try_join_next() {
            if result.is_err() {
                self.failure = Some(Failure::Ipc);
            }
        }
        &mut self.tasks
    }

    async fn drain(mut self) -> Option<Failure> {
        while let Some(result) = self.tasks.join_next().await {
            if result.is_err() {
                self.failure = Some(Failure::Ipc);
            }
        }
        self.failure
    }
}

async fn drain_worker(worker: &mut JoinHandle<Option<Failure>>) -> Option<Failure> {
    match tokio::time::timeout(Duration::from_secs(5), worker).await {
        Ok(Ok(failure)) => failure,
        Ok(Err(_)) => Some(Failure::Ipc),
        Err(_) => Some(Failure::Timeout),
    }
}

impl Gateway {
    // The SDK can finish reading the challenge before the pipe server observes
    // EOF. Let accepted requests finish before Drop aborts the worker.
    pub(crate) async fn finish_probe(mut self) {
        let span = Span::gateway(Stage::Drain);
        self.stop_accepting.cancel();
        let failure = match self.worker.as_mut() {
            Some(worker) => drain_worker(worker).await,
            None => Some(Failure::Ipc),
        };
        span.finish(failure);
    }

    pub(crate) fn bind_account(&self, client: &matrix_sdk::Client) {
        let _ = self.account.set(client.downgrade());
    }

    pub(crate) fn start(base: Url) -> Result<(Self, Url, Client), NetworkError> {
        let mut span = Span::gateway(Stage::GatewayStart);
        let result = Self::start_inner(base, &mut span);
        let failure = match &result {
            Err(NetworkError::InvalidHomeserverUrl) => Some(Failure::Rejected),
            Err(_) => Some(Failure::Ipc),
            Ok((gateway, _, _)) if gateway.worker.is_none() => Some(Failure::Ipc),
            Ok(_) => None,
        };
        span.finish(failure);
        result
    }

    fn start_inner(base: Url, span: &mut Span) -> Result<(Self, Url, Client), NetworkError> {
        if !valid_base(&base) {
            return Err(NetworkError::InvalidHomeserverUrl);
        }
        let mut nonce = [0; 32];
        getrandom::fill(&mut nonce).map_err(|_| NetworkError::HttpClient)?;
        let mut secret = HeaderValue::from_str(&Base64::<UrlSafe>::new(nonce.to_vec()).encode())
            .map_err(|_| NetworkError::HttpClient)?;
        secret.set_sensitive(true);
        let mut headers = HeaderMap::new();
        headers.insert(PRIVATE_HEADER, secret.clone());
        let mut origin =
            Url::parse("http://matrix.invalid").map_err(|_| NetworkError::HttpClient)?;
        origin.set_path(base.path());
        let account = Arc::new(OnceLock::new());
        let upstream = Arc::new(Upstream {
            client: authenticated_http_client()?,
            base,
            secret,
            account: account.clone(),
        });
        let stop_accepting = CancellationToken::new();
        let builder = Client::builder()
            .default_headers(headers)
            .no_proxy()
            .http1_only()
            .pool_max_idle_per_host(0)
            .redirect(reqwest::redirect::Policy::none())
            .retry(reqwest::retry::never());
        #[cfg(unix)]
        let (gateway, builder) = {
            use std::os::unix::fs::PermissionsExt;
            let directory = tempfile::Builder::new()
                .permissions(std::fs::Permissions::from_mode(0o700))
                .tempdir()
                .inspect_err(|error| span.io_error(error))
                .map_err(|_| NetworkError::HttpClient)?;
            let path = directory.path().join("m");
            let (worker, builder) = match tokio::net::UnixListener::bind(&path)
                .inspect_err(|error| span.io_error(error))
            {
                Ok(listener) => {
                    let stop = stop_accepting.clone();
                    let worker = tokio::spawn(async move {
                        let mut requests = AcceptedRequests::default();
                        loop {
                            let span = Span::gateway(Stage::Accept);
                            let accepted = tokio::select! {
                                biased;
                                _ = stop.cancelled() => break,
                                result = listener.accept() => result,
                            };
                            let Ok((stream, _)) = span.io(accepted) else {
                                requests.failure = Some(Failure::Ipc);
                                break;
                            };
                            upstream.dispatch(requests.reap_finished(), stream);
                        }
                        requests.drain().await
                    });
                    (Some(worker), builder.unix_socket(path))
                }
                Err(error) if error.kind() == std::io::ErrorKind::PermissionDenied => {
                    (None, builder.unix_socket("/dev/null/evernet-offline"))
                }
                Err(_) => return Err(NetworkError::HttpClient),
            };
            (
                Self {
                    worker,
                    stop_accepting,
                    account,
                    _directory: directory,
                },
                builder,
            )
        };
        #[cfg(windows)]
        let (gateway, builder) = {
            use tokio::net::windows::named_pipe::ServerOptions;

            let mut random = [0; 32];
            getrandom::fill(&mut random).map_err(|_| NetworkError::HttpClient)?;
            let path = format!(
                r"\\.\pipe\evernet-{}",
                Base64::<UrlSafe>::new(random.to_vec()).encode()
            );
            let builder = builder.windows_named_pipe(path.clone());
            // reqwest opens a pipe once per request. A burst can arrive before
            // the accept task runs, so create the listening instances up front.
            let listen = move |first| {
                ServerOptions::new()
                    .first_pipe_instance(first)
                    .reject_remote_clients(true)
                    .create(&path)
                    .map(|pipe| async move { pipe.connect().await.map(|()| pipe) })
            };
            let mut listeners = Vec::with_capacity(MAX_CONCURRENT_REQUESTS);
            for index in 0..MAX_CONCURRENT_REQUESTS {
                listeners.push(
                    listen(index == 0)
                        .inspect_err(|error| span.io_error(error))
                        .map_err(|_| NetworkError::HttpClient)?,
                );
            }
            let worker = tokio::spawn(run_listeners(
                stop_accepting.clone(),
                listeners,
                move || listen(false),
                move |tasks, pipe| upstream.dispatch(tasks, pipe),
            ));
            (
                Self {
                    worker: Some(worker),
                    stop_accepting,
                    account,
                },
                builder,
            )
        };
        Ok((
            gateway,
            origin,
            builder.build().map_err(|_| NetworkError::HttpClient)?,
        ))
    }
}

#[cfg(any(windows, test))]
async fn run_listeners<T, F: Future<Output = std::io::Result<T>>>(
    stop: CancellationToken,
    initial: Vec<F>,
    listen: impl Fn() -> std::io::Result<F>,
    mut dispatch: impl FnMut(&mut JoinSet<()>, T),
) -> Option<Failure> {
    use futures_util::{StreamExt, stream::FuturesUnordered};

    // Back off only the failed instance. Other pipes can still accept requests.
    let listen = &listen;
    let accept = |initial: std::io::Result<F>| async move {
        let mut pending = initial;
        let mut delays = [10, 50, 200].into_iter();
        loop {
            let span = Span::gateway(Stage::Accept);
            let result = match pending {
                Ok(connection) => connection.await,
                Err(error) => Err(error),
            };
            if let Ok(pipe) = span.io(result) {
                return Some(pipe);
            }
            let delay = delays.next()?;
            tokio::time::sleep(Duration::from_millis(delay)).await;
            pending = listen();
        }
    };
    let mut listeners: FuturesUnordered<_> =
        initial.into_iter().map(|pipe| accept(Ok(pipe))).collect();
    let mut requests = AcceptedRequests::default();
    while let Some(result) = tokio::select! {
        biased;
        _ = stop.cancelled() => None,
        result = listeners.next() => result,
    } {
        if let Some(pipe) = result {
            listeners.push(accept(listen()));
            dispatch(requests.reap_finished(), pipe);
        }
    }
    // Stop accepting on probe completion or exhausted listener retries.
    drop(listeners);
    requests.drain().await
}

impl Upstream {
    fn dispatch<Stream: AsyncRead + AsyncWrite + Unpin + Send + 'static>(
        self: &Arc<Self>,
        tasks: &mut JoinSet<()>,
        mut stream: Stream,
    ) {
        if tasks.len() >= MAX_CONCURRENT_REQUESTS {
            Span::gateway(Stage::Accept).finish(Some(Failure::Capacity));
            return;
        }
        let upstream = Arc::clone(self);
        tasks.spawn(async move {
            let _ =
                tokio::time::timeout(Duration::from_secs(90), upstream.serve(&mut stream)).await;
        });
    }

    async fn serve(&self, stream: &mut (impl AsyncRead + AsyncWrite + Unpin)) -> Result<(), ()> {
        let parse = Span::gateway(Stage::Parse);
        let Ok(request) =
            tokio::time::timeout(Duration::from_secs(5), self.read_request(stream)).await
        else {
            parse.finish(Some(Failure::Timeout));
            return Err(());
        };
        let Ok((request, room_list)) = request else {
            parse.finish(Some(Failure::Rejected));
            return reply::<NAMED_PIPE>(
                stream,
                StatusCode::FORBIDDEN,
                br#"{"errcode":"M_FORBIDDEN","error":"request rejected"}"#,
            )
            .await;
        };
        parse.finish(None);
        let mut forward = Span::gateway(Stage::Forward);
        let mut result = match request.send().await {
            Ok(response) => response,
            Err(error) => {
                forward.upstream_error(&error);
                if !room_list || !upstream_unavailable(&error) {
                    return Err(());
                }
                return reply::<NAMED_PIPE>(
                    stream,
                    StatusCode::SERVICE_UNAVAILABLE,
                    br#"{"errcode":"M_UNAVAILABLE","error":"upstream unavailable"}"#,
                )
                .await;
            }
        };
        let status = result.status();
        forward.status(status);
        if status.is_redirection()
            || result
                .content_length()
                .is_some_and(|size| size > RESPONSE_LIMIT as u64)
        {
            forward.finish(Some(Failure::Rejected));
            return Err(());
        }
        forward.finish(None);
        let chunked = room_list && NAMED_PIPE;
        if room_list {
            // Send status early for the room-list deadline. A pipe reader needs
            // an explicit end of body before it can close its side.
            let framing = if chunked {
                "Transfer-Encoding: chunked\r\n"
            } else {
                ""
            };
            let header = format!(
                "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Type: application/json\r\n{framing}\r\n"
            );
            Span::reply(status, stream.write_all(header.as_bytes())).await?;
        }
        let mut body = Span::gateway(Stage::ResponseBody);
        body.status(status);
        let mut bytes = Zeroizing::new(Vec::new());
        loop {
            match result.chunk().await {
                Ok(None) => break,
                Ok(Some(chunk)) if bytes.len() + chunk.len() <= RESPONSE_LIMIT => {
                    bytes.extend_from_slice(&chunk)
                }
                Ok(Some(_)) => {
                    body.finish(Some(Failure::Rejected));
                    return Err(());
                }
                Err(error) => {
                    body.upstream_error(&error);
                    return Err(());
                }
            }
        }
        body.finish(None);
        if room_list {
            Span::reply(status, async {
                if chunked {
                    if !bytes.is_empty() {
                        stream
                            .write_all(format!("{:x}\r\n", bytes.len()).as_bytes())
                            .await?;
                        stream.write_all(&bytes).await?;
                        stream.write_all(b"\r\n").await?;
                    }
                    stream.write_all(b"0\r\n\r\n").await?;
                } else {
                    stream.write_all(&bytes).await?;
                }
                finish_response(stream, NAMED_PIPE).await
            })
            .await
        } else {
            reply::<NAMED_PIPE>(stream, status, &bytes).await
        }
    }

    async fn read_request(
        &self,
        stream: &mut (impl AsyncRead + Unpin),
    ) -> Result<(reqwest::RequestBuilder, bool), ()> {
        let mut bytes = Zeroizing::new(vec![0; HEADER_LIMIT]);
        let mut used = 0;
        let end = loop {
            let read = stream.read(&mut bytes[used..]).await.map_err(|_| ())?;
            if read == 0 {
                return Err(());
            }
            let start = used.saturating_sub(3);
            used += read;
            if let Some(index) = bytes[start..used]
                .windows(4)
                .position(|window| window == b"\r\n\r\n")
            {
                break start + index;
            }
        };
        let mut lines = std::str::from_utf8(&bytes[..end])
            .map_err(|_| ())?
            .split("\r\n");
        let mut line = lines.next().ok_or(())?.split(' ');
        let method = Method::from_bytes(line.next().ok_or(())?.as_bytes()).map_err(|_| ())?;
        let target = line.next().ok_or(())?.to_owned();
        if line.next() != Some("HTTP/1.1") || line.next().is_some() {
            return Err(());
        }
        let mut fields = HeaderMap::new();
        for line in lines {
            let (name, value) = line.split_once(':').ok_or(())?;
            let name = header::HeaderName::from_bytes(name.as_bytes()).map_err(|_| ())?;
            let value = HeaderValue::from_str(value.trim_matches(' ')).map_err(|_| ())?;
            if fields.insert(name, value).is_some() {
                return Err(());
            }
        }
        if fields.get(PRIVATE_HEADER) != Some(&self.secret)
            || fields.get(header::HOST).is_none_or(|host| host != HOST)
            || [
                header::TRANSFER_ENCODING,
                header::CONTENT_ENCODING,
                header::EXPECT,
                header::UPGRADE,
            ]
            .iter()
            .any(|name| fields.contains_key(name))
        {
            return Err(());
        }
        let size = match fields.get(header::CONTENT_LENGTH) {
            None => 0,
            Some(value) => {
                let text = value.to_str().map_err(|_| ())?;
                let size = text.parse::<usize>().map_err(|_| ())?;
                if size > BODY_LIMIT || size.to_string() != text {
                    return Err(());
                }
                size
            }
        };
        if used > end + 4 + size
            || (size != 0
                && fields.get(header::CONTENT_TYPE).is_none_or(|value| {
                    value != "application/json" && value != "application/json; charset=utf-8"
                }))
        {
            return Err(());
        }
        bytes.resize(end + 4 + size, 0);
        stream
            .read_exact(&mut bytes[used..])
            .await
            .map_err(|_| ())?;
        let body = (size != 0).then_some(&bytes[end + 4..]);
        let generation = fields
            .get("evernet-room-generation")
            .map(|value| value.to_str())
            .transpose()
            .map_err(|_| ())?;
        if generation.is_some_and(|value| !super::valid_generation(value)) {
            return Err(());
        }
        let account = self.account.get().and_then(matrix_sdk::WeakClient::get);
        let url = checked_url(
            &self.base,
            &method,
            &target,
            body,
            generation,
            account.as_ref(),
        )?;
        validate_attachment_source(
            &self.base,
            &method,
            &url,
            generation,
            fields
                .get(ATTACHMENT_HEADER)
                .map(HeaderValue::to_str)
                .transpose()
                .map_err(|_| ())?,
        )?;
        if let Some(kind) = url
            .path()
            .strip_prefix(self.base.path().trim_end_matches('/'))
            .and_then(|path| path.strip_prefix("/_matrix/client/v3/sendToDevice/"))
            .and_then(|path| path.split_once('/'))
            .map(|(kind, _)| kind)
            && !fields.contains_key("evernet-room-generation")
        {
            let client = account.ok_or(())?;
            let user = client.user_id().ok_or(())?;
            let data = strict_json::from_slice(body.ok_or(())?).map_err(|_| ())?;
            let messages = data["messages"].as_object().ok_or(())?;
            if messages.len() != 1 || !messages.contains_key(user.as_str()) {
                return Err(());
            }
            if kind == "m.room_key_request" {
                for content in messages[user.as_str()].as_object().ok_or(())?.values() {
                    if content["action"] == "request_cancellation" && content.get("body").is_none()
                    {
                        continue;
                    }
                    let room = matrix_sdk::ruma::RoomId::parse(
                        content["body"]["room_id"].as_str().ok_or(())?,
                    )
                    .map_err(|_| ())?;
                    if content["action"] != "request" || !super::legacy_room(&client, &room) {
                        return Err(());
                    }
                }
            }
        }
        let mut request = self.client.request(method, url);
        for name in [
            header::AUTHORIZATION,
            header::CONTENT_TYPE,
            header::HeaderName::from_static("evernet-room-generation"),
            header::HeaderName::from_static(ATTACHMENT_HEADER),
        ] {
            if let Some(value) = fields.remove(&name) {
                request = request.header(name, value);
            }
        }
        if let Some(body) = body {
            request = request.body(body.to_vec());
        }
        Ok((
            request,
            fields.get(LIST_HEADER).is_some_and(|value| value == "1"),
        ))
    }
}

pub(super) fn validate_attachment_source(
    base: &Url,
    method: &Method,
    url: &Url,
    generation: Option<&str>,
    source: Option<&str>,
) -> Result<(), ()> {
    let Some(source) = source else {
        return Ok(());
    };
    let route = url
        .path()
        .strip_prefix(base.path().trim_end_matches('/'))
        .ok_or(())?;
    let parts = route.split('/').collect::<Vec<_>>();
    if *method == Method::PUT
        && generation.is_some()
        && crate::identity::files::token(source)
        && matches!(
            parts.as_slice(),
            [
                "",
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "send",
                "m.room.encrypted",
                _
            ]
        )
    {
        Ok(())
    } else {
        Err(())
    }
}

fn upstream_unavailable(error: &reqwest::Error) -> bool {
    use std::{error::Error, io::ErrorKind};

    if error.is_timeout() {
        return true;
    }
    let mut cause = error.source();
    while let Some(source) = cause {
        if let Some(error) = source.downcast_ref::<std::io::Error>() {
            return matches!(
                error.kind(),
                ErrorKind::ConnectionRefused
                    | ErrorKind::ConnectionReset
                    | ErrorKind::ConnectionAborted
                    | ErrorKind::NetworkUnreachable
                    | ErrorKind::HostUnreachable
                    | ErrorKind::NetworkDown
                    | ErrorKind::BrokenPipe
                    | ErrorKind::TimedOut
            );
        }
        cause = source.source();
    }
    false
}

async fn finish_response(
    stream: &mut (impl AsyncRead + AsyncWrite + Unpin),
    named_pipe: bool,
) -> std::io::Result<()> {
    if named_pipe {
        // Tokio pipe flush/shutdown are no-ops. With Connection: close and
        // explicit framing, reqwest closes after reading the response. Keep
        // the server alive until EOF, but bound the time a stalled client
        // can hold a request slot after the final write.
        let mut extra = [0];
        let read = tokio::time::timeout(Duration::from_secs(5), stream.read(&mut extra))
            .await
            .map_err(|_| std::io::ErrorKind::TimedOut)??;
        if read != 0 {
            return Err(std::io::ErrorKind::InvalidData.into());
        }
    }
    stream.shutdown().await
}

async fn reply<const PIPE: bool>(
    stream: &mut (impl AsyncRead + AsyncWrite + Unpin),
    status: StatusCode,
    body: &[u8],
) -> Result<(), ()> {
    let header = format!(
        "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n",
        body.len()
    );
    Span::reply(status, async {
        stream.write_all(header.as_bytes()).await?;
        stream.write_all(body).await?;
        finish_response(stream, PIPE).await
    })
    .await
}

pub(super) fn checked_url(
    base: &Url,
    method: &Method,
    target: &str,
    body: Option<&[u8]>,
    generation: Option<&str>,
    account: Option<&matrix_sdk::Client>,
) -> Result<Url, ()> {
    let prefix = base.path().trim_end_matches('/');
    let target = target
        .strip_prefix(prefix)
        .and_then(|path| path.strip_prefix('/'))
        .ok_or(())?;
    let (path, raw) = target
        .split_once('?')
        .map_or((target, None), |(path, query)| (path, Some(query)));
    if target.contains(['#', '\\'])
        || !target.is_ascii()
        || target.match_indices('%').any(|(index, _)| {
            !target
                .as_bytes()
                .get(index + 1..index + 3)
                .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err(());
    }
    let parts = path.split('/').collect::<Vec<_>>();
    let route = parts.as_slice();
    let backup_key = matches!(
        route,
        ["_matrix", "client", "v3", "room_keys", "keys", _, _]
    );
    if parts.iter().enumerate().any(|(index, part)| {
        matches!(*part, "" | "." | "..")
            || (part.contains('%')
                && !(backup_key
                    && index == 6
                    && part.replace("%2F", "/").bytes().all(|byte| {
                        byte.is_ascii_alphanumeric() || matches!(byte, b'+' | b'/' | b'-' | b'_')
                    })))
    }) {
        return Err(());
    }
    let mut query = Vec::new();
    for field in raw.into_iter().flat_map(|text| text.split('&')) {
        let (name, encoded) = field.split_once('=').ok_or(())?;
        if name.is_empty()
            || !name
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_')
            || query.iter().any(|(old, _)| name == *old)
            || encoded.contains([';', '?'])
            || (name == "set_presence" && encoded != "offline")
        {
            return Err(());
        }
        let value = percent_encoding::percent_decode_str(&encoded.replace('+', " "))
            .decode_utf8()
            .map_err(|_| ())?
            .into_owned();
        if value.chars().any(char::is_control) {
            return Err(());
        }
        query.push((name, value));
    }
    let pairs = query
        .iter()
        .map(|(key, value)| (*key, value.as_str()))
        .collect::<Vec<_>>();
    if let Ok(url) = prepare_url(base.clone(), method, route, &pairs, body) {
        if super::room_write(method, route) && generation.is_none() {
            let [
                "_matrix",
                "client",
                "v3",
                "rooms",
                room,
                "send",
                "m.room.encrypted",
                _,
            ] = route
            else {
                return Err(());
            };
            let room = matrix_sdk::ruma::RoomId::parse(*room).map_err(|_| ())?;
            if !super::legacy_room(account.ok_or(())?, &room) {
                return Err(());
            }
        }
        if matches!(
            route,
            [
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "send",
                "m.room.encrypted",
                _
            ]
        ) {
            let message = strict_json::from_slice(body.ok_or(())?).map_err(|_| ())?;
            if message["org.evernet.send_generation"].as_str() != generation {
                return Err(());
            }
        }
        return Ok(url);
    }
    if generation.is_some() || !matches!(route, ["_matrix", "client", ..]) {
        return Err(());
    }
    let object = body
        .map(strict_json::from_slice)
        .transpose()
        .map_err(|_| ())?;
    if object.as_ref().is_some_and(|value| !value.is_object())
        || (*method == Method::GET && body.is_some())
    {
        return Err(());
    }
    let allowed = match (method, &route[2..]) {
        (
            &Method::GET,
            ["versions"]
            | ["v3", "account", "whoami"]
            | ["v3", "devices" | "login" | "capabilities"]
            | ["v3", "rooms", _, "members"]
            | ["v3", "rooms", _, "state", "m.room.encryption"]
            | ["v3", "profile", _]
            | ["v3", "keys", "changes"],
        ) => true,
        (
            &Method::GET | &Method::PUT,
            ["v3", "profile", _, "displayname"] | ["v3", "user", _, "account_data", _],
        ) => true,
        (
            &Method::POST,
            [
                "v3",
                "register" | "login" | "logout" | "refresh" | "delete_devices",
            ]
            | ["v3", "keys", "upload"]
            | ["v3", "keys", "device_signing" | "signatures", "upload"]
            | ["v3", "user", _, "filter"],
        ) => true,
        (
            &Method::GET | &Method::PUT | &Method::DELETE | &Method::POST,
            ["v3", "room_keys", "version"]
            | ["v3", "room_keys", "version", _]
            | ["v3", "room_keys", "keys"]
            | ["v3", "room_keys", "keys", _]
            | ["v3", "room_keys", "keys", _, _],
        ) => true,
        (&Method::PUT, ["v3", "sendToDevice", kind, _])
            if object
                .as_ref()
                .is_some_and(|value| value["messages"].is_object()) =>
        {
            matches!(
                *kind,
                "m.room.encrypted"
                    | "m.room_key_request"
                    | "m.room_key.withheld"
                    | "m.secret.request"
                    | "m.key.verification.request"
                    | "m.key.verification.ready"
                    | "m.key.verification.start"
                    | "m.key.verification.accept"
                    | "m.key.verification.key"
                    | "m.key.verification.mac"
                    | "m.key.verification.done"
                    | "m.key.verification.cancel"
            )
        }
        _ => false,
    };
    if !allowed
        || pairs.iter().any(|(key, _)| {
            !matches!(
                *key,
                "version" | "kind" | "at" | "from" | "to" | "membership" | "not_membership"
            )
        })
    {
        return Err(());
    }
    let mut url = base.clone();
    url.set_path(&format!("{prefix}/{path}"));
    if !pairs.is_empty() {
        url.query_pairs_mut().extend_pairs(pairs);
    }
    Ok(url)
}

#[cfg(test)]
mod tests {
    use super::*;
    use matrix_sdk::ruma::{
        api::{
            MatrixVersion, OutgoingRequest, OutgoingRequestExt, SupportedVersions,
            auth_scheme::{AuthScheme, SendAccessToken},
            client::{
                backup::get_backup_keys_for_session, keys::get_keys, read_marker::set_read_marker,
                receipt::create_receipt, session::login, sync::sync_events,
            },
            path_builder::VersionHistory,
        },
        owned_event_id, owned_room_id, owned_user_id,
    };

    #[tokio::test(start_paused = true)]
    async fn pipe_reply_waits_for_reader_to_consume_the_frame_and_close() {
        let (mut writer, mut reader) = tokio::io::duplex(1024);
        let mut response = std::pin::pin!(reply::<true>(&mut writer, StatusCode::OK, b"{}"));
        assert!(
            tokio::time::timeout(Duration::from_millis(50), &mut response)
                .await
                .is_err(),
            "released the pipe while the response was unread"
        );
        let expected = b"HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}";
        let mut frame = vec![0; expected.len()];
        tokio::time::timeout(Duration::from_secs(1), reader.read_exact(&mut frame))
            .await
            .unwrap()
            .unwrap();
        assert_eq!(frame.as_slice(), expected);
        drop(reader);
        tokio::time::timeout(Duration::from_secs(1), response)
            .await
            .unwrap()
            .unwrap();
    }

    #[tokio::test(start_paused = true)]
    async fn pipe_reply_bounds_wait_for_unresponsive_reader() {
        let (mut writer, _reader) = tokio::io::duplex(1024);
        let response = reply::<true>(&mut writer, StatusCode::OK, b"{}");
        assert_eq!(
            tokio::time::timeout(Duration::from_secs(6), response).await,
            Ok(Err(()))
        );
    }

    #[tokio::test]
    async fn concurrent_clients_receive_complete_versions_and_registration_responses() {
        use tokio::io::{AsyncBufReadExt, BufReader};

        const CLIENTS: usize = 16;
        const ROUNDS: usize = 4;
        const VERSIONS: &str = r#"{"versions":["v1.16"]}"#;
        const CHALLENGE: &str = r#"{"flows":[{"stages":["m.login.dummy"]}]}"#;
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = Url::parse(&format!("http://{}", listener.local_addr().unwrap())).unwrap();
        let (_gateway, origin, http) = Gateway::start(base).unwrap();
        let server = async {
            for _ in 0..CLIENTS * ROUNDS * 2 {
                let (mut socket, _) = listener.accept().await.unwrap();
                let mut reader = BufReader::new(&mut socket);
                let mut line = String::new();
                reader.read_line(&mut line).await.unwrap();
                let (status, body) = match line.as_str() {
                    "GET /_matrix/client/versions HTTP/1.1\r\n" => (StatusCode::OK, VERSIONS),
                    "POST /_matrix/client/v3/register HTTP/1.1\r\n" => {
                        (StatusCode::UNAUTHORIZED, CHALLENGE)
                    }
                    _ => panic!("unexpected request"),
                };
                loop {
                    line.clear();
                    assert_ne!(reader.read_line(&mut line).await.unwrap(), 0);
                    if line == "\r\n" {
                        break;
                    }
                }
                if status == StatusCode::UNAUTHORIZED {
                    let mut payload = [0; 2];
                    reader.read_exact(&mut payload).await.unwrap();
                    assert_eq!(&payload, b"{}");
                }
                let response = format!(
                    "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{body}",
                    body.len()
                );
                socket.write_all(response.as_bytes()).await.unwrap();
            }
        };
        let clients = futures_util::future::join_all((0..CLIENTS).map(|_| async {
            for round in 0..ROUNDS {
                let mut get = http.get(origin.join("/_matrix/client/versions").unwrap());
                if round % 2 == 1 {
                    get = get.header(LIST_HEADER, "1");
                }
                let versions = get.send().await.unwrap();
                assert_eq!(versions.status(), StatusCode::OK);
                assert_eq!(
                    versions.bytes().await.unwrap().as_ref(),
                    VERSIONS.as_bytes()
                );
                let registration = http
                    .post(origin.join("/_matrix/client/v3/register").unwrap())
                    .header(header::CONTENT_TYPE, "application/json")
                    .body("{}")
                    .send()
                    .await
                    .unwrap();
                assert_eq!(registration.status(), StatusCode::UNAUTHORIZED);
                assert_eq!(
                    registration.bytes().await.unwrap().as_ref(),
                    CHALLENGE.as_bytes()
                );
            }
        }));
        tokio::time::timeout(Duration::from_secs(15), async {
            tokio::join!(server, clients);
        })
        .await
        .unwrap();
    }

    #[tokio::test(start_paused = true)]
    async fn probe_drain_classifies_timeout_and_worker_failure() {
        let mut stalled = tokio::spawn(std::future::pending());
        let failure = tokio::time::timeout(Duration::from_secs(6), drain_worker(&mut stalled))
            .await
            .unwrap();
        assert!(matches!(failure, Some(Failure::Timeout)));
        stalled.abort();

        let mut failed = tokio::spawn(std::future::pending());
        failed.abort();
        assert!(matches!(
            drain_worker(&mut failed).await,
            Some(Failure::Ipc)
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn probe_drain_reports_failed_accepted_tasks_and_finishes_siblings() {
        for reap_before_stop in [false, true] {
            let stop = CancellationToken::new();
            let accept = |delay| async move {
                tokio::time::sleep(delay).await;
                Ok(delay)
            };
            let mut initial = vec![accept(Duration::ZERO)];
            if reap_before_stop {
                initial.push(accept(Duration::from_millis(1)));
            }
            let (completed, mut replies) = tokio::sync::mpsc::unbounded_channel();
            let mut worker = tokio::spawn(run_listeners(
                stop.clone(),
                initial,
                || Err(std::io::ErrorKind::BrokenPipe.into()),
                move |tasks, delay| {
                    if delay.is_zero() {
                        tasks.spawn(std::future::pending()).abort();
                        if reap_before_stop {
                            return;
                        }
                    }
                    stop.cancel();
                    let completed = completed.clone();
                    tasks.spawn(async move {
                        tokio::time::sleep(Duration::from_millis(10)).await;
                        completed.send(()).unwrap();
                    });
                },
            ));
            let failure = drain_worker(&mut worker).await;
            assert_eq!(replies.try_recv(), Ok(()));
            assert!(matches!(failure, Some(Failure::Ipc)));
        }
    }

    #[tokio::test(start_paused = true)]
    async fn probe_shutdown_waits_for_the_last_pipe_reply() {
        let stop = CancellationToken::new();
        let (writer, mut reader) = tokio::io::duplex(1024);
        let (completed, mut replies) = tokio::sync::mpsc::unbounded_channel();
        let accept = |pipe| async move {
            match pipe {
                Some(pipe) => Ok(pipe),
                None => std::future::pending().await,
            }
        };
        let listeners = run_listeners(
            stop.clone(),
            vec![accept(Some(writer))],
            || Ok(accept(None)),
            |tasks, mut pipe| {
                let completed = completed.clone();
                tasks.spawn(async move {
                    let result = reply::<true>(&mut pipe, StatusCode::UNAUTHORIZED, b"{}").await;
                    completed.send(result).unwrap();
                });
            },
        );
        let client = async {
            let mut frame = Vec::new();
            while !frame.ends_with(b"\r\n\r\n{}") {
                assert_ne!(reader.read_buf(&mut frame).await.unwrap(), 0);
            }
            stop.cancel();
            tokio::task::yield_now().await;
            drop(reader);
        };
        tokio::time::timeout(Duration::from_secs(1), async {
            let (failure, ()) = tokio::join!(listeners, client);
            assert!(failure.is_none());
        })
        .await
        .unwrap();
        assert_eq!(replies.try_recv(), Ok(Ok(())));
    }

    #[tokio::test(start_paused = true)]
    async fn listener_errors_preserve_other_connections_and_drain_requests() {
        use std::{cell::Cell, future::ready, io::ErrorKind};

        let attempts = Cell::new(0);
        let listen = || {
            attempts.set(attempts.get() + 1);
            match attempts.get() {
                2 => Ok(ready(Ok(3))),
                _ => Err(ErrorKind::PermissionDenied.into()),
            }
        };
        let initial = vec![
            ready(Ok(1)),
            ready(Err(ErrorKind::BrokenPipe.into())),
            ready(Ok(2)),
        ];
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let failure = run_listeners(CancellationToken::new(), initial, listen, |tasks, id| {
            let tx = tx.clone();
            tasks.spawn(async move {
                tokio::time::sleep(Duration::from_secs(1)).await;
                tx.send(id).unwrap();
            });
        })
        .await;
        assert!(failure.is_none());
        let mut completed = Vec::new();
        while let Ok(id) = rx.try_recv() {
            completed.push(id);
        }
        completed.sort();
        assert_eq!(completed, [1, 2, 3]);
    }

    async fn forward_sdk<Request: OutgoingRequest<PathBuilder = VersionHistory>>(
        request: Request,
    ) -> Result<reqwest::Request, ()>
    where
        for<'token> Request::Authentication: AuthScheme<Input<'token> = SendAccessToken<'token>>,
    {
        let versions = SupportedVersions {
            versions: [MatrixVersion::V1_11].into(),
            features: Default::default(),
        };
        let (parts, body) = request
            .try_into_http_request::<Vec<u8>>(
                "http://matrix.invalid",
                SendAccessToken::IfRequired("fixture"),
                std::borrow::Cow::Borrowed(&versions),
            )
            .unwrap()
            .into_parts();
        let mut frame = format!(
            "{} {} HTTP/1.1\r\nhost: matrix.invalid\r\nevernet-local: fixture\r\ncontent-length: {}\r\n",
            parts.method,
            parts.uri.path_and_query().unwrap(),
            body.len()
        );
        for (name, value) in &parts.headers {
            frame.push_str(&format!("{name}: {}\r\n", value.to_str().unwrap()));
        }
        frame.push_str("\r\n");
        let mut frame = frame.into_bytes();
        frame.extend(body);
        let upstream = Upstream {
            client: authenticated_http_client().unwrap(),
            account: Default::default(),
            base: Url::parse("https://trusted.test").unwrap(),
            secret: HeaderValue::from_static("fixture"),
        };
        upstream
            .read_request(&mut frame.as_slice())
            .await?
            .0
            .build()
            .map_err(|_| ())
    }

    #[tokio::test]
    async fn sdk_wire_requests_preserve_private_receipts_login_and_queries() {
        let login = login::v3::Request::new(login::v3::LoginInfo::Token(login::v3::Token::new(
            "fixture".into(),
        )));
        assert_eq!(
            forward_sdk(login).await.unwrap().url().path(),
            "/_matrix/client/v3/login"
        );
        let mut keys = get_keys::v3::Request::new();
        keys.device_keys
            .insert(owned_user_id!("@viewer:example.test"), Vec::new());
        assert_eq!(
            forward_sdk(keys).await.unwrap().url().path(),
            "/_matrix/client/v3/keys/query"
        );
        let mut sync = sync_events::v3::Request::new();
        sync.use_state_after = true;
        assert_eq!(
            forward_sdk(sync).await.unwrap().url().query(),
            Some("use_state_after=true&set_presence=offline")
        );
        let room = owned_room_id!("!room:example.test");
        let backup =
            get_backup_keys_for_session::v3::Request::new("1".into(), room.clone(), "a/b+c".into());
        let backup = forward_sdk(backup).await.unwrap();
        assert_eq!(
            backup.url().path(),
            "/_matrix/client/v3/room_keys/keys/!room:example.test/a%2Fb+c"
        );
        assert_eq!(backup.url().query(), Some("version=1"));
        let receipt =
            |kind| create_receipt::v3::Request::new(room.clone(), kind, owned_event_id!("$event"));
        assert!(
            forward_sdk(receipt(create_receipt::v3::ReceiptType::Read))
                .await
                .is_err()
        );
        let private = forward_sdk(receipt(create_receipt::v3::ReceiptType::ReadPrivate))
            .await
            .unwrap();
        assert!(
            private
                .url()
                .path()
                .ends_with("/receipt/m.read.private/$event")
        );
        assert_eq!(private.body().unwrap().as_bytes().unwrap(), b"{}");
        let mut markers = set_read_marker::v3::Request::new(room);
        markers.fully_read = Some(owned_event_id!("$fully"));
        markers.private_read_receipt = Some(owned_event_id!("$private"));
        assert!(forward_sdk(markers.clone()).await.is_ok());
        markers.read_receipt = Some(owned_event_id!("$public"));
        assert!(forward_sdk(markers).await.is_err());
    }

    #[tokio::test]
    async fn first_request_is_fully_validated_before_forwarding() {
        let upstream = Upstream {
            client: authenticated_http_client().unwrap(),
            account: Default::default(),
            base: Url::parse("https://trusted.test/prefix").unwrap(),
            secret: HeaderValue::from_static("fixture"),
        };
        let parse = async |line: &str, extra: &str, body: &str| {
            let frame = format!(
                "{line} HTTP/1.1\r\nhost: matrix.invalid\r\nevernet-local: fixture\r\ncontent-type: application/json\r\ncontent-length: {}\r\n{extra}\r\n{body}",
                body.len()
            );
            upstream
                .read_request(&mut frame.as_bytes())
                .await?
                .0
                .build()
                .map_err(|_| ())
        };
        let sync = "GET /prefix/_matrix/client/v3/sync?use_state_after=true";
        let result = parse(sync, "authorization: Bearer token\r\n", "")
            .await
            .unwrap();
        assert_eq!(
            result.url().as_str(),
            "https://trusted.test/prefix/_matrix/client/v3/sync?use_state_after=true&set_presence=offline"
        );
        assert_eq!(result.headers()[header::AUTHORIZATION], "Bearer token");
        assert!(!result.headers().contains_key(PRIVATE_HEADER));
        for header in [
            "host: attacker\r\n",
            "Content-Length: 0\r\n",
            "Transfer-Encoding: chunked\r\n",
            "Content-Encoding: gzip\r\n",
            " Header: folded\r\n",
        ] {
            assert!(parse(sync, header, "").await.is_err());
        }
        for path in [
            "sync?set_presence=online",
            "sync?set_presence=offline&set_presence=offline",
            "sync?%73et_presence=offline",
            "%73ync",
            "sync/../sync",
            "rooms/!r:x/receipt/m.read/$e",
            "rooms/!r:x/typing/@a:x",
            "presence/@a:x/status",
        ] {
            assert!(
                parse(&format!("GET /prefix/_matrix/client/v3/{path}"), "", "")
                    .await
                    .is_err()
            );
        }
        let marker = "POST /prefix/_matrix/client/v3/rooms/!r:x/read_markers";
        for invalid in [
            r#"{"m.read.private":"$a","m.read":"$b"}"#,
            r#"{"m.fully_read":"$a","m.fully\u005fread":"$b"}"#,
            r#"{"m.read.private":"$a"}{}"#,
        ] {
            assert!(parse(marker, "", invalid).await.is_err());
        }
        assert!(
            parse(marker, "", r#"{"m.read.private":"$a","m.fully_read":"$b"}"#)
                .await
                .is_ok()
        );
        let headers = "EverNet-Room-Generation: s4\r\nEverNet-Attachment-Source-Id: src-1\r\n";
        let send = "PUT /prefix/_matrix/client/v3/rooms/!r:x/send/m.room.encrypted/op";
        let encrypted = r#"{"algorithm":"m.megolm.v1.aes-sha2","ciphertext":"opaque","org.evernet.send_generation":"s4"}"#;
        let request = parse(send, headers, encrypted).await.unwrap();
        assert_eq!(request.headers()[ATTACHMENT_HEADER], "src-1");
        assert!(
            !parse(send, "EverNet-Room-Generation: s4\r\n", encrypted)
                .await
                .unwrap()
                .headers()
                .contains_key(ATTACHMENT_HEADER)
        );
        for route in [
            "PUT /prefix/_matrix/client/v3/rooms/!r:x/redact/$event/op",
            "PUT /prefix/_matrix/client/v3/rooms/!r:x/send/m.room.message/op",
            "POST /prefix/_matrix/media/v3/upload",
        ] {
            assert!(parse(route, headers, encrypted).await.is_err(), "{route}");
        }
    }
}

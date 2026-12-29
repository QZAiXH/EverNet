mod gateway;
pub(crate) use gateway::Gateway;

use std::{cell::Cell, time::Duration};

use matrix_sdk::{
    Client,
    config::SyncSettings,
    ruma::{
        EventId, RoomId,
        api::{
            IncomingResponseExt, MatrixVersion, OutgoingBody, OutgoingRequest, SupportedVersions,
            auth_scheme::AccessToken, path_builder::VersionHistory,
        },
        exports::http,
        presence::PresenceState,
        serde::{Base64, base64::UrlSafe},
    },
};
use reqwest::{Method, Response, StatusCode, Url};
use serde_json::{Value, json};
use tokio::time::{Instant, timeout_at};
use zeroize::Zeroizing;

use crate::strict_json;

#[derive(Debug)]
pub(crate) enum TransportError {
    InvalidRequest,
    Unavailable,
    ResponseTooLarge,
}

tokio::task_local! {
    static REQUESTS_LEFT: Cell<usize>;
    static ROOM_LIST_DEADLINE: Instant;
    static ROOM_LIST_FAILURES: Cell<RoomListFailures>;
}

#[derive(Clone, Copy, Default)]
pub(crate) struct RoomListFailures {
    pub(crate) outage: bool,
    rejected: bool,
}

impl RoomListFailures {
    pub(crate) fn only_outage(self) -> bool {
        self.outage && !self.rejected
    }
}

pub(crate) async fn room_list_outcome<T>(work: impl Future<Output = T>) -> (T, RoomListFailures) {
    ROOM_LIST_FAILURES
        .scope(Cell::default(), async {
            (work.await, ROOM_LIST_FAILURES.with(Cell::get))
        })
        .await
}

pub(crate) async fn room_list_check<T>(work: impl Future<Output = T>) -> Option<T> {
    let (result, failures) = room_list_outcome(work).await;
    (!failures.only_outage()).then_some(result)
}

fn record_room_list_outage() {
    let _ = ROOM_LIST_FAILURES.try_with(|observed| {
        observed.update(|prior| RoomListFailures {
            outage: true,
            ..prior
        });
    });
}

fn record_room_list_rejection() {
    let _ = ROOM_LIST_FAILURES.try_with(|observed| {
        observed.update(|prior| RoomListFailures {
            rejected: true,
            ..prior
        });
    });
}

pub(crate) async fn with_room_list_budget<T>(
    limit: usize,
    deadline: Instant,
    work: impl Future<Output = T>,
) -> T {
    ROOM_LIST_DEADLINE
        .scope(deadline, REQUESTS_LEFT.scope(Cell::new(limit), work))
        .await
}

pub(crate) fn requests_left() -> usize {
    REQUESTS_LEFT.try_with(Cell::get).unwrap_or(usize::MAX)
}

#[cfg(test)]
tokio::task_local! {
    pub(crate) static TEST_SERVER: Box<dyn Fn(&reqwest::Request) -> Result<(StatusCode, Value), TransportError> + Send + Sync>;
}

pub(crate) async fn sdk_sync_settings(client: &Client) -> Result<SyncSettings, TransportError> {
    let versions = client
        .server_versions()
        .await
        .map_err(|_| TransportError::Unavailable)?;
    if !versions
        .iter()
        .any(|version| *version >= MatrixVersion::V1_1)
    {
        return Err(TransportError::InvalidRequest);
    }
    Ok(SyncSettings::new().set_presence(PresenceState::Offline))
}

pub(crate) fn valid_base(url: &Url) -> bool {
    url.query().is_none()
        && url.fragment().is_none()
        && !url.path().contains("//")
        && url.path().split('/').all(|part| {
            percent_encoding::percent_decode_str(part)
                .decode_utf8()
                .is_ok_and(|decoded| {
                    !matches!(decoded.as_ref(), "_matrix" | "_evernet" | "." | "..")
                        && !decoded.contains(['/', '\\', '%', '?', '#'])
                        && !decoded.chars().any(char::is_control)
                })
        })
}

pub(crate) fn is_event(value: &str) -> bool {
    (2..=255).contains(&value.len())
        && !value.contains(['/', '\\', '%', '?', '#'])
        && !value
            .chars()
            .any(|ch| ch.is_control() || ch.is_whitespace())
        && EventId::parse(value).is_ok()
}

pub(crate) fn legacy_room(client: &Client, room: &RoomId) -> bool {
    client.get_room(room).is_some_and(|room| {
        room.state() == matrix_sdk::RoomState::Joined
            && room
                .create_content()
                .is_some_and(|create| create.federate && create.creator == room.own_user_id())
    })
}

pub(crate) async fn send_sdk<Request>(
    client: &Client,
    request: Request,
) -> Result<Request::IncomingResponse, TransportError>
where
    Request: OutgoingRequest<PathBuilder = VersionHistory, Authentication = AccessToken>,
{
    let versions = SupportedVersions {
        versions: [MatrixVersion::V1_1].into(),
        features: Default::default(),
    };
    let (parts, body) = request
        .try_into_http_request_inner(
            &client.homeserver().origin().ascii_serialization(),
            std::borrow::Cow::Borrowed(&versions),
        )
        .map_err(|_| TransportError::InvalidRequest)?
        .into_parts();
    let segments = parts
        .uri
        .path()
        .strip_prefix('/')
        .ok_or(TransportError::InvalidRequest)?
        .split('/')
        .collect::<Vec<_>>();
    if !matches!(
        segments.as_slice(),
        ["_matrix", "client", "v3", "keys", "query" | "claim"]
            | ["_matrix", "client", "v3", "sync"]
            | [
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "read_markers" | "receipt",
                ..
            ]
    ) {
        return Err(TransportError::InvalidRequest);
    }
    let query = parts
        .uri
        .query()
        .into_iter()
        .flat_map(|value| value.split('&'))
        .map(|pair| pair.split_once('=').ok_or(TransportError::InvalidRequest))
        .collect::<Result<Vec<_>, _>>()?;
    let body = Zeroizing::new(
        body.try_into_buf::<Vec<u8>>()
            .map_err(|_| TransportError::InvalidRequest)?,
    );
    let (status, response) = request_bytes(
        client,
        parts.method,
        &segments,
        &query,
        (!body.is_empty()).then_some(body.as_slice()),
        None,
        None,
    )
    .await?;
    if !status.is_success() {
        return Err(TransportError::Unavailable);
    }
    let bytes =
        Zeroizing::new(serde_json::to_vec(&response).map_err(|_| TransportError::Unavailable)?);
    Request::IncomingResponse::try_from_http_response(http::Response::new(bytes.as_slice()))
        .map_err(|_| TransportError::Unavailable)
}

pub(crate) fn request_binding(
    client: &Client,
    method: &Method,
    segments: &[&str],
    body: &Value,
) -> Result<(String, String), TransportError> {
    let invalid = TransportError::InvalidRequest;
    let bytes = Zeroizing::new(serde_json::to_vec(body).map_err(|_| invalid)?);
    let url = prepare_url(client.homeserver(), method, segments, &[], Some(&bytes))?;
    let digest = crate::storage::sha256(&bytes).ok_or(TransportError::Unavailable)?;
    Ok((
        url.path().to_owned(),
        Base64::<UrlSafe>::new(digest.to_vec()).encode(),
    ))
}

pub(crate) async fn request(
    client: &Client,
    method: Method,
    segments: &[&str],
    query: &[(&str, &str)],
    body: Option<&Value>,
    generation: Option<&str>,
) -> Result<(StatusCode, Value), TransportError> {
    let body = body
        .map(serde_json::to_vec)
        .transpose()
        .map_err(|_| TransportError::InvalidRequest)?
        .map(Zeroizing::new);
    request_bytes(
        client,
        method,
        segments,
        query,
        body.as_ref().map(|value| value.as_slice()),
        generation,
        None,
    )
    .await
}

pub(crate) async fn send_attachment(
    client: &Client,
    segments: &[&str],
    ciphertext: &Value,
    generation: &str,
    source_id: &str,
) -> Result<(StatusCode, Value), TransportError> {
    let body =
        Zeroizing::new(serde_json::to_vec(ciphertext).map_err(|_| TransportError::InvalidRequest)?);
    request_bytes(
        client,
        Method::PUT,
        segments,
        &[],
        Some(&body),
        Some(generation),
        Some(source_id),
    )
    .await
}

fn room_write(method: &Method, segments: &[&str]) -> bool {
    matches!(
        (method, segments),
        (&Method::POST, ["_matrix", "client", "v3", "join", _])
            | (
                &Method::POST,
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    _,
                    "invite" | "kick" | "leave"
                ]
            )
            | (&Method::PUT, ["_matrix", "client", "v3", "rooms", _, ..])
            | (
                &Method::PUT,
                ["_matrix", "client", "v3", "sendToDevice", ..]
            )
    )
}

fn valid_generation(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.'))
        && !matches!(value, "." | "..")
}

async fn request_bytes(
    client: &Client,
    method: Method,
    segments: &[&str],
    query: &[(&str, &str)],
    body: Option<&[u8]>,
    generation: Option<&str>,
    attachment_source: Option<&str>,
) -> Result<(StatusCode, Value), TransportError> {
    let url = prepare_url(client.homeserver(), &method, segments, query, body)?;
    if (room_write(&method, segments) && generation.is_none())
        || generation.is_some_and(|value| !valid_generation(value))
    {
        return Err(TransportError::InvalidRequest);
    }
    gateway::validate_attachment_source(
        &client.homeserver(),
        &method,
        &url,
        generation,
        attachment_source,
    )
    .map_err(|_| TransportError::InvalidRequest)?;
    let token = Zeroizing::new(client.access_token().ok_or(TransportError::Unavailable)?);
    let mut request = client
        .http_client()
        .raw()
        .request(method, url)
        .timeout(Duration::from_secs(12))
        .bearer_auth(token.as_str());
    if let Some(body) = body {
        request = request
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(body.to_vec());
    }
    if let Some(generation) = generation {
        request = request.header("EverNet-Room-Generation", generation);
    }
    if let Some(source) = attachment_source {
        request = request.header(gateway::ATTACHMENT_HEADER, source);
    }
    if matches!(
        REQUESTS_LEFT.try_with(|budget| budget.replace(budget.get().saturating_sub(1))),
        Ok(0)
    ) {
        return Err(TransportError::Unavailable);
    }
    #[cfg(test)]
    if let Ok(response) = TEST_SERVER.try_with(|server| {
        let request = request.try_clone().unwrap().build().unwrap();
        let base = client.homeserver();
        let target = request
            .url()
            .as_str()
            .strip_prefix(&base.origin().ascii_serialization())
            .unwrap();
        let checked = gateway::checked_url(
            &base,
            request.method(),
            target,
            request.body().and_then(reqwest::Body::as_bytes),
            request
                .headers()
                .get("evernet-room-generation")
                .map(|value| value.to_str().unwrap()),
            Some(client),
        )
        .expect("gateway rejected a worker request");
        assert_eq!(&checked, request.url());
        server(&request)
    }) {
        let (status, value) = response.inspect_err(|error| match error {
            TransportError::Unavailable => record_room_list_outage(),
            _ => record_room_list_rejection(),
        })?;
        let body = serde_json::to_vec(&value).map_err(|_| TransportError::Unavailable)?;
        let response = http::Response::builder()
            .status(status)
            .body(body)
            .map_err(|_| TransportError::Unavailable)?;
        return read_response(response.into()).await;
    }
    if let Ok(deadline) = ROOM_LIST_DEADLINE.try_with(|deadline| *deadline) {
        if Instant::now() >= deadline {
            return Err(TransportError::Unavailable);
        }
        let invalid_response = || {
            record_room_list_rejection();
            TransportError::Unavailable
        };
        let response = timeout_at(deadline, request.header(gateway::LIST_HEADER, "1").send())
            .await
            .map_err(|_| {
                record_room_list_outage();
                TransportError::Unavailable
            })?
            .map_err(|_| invalid_response())?;
        return timeout_at(deadline, read_response(response))
            .await
            .map_err(|_| invalid_response())?;
    }
    let response = request
        .send()
        .await
        .map_err(|_| TransportError::Unavailable)?;
    read_response(response).await
}

async fn read_response(response: Response) -> Result<(StatusCode, Value), TransportError> {
    let status = response.status();
    let gateway_error = matches!(
        status,
        StatusCode::BAD_GATEWAY | StatusCode::SERVICE_UNAVAILABLE | StatusCode::GATEWAY_TIMEOUT
    );
    if !status.is_success() && !gateway_error {
        record_room_list_rejection();
    }
    let body = read_json(response)
        .await
        .inspect_err(|_| record_room_list_rejection())?;
    if gateway_error {
        if body.as_object().is_some_and(|object| {
            object
                .keys()
                .all(|key| matches!(key.as_str(), "errcode" | "error"))
                && object.get("error").is_none_or(Value::is_string)
                && object
                    .get("errcode")
                    .is_none_or(|code| matches!(code.as_str(), Some("M_UNKNOWN" | "M_UNAVAILABLE")))
        }) {
            record_room_list_outage();
        } else {
            record_room_list_rejection();
        }
    }
    Ok((status, body))
}

async fn read_json(mut response: Response) -> Result<Value, TransportError> {
    let mut bytes = Zeroizing::new(Vec::new());
    while let Some(data) = response
        .chunk()
        .await
        .map_err(|_| TransportError::Unavailable)?
    {
        if bytes.len() + data.len() > 512 * 1024 {
            return Err(TransportError::ResponseTooLarge);
        }
        bytes.extend_from_slice(&data);
    }
    strict_json::from_slice(&bytes).map_err(|_| TransportError::Unavailable)
}

fn prepare_url(
    mut url: Url,
    method: &Method,
    segments: &[&str],
    query: &[(&str, &str)],
    body: Option<&[u8]>,
) -> Result<Url, TransportError> {
    let invalid = TransportError::InvalidRequest;
    if !valid_base(&url)
        || segments.iter().any(|segment| {
            matches!(*segment, "" | "." | "..")
                || segment.contains(['/', '\\', '%', '#', '?'])
                || segment
                    .chars()
                    .any(|ch| ch.is_control() || ch.is_whitespace())
        })
        || matches!(segments, [_, _, _, "rooms" | "join", room, ..]
        if room.len() < 2 || RoomId::parse(*room).is_err())
        || query.iter().enumerate().any(|(index, (key, value))| {
            key.is_empty()
                || value.chars().any(char::is_control)
                || !key
                    .bytes()
                    .all(|byte| byte.is_ascii_alphanumeric() || byte == b'_')
                || query[..index].iter().any(|(old, _)| old == key)
        })
    {
        return Err(invalid);
    }
    let value = body
        .map(strict_json::from_slice)
        .transpose()
        .map_err(|_| TransportError::InvalidRequest)?;
    let mut sync = false;
    match (method, segments) {
        (
            &Method::POST,
            [
                "_matrix",
                "client",
                "v3",
                "keys",
                operation @ ("query" | "claim"),
            ],
        ) if query.is_empty() => {
            let field = if *operation == "claim" {
                "one_time_keys"
            } else {
                "device_keys"
            };
            let fields = value.as_ref().and_then(Value::as_object).ok_or(invalid)?;
            if !fields
                .get(field)
                .and_then(Value::as_object)
                .is_some_and(|keys| !keys.is_empty())
                || fields.keys().any(|name| name != field && name != "timeout")
                || fields
                    .get("timeout")
                    .is_some_and(|timeout| !timeout.is_u64())
            {
                return Err(TransportError::InvalidRequest);
            }
        }
        (&Method::GET, ["_matrix", "client", "v3", "sync"]) if value.is_none() => {
            if query.iter().any(|(key, value)| match *key {
                "set_presence" => *value != "offline",
                "since" => value.is_empty() || value.len() > 4096,
                "filter" => {
                    value.is_empty()
                        || (value.trim_start().starts_with('{')
                            && !strict_json::from_slice(value.as_bytes())
                                .is_ok_and(|filter| filter.is_object()))
                }
                "timeout" => {
                    !value.bytes().all(|byte| byte.is_ascii_digit())
                        || value.parse::<u32>().is_err()
                }
                "full_state" | "use_state_after" => !matches!(*value, "true" | "false"),
                _ => true,
            }) {
                return Err(invalid);
            }
            sync = !query.iter().any(|(key, _)| *key == "set_presence");
        }
        (&Method::POST, ["_matrix", "client", "v3", "rooms", _, "read_markers"])
            if query.is_empty() =>
        {
            let markers = value.as_ref().and_then(Value::as_object).ok_or(invalid)?;
            if markers.is_empty()
                || !markers.iter().all(|(key, event)| {
                    matches!(key.as_str(), "m.read.private" | "m.fully_read")
                        && event.as_str().is_some_and(is_event)
                })
            {
                return Err(TransportError::InvalidRequest);
            }
        }
        (
            &Method::POST,
            [
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "receipt",
                "m.read.private",
                event,
            ],
        ) if query.is_empty()
            && is_event(event)
            && value.as_ref().is_some_and(|value| *value == json!({})) => {}
        (&Method::POST, ["_matrix", "client", "v3", "rooms", _, "invite"])
            if query.is_empty()
                && value
                    .as_ref()
                    .and_then(Value::as_object)
                    .is_some_and(|object| {
                        object.keys().all(|key| {
                            matches!(
                                key.as_str(),
                                "user_id" | "org.evernet.invite_roots" | "org.evernet.binding_id"
                            )
                        })
                    }) => {}
        (&Method::POST, ["_matrix", "client", "v3", "createRoom"])
        | (&Method::POST, ["_matrix", "client", "v3", "join", _])
        | (&Method::POST, ["_matrix", "client", "v3", "rooms", _, "kick" | "leave"])
        | (
            &Method::PUT,
            [
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "send",
                "m.room.encrypted",
                _,
            ],
        )
        | (&Method::PUT, ["_matrix", "client", "v3", "rooms", _, "redact", _, _])
            if query.is_empty() && value.as_ref().is_some_and(Value::is_object) => {}
        (
            &Method::PUT,
            [
                "_matrix",
                "client",
                "v3",
                "sendToDevice",
                "m.room.encrypted",
                _,
            ],
        ) if matches!(query, [("evernet_room_id", room)] if matrix_sdk::ruma::RoomId::parse(*room).is_ok())
            && value.as_ref().is_some_and(Value::is_object) => {}
        (&Method::GET, ["_matrix", "client", "v3", "rooms", _, "messages"])
            if value.is_none()
                && query
                    .iter()
                    .all(|(key, _)| matches!(*key, "dir" | "limit" | "from" | "to")) => {}
        (&Method::GET, ["_matrix", "client", "v3", "rooms", _, "context", _])
            if value.is_none() && matches!(query, [("limit", "0")]) => {}
        (
            &Method::GET,
            [
                "_matrix",
                "client",
                "v3",
                "rooms",
                _,
                "relations",
                _,
                "m.replace",
                "m.room.encrypted",
            ],
        ) if value.is_none()
            && (matches!(query, [("limit", "1" | "2" | "4" | "8"), ("dir", "b")])
                || matches!(query, [("limit", "1" | "2" | "4" | "8"), ("dir", "b"), ("from", token)]
                if !token.is_empty() && token.len() <= 4096 && !token.chars().any(char::is_whitespace))) =>
            {}
        (&Method::GET, ["_matrix", "client", "v3", "rooms", _, "event", _])
            if value.is_none() && query.is_empty() => {}
        (&Method::GET, ["_matrix", "client", "v3", "rooms", _, "joined_members"])
            if value.is_none() && query.is_empty() => {}
        (&Method::GET, ["_evernet", "matrix", "v1", "capabilities"])
        | (&Method::GET, ["_evernet", "matrix", "v1", "rooms", _, "admission"])
            if query.is_empty() && value.is_none() => {}
        (&Method::GET, ["_evernet", "matrix", "v1", "rooms", _, "transactions", _])
            if value.is_none()
                && matches!(
                    query,
                    [
                        ("method", "PUT"),
                        ("path", _),
                        ("body_sha256", _),
                        ("generation", _)
                    ]
                ) => {}
        _ => return Err(TransportError::InvalidRequest),
    }
    url.path_segments_mut()
        .map_err(|_| TransportError::InvalidRequest)?
        .pop_if_empty()
        .extend(segments.iter().copied());
    if sync || !query.is_empty() {
        let mut output = url.query_pairs_mut();
        output.extend_pairs(query.iter().copied());
        if sync {
            output.append_pair("set_presence", "offline");
        }
    }
    Ok(url)
}

#[cfg(test)]
mod tests {
    use super::*;
    use matrix_sdk::{
        SessionMeta,
        authentication::{SessionTokens, matrix::MatrixSession},
        config::RequestConfig,
        ruma::UserId,
    };

    const DEFAULT_KEY_PATH: &str =
        "/_matrix/client/v3/user/@viewer:example.test/account_data/m.secret_storage.default_key";
    const RECOVERY_PROBES: usize = 2;

    fn viewer_session() -> MatrixSession {
        MatrixSession {
            meta: SessionMeta {
                user_id: UserId::parse("@viewer:example.test").unwrap(),
                device_id: "VIEWER".into(),
            },
            tokens: SessionTokens {
                access_token: "fixture-token".into(),
                refresh_token: None,
            },
        }
    }

    async fn reject_public_sdk_requests(client: &Client) {
        use matrix_sdk::ruma::{
            api::client::{
                presence::set_presence, read_marker::set_read_marker, receipt::create_receipt,
                typing::create_typing_event,
            },
            owned_event_id, owned_room_id,
        };
        let room = owned_room_id!("!room:example.test");
        let user = viewer_session().meta.user_id;
        let presence = set_presence::v3::Request::new(user.clone(), PresenceState::Online);
        let typing = create_typing_event::v3::Request::new(
            user,
            room.clone(),
            create_typing_event::v3::Typing::No,
        );
        let read = create_receipt::v3::Request::new(
            room.clone(),
            create_receipt::v3::ReceiptType::Read,
            owned_event_id!("$event"),
        );
        let mut markers = set_read_marker::v3::Request::new(room);
        markers.fully_read = Some(owned_event_id!("$fully"));
        markers.read_receipt = Some(owned_event_id!("$public"));
        for error in [
            send_sdk(client, presence).await.err(),
            send_sdk(client, typing).await.err(),
            send_sdk(client, read).await.err(),
            send_sdk(client, markers).await.err(),
        ] {
            assert!(matches!(error, Some(TransportError::InvalidRequest)));
        }
    }

    async fn reject_direct_requests(client: &Client) {
        use matrix_sdk::ruma::{
            api::client::{
                presence::set_presence, read_marker::set_read_marker, receipt::create_receipt,
                sync::sync_events, typing::create_typing_event,
            },
            owned_event_id, owned_room_id,
        };
        let room = owned_room_id!("!room:example.test");
        let user = viewer_session().meta.user_id;
        let mut sync = sync_events::v3::Request::new();
        sync.set_presence = PresenceState::Unavailable;
        assert!(client.send(sync).await.is_err());
        let mut markers = set_read_marker::v3::Request::new(room.clone());
        markers.private_read_receipt = Some(owned_event_id!("$private"));
        markers.read_receipt = Some(owned_event_id!("$public"));
        assert!(client.send(markers).await.is_err());
        assert!(
            client
                .send(set_presence::v3::Request::new(
                    user.clone(),
                    PresenceState::Online
                ))
                .await
                .is_err()
        );
        assert!(
            client
                .send(create_typing_event::v3::Request::new(
                    user,
                    room.clone(),
                    create_typing_event::v3::Typing::No
                ))
                .await
                .is_err()
        );
        assert!(
            client
                .send(create_receipt::v3::Request::new(
                    room,
                    create_receipt::v3::ReceiptType::Read,
                    owned_event_id!("$public")
                ))
                .await
                .is_err()
        );
        for (path, body) in [
            (
                "v3/rooms/!room:example.test/read_markers",
                r#"{"m.fully_read":"$a","m.fully\u005fread":"$b"}"#,
            ),
            (
                "v3/rooms/!room:example.test/read_markers",
                r#"{"m.fully_read":"$a"}{}"#,
            ),
            (
                "r0/rooms/!room:example.test/read_markers",
                r#"{"m.fully_read":"$a"}"#,
            ),
            (
                "v3/rooms/!room:example.test/%72ead_markers",
                r#"{"m.fully_read":"$a"}"#,
            ),
        ] {
            let url = client
                .homeserver()
                .join(&format!("_matrix/client/{path}"))
                .unwrap();
            let result = client
                .http_client()
                .raw()
                .post(url)
                .header("Content-Type", "application/json")
                .body(body)
                .send()
                .await
                .unwrap();
            assert_eq!(result.status(), StatusCode::FORBIDDEN);
        }
        for query in [
            "set_presence=online",
            "%73et_presence=offline",
            "set_presence=offline&set_presence=offline",
        ] {
            let url = client
                .homeserver()
                .join(&format!("_matrix/client/v3/sync?{query}"))
                .unwrap();
            let result = client.http_client().raw().get(url).send().await.unwrap();
            assert_eq!(result.status(), StatusCode::FORBIDDEN);
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn session_restore_only_probes_versions_or_private_account_data() {
        for known_versions in [false, true] {
            let (records, mut received) = tokio::sync::mpsc::unbounded_channel();
            let directory = tempfile::tempdir().unwrap();
            let http = reqwest::Client::builder()
                .no_proxy()
                .unix_socket(directory.path().join("missing"))
                .retry(reqwest::retry::never().classify_fn(move |request| {
                    records
                        .send((
                            request.method().clone(),
                            request.uri().path_and_query().unwrap().to_string(),
                        ))
                        .unwrap();
                    request.success()
                }))
                .build()
                .unwrap();
            let mut builder = Client::builder()
                .homeserver_url("http://127.0.0.1")
                .request_config(RequestConfig::new().disable_retry())
                .http_client(http);
            if known_versions {
                builder = builder.server_versions([MatrixVersion::V1_11]);
            }
            let client = builder.build().await.unwrap();
            client.restore_session(viewer_session()).await.unwrap();
            client
                .encryption()
                .wait_for_e2ee_initialization_tasks()
                .await;
            let mut requests = Vec::new();
            let expected = if known_versions {
                for _ in 0..RECOVERY_PROBES {
                    requests.push(
                        tokio::time::timeout(Duration::from_secs(5), received.recv())
                            .await
                            .unwrap()
                            .unwrap(),
                    );
                }
                assert!(received.try_recv().is_err());
                DEFAULT_KEY_PATH
            } else {
                while let Ok(request) = received.try_recv() {
                    requests.push(request);
                }
                "/_matrix/client/versions"
            };
            assert!(!requests.is_empty());
            for (method, path) in requests {
                assert_eq!(method, Method::GET);
                assert_eq!(path, expected);
            }
            if known_versions {
                reject_public_sdk_requests(&client).await;
                assert!(received.try_recv().is_err());
                let mut keys = matrix_sdk::ruma::api::client::keys::get_keys::v3::Request::new();
                keys.device_keys
                    .insert(viewer_session().meta.user_id, Vec::new());
                assert!(matches!(
                    send_sdk(&client, keys).await,
                    Err(TransportError::Unavailable)
                ));
                assert_eq!(
                    received.try_recv().unwrap(),
                    (Method::POST, "/_matrix/client/v3/keys/query".into())
                );
                let room = RoomId::parse("!room:example.test").unwrap();
                let mut markers =
                    matrix_sdk::ruma::api::client::read_marker::set_read_marker::v3::Request::new(
                        room,
                    );
                markers.fully_read = Some(EventId::parse("$fully").unwrap());
                markers.private_read_receipt = Some(EventId::parse("$private").unwrap());
                assert!(matches!(
                    send_sdk(&client, markers).await,
                    Err(TransportError::Unavailable)
                ));
                assert_eq!(
                    received.try_recv().unwrap(),
                    (
                        Method::POST,
                        "/_matrix/client/v3/rooms/!room:example.test/read_markers".into()
                    )
                );
                let settings = sdk_sync_settings(&client)
                    .await
                    .unwrap()
                    .timeout(Duration::ZERO);
                assert!(client.sync_once(settings).await.is_err());
                let mut syncs = 0;
                while let Ok((method, target)) = received.try_recv() {
                    let url = client.homeserver().join(&target).unwrap();
                    if url.path().ends_with("/sync") {
                        syncs += 1;
                        assert_eq!(method, Method::GET);
                        assert_eq!(url.path(), "/_matrix/client/v3/sync");
                        let presence = url
                            .query_pairs()
                            .filter(|(key, _)| key == "set_presence")
                            .map(|(_, value)| value.into_owned())
                            .collect::<Vec<_>>();
                        assert_eq!(presence, ["offline"]);
                    } else {
                        assert!(
                            matches!(
                                url.path(),
                                "/_matrix/client/v3/keys/upload" | "/_matrix/client/v3/keys/query"
                            ),
                            "{target}"
                        );
                    }
                }
                assert_eq!(syncs, 1);
            }
        }
    }

    #[tokio::test]
    async fn never_sync_using_the_sdk_legacy_alias() {
        let legacy = Client::builder()
            .homeserver_url("https://matrix.example.test")
            .server_versions([MatrixVersion::V1_0])
            .build()
            .await
            .unwrap();
        assert!(matches!(
            sdk_sync_settings(&legacy).await,
            Err(TransportError::InvalidRequest)
        ));
    }

    #[tokio::test]
    async fn gateway_handles_concurrent_requests_before_the_worker_runs() {
        let (_gateway, origin, http) =
            Gateway::start(Url::parse("http://127.0.0.1:1").unwrap()).unwrap();
        // Rejected routes exercise the local connection without an upstream server.
        let request = || http.get(origin.clone()).send();
        let (first, second) = tokio::join!(request(), request());
        for result in [first, second] {
            let response = result.unwrap();
            assert_eq!(response.status(), StatusCode::FORBIDDEN);
            assert_eq!(
                response.bytes().await.unwrap().as_ref(),
                br#"{"errcode":"M_FORBIDDEN","error":"request rejected"}"#
            );
        }
    }

    #[tokio::test]
    async fn transport_sends_only_offline_sync_and_private_markers_to_homeserver() {
        use matrix_sdk::ruma::api::client::{receipt::create_receipt, sync::sync_events};
        use std::{
            io::{BufRead, BufReader, Read, Write},
            net::{TcpListener, TcpStream},
            thread,
        };

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let address = listener.local_addr().unwrap();
        let (records, mut received) = tokio::sync::mpsc::unbounded_channel();
        let server = thread::spawn(move || {
            for connection in listener.incoming() {
                let mut connection = connection.unwrap();
                connection
                    .set_read_timeout(Some(Duration::from_secs(2)))
                    .unwrap();
                let mut reader = BufReader::new(&mut connection);
                let mut start = String::new();
                if reader.read_line(&mut start).unwrap() == 0 {
                    break;
                }
                let mut size = 0;
                loop {
                    let mut header = String::new();
                    if reader.read_line(&mut header).unwrap() == 0 || header == "\r\n" {
                        break;
                    }
                    if let Some((name, value)) = header.split_once(':')
                        && name.eq_ignore_ascii_case("content-length")
                    {
                        size = value.trim().parse().unwrap();
                    }
                }
                let mut body = vec![0; size];
                reader.read_exact(&mut body).unwrap();
                records.send((start.trim_end().to_owned(), body)).unwrap();
                let response = if start.starts_with("GET /_matrix/client/v3/sync?") {
                    r#"{"next_batch":"fixture"}"#
                } else {
                    "{}"
                };
                write!(connection,"HTTP/1.1 200 OK\r\nContent-Length: {}\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n{response}", response.len()).unwrap();
            }
        });
        let (gateway, origin, http) =
            Gateway::start(Url::parse(&format!("http://{address}")).unwrap()).unwrap();
        let client = Client::builder()
            .homeserver_url(origin)
            .server_versions([MatrixVersion::V1_11])
            .request_config(RequestConfig::new().disable_retry())
            .http_client(http)
            .build()
            .await
            .unwrap();
        client.restore_session(viewer_session()).await.unwrap();
        client
            .encryption()
            .wait_for_e2ee_initialization_tasks()
            .await;
        for _ in 0..RECOVERY_PROBES {
            let (line, body) = tokio::time::timeout(Duration::from_secs(5), received.recv())
                .await
                .unwrap()
                .unwrap();
            assert_eq!(line, format!("GET {DEFAULT_KEY_PATH} HTTP/1.1"));
            assert!(body.is_empty());
        }
        assert!(received.try_recv().is_err());
        reject_public_sdk_requests(&client).await;
        reject_direct_requests(&client).await;
        assert!(received.try_recv().is_err());
        let mut direct_sync = sync_events::v3::Request::new();
        direct_sync.use_state_after = true;
        let response = client.send(direct_sync).await.unwrap();
        assert_eq!(response.next_batch, "fixture");
        let (line, body) = received.recv().await.unwrap();
        assert_eq!(
            line,
            "GET /_matrix/client/v3/sync?use_state_after=true&set_presence=offline HTTP/1.1"
        );
        assert!(body.is_empty());
        client
            .send(create_receipt::v3::Request::new(
                RoomId::parse("!room:example.test").unwrap(),
                create_receipt::v3::ReceiptType::ReadPrivate,
                EventId::parse("$private").unwrap(),
            ))
            .await
            .unwrap();
        let (line, body) = received.recv().await.unwrap();
        assert_eq!(
            line,
            "POST /_matrix/client/v3/rooms/!room:example.test/receipt/m.read.private/$private HTTP/1.1"
        );
        assert_eq!(body, b"{}");

        let sync = ["_matrix", "client", "v3", "sync"];
        let markers = [
            "_matrix",
            "client",
            "v3",
            "rooms",
            "!room:example.test",
            "read_markers",
        ];
        for (method, route, query, body) in [
            (
                Method::GET,
                sync.as_slice(),
                &[("set_presence", "online")][..],
                None,
            ),
            (
                Method::GET,
                sync.as_slice(),
                &[("set_presence", "offline"), ("set_presence", "offline")][..],
                None,
            ),
            (
                Method::GET,
                &["_matrix", "client", "r0", "sync"][..],
                &[][..],
                None,
            ),
            (
                Method::POST,
                markers.as_slice(),
                &[][..],
                Some(br#"{"m.read":"$public","m.read.private":"$private"}"#.as_slice()),
            ),
            (
                Method::POST,
                markers.as_slice(),
                &[][..],
                Some(br#"{"m.fully_read":"$one","m.fully\u005fread":"$two"}"#.as_slice()),
            ),
            (
                Method::POST,
                markers.as_slice(),
                &[][..],
                Some(br#"{"m.fully_read":"$one"}{}"#.as_slice()),
            ),
            (
                Method::POST,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    "!room:example.test",
                    "receipt",
                    "m.read",
                    "$event",
                ][..],
                &[][..],
                Some(b"{}".as_slice()),
            ),
            (
                Method::PUT,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    "!room:example.test",
                    "typing",
                    "@viewer:example.test",
                ][..],
                &[][..],
                Some(br#"{"typing":true}"#.as_slice()),
            ),
            (
                Method::PUT,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "presence",
                    "@viewer:example.test",
                    "status",
                ][..],
                &[][..],
                Some(br#"{"presence":"online"}"#.as_slice()),
            ),
        ] {
            assert!(matches!(
                request_bytes(&client, method, route, query, body, None, None).await,
                Err(TransportError::InvalidRequest),
            ));
        }
        let private = json!({"m.read.private": "$private", "m.fully_read": "$fully"});
        request(&client, Method::GET, &sync, &[], None, None)
            .await
            .unwrap();
        let mut read =
            matrix_sdk::ruma::api::client::read_marker::set_read_marker::v3::Request::new(
                RoomId::parse(markers[4]).unwrap(),
            );
        read.fully_read = Some(EventId::parse("$fully").unwrap());
        read.private_read_receipt = Some(EventId::parse("$private").unwrap());
        send_sdk(&client, read.clone()).await.unwrap();
        let (line, body) = received.recv().await.unwrap();
        assert_eq!(
            line,
            "GET /_matrix/client/v3/sync?set_presence=offline HTTP/1.1"
        );
        assert!(body.is_empty());
        let (line, body) = received.recv().await.unwrap();
        assert!(line.ends_with("/read_markers HTTP/1.1"));
        assert_eq!(strict_json::from_slice(&body).unwrap(), private);
        request(&client, Method::GET, &sync, &[], None, None)
            .await
            .unwrap();
        client.send(read).await.unwrap();
        request(
            &client,
            Method::POST,
            &[
                "_matrix",
                "client",
                "v3",
                "rooms",
                "!room:example.test",
                "receipt",
                "m.read.private",
                "$private",
            ],
            &[],
            Some(&json!({})),
            None,
        )
        .await
        .unwrap();
        drop(gateway);
        assert!(
            request(&client, Method::GET, &sync, &[], None, None)
                .await
                .is_err()
        );
        drop(TcpStream::connect(address).unwrap());
        server.join().unwrap();
        let mut records = Vec::new();
        while let Some(record) = received.recv().await {
            records.push(record);
        }
        assert_eq!(records.len(), 3);
        assert_eq!(
            records[0].0,
            "GET /_matrix/client/v3/sync?set_presence=offline HTTP/1.1"
        );
        assert!(records[0].1.is_empty());
        assert!(records[1].0.ends_with("/read_markers HTTP/1.1"));
        assert_eq!(strict_json::from_slice(&records[1].1).unwrap(), private);
        assert!(records[2].0.contains("/receipt/m.read.private/"));
        assert_eq!(records[2].1, b"{}");
    }

    #[test]
    fn privacy_checks_reject_whole_invalid_requests() {
        let origin = Url::parse("https://matrix.example.test").unwrap();
        let sync = ["_matrix", "client", "v3", "sync"];
        let markers = [
            "_matrix",
            "client",
            "v3",
            "rooms",
            "!a:example.test",
            "read_markers",
        ];
        assert_eq!(
            prepare_url(origin.clone(), &Method::GET, &sync, &[], None)
                .unwrap()
                .query(),
            Some("set_presence=offline"),
        );
        for query in [
            vec![("set_presence", "online")],
            vec![("set_presence", "offline"), ("set_presence", "offline")],
            vec![("%73et_presence", "offline")],
            vec![("timeout", "+1")],
            vec![("since", "token\n")],
        ] {
            assert!(prepare_url(origin.clone(), &Method::GET, &sync, &query, None).is_err());
        }
        assert!(
            prepare_url(
                origin.clone(),
                &Method::POST,
                &markers,
                &[],
                Some(br#"{"m.read.private":"$a","m.fully_read":"$b"}"#),
            )
            .is_ok()
        );
        for body in [
            br#"{"m.read":"$x","m.fully_read":"$b"}"#.as_slice(),
            br#"{"m.fully_read":"$a","m.fully\u005fread":"$b"}"#,
            br#"{"m.read.private":"$a"}{}"#,
            br#"{"m.read.private":null}"#,
            br#"{"m.read.private":"$"}"#,
            br#"{"m.read.private":"$x\n"}"#,
            br#"{"m.fully_read":"$x%2fy"}"#,
            br#"{"m.fully_read":{"event_id":"$b"}}"#,
            br#"{}"#,
        ] {
            assert!(prepare_url(origin.clone(), &Method::POST, &markers, &[], Some(body)).is_err());
        }
        for route in [
            vec!["_matrix", "client", "r0", "sync"],
            vec!["_matrix", "client", "unstable", "sync"],
            vec![
                "_matrix", "client", "v3", "rooms", "!r", "receipt", "m.read", "$a",
            ],
            vec!["_matrix", "client", "v3", "rooms", "!r", "typing", "@alice"],
            vec!["_matrix", "client", "v3", "rooms", "!r", "%72ead_markers"],
            vec!["_matrix", "client", "v3", "presence", "@alice", "status"],
        ] {
            for method in [Method::GET, Method::POST, Method::PUT] {
                assert!(
                    prepare_url(origin.clone(), &method, &route, &[], Some(b"{}")).is_err(),
                    "{route:?}",
                );
            }
        }
        for room in ["!", "room", "!bad name", "!bad%2Froom"] {
            let mut route = markers;
            route[4] = room;
            assert!(
                prepare_url(
                    origin.clone(),
                    &Method::POST,
                    &route,
                    &[],
                    Some(br#"{"m.read.private":"$event"}"#)
                )
                .is_err()
            );
        }
        for unsafe_url in [
            "https://matrix.example.test?set_presence=online",
            "https://matrix.example.test/_matrix/client/r0",
            "https://matrix.example.test/%252f",
        ] {
            assert!(
                prepare_url(
                    Url::parse(unsafe_url).unwrap(),
                    &Method::GET,
                    &sync,
                    &[],
                    None
                )
                .is_err()
            );
        }
    }
}

use serde_json::{Value, json};
use std::io::{self, BufRead, BufReader, ErrorKind, Read, Write};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::sync::mpsc::{self, Receiver};
use std::thread;
use std::time::{Duration, Instant};

const DEADLINE: Duration = Duration::from_secs(5);

struct Helper {
    child: Child,
    replies: Receiver<String>,
    _scope: Scope,
}

fn spawn_helper(mut command: Command, stdout: impl Into<Stdio>) -> (Child, Scope) {
    #[cfg(target_os = "linux")]
    let scope = Scope::configure(&mut command);
    #[cfg(not(target_os = "linux"))]
    let scope = ();
    let child = command
        .stdin(Stdio::piped())
        .stdout(stdout)
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    (child, scope)
}

#[cfg(not(target_os = "linux"))]
type Scope = ();

impl Helper {
    fn start() -> Self {
        Self::start_command(Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper")))
    }

    fn start_command(command: Command) -> Self {
        let (mut child, _scope) = spawn_helper(command, Stdio::piped());
        let stdout = child.stdout.take().unwrap();
        let (sender, replies) = mpsc::channel();
        thread::spawn(move || {
            for line in BufReader::new(stdout).lines() {
                if sender.send(line.unwrap()).is_err() {
                    break;
                }
            }
        });
        Self {
            child,
            replies,
            _scope,
        }
    }

    fn send(&mut self, line: &[u8]) {
        self.child.stdin.as_mut().unwrap().write_all(line).unwrap();
    }

    fn response(&self) -> Value {
        let line = self.replies.recv_timeout(DEADLINE).unwrap();
        let response: Value = serde_json::from_str(&line).unwrap();
        assert_eq!(response["jsonrpc"], "2.0");
        response
    }

    fn rpc(&mut self, method: &str, id: u32) -> Value {
        self.call(json!({"jsonrpc": "2.0", "method": method, "id": id}))
    }

    fn call(&mut self, request: Value) -> Value {
        self.send(format!("{request}\n").as_bytes());
        let response = self.response();
        assert_eq!(response["id"], request["id"]);
        response
    }

    fn wait(&mut self) -> ExitStatus {
        self.wait_until(Instant::now() + DEADLINE)
    }

    fn wait_until(&mut self, deadline: Instant) -> ExitStatus {
        loop {
            assert!(
                Instant::now() < deadline,
                "helper failed to exit before deadline"
            );
            if let Some(status) = self.child.try_wait().unwrap() {
                return status;
            }
            thread::sleep(Duration::from_millis(10));
        }
    }
}

impl Drop for Helper {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

#[test]
fn stdio_broken_stdout_exits_while_stdin_stays_open() {
    let (stdout, mut stdout_probe) = io::pipe().unwrap();
    let command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
    let (child, _scope) = spawn_helper(command, stdout_probe.try_clone().unwrap());
    let (_sender, replies) = mpsc::channel();
    let mut helper = Helper {
        child,
        replies,
        _scope,
    };
    let (sender, first_reply) = mpsc::channel();
    thread::spawn(move || {
        let mut stdout = BufReader::new(stdout);
        let mut line = String::new();
        stdout.read_line(&mut line).unwrap();
        let _ = sender.send((line, stdout));
    });
    helper.send(b"{\"jsonrpc\":\"2.0\",\"method\":\"system.ping\",\"id\":1}\n");
    let (line, stdout) = first_reply.recv_timeout(DEADLINE).unwrap();
    let response: Value = serde_json::from_str(&line).unwrap();
    assert_eq!(response["id"], 1);
    assert_eq!(response["result"]["pong"], true);
    drop(stdout);

    // A concurrent spawn can briefly hold a reference to the read end. Verify
    // the write end actually reports BrokenPipe before sending the second ping.
    let deadline = Instant::now() + Duration::from_secs(1);
    loop {
        assert!(Instant::now() < deadline, "stdout read end did not close");
        match stdout_probe.write_all(b"\n") {
            Err(error) if error.kind() == ErrorKind::BrokenPipe => break,
            Err(error) => panic!("unexpected pipe error: {error}"),
            Ok(()) => thread::sleep(Duration::from_millis(1)),
        }
    }
    drop(stdout_probe);

    helper.send(b"{\"jsonrpc\":\"2.0\",\"method\":\"system.ping\",\"id\":2}\n");
    assert_eq!(helper.wait_until(deadline).code(), Some(1));
    assert!(helper.child.stdin.is_some());
    let mut logs = String::new();
    helper
        .child
        .stderr
        .take()
        .unwrap()
        .read_to_string(&mut logs)
        .unwrap();
    assert!(
        logs.lines()
            .any(|line| line == r#"{"event":"stdout_write_error"}"#),
        "{logs}"
    );
}

#[test]
fn stdio_roundtrip_flushes_shutdown_reply_before_successful_exit() {
    let mut helper = Helper::start();
    assert_eq!(helper.rpc("system.ping", 1)["result"]["pong"], true);
    let capabilities = &helper.rpc("system.capabilities", 2)["result"];
    assert_eq!(capabilities["matrixEngine"], "matrix-sdk-0.20.0");
    assert_eq!(capabilities["ipcProtocolVersion"], "0.2.0");
    assert!(
        capabilities["sqlcipherVersion"]
            .as_str()
            .is_some_and(|value| !value.is_empty())
    );
    assert!(capabilities["secretStore"].is_string());
    assert!(
        capabilities["methods"]
            .as_array()
            .unwrap()
            .contains(&json!("recovery.claim_one_time_key"))
    );
    assert_eq!(helper.rpc("system.shutdown", 3)["result"]["shutdown"], true);
    assert!(helper.wait().success());
}

#[test]
fn stdio_file_methods_are_independent_and_bounded() {
    let mut helper = Helper::start();
    let capabilities = helper.rpc("system.capabilities", 1);
    let result = &capabilities["result"];
    let methods = result["fileMethods"].as_array().unwrap();
    assert_eq!(methods.len(), 19);
    for method in methods {
        let method = method.as_str().unwrap();
        assert!(method.starts_with("file."));
        for group in ["methods", "businessMethods", "messagingMethods"] {
            assert!(!result[group].as_array().unwrap().contains(&json!(method)));
        }
        assert_eq!(helper.rpc(method, 2)["error"]["code"], -32002);
    }
    let mut request = json!({"jsonrpc":"2.0","id":"","method":"file.get_policy"});
    let error = helper.call(request.clone());
    let limit = evernet_matrix_core::MAX_FRAME_BYTES as usize;
    let id_length = limit - error.to_string().len() - 1;
    request["id"] = json!("a".repeat(id_length));
    let reply = helper.call(request.clone());
    assert_eq!(reply["error"]["code"], -32002);
    assert_eq!(reply.to_string().len() + 1, limit);
    request["id"] = json!("a".repeat(id_length + 1));
    let frame = format!("{request}\n");
    assert!(frame.len() <= limit);
    helper.send(frame.as_bytes());
    let overflow = helper.response();
    assert_eq!(overflow["error"]["code"], -32010);
    assert!(overflow.to_string().len() < limit);
    assert_eq!(helper.rpc("file.get_policy", 2)["error"]["code"], -32002);
    let oversized = json!({"jsonrpc":"2.0","id":3,"method":"file.put_transfer",
        "params":{"bitfield":"A".repeat(256 * 1024)}});
    helper.send(format!("{oversized}\n").as_bytes());
    assert_eq!(helper.response()["error"]["code"], -32700);
    drop(helper.child.stdin.take());
    assert!(!helper.wait().success());
}

#[test]
fn stdio_business_methods_require_a_session_and_reject_unknown_purposes() {
    let mut helper = Helper::start();
    let capabilities = helper.rpc("system.capabilities", 1);
    for method in [
        "business.getPublicKey",
        "business.signRegistrationChallenge",
        "business.sign",
    ] {
        assert!(
            capabilities["result"]["businessMethods"]
                .as_array()
                .unwrap()
                .contains(&json!(method))
        );
        assert!(
            !capabilities["result"]["methods"]
                .as_array()
                .unwrap()
                .contains(&json!(method))
        );
    }
    assert_eq!(
        helper.rpc("business.getPublicKey", 2)["error"]["code"],
        -32002
    );
    let call =
        |params| json!({"jsonrpc": "2.0", "id": 3, "method": "business.sign", "params": params});
    assert_eq!(
        helper.call(call(
            json!({"purpose": "registration", "message": "arbitrary"})
        ))["error"]["code"],
        -32602
    );
    assert_eq!(
        helper.call(call(json!({
            "purpose": "tcp_pop", "aud": "provider", "resource_ref": "service",
            "challenge_nonce": "AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM",
            "permit_sha256": "AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM",
        })))["error"]["code"],
        -32002
    );
    assert_eq!(helper.rpc("system.shutdown", 4)["result"]["shutdown"], true);
    assert!(helper.wait().success());
}

#[test]
fn stdio_messaging_requires_a_session_and_rejects_escaped_duplicate_keys() {
    let mut helper = Helper::start();
    let capabilities = helper.rpc("system.capabilities", 1);
    for method in ["message.enqueue", "room.invites", "room.read_markers"] {
        assert!(
            capabilities["result"]["messagingMethods"]
                .as_array()
                .unwrap()
                .contains(&json!(method))
        );
        assert_eq!(helper.rpc(method, 2)["error"]["code"], -32002);
    }
    for removed in [
        "room.set_history",
        "room.background",
        "room.background_status",
    ] {
        assert!(
            !capabilities["result"]["messagingMethods"]
                .as_array()
                .unwrap()
                .contains(&json!(removed))
        );
        assert_eq!(helper.rpc(removed, 2)["error"]["code"], -32601);
    }
    helper.send(br#"{"jsonrpc":"2.0","id":3,"method":"room.read_markers","params":{"m.fully_read":"$safe","m.fully\u005fread":"$duplicate"}}"#);
    helper.send(b"\n");
    let error = helper.response();
    assert!(error["id"].is_null());
    assert_eq!(error["error"]["code"], -32700);
    assert!(!error.to_string().contains("$duplicate"));
    assert_eq!(helper.rpc("system.shutdown", 4)["result"]["shutdown"], true);
    assert!(helper.wait().success());
}

#[test]
fn stdio_recovers_after_invalid_frames_and_logs_only_fixed_events() {
    let mut helper = Helper::start();
    let frames: &[(&[u8], i64)] = &[
        (b"{secret-token\n", -32700),
        (b"{\"secret-token\":true}\n", -32600),
        (b"{\"jsonrpc\":\"2.0\",\"method\":\"secret-token\",\"id\":1}\n", -32601),
        (b"{\"jsonrpc\":\"2.0\",\"method\":\"system.ping\",\"params\":[\"secret-token\"],\"id\":2}\n", -32602),
    ];
    for (frame, code) in frames {
        helper.send(frame);
        assert_eq!(helper.response()["error"]["code"], *code);
    }
    assert_eq!(helper.rpc("system.ping", 3)["result"]["pong"], true);
    drop(helper.child.stdin.take());
    assert!(helper.wait().success());
    let mut logs = String::new();
    helper
        .child
        .stderr
        .take()
        .unwrap()
        .read_to_string(&mut logs)
        .unwrap();
    assert!(!logs.contains("secret-token"));
    let entries: Vec<Value> = logs
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    assert_eq!(
        entries,
        [
            json!({"event": "started"}),
            json!({"event": "stdin_closed"})
        ]
    );
}

#[test]
fn stdio_oversized_unterminated_frame_gets_error_and_bounded_exit() {
    let mut helper = Helper::start();
    let mut stdin = helper.child.stdin.take().unwrap();
    let (send, finished) = mpsc::sync_channel(1);
    thread::spawn(move || {
        let result = stdin.write_all(&vec![b'a'; 256 * 1024 + 1]);
        // Keep stdin open until the helper exits so the test cannot pass via EOF.
        let _ = send.send((result, stdin));
    });
    let reply = helper.response();
    assert_eq!(reply["error"]["code"], -32700);
    assert!(reply["id"].is_null());
    assert_eq!(helper.wait().code(), Some(1));
    let (result, _stdin) = finished.recv_timeout(DEADLINE).unwrap();
    if let Err(error) = result {
        assert_eq!(error.kind(), ErrorKind::BrokenPipe);
    }
}

#[test]
fn stdio_flushes_the_entire_batch_before_shutdown() {
    let mut helper = Helper::start();
    helper.send(br#"[{"jsonrpc":"2.0","method":"system.shutdown","id":8},{"jsonrpc":"2.0","method":"system.ping","id":9}]"#);
    helper.send(b"\n");
    let line = helper.replies.recv_timeout(DEADLINE).unwrap();
    let response: Value = serde_json::from_str(&line).unwrap();
    assert_eq!(response.as_array().unwrap().len(), 2);
    assert_eq!(
        response[0],
        json!({"jsonrpc":"2.0","id":8,"result":{"shutdown":true}})
    );
    assert_eq!(response[1]["id"], 9);
    assert_eq!(response[1]["result"]["pong"], true);
    assert!(helper.wait().success());
    assert_eq!(
        helper.replies.recv_timeout(DEADLINE),
        Err(mpsc::RecvTimeoutError::Disconnected)
    );
}

#[test]
fn stdio_accepts_exact_limit_and_bounds_expanded_batch_responses() {
    let mut helper = Helper::start();
    let mut frame = br#"{"jsonrpc":"2.0","method":"system.ping","id":1}"#.to_vec();
    frame.resize(256 * 1024 - 1, b' ');
    frame.push(b'\n');
    helper.send(&frame);
    assert_eq!(helper.response()["id"], 1);

    let request = r#"{"jsonrpc":"2.0","method":"system.capabilities","id":2}"#;
    let batch = std::iter::repeat_n(request, 500)
        .collect::<Vec<_>>()
        .join(",");
    helper.send(format!("[{batch}]\n").as_bytes());
    assert_eq!(helper.response()["error"]["code"], -32010);
    assert_eq!(helper.rpc("system.shutdown", 3)["result"]["shutdown"], true);
    assert!(helper.wait().success());
}

#[test]
fn stdio_eof_exits_idle_helper_without_a_response() {
    let mut helper = Helper::start();
    drop(helper.child.stdin.take());
    assert!(helper.wait().success());
    assert_eq!(
        helper.replies.recv_timeout(DEADLINE),
        Err(mpsc::RecvTimeoutError::Disconnected)
    );
}

fn diagnostics(helper: &mut Helper) -> Vec<Value> {
    drop(helper.child.stdin.take());
    assert!(helper.wait().success());
    BufReader::new(helper.child.stderr.take().unwrap())
        .lines()
        .map(|line| serde_json::from_str(&line.unwrap()).unwrap())
        .collect()
}

#[test]
fn stdio_auth_errors_log_only_stage_duration_and_rpc_code() {
    let mut helper = Helper::start();
    let probe = helper.call(json!({
        "jsonrpc":"2.0", "id":1, "method":"auth.probe_homeserver",
        "params":{"homeserverUrl":"https://private:secret@example.org"}
    }));
    assert_eq!(probe["error"]["code"], -32602);
    assert_eq!(helper.rpc("auth.logout", 2)["error"]["code"], -32002);
    let mut events = diagnostics(&mut helper);
    for entry in &mut events {
        if entry.get("stage").is_some() {
            assert!(
                entry
                    .as_object_mut()
                    .unwrap()
                    .remove("dur_ms")
                    .unwrap()
                    .is_u64()
            );
        }
    }
    assert_eq!(
        events,
        [
            json!({"event":"started"}),
            json!({"event":"probe","stage":"operation","outcome":"start"}),
            json!({"event":"probe","stage":"operation","outcome":"error","err_kind":"rpc","rpc_code":-32602}),
            json!({"event":"logout","stage":"operation","outcome":"start"}),
            json!({"event":"logout","stage":"operation","outcome":"error","err_kind":"rpc","rpc_code":-32002}),
            json!({"event":"stdin_closed"}),
        ]
    );
}

fn run_registration_probe(deny_versions: bool) -> Vec<Value> {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let server = thread::spawn(move || {
        // matrix-sdk 0.20.0 fetches versions twice for an unauthenticated probe.
        for step in 0..3 {
            let (mut socket, _) = listener.accept().unwrap();
            socket.set_read_timeout(Some(DEADLINE)).unwrap();
            let mut reader = BufReader::new(&socket);
            let mut request = String::new();
            reader.read_line(&mut request).unwrap();
            let register = step == 2;
            let expected = if register {
                "POST /_matrix/client/v3/register HTTP/1.1\r\n"
            } else {
                "GET /_matrix/client/versions HTTP/1.1\r\n"
            };
            assert!(request == expected, "unexpected probe step {step}");
            let mut size = 0usize;
            for line in reader.by_ref().lines() {
                let line = line.unwrap();
                if line.is_empty() {
                    break;
                }
                let (name, value) = line.split_once(':').unwrap();
                assert!(!matches!(
                    name.to_ascii_lowercase().as_str(),
                    "authorization" | "cookie" | "evernet-local" | "transfer-encoding"
                ));
                if name.eq_ignore_ascii_case("content-length") {
                    size = value.trim().parse().unwrap();
                }
            }
            let mut payload = vec![0; size];
            reader.read_exact(&mut payload).unwrap();
            let (status, body) = if register {
                assert!(
                    serde_json::from_slice::<Value>(&payload).ok()
                        == Some(json!({"inhibit_login":true,"auth":{"session":""}})),
                    "unexpected registration body"
                );
                (
                    "401 Unauthorized",
                    r#"{"flows":[{"stages":["m.login.dummy"]}],"session":"private-session","params":{},"completed":[]}"#,
                )
            } else {
                assert!(payload.is_empty());
                if deny_versions {
                    (
                        "403 Forbidden",
                        r#"{"errcode":"M_FORBIDDEN","error":"private-reason"}"#,
                    )
                } else {
                    ("200 OK", r#"{"versions":["v1.16"]}"#)
                }
            };
            write!(socket, "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{body}", body.len()).unwrap();
            if deny_versions {
                break;
            }
        }
    });
    let mut helper = Helper::start();
    // Drain concurrently so the full probe fits even on small Windows pipes.
    let stderr = helper.child.stderr.take().unwrap();
    let logs = thread::spawn(move || std::io::read_to_string(stderr).unwrap());
    let response = helper.call(json!({
        "jsonrpc":"2.0","id":1,"method":"auth.probe_homeserver",
        "params":{"homeserverUrl":url}
    }));
    if deny_versions {
        assert_eq!(response["error"]["code"], -32001);
    } else {
        assert_eq!(response["result"]["registrationMode"], "open");
    }
    drop(helper.child.stdin.take());
    assert!(helper.wait().success());
    let logs = logs.join().unwrap();
    assert!(!logs.contains(&url) && !logs.contains("private-session") && !logs.contains("m.login"));
    assert!(!logs.contains("private-reason"));
    let events: Vec<Value> = logs
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    assert!(events.iter().any(|event| event["stage"] == "forward"
        && event["http_status"] == if deny_versions { 403 } else { 401 }));
    server.join().unwrap();
    events
}

#[test]
fn stdio_probe_drains_versions_denial_before_reporting_failure() {
    let events = run_registration_probe(true);
    assert!(
        !events
            .iter()
            .any(|event| event["stage"] == "register_request")
    );
    let position = |stage: &str, outcome: &str| {
        events
            .iter()
            .position(|event| event["stage"] == stage && event["outcome"] == outcome)
            .unwrap_or_else(|| panic!("missing {stage}/{outcome}"))
    };
    let reply = position("reply", "ok");
    assert_eq!(events[reply]["http_status"], 403);
    let drain = position("drain", "ok");
    let failed = position("operation", "error");
    assert!(reply < drain && drain < failed);
    assert!(position("versions_request", "error") < failed);
}

#[test]
fn stdio_probe_distinguishes_registration_challenge_from_gateway_failure() {
    let events = run_registration_probe(false);
    for (event, stages) in [
        (
            "probe",
            &[
                "operation",
                "client_build",
                "versions_request",
                "register_request",
            ][..],
        ),
        (
            "gateway",
            &[
                "gateway_start",
                "accept",
                "parse",
                "forward",
                "response_body",
                "reply",
                "drain",
            ][..],
        ),
    ] {
        for stage in stages {
            assert!(
                events.iter().any(|entry| entry["event"] == event
                    && entry["stage"] == *stage
                    && entry["outcome"] == "ok"
                    && entry["dur_ms"].is_u64()),
                "missing {event}/{stage}"
            );
        }
    }
    let statuses = |stage: &str| {
        events
            .iter()
            .filter(|entry| {
                entry["event"] == "gateway"
                    && entry["stage"] == stage
                    && entry["outcome"] != "start"
            })
            .map(|entry| {
                let status = entry["http_status"].as_u64().unwrap();
                assert_eq!(
                    entry["outcome"], "ok",
                    "{stage} HTTP {status} failed with {}",
                    entry["err_kind"]
                );
                status
            })
            .collect::<Vec<_>>()
    };
    let forwarded = statuses("forward");
    assert_eq!(forwarded, [200, 200, 401]);
    assert_eq!(statuses("reply"), forwarded);
    let completed = events
        .iter()
        .position(|entry| {
            entry["event"] == "probe" && entry["stage"] == "operation" && entry["outcome"] == "ok"
        })
        .unwrap();
    assert!(
        events[..completed].iter().any(|entry| {
            entry["stage"] == "reply" && entry["outcome"] == "ok" && entry["http_status"] == 401
        }),
        "probe completed before the registration reply drained"
    );
}

#[test]
fn stdio_probe_reports_truncated_upstream_body_without_response_text() {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    thread::spawn(move || {
        let (mut socket, _) = listener.accept().unwrap();
        socket.set_read_timeout(Some(DEADLINE)).unwrap();
        for line in BufReader::new(&socket).lines() {
            if line.unwrap().is_empty() {
                break;
            }
        }
        socket
            .write_all(
                b"HTTP/1.1 200 OK\r\nContent-Length: 500\r\nConnection: close\r\n\r\nprivate-body",
            )
            .unwrap();
    });
    let mut helper = Helper::start();
    let response = helper.call(json!({
        "jsonrpc":"2.0","id":1,"method":"auth.probe_homeserver",
        "params":{"homeserverUrl":url}
    }));
    assert_eq!(response["error"]["code"], -32001);
    let events = diagnostics(&mut helper);
    assert!(
        events
            .iter()
            .all(|event| !event.to_string().contains("private-body"))
    );
    assert!(events.iter().any(|event| event["event"] == "gateway"
        && event["stage"] == "response_body"
        && event["outcome"] == "error"
        && event["http_status"] == 200
        && event["err_kind"] == "upstream"));
}

#[test]
fn stdio_eof_cancels_an_inflight_homeserver_probe() {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let (send, connected) = mpsc::channel();
    thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        stream.set_read_timeout(Some(DEADLINE)).unwrap();
        let mut request = [0; 1024];
        assert!(stream.read(&mut request).unwrap() > 0);
        send.send(stream).unwrap();
    });
    let mut helper = Helper::start();
    helper.send(
        format!(
            "{}\n",
            json!({
                "jsonrpc": "2.0", "id": 1, "method": "auth.probe_homeserver",
                "params": {"homeserverUrl": url},
            })
        )
        .as_bytes(),
    );
    let _server = connected.recv_timeout(DEADLINE).unwrap();
    drop(helper.child.stdin.take());
    assert!(
        helper
            .wait_until(Instant::now() + Duration::from_secs(2))
            .success()
    );
    assert_eq!(
        helper.replies.recv_timeout(DEADLINE),
        Err(mpsc::RecvTimeoutError::Disconnected)
    );
    assert!(diagnostics(&mut helper).iter().any(|entry| {
        entry["event"] == "probe"
            && entry["stage"] == "operation"
            && entry["outcome"] == "error"
            && entry["err_kind"] == "canceled"
    }));
}

#[cfg(any(target_os = "macos", target_os = "linux"))]
#[test]
fn stdio_live_helper_has_no_network_sockets() {
    let mut command = Command::new("sh");
    command.args([
        "-c",
        r#"exec 5<&0; exec "$1""#,
        "helper-fixture",
        env!("CARGO_BIN_EXE_evernet-matrix-helper"),
    ]);
    let mut helper = Helper::start_command(command);
    assert_eq!(helper.rpc("system.ping", 1)["result"]["pong"], true);
    let pid = helper.child.id();
    #[cfg(target_os = "macos")]
    {
        let output = Command::new("/usr/sbin/lsof")
            .args(["-nP", "-p", &pid.to_string(), "-Fft"])
            .output()
            .unwrap();
        assert!(output.status.success() && output.stderr.is_empty());
        let fields = String::from_utf8(output.stdout).unwrap();
        let mut fd = "";
        let mut types = std::collections::BTreeMap::new();
        for line in fields.lines() {
            if let Some(number) = line.strip_prefix('f') {
                fd = number;
            } else if let Some(kind) = line.strip_prefix('t') {
                assert!(
                    matches!(kind, "DIR" | "REG" | "PIPE" | "KQUEUE" | "CHR"),
                    "unexpected descriptor {fd}: {kind}"
                );
                types.insert(fd, kind);
            }
        }
        // fd 5 is an inherited pipe and is independent of the standard descriptors.
        for fd in ["0", "1", "2", "5"] {
            assert_eq!(types.get(fd), Some(&"PIPE"), "descriptor {fd}");
        }
    }
    #[cfg(target_os = "linux")]
    {
        let mut pipes = [false; 3];
        for fd in std::fs::read_dir(format!("/proc/{pid}/fd")).unwrap() {
            let fd = fd.unwrap();
            let target = std::fs::read_link(fd.path()).unwrap();
            let target = target.to_string_lossy();
            assert!(!target.starts_with("socket:"), "unexpected socket: {fd:?}");
            if let Ok(index @ 0..=2) = fd.file_name().to_string_lossy().parse::<usize>() {
                pipes[index] = target.starts_with("pipe:");
            }
        }
        assert_eq!(pipes, [true; 3]);
        assert!(
            std::fs::read_link(format!("/proc/{pid}/fd/5"))
                .unwrap()
                .to_string_lossy()
                .starts_with("pipe:")
        );
    }
    assert!(helper.child.try_wait().unwrap().is_none());
}

#[test]
fn stdio_eof_exits_when_parent_keeps_full_stdout_open() {
    let command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
    let (mut child, _scope) = spawn_helper(command, Stdio::piped());
    let stdout = child.stdout.take().unwrap();
    #[cfg(target_os = "linux")]
    {
        use std::os::fd::AsRawFd;
        // SAFETY: stdout owns a live pipe descriptor, and F_SETPIPE_SZ takes an integer size.
        let capacity = unsafe { libc::fcntl(stdout.as_raw_fd(), libc::F_SETPIPE_SZ, 4096) };
        assert!(
            capacity > 0 && capacity <= 64 * 1024,
            "pipe capacity: {capacity}"
        );
    }
    let mut stdin = child.stdin.take().unwrap();
    let (_sender, replies) = mpsc::channel();
    let mut helper = Helper {
        child,
        replies,
        _scope,
    };
    let request = r#"{"jsonrpc":"2.0","method":"system.ping","id":1}"#;
    let batch = std::iter::repeat_n(request, 1000)
        .collect::<Vec<_>>()
        .join(",");
    let (sender, written) = mpsc::channel();
    thread::spawn(move || {
        let result = writeln!(stdin, "[{batch}]");
        drop(stdin);
        let _ = sender.send(result);
    });
    written.recv_timeout(DEADLINE).unwrap().unwrap();
    assert!(helper.wait().success());
    drop(stdout);
    let mut logs = String::new();
    helper
        .child
        .stderr
        .take()
        .unwrap()
        .read_to_string(&mut logs)
        .unwrap();
    assert!(logs.contains(r#"{"event":"stdin_closed"}"#), "{logs}");
    assert!(logs.contains(r#"{"event":"stdout_stalled"}"#), "{logs}");
}

#[cfg(target_os = "linux")]
struct Scope(std::path::PathBuf);

#[cfg(target_os = "linux")]
impl Scope {
    fn configure(command: &mut Command) -> Self {
        use std::os::unix::fs::DirBuilderExt;
        let mut random = zeroize::Zeroizing::new([0u8; 48]);
        std::fs::File::open("/dev/urandom")
            .unwrap()
            .read_exact(random.as_mut())
            .unwrap();
        let hex = |bytes: &[u8]| bytes.iter().map(|b| format!("{b:02x}")).collect::<String>();
        let run = format!("evernet-s4-{}", hex(&random[..16]));
        let root = std::env::temp_dir().join(format!("{run}-stdio"));
        std::fs::DirBuilder::new()
            .mode(0o700)
            .create(&root)
            .unwrap();
        command
            .env("EVERNET_VERIFY_ROOT", &root)
            .env("EVERNET_VERIFY_RUN", run)
            .env("EVERNET_VERIFY_VAULT_KEY", hex(&random[16..]))
            .env("EVERNET_PROFILE_ID", "alice")
            .env("EVERNET_DATA_DIR", root.join("alice"));
        Self(root)
    }
}

#[cfg(target_os = "linux")]
impl Drop for Scope {
    fn drop(&mut self) {
        std::fs::remove_dir_all(&self.0).expect("remove Linux fixture directory");
    }
}

#[cfg(target_os = "linux")]
#[test]
fn linux_secret_store_contract() {
    let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
    command.env("DBUS_SESSION_BUS_ADDRESS", "unix:path=/dev/null");
    let mut helper = Helper::start_command(command);
    let caps = helper.rpc("system.capabilities", 1);
    let restore = helper.rpc("auth.restore_session", 2);
    if cfg!(feature = "verify-linux-vault") {
        assert_eq!(caps["result"]["secretStore"], "linux-fixture-vault");
        assert_eq!(restore.get("result"), Some(&Value::Null));
    } else {
        assert_eq!(caps["result"]["secretStore"], "unsupported");
        assert_eq!(restore["error"]["code"], -32011);
        let register = helper.call(json!({"jsonrpc":"2.0","id":3,"method":"auth.register",
            "params":{"homeserverUrl":"https://example.org","username":"alice","password":"test-password"}}));
        assert_eq!(register["error"]["code"], -32011);
    }
    let logs = diagnostics(&mut helper);
    for stage in ["operation", "storage_open"] {
        assert!(
            logs.iter().any(|entry| {
                entry["event"] == "restore"
                    && entry["stage"] == stage
                    && if cfg!(feature = "verify-linux-vault") {
                        entry["outcome"] == "ok"
                    } else {
                        entry["outcome"] == "error" && entry["rpc_code"] == -32011
                    }
            }),
            "missing restore/{stage}"
        );
    }
}

#[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
#[test]
fn fixture_rejects_invalid_scope_before_processing_input() {
    use std::os::unix::fs::{DirBuilderExt, PermissionsExt, symlink};
    let reject = |command: &mut Command| {
        let output = command.output().unwrap();
        assert_eq!(output.status.code(), Some(1));
        assert!(output.stdout.is_empty());
        assert_eq!(output.stderr, b"{\"event\":\"invalid_fixture_scope\"}\n");
    };
    {
        let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
        let scope = Scope::configure(&mut command);
        let other = Scope::configure(&mut command);
        reject(
            command
                .env("EVERNET_VERIFY_ROOT", &scope.0)
                .env("EVERNET_DATA_DIR", scope.0.join("alice")),
        );
        drop(other);
    }
    for (var, bad) in [
        ("EVERNET_VERIFY_ROOT", "relative"),
        (
            "EVERNET_VERIFY_RUN",
            "evernet-s4-1111111111111111111111111111111g",
        ),
        ("EVERNET_VERIFY_VAULT_KEY", "bad"),
        ("EVERNET_VERIFY_VAULT_KEY", &"g".repeat(64)),
        ("EVERNET_PROFILE_ID", "../alice"),
        ("EVERNET_PROFILE_ID", ""),
        ("EVERNET_PROFILE_ID", "Alice"),
        ("EVERNET_PROFILE_ID", &"a".repeat(129)),
        ("EVERNET_DATA_DIR", "/tmp"),
    ] {
        let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
        let scope = Scope::configure(&mut command);
        if var == "EVERNET_PROFILE_ID" {
            command.env("EVERNET_DATA_DIR", scope.0.join(bad));
        }
        reject(command.env_remove(var));
        match var {
            "EVERNET_VERIFY_ROOT" => {
                let relative = std::path::Path::new(scope.0.file_name().unwrap());
                command
                    .current_dir(scope.0.parent().unwrap())
                    .env("EVERNET_DATA_DIR", relative.join("alice"));
                reject(command.env(var, relative));
            }
            "EVERNET_VERIFY_RUN" => {
                let renamed = scope.0.join(format!("{bad}-stdio"));
                std::fs::DirBuilder::new()
                    .mode(0o700)
                    .create(&renamed)
                    .unwrap();
                command
                    .env("EVERNET_VERIFY_ROOT", &renamed)
                    .env("EVERNET_DATA_DIR", renamed.join("alice"));
                reject(command.env(var, bad));
            }
            _ => reject(command.env(var, bad)),
        }
    }
    let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
    let scope = Scope::configure(&mut command);
    let root = &scope.0;
    std::fs::set_permissions(root, std::fs::Permissions::from_mode(0o750)).unwrap();
    reject(&mut command);
    std::fs::set_permissions(root, std::fs::Permissions::from_mode(0o700)).unwrap();
    for name in ["alice", ".vault"] {
        let path = root.join(name);
        symlink(root, &path).unwrap();
        reject(&mut command);
        std::fs::remove_file(path).unwrap();
    }
    let dir = root.join(".vault");
    std::fs::create_dir(&dir).unwrap();
    std::fs::set_permissions(&dir, std::fs::Permissions::from_mode(0o755)).unwrap();
    reject(&mut command);
    std::fs::set_permissions(&dir, std::fs::Permissions::from_mode(0o700)).unwrap();
    symlink(root, dir.join("alice.vault")).unwrap();
    reject(&mut command);
    std::fs::remove_file(dir.join("alice.vault")).unwrap();
    let link = root.join(root.file_name().unwrap());
    reject(
        command
            .env("EVERNET_VERIFY_ROOT", &link)
            .env("EVERNET_DATA_DIR", link.join("alice")),
    );
    symlink(root, &link).unwrap();
    reject(
        command
            .env("EVERNET_VERIFY_ROOT", &link)
            .env("EVERNET_DATA_DIR", link.join("alice")),
    );
}

#[cfg(all(target_os = "linux", not(feature = "verify-linux-vault")))]
#[path = "support/secret_service.rs"]
mod secret_service;

#[cfg(windows)]
#[test]
fn windows_profiles_share_the_desktop_root_and_lock_only_the_active_profile() {
    let local = tempfile::tempdir().unwrap();
    let default = local.path().join("EverNet");
    let start = |profile: &str, root: Option<&std::path::Path>| {
        let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
        command
            .env("LOCALAPPDATA", local.path())
            .env_remove("EVERNET_DATA_DIR")
            .env("EVERNET_PROFILE_ID", profile);
        if let Some(root) = root {
            command.env("EVERNET_DATA_DIR", root);
        }
        Helper::start_command(command)
    };
    let mut helper = start("alice", None);
    assert_eq!(
        helper.rpc("system.capabilities", 1)["result"]["secretStore"],
        "windows-dpapi"
    );
    assert!(!default.exists());
    assert_eq!(
        helper.rpc("auth.restore_session", 2).get("result"),
        Some(&Value::Null)
    );
    assert!(default.join("profiles/alice/.profile.lock").is_file());
    let _lock = evernet_matrix_core::profile::Profile::open(&default, "alice").unwrap();
    assert_eq!(
        helper.rpc("auth.restore_session", 3)["error"]["code"],
        -32003
    );
    let other = local.path().join("override");
    assert_eq!(
        start("alice", Some(&other))
            .rpc("auth.restore_session", 4)
            .get("result"),
        Some(&Value::Null)
    );
    let profile = other.join("profiles/alice");
    let lock = std::fs::metadata(profile.join(".profile.lock")).unwrap();
    assert!(lock.is_file());
    assert_eq!(lock.len(), 0);
    std::fs::write(profile.join(".tmpABC123"), b"{").unwrap();
    let mut restarted = start("alice", Some(&other));
    assert_eq!(restarted.rpc("system.ping", 1)["result"]["pong"], true);
    assert_eq!(
        restarted.rpc("system.capabilities", 2)["result"]["secretStore"],
        "windows-dpapi"
    );
    assert_eq!(
        restarted.rpc("auth.restore_session", 3).get("result"),
        Some(&Value::Null)
    );
    assert_eq!(
        start("bob", None)
            .rpc("auth.restore_session", 5)
            .get("result"),
        Some(&Value::Null)
    );
}

#[cfg(windows)]
#[test]
fn windows_invalid_data_roots_report_storage_failure_with_dpapi_available() {
    let local = tempfile::tempdir().unwrap();
    for empty_override in [false, true] {
        let mut command = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"));
        command
            .env_remove("EVERNET_DATA_DIR")
            .env_remove("LOCALAPPDATA");
        if empty_override {
            command
                .env("LOCALAPPDATA", local.path())
                .env("EVERNET_DATA_DIR", "");
        }
        let mut helper = Helper::start_command(command);
        assert_eq!(
            helper.rpc("system.capabilities", 1)["result"]["secretStore"],
            "windows-dpapi"
        );
        assert_eq!(
            helper.rpc("auth.restore_session", 2)["error"]["code"],
            -32003
        );
    }
    assert!(!local.path().join("EverNet").exists());
}

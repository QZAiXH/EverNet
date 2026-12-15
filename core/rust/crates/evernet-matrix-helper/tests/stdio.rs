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
}

impl Helper {
    fn start() -> Self {
        Self::start_command(Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper")))
    }

    fn start_command(mut command: Command) -> Self {
        let mut child = command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        let stdout = child.stdout.take().unwrap();
        let (sender, replies) = mpsc::channel();
        thread::spawn(move || {
            for line in BufReader::new(stdout).lines() {
                if sender.send(line.unwrap()).is_err() {
                    break;
                }
            }
        });
        Self { child, replies }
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
    let child = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"))
        .stdin(Stdio::piped())
        .stdout(stdout_probe.try_clone().unwrap())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let (_sender, replies) = mpsc::channel();
    let mut helper = Helper { child, replies };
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
    let mut child = Command::new(env!("CARGO_BIN_EXE_evernet-matrix-helper"))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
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
    let mut helper = Helper { child, replies };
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

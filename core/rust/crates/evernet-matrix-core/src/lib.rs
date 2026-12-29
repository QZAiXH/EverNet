//! Matrix kernel and transport-independent JSON-RPC dispatch.
#![recursion_limit = "512"]

use serde_json::{Value, json};
use std::io::{self, Write};
use std::time::{Duration, Instant};
use tokio::sync::mpsc;
use zeroize::{Zeroize, Zeroizing};

mod diagnostics;
pub use diagnostics::enable_helper_diagnostics;
mod identity;
#[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
pub mod linux_fixture_vault;
mod local;
mod matrix_transport;
pub mod network;
pub mod profile;
pub mod secrets;
pub mod session_runtime;
pub mod storage;
mod strict_json;

pub const VERSION: &str = env!("CARGO_PKG_VERSION");
pub const IPC_PROTOCOL_VERSION: &str = "0.2.0";
pub const MAX_FRAME_BYTES: u64 = 256 * 1024;
pub const OUTPUT_GRACE: Duration = Duration::from_millis(500);
const PING: &str = "system.ping";
const CAPABILITIES: &str = "system.capabilities";
const SHUTDOWN: &str = "system.shutdown";
const PARSE_ERROR: (i32, &str) = (-32700, "Parse error");
const METHODS: &[&str] = &[
    PING,
    CAPABILITIES,
    SHUTDOWN,
    "auth.probe_homeserver",
    "auth.restore_session",
    "auth.login",
    "auth.register",
    "auth.logout",
    "session.status",
    "devices.list",
    "devices.confirm_password",
    "devices.delete",
    "devices.retry_delete",
    "verification.request_self",
    "verification.accept",
    "verification.start_sas",
    "verification.confirm_sas",
    "verification.mismatch_sas",
    "verification.cancel",
    "recovery.setup",
    "recovery.reset_key",
    "recovery.claim_one_time_key",
    "recovery.recover_with_key",
    "recovery.reset_identity",
];
const BUSINESS_METHODS: &[&str] = &[
    "business.getPublicKey",
    "business.signRegistrationChallenge",
    "business.sign",
];

type RpcError = (i32, &'static str);
type RpcResult = Result<Value, RpcError>;
const INVALID_PARAMS: RpcError = (-32602, "Invalid params");
const OUTPUT_STALLED: RpcError = (-32015, "IPC output stalled");
pub type Frame = Zeroizing<Vec<u8>>;
pub use identity::{MatrixService, SessionCleanupError};

pub struct Dispatch {
    pub response: Option<Value>,
    pub shutdown: bool,
    pub output_stalled: bool,
}

impl Dispatch {
    fn rejected(code: i32, message: &str) -> Self {
        Self {
            response: Some(error_response(&Value::Null, code, message)),
            shutdown: false,
            output_stalled: false,
        }
    }
}

fn error_response(id: &Value, code: i32, message: &str) -> Value {
    json!({"jsonrpc": "2.0", "id": id, "error": {"code": code, "message": message}})
}

/// Builds a parse error for an incomplete or oversized transport frame.
pub fn invalid_frame() -> Value {
    error_response(&Value::Null, PARSE_ERROR.0, PARSE_ERROR.1)
}

pub fn encode_response(mut value: Value) -> Frame {
    let frame = encode_frame(&value).unwrap_or_else(|| {
        let id = value.get("id").unwrap_or(&Value::Null);
        encode_frame(&error_response(id, -32010, "Reply exceeds frame limit")).unwrap_or_else(
            || {
                encode_frame(&error_response(
                    &Value::Null,
                    -32010,
                    "Reply exceeds frame limit",
                ))
                .unwrap()
            },
        )
    });
    wipe_json(&mut value);
    frame
}

fn encode_frame(value: &Value) -> Option<Frame> {
    struct BoundedFrame(Frame);

    impl Write for BoundedFrame {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            if self.0.len() + data.len() >= MAX_FRAME_BYTES as usize {
                return Err(io::ErrorKind::FileTooLarge.into());
            }
            self.0.extend_from_slice(data);
            Ok(data.len())
        }

        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    let mut output = BoundedFrame(Zeroizing::new(Vec::new()));
    serde_json::to_writer(&mut output, value).ok()?;
    output.0.push(b'\n');
    Some(output.0)
}

struct SensitiveJson(Value);

impl Drop for SensitiveJson {
    fn drop(&mut self) {
        wipe_json(&mut self.0);
    }
}

fn wipe_json(value: &mut Value) {
    match value {
        Value::String(text) => text.zeroize(),
        Value::Array(items) => items.iter_mut().for_each(wipe_json),
        Value::Object(fields) => fields.values_mut().for_each(wipe_json),
        _ => {}
    }
}

#[derive(Clone)]
struct Events(mpsc::Sender<Frame>);

impl Events {
    async fn send(&self, method: &'static str, params: Value) {
        let _ = self.enqueue(method, params).await;
    }

    async fn send_bounded(&self, method: &'static str, params: Value) -> Result<(), RpcError> {
        tokio::time::timeout(OUTPUT_GRACE, self.enqueue(method, params))
            .await
            .map_err(|_| OUTPUT_STALLED)?
    }

    async fn enqueue(&self, method: &'static str, params: Value) -> Result<(), RpcError> {
        if let Some(frame) =
            encode_frame(&json!({"jsonrpc": "2.0", "method": method, "params": params}))
        {
            self.0.send(frame).await.map_err(|_| OUTPUT_STALLED)?;
        }
        Ok(())
    }
}

pub async fn dispatch(service: &mut MatrixService, input: &[u8]) -> Dispatch {
    let Ok(request) = strict_json::from_slice(input) else {
        return Dispatch {
            response: Some(invalid_frame()),
            shutdown: false,
            output_stalled: false,
        };
    };
    let mut request = SensitiveJson(request);
    let Value::Array(batch) = &mut request.0 else {
        return dispatch_request(service, &mut request.0).await;
    };
    if batch.is_empty() {
        return Dispatch::rejected(-32600, "Invalid Request");
    }

    let mut shutdown = false;
    let mut responses = SensitiveJson(Value::Array(Vec::new()));
    let mut remaining = MAX_FRAME_BYTES as usize - 3;
    let mut overflow = false;
    for request in batch {
        let reply = dispatch_request(service, request).await;
        if reply.output_stalled {
            return reply;
        }
        shutdown |= reply.shutdown;
        if let Some(response) = reply.response {
            let mut response = SensitiveJson(response);
            match encode_frame(&response.0) {
                Some(encoded) if encoded.len() <= remaining && !overflow => {
                    remaining -= encoded.len();
                    responses
                        .0
                        .as_array_mut()
                        .unwrap()
                        .push(std::mem::take(&mut response.0));
                }
                _ => overflow = true,
            }
        }
    }
    Dispatch {
        response: if overflow {
            Some(error_response(
                &Value::Null,
                -32010,
                "Reply exceeds frame limit",
            ))
        } else if responses
            .0
            .as_array()
            .is_some_and(|array| !array.is_empty())
        {
            Some(std::mem::take(&mut responses.0))
        } else {
            None
        },
        shutdown,
        output_stalled: false,
    }
}

async fn dispatch_request(service: &mut MatrixService, request: &mut Value) -> Dispatch {
    let started = Instant::now();
    let params = SensitiveJson(
        request
            .get_mut("params")
            .map_or(Value::Null, std::mem::take),
    );
    let id = request.get("id");
    let Some(method) = request.get("method").and_then(Value::as_str) else {
        return Dispatch::rejected(-32600, "Invalid Request");
    };
    if request.get("jsonrpc").and_then(Value::as_str) != Some("2.0")
        || id.is_some_and(|value| !(value.is_null() || value.is_string() || value.is_number()))
    {
        return Dispatch::rejected(-32600, "Invalid Request");
    }

    let no_params = match &params.0 {
        Value::Null => request.get("params").is_none(),
        Value::Object(fields) => fields.is_empty(),
        Value::Array(items) => items.is_empty(),
        _ => false,
    };
    let (result, shutdown) = match method {
        PING | CAPABILITIES | SHUTDOWN if !no_params => (Err(INVALID_PARAMS), false),
        PING => (
            Ok(json!({
                "pong": true,
                "version": VERSION,
                "ipcProtocolVersion": IPC_PROTOCOL_VERSION,
                "processingMicros": started.elapsed().as_micros() as u64,
            })),
            false,
        ),
        CAPABILITIES => (
            Ok(json!({
                "matrixEngine": "matrix-sdk-0.20.0",
                "ipcProtocolVersion": IPC_PROTOCOL_VERSION,
                "methods": METHODS,
                "businessMethods": BUSINESS_METHODS,
                "messagingMethods": identity::messaging::METHODS,
                "fileMethods": identity::files::METHODS,
                "sqlcipherVersion": storage::sqlcipher_version().unwrap_or_default(),
                "secretStore": service.secret_store_name(),
            })),
            false,
        ),
        SHUTDOWN => (Ok(json!({"shutdown": true})), true),
        "recovery.claim_one_time_key" if id.is_none() => (Err(INVALID_PARAMS), false),
        method
            if METHODS.contains(&method)
                || BUSINESS_METHODS.contains(&method)
                || identity::messaging::METHODS.contains(&method)
                || identity::files::METHODS.contains(&method) =>
        {
            (service.call(method, &params.0, no_params).await, false)
        }
        _ => (Err((-32601, "Method not found")), false),
    };
    if result == Err(OUTPUT_STALLED) {
        return Dispatch {
            response: None,
            shutdown: false,
            output_stalled: true,
        };
    }
    let response = match (id, result) {
        (Some(id), Ok(result)) => {
            let mut response = json!({"jsonrpc": "2.0", "id": id});
            response["result"] = result;
            Some(response)
        }
        (Some(id), Err((code, message))) => Some(error_response(id, code, message)),
        (None, Ok(mut result)) => {
            wipe_json(&mut result);
            None
        }
        (None, Err(_)) => None,
    };
    Dispatch {
        response,
        shutdown,
        output_stalled: false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn dispatch(input: &[u8]) -> Dispatch {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                let (output, _input) = mpsc::channel(4);
                super::dispatch(&mut MatrixService::from_env(output), input).await
            })
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn environment_service_never_selects_the_fixture_vault() {
        let reply = dispatch(br#"{"jsonrpc":"2.0","method":"system.capabilities","id":1}"#);
        assert!(matches!(
            reply.response.unwrap()["result"]["secretStore"].as_str(),
            Some("unsupported" | "linux-secret-service")
        ));
    }

    #[test]
    fn ping_preserves_id_and_reports_versions_and_processing_time() {
        let reply = dispatch(br#"{"jsonrpc":"2.0","method":"system.ping","id":"ping"}"#);
        let response = reply.response.unwrap();
        assert_eq!(response["id"], "ping");
        assert_eq!(response["jsonrpc"], "2.0");
        assert_eq!(response["result"]["pong"], true);
        assert_eq!(response["result"]["version"], "0.1.0");
        assert_eq!(response["result"]["ipcProtocolVersion"], "0.2.0");
        assert!(response["result"]["processingMicros"].is_u64());
        assert!(!reply.shutdown);
    }

    #[test]
    fn invalid_requests_return_standard_errors_without_echoing_input() {
        let cases: &[(&[u8], i64, serde_json::Value)] = &[
            (br#"{"secret": "# as &[u8], -32700, json!(null)),
            (br#"[]"#, -32600, json!(null)),
            (
                br#"{"jsonrpc":"1.0","method":"system.ping","id":1}"#,
                -32600,
                json!(null),
            ),
            (
                br#"{"jsonrpc":"2.0","method":"system.ping","id":true}"#,
                -32600,
                json!(null),
            ),
            (
                br#"{"jsonrpc":"2.0","method":"secret","id":2}"#,
                -32601,
                json!(2),
            ),
            (
                br#"{"jsonrpc":"2.0","method":"system.shutdown","params":{"secret":1},"id":3}"#,
                -32602,
                json!(3),
            ),
            (
                br#"{"jsonrpc":"2.0","method":"system.ping","params":null,"id":4}"#,
                -32602,
                json!(4),
            ),
        ];
        for (input, code, id) in cases {
            let reply = dispatch(input);
            assert!(!reply.shutdown);
            let response = reply.response.unwrap();
            assert_eq!(response["jsonrpc"], "2.0");
            assert_eq!(response["error"]["code"], *code);
            assert_eq!(response["id"], *id);
            assert!(response.get("result").is_none());
            assert!(!response.to_string().contains("secret"));
        }
    }

    #[test]
    fn notifications_have_no_response_and_explicit_null_ids_do() {
        let notification = dispatch(br#"{"jsonrpc":"2.0","method":"system.ping"}"#);
        assert!(notification.response.is_none());
        let request =
            dispatch(br#"{"jsonrpc":"2.0","method":"system.ping","id":null,"params":[]}"#);
        assert_eq!(request.response.unwrap()["result"]["pong"], true);
    }

    #[test]
    fn singleton_batch_keeps_array_envelope() {
        let reply = dispatch(br#"[{"jsonrpc":"2.0","method":"system.ping","id":41}]"#);
        let response = reply.response.unwrap();
        assert_eq!(response.as_array().unwrap().len(), 1);
        assert_eq!(response[0]["id"], 41);
        assert_eq!(response[0]["result"]["pong"], true);
    }

    #[test]
    fn batch_skips_notifications_and_preserves_errors_and_request_ids() {
        let reply = dispatch(
            br#"[
              {"jsonrpc":"2.0","method":"system.ping"},
              42,
              {"jsonrpc":"2.0","method":"unknown","id":"unknown"},
              {"jsonrpc":"2.0","method":"system.capabilities","id":"capabilities"}
            ]"#,
        );
        let response = reply.response.unwrap();
        assert_eq!(response.as_array().unwrap().len(), 3);
        assert_eq!(response[0]["error"]["code"], -32600);
        assert!(response[0]["id"].is_null());
        assert_eq!(response[1]["error"]["code"], -32601);
        assert_eq!(response[1]["id"], "unknown");
        assert_eq!(response[2]["id"], "capabilities");
        assert_eq!(response[2]["result"]["matrixEngine"], "matrix-sdk-0.20.0");
        assert!(!reply.shutdown);
    }

    #[test]
    fn batch_of_notifications_has_no_response() {
        let reply = dispatch(
            br#"[{"jsonrpc":"2.0","method":"system.ping"},{"jsonrpc":"2.0","method":"system.shutdown"}]"#,
        );
        assert!(reply.response.is_none());
        assert!(reply.shutdown);
    }
}

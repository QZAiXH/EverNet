//! S0a Matrix kernel capabilities and transport-independent JSON-RPC dispatch.

use serde_json::{Value, json};
use std::time::Instant;

pub mod network;
pub mod profile;
pub mod secrets;
pub mod session_runtime;
pub mod storage;

pub const VERSION: &str = env!("CARGO_PKG_VERSION");
pub const IPC_PROTOCOL_VERSION: &str = "0.1.0";
pub const MAX_FRAME_BYTES: u64 = 64 * 1024;
const PING: &str = "system.ping";
const CAPABILITIES: &str = "system.capabilities";
const SHUTDOWN: &str = "system.shutdown";
const PARSE_ERROR: (i32, &str) = (-32700, "Parse error");

pub struct Capabilities {
    pub matrix_engine: &'static str,
    pub ipc_protocol_version: &'static str,
    pub methods: [&'static str; 3],
}

pub fn capabilities() -> Capabilities {
    Capabilities {
        matrix_engine: "skeleton",
        ipc_protocol_version: IPC_PROTOCOL_VERSION,
        methods: [PING, CAPABILITIES, SHUTDOWN],
    }
}

pub struct Dispatch {
    pub response: Option<Value>,
    pub shutdown: bool,
}

impl Dispatch {
    fn rejected(code: i32, message: &str) -> Self {
        Self {
            response: Some(error_response(&Value::Null, code, message)),
            shutdown: false,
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

/// Dispatches one frame, including all requests in a batch before requesting shutdown.
pub fn dispatch(input: &[u8]) -> Dispatch {
    let Ok(request) = serde_json::from_slice::<Value>(input) else {
        return Dispatch {
            response: Some(invalid_frame()),
            shutdown: false,
        };
    };
    let Value::Array(batch) = request else {
        return dispatch_request(&request);
    };
    if batch.is_empty() {
        return Dispatch::rejected(-32600, "Invalid Request");
    }

    let mut shutdown = false;
    let mut responses = Vec::new();
    for request in &batch {
        let reply = dispatch_request(request);
        shutdown |= reply.shutdown;
        responses.extend(reply.response);
    }
    Dispatch {
        response: (!responses.is_empty()).then_some(Value::Array(responses)),
        shutdown,
    }
}

fn dispatch_request(request: &Value) -> Dispatch {
    let started = Instant::now();
    let id = request.get("id");
    let Some(method) = request.get("method").and_then(Value::as_str) else {
        return Dispatch::rejected(-32600, "Invalid Request");
    };
    if request.get("jsonrpc").and_then(Value::as_str) != Some("2.0")
        || id.is_some_and(|value| !(value.is_null() || value.is_string() || value.is_number()))
    {
        return Dispatch::rejected(-32600, "Invalid Request");
    }

    let no_params = match request.get("params") {
        None => true,
        Some(Value::Object(fields)) => fields.is_empty(),
        Some(Value::Array(items)) => items.is_empty(),
        _ => false,
    };
    let (result, shutdown) = match method {
        PING | CAPABILITIES | SHUTDOWN if !no_params => (Err((-32602, "Invalid params")), false),
        PING => (
            Ok(json!({
                "pong": true,
                "version": VERSION,
                "ipcProtocolVersion": IPC_PROTOCOL_VERSION,
                "processingMicros": started.elapsed().as_micros() as u64,
            })),
            false,
        ),
        CAPABILITIES => {
            let capabilities = capabilities();
            (
                Ok(json!({
                    "matrixEngine": capabilities.matrix_engine,
                    "ipcProtocolVersion": capabilities.ipc_protocol_version,
                    "methods": capabilities.methods,
                })),
                false,
            )
        }
        SHUTDOWN => (Ok(json!({"shutdown": true})), true),
        _ => (Err((-32601, "Method not found")), false),
    };
    let response = id.map(|id| match result {
        Ok(result) => json!({"jsonrpc": "2.0", "id": id, "result": result}),
        Err((code, message)) => error_response(id, code, message),
    });
    Dispatch { response, shutdown }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn ping_preserves_id_and_reports_versions_and_processing_time() {
        let reply = dispatch(br#"{"jsonrpc":"2.0","method":"system.ping","id":"ping"}"#);
        let response = reply.response.unwrap();
        assert_eq!(response["id"], "ping");
        assert_eq!(response["jsonrpc"], "2.0");
        assert_eq!(response["result"]["pong"], true);
        assert_eq!(response["result"]["version"], "0.1.0");
        assert_eq!(response["result"]["ipcProtocolVersion"], "0.1.0");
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
        assert_eq!(response[2]["result"]["matrixEngine"], "skeleton");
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

//! Closed stderr vocabulary shared with the desktop helper log reader.
use std::{
    io::{self, Write},
    sync::atomic::{AtomicBool, Ordering},
    time::Instant,
};

use serde::Serialize;
use serde_json::json;

static ENABLED: AtomicBool = AtomicBool::new(false);

/// Opt in only in the helper process, which has a dedicated stderr reader.
pub fn enable_helper_diagnostics() {
    ENABLED.store(true, Ordering::Relaxed);
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum Event {
    Gateway,
    Probe,
    Restore,
    Logout,
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum Stage {
    Operation,
    ClientBuild,
    VersionsRequest,
    RegisterRequest,
    StorageOpen,
    SessionCheck,
    RemoteLogout,
    ProfileCleanup,
    GatewayStart,
    Accept,
    Parse,
    Forward,
    ResponseBody,
    Reply,
    Drain,
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum Failure {
    Rpc(i32),
    Canceled,
    Ipc,
    Timeout,
    Rejected,
    Upstream,
    Capacity,
}

pub(crate) struct Span {
    event: Event,
    stage: Stage,
    started: Instant,
    finished: bool,
    status: Option<u16>,
    os_error: Option<u32>,
}

impl Span {
    pub(crate) fn start(event: Event, stage: Stage) -> Self {
        let span = Self {
            event,
            stage,
            started: Instant::now(),
            finished: false,
            status: None,
            os_error: None,
        };
        // Idle listeners can wait indefinitely (32 simultaneous instances on Windows).
        if !matches!(span.stage, Stage::Accept) {
            span.emit("start", None);
        }
        span
    }

    pub(crate) fn rpc<T>(
        self,
        action: impl Future<Output = Result<T, crate::RpcError>>,
    ) -> impl Future<Output = Result<T, crate::RpcError>> {
        // Keep large SDK futures out of the enclosing dispatch future, including
        // nested logout → restore calls on small runtime stacks.
        let action = Box::pin(action);
        async move {
            let result = action.await;
            self.finish(result.as_ref().err().map(|error| Failure::Rpc(error.0)));
            result
        }
    }

    pub(crate) fn gateway(stage: Stage) -> Self {
        Self::start(Event::Gateway, stage)
    }

    pub(crate) fn status(&mut self, status: reqwest::StatusCode) {
        self.status = Some(status.as_u16()).filter(|code| (100..=599).contains(code));
    }

    pub(crate) fn upstream_error(mut self, error: &reqwest::Error) {
        if let Some(status) = error.status() {
            self.status(status);
        }
        self.finish(Some(if error.is_timeout() {
            Failure::Timeout
        } else {
            Failure::Upstream
        }));
    }

    pub(crate) async fn reply(
        status: reqwest::StatusCode,
        action: impl Future<Output = io::Result<()>>,
    ) -> Result<(), ()> {
        let mut span = Self::gateway(Stage::Reply);
        span.status(status);
        span.io(action.await).map_err(|_| ())
    }

    pub(crate) fn io_error(&mut self, error: &io::Error) {
        self.os_error = error.raw_os_error().map(|code| code as u32);
    }

    pub(crate) fn io<T>(mut self, result: io::Result<T>) -> io::Result<T> {
        if let Err(error) = &result {
            self.io_error(error);
            self.finish(Some(Failure::Ipc));
        } else {
            self.finish(None);
        }
        result
    }

    pub(crate) fn finish(mut self, failure: Option<Failure>) {
        self.finished = true;
        self.emit(if failure.is_some() { "error" } else { "ok" }, failure);
    }

    fn emit(&self, outcome: &str, failure: Option<Failure>) {
        if !ENABLED.load(Ordering::Relaxed) {
            return;
        }
        let mut line = json!({
            "event": self.event,
            "stage": self.stage,
            "outcome": outcome,
            "dur_ms": self.started.elapsed().as_millis() as u64,
        });
        if let Some(status) = self.status {
            line["http_status"] = json!(status);
        }
        if let Some(code) = self.os_error {
            line[if cfg!(windows) {
                "win32_err"
            } else {
                "os_errno"
            }] = json!(code);
        }
        if let Some(failure) = failure {
            if let Failure::Rpc(code) = failure {
                line["err_kind"] = json!("rpc");
                line["rpc_code"] = json!(code);
            } else {
                line["err_kind"] = json!(failure);
            }
        }
        let _ = writeln!(io::stderr().lock(), "{line}");
    }
}

impl Drop for Span {
    fn drop(&mut self) {
        if !self.finished && !matches!(self.stage, Stage::Accept) {
            self.emit("error", Some(Failure::Canceled));
        }
    }
}

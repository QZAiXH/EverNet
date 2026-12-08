#[cfg(unix)]
mod parent_watch;

use evernet_matrix_core::{MAX_FRAME_BYTES, dispatch, invalid_frame};
use serde_json::Value;
use std::io::{self, BufRead, Read, Write};
use std::process::ExitCode;
use std::sync::mpsc::{self, SyncSender, TrySendError};
use std::thread;
use std::time::{Duration, Instant};

const OUTPUT_GRACE: Duration = Duration::from_millis(500);
const MAX_PENDING_REPLIES: usize = 16;

enum StdioEvent {
    InputFinished(io::Result<bool>),
    OutputFinished(io::Result<()>),
}

fn main() -> ExitCode {
    #[cfg(unix)]
    if parent_watch::start().is_err() {
        log("parent_watch_error");
        return ExitCode::FAILURE;
    }
    log("started");
    let (replies, pending) = mpsc::sync_channel(MAX_PENDING_REPLIES);
    let (finished, events) = mpsc::channel();
    let input_finished = finished.clone();
    thread::spawn(move || {
        let result = serve(io::stdin().lock(), &replies);
        // Report the input result before closing the reply queue. A successful
        // output completion must follow the input event.
        let _ = input_finished.send(StdioEvent::InputFinished(result));
        drop(replies);
    });
    thread::spawn(move || {
        let stdout = io::stdout();
        let mut output = stdout.lock();
        let result = pending
            .iter()
            .try_for_each(|response| write_response(&mut output, &response));
        drop(output);
        let _ = finished.send(StdioEvent::OutputFinished(result));
    });
    let success = match events.recv() {
        Ok(StdioEvent::InputFinished(Ok(success))) => success,
        Ok(StdioEvent::InputFinished(Err(error))) if error.kind() == io::ErrorKind::TimedOut => {
            log("stdout_stalled");
            exit_without_flushing_stdout(true);
        }
        Ok(StdioEvent::InputFinished(Err(_))) => {
            log("io_error");
            false
        }
        Ok(StdioEvent::OutputFinished(Err(_))) => exit_on_stdout_error(),
        _ => {
            log("io_error");
            return ExitCode::FAILURE;
        }
    };
    match events.recv_timeout(OUTPUT_GRACE) {
        Ok(StdioEvent::OutputFinished(Ok(()))) if success => ExitCode::SUCCESS,
        Ok(StdioEvent::OutputFinished(Ok(()))) => ExitCode::FAILURE,
        Ok(StdioEvent::OutputFinished(Err(_))) => exit_on_stdout_error(),
        Err(mpsc::RecvTimeoutError::Timeout) => {
            log("stdout_stalled");
            exit_without_flushing_stdout(success);
        }
        _ => {
            log("io_error");
            ExitCode::FAILURE
        }
    }
}

fn exit_on_stdout_error() -> ! {
    log("stdout_write_error");
    std::process::exit(1);
}

fn serve(mut input: impl BufRead, replies: &SyncSender<Value>) -> io::Result<bool> {
    let mut frame = Vec::new();
    loop {
        frame.clear();
        let length = (&mut input)
            .take(MAX_FRAME_BYTES + 1)
            .read_until(b'\n', &mut frame)?;
        if length == 0 {
            log("stdin_closed");
            return Ok(true);
        }
        if frame.last() != Some(&b'\n') {
            queue_response(replies, invalid_frame())?;
            let oversized = length as u64 > MAX_FRAME_BYTES;
            log(if oversized {
                "frame_too_large"
            } else {
                "stdin_closed"
            });
            return Ok(!oversized);
        }
        let reply = dispatch(&frame);
        if let Some(response) = reply.response {
            queue_response(replies, response)?;
        }
        if reply.shutdown {
            log("shutdown");
            return Ok(true);
        }
    }
}

// Bound memory and time if a live parent sends faster than it reads. EOF and
// shutdown still give the worker a separate grace period to flush queued replies.
fn queue_response(replies: &SyncSender<Value>, mut response: Value) -> io::Result<()> {
    let deadline = Instant::now() + OUTPUT_GRACE;
    loop {
        match replies.try_send(response) {
            Ok(()) => return Ok(()),
            Err(TrySendError::Disconnected(_)) => return Err(io::ErrorKind::BrokenPipe.into()),
            Err(TrySendError::Full(_)) if Instant::now() >= deadline => {
                return Err(io::ErrorKind::TimedOut.into());
            }
            Err(TrySendError::Full(pending)) => response = pending,
        }
        thread::sleep(Duration::from_millis(1));
    }
}

// Normal Rust shutdown flushes global stdout. When its lock is held by a
// stalled writer, exit through the platform API so the OS releases the pipes.
#[cfg(unix)]
fn exit_without_flushing_stdout(success: bool) -> ! {
    // SAFETY: _exit terminates only this process and does not acquire stdio locks.
    unsafe { libc::_exit(i32::from(!success)) }
}

#[cfg(windows)]
fn exit_without_flushing_stdout(success: bool) -> ! {
    #[link(name = "kernel32")]
    unsafe extern "system" {
        fn ExitProcess(code: u32) -> !;
    }
    // SAFETY: ExitProcess terminates only this process and releases its handles.
    unsafe { ExitProcess(u32::from(!success)) }
}

fn write_response(output: &mut impl Write, response: &Value) -> io::Result<()> {
    serde_json::to_writer(&mut *output, response)?;
    output.write_all(b"\n")?;
    output.flush()
}

fn log(event: &'static str) {
    let _ = writeln!(io::stderr().lock(), "{{\"event\":\"{event}\"}}");
}

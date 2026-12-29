#[cfg(all(target_os = "macos", feature = "verify-s1"))]
mod fixture_keychain;
#[cfg(unix)]
mod parent_watch;
#[cfg(all(target_os = "macos", feature = "verify-s1"))]
mod verify_s1;

use evernet_matrix_core::{
    Frame, MAX_FRAME_BYTES, MatrixService, OUTPUT_GRACE, SessionCleanupError, dispatch,
    encode_response, invalid_frame,
};
use std::io::{self, BufRead, Read, Write};
use std::process::ExitCode;
use std::sync::{
    Arc,
    atomic::{AtomicBool, Ordering},
};
use std::thread;
use tokio::sync::{mpsc, oneshot, watch};
use tokio::time::timeout;
use zeroize::Zeroizing;

const MAX_PENDING_FRAMES: usize = 16;

fn main() -> ExitCode {
    #[cfg(unix)]
    if parent_watch::start().is_err() {
        log("parent_watch_error");
        return ExitCode::FAILURE;
    }
    #[cfg(all(target_os = "macos", feature = "verify-s1"))]
    let fixture = match fixture_keychain::FixtureKeychain::from_env() {
        Ok(fixture) => fixture,
        Err(label) => {
            eprintln!("verify-s1 driver: {label}");
            return ExitCode::FAILURE;
        }
    };
    #[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
    let vault = match evernet_matrix_core::linux_fixture_vault::LinuxFixtureVault::from_env() {
        Ok(vault) => vault,
        Err(_) => {
            log("invalid_fixture_scope");
            return ExitCode::FAILURE;
        }
    };
    evernet_matrix_core::enable_helper_diagnostics();
    log("started");
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build();
    match runtime {
        Ok(runtime) => {
            #[cfg(all(target_os = "macos", feature = "verify-s1"))]
            {
                if let Some(mode) = std::env::args().nth(1) {
                    return runtime.block_on(verify_s1::probe(&fixture, &mode));
                }
                let store = match fixture.helper_store() {
                    Ok(store) => store,
                    Err(label) => {
                        eprintln!("verify-s1 driver: {label}");
                        return ExitCode::FAILURE;
                    }
                };
                runtime.block_on(run(|output| {
                    MatrixService::with_fixture_secrets(output, store)
                }))
            }
            #[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
            {
                runtime.block_on(run(|output| {
                    MatrixService::with_fixture_secrets(output, vault)
                }))
            }
            #[cfg(not(any(
                all(target_os = "macos", feature = "verify-s1"),
                all(target_os = "linux", feature = "verify-linux-vault")
            )))]
            runtime.block_on(run(MatrixService::from_env))
        }
        Err(_) => {
            log("io_error");
            ExitCode::FAILURE
        }
    }
}

async fn run(make_service: impl FnOnce(mpsc::Sender<Frame>) -> MatrixService) -> ExitCode {
    let (output, mut replies) = mpsc::channel::<Frame>(MAX_PENDING_FRAMES);
    let (input, mut frames) = mpsc::channel::<Frame>(MAX_PENDING_FRAMES);
    let (end_input, mut input_done) = watch::channel(None);
    let (end_output, mut output_done) = oneshot::channel();
    let shutting_down = Arc::new(AtomicBool::new(false));
    let input_shutdown = shutting_down.clone();
    thread::spawn(move || {
        let success =
            read_input(io::stdin().lock(), &input, &input_shutdown).unwrap_or_else(|_| {
                log("io_error");
                false
            });
        let _ = end_input.send(Some(success));
        drop(input);
    });
    thread::spawn(move || {
        let result = (|| {
            let mut stdout = io::stdout().lock();
            while let Some(frame) = replies.blocking_recv() {
                stdout.write_all(&frame)?;
                stdout.flush()?;
            }
            Ok::<_, io::Error>(())
        })();
        let _ = end_output.send(result);
    });

    let mut service = make_service(output.clone());
    let success = tokio::select! {
        result = serve(&mut service, &mut frames, &mut input_done, &output, &shutting_down) => result,
        _ = &mut output_done => {
            log("stdout_write_error");
            let _ = service.close().await;
            return ExitCode::FAILURE;
        }
    };
    let closed = service.close().await.is_ok();
    drop(service);
    drop(output);
    match timeout(OUTPUT_GRACE, output_done).await {
        Ok(Ok(Ok(()))) if success && closed => ExitCode::SUCCESS,
        Ok(Ok(Ok(()))) => ExitCode::FAILURE,
        Ok(_) => {
            log("stdout_write_error");
            ExitCode::FAILURE
        }
        Err(_) => {
            log("stdout_stalled");
            exit_without_flushing_stdout(success && closed);
        }
    }
}

fn read_input(
    mut input: impl BufRead,
    frames: &mpsc::Sender<Frame>,
    shutting_down: &AtomicBool,
) -> io::Result<bool> {
    loop {
        let mut frame = Zeroizing::new(Vec::new());
        let length = (&mut input)
            .take(MAX_FRAME_BYTES + 1)
            .read_until(b'\n', &mut frame)?;
        if length == 0 {
            if !shutting_down.load(Ordering::Acquire) {
                log("stdin_closed");
            }
            return Ok(true);
        }
        if frame.last() != Some(&b'\n') {
            let oversized = length as u64 > MAX_FRAME_BYTES;
            log(if oversized {
                "frame_too_large"
            } else {
                "stdin_closed"
            });
            let _ = frames.blocking_send(frame);
            return Ok(!oversized);
        }
        if frames.blocking_send(frame).is_err() {
            return Ok(true);
        }
    }
}

async fn serve(
    service: &mut MatrixService,
    frames: &mut mpsc::Receiver<Frame>,
    input_done: &mut watch::Receiver<Option<bool>>,
    output: &mpsc::Sender<Frame>,
    shutting_down: &AtomicBool,
) -> bool {
    loop {
        let frame = tokio::select! {
            biased;
            generation = service.wait_for_session_cleanup() => {
                match service.handle_session_cleanup(generation).await {
                    Ok(()) => {}
                    Err(SessionCleanupError::Profile(_)) => log("profile_cleanup_failed"),
                    Err(SessionCleanupError::OutputStalled) => {
                        return input_done.borrow().unwrap_or(false);
                    }
                }
                continue;
            }
            frame = frames.recv() => frame,
        };
        let Some(frame) = frame else {
            return input_done.borrow().unwrap_or(false);
        };
        if frame.len() as u64 > MAX_FRAME_BYTES || frame.last() != Some(&b'\n') {
            if timeout(OUTPUT_GRACE, output.send(encode_response(invalid_frame())))
                .await
                .is_err()
            {
                return false;
            }
            return frame.len() as u64 <= MAX_FRAME_BYTES;
        }
        let reply = tokio::select! {
            biased;
            reply = dispatch(service, &frame) => reply,
            end = input_done.wait_for(Option::is_some) => return end.ok().and_then(|value| *value).unwrap_or(false),
        };
        if reply.output_stalled {
            return input_done.borrow().unwrap_or(false);
        }
        if reply.shutdown {
            shutting_down.store(true, Ordering::Release);
            log("shutdown");
        }
        if let Some(response) = reply.response {
            match timeout(OUTPUT_GRACE, output.send(encode_response(response))).await {
                Ok(Ok(())) => {}
                Ok(Err(_)) => return false,
                Err(_) => return input_done.borrow().unwrap_or(false),
            }
        }
        if reply.shutdown {
            return true;
        }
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

fn log(event: &'static str) {
    let _ = writeln!(io::stderr().lock(), "{{\"event\":\"{event}\"}}");
}

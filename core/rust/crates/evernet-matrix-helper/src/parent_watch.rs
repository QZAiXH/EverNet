use std::env::{self, VarError};
use std::io;

pub fn start() -> io::Result<()> {
    let parent = match env::var("EVERNET_HELPER_PARENT_PID") {
        Ok(value) => value.parse::<libc::pid_t>().map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "invalid expected parent PID")
        })?,
        Err(VarError::NotPresent) => parent_pid(),
        Err(error) => return Err(io::Error::new(io::ErrorKind::InvalidInput, error)),
    };
    check_parent(parent);

    std::thread::Builder::new()
        .name("parent-watch".into())
        .spawn(move || {
            wait_for_parent(parent);
            // Use a process ID check when the platform event source is unavailable.
            loop {
                check_parent(parent);
                std::thread::sleep(std::time::Duration::from_millis(50));
            }
        })?;
    Ok(())
}

fn parent_pid() -> libc::pid_t {
    // SAFETY: getppid has no arguments and returns the current parent process ID.
    unsafe { libc::getppid() }
}

fn check_parent(parent: libc::pid_t) {
    if parent <= 1 || parent_pid() != parent {
        exit_after_parent_death();
    }
}

fn exit_after_parent_death() -> ! {
    // SAFETY: _exit closes descriptors without waiting on the main thread's stdio locks.
    unsafe { libc::_exit(0) }
}

#[cfg(target_os = "linux")]
fn wait_for_parent(parent: libc::pid_t) {
    use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};

    // SAFETY: pidfd_open receives a process ID and zero flags, so it watches the entire process.
    let flags: libc::c_uint = 0;
    let fd = unsafe { libc::syscall(libc::SYS_pidfd_open, parent, flags) };
    if fd < 0 {
        return;
    }
    // SAFETY: successful pidfd_open returns a new owned descriptor.
    let fd = unsafe { OwnedFd::from_raw_fd(fd as libc::c_int) };
    check_parent(parent);
    let mut poll_fd = libc::pollfd {
        fd: fd.as_raw_fd(),
        events: libc::POLLIN,
        revents: 0,
    };
    loop {
        // SAFETY: poll receives a valid array of one descriptor and an infinite timeout.
        let count = unsafe { libc::poll(&mut poll_fd, 1, -1) };
        if count > 0 && poll_fd.revents & (libc::POLLIN | libc::POLLHUP) != 0 {
            exit_after_parent_death();
        }
        if count >= 0 || io::Error::last_os_error().kind() != io::ErrorKind::Interrupted {
            return;
        }
    }
}

#[cfg(any(
    target_os = "macos",
    target_os = "freebsd",
    target_os = "netbsd",
    target_os = "openbsd",
    target_os = "dragonfly",
))]
fn wait_for_parent(parent: libc::pid_t) {
    use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
    use std::ptr::{null, null_mut};

    // SAFETY: kqueue has no arguments and returns a new owned descriptor on success.
    let queue = unsafe { libc::kqueue() };
    if queue < 0 {
        return;
    }
    // SAFETY: queue is a new valid descriptor. kevent uses only integral and nullable pointer fields.
    let queue = unsafe { OwnedFd::from_raw_fd(queue) };
    let mut event: libc::kevent = unsafe { std::mem::zeroed() };
    event.ident = parent as libc::uintptr_t;
    event.filter = libc::EVFILT_PROC;
    event.flags = libc::EV_ADD | libc::EV_ONESHOT;
    event.fflags = libc::NOTE_EXIT;
    // SAFETY: the initialized change is valid for one registration, with no output events requested.
    if unsafe { libc::kevent(queue.as_raw_fd(), &event, 1, null_mut(), 0, null()) } < 0 {
        return;
    }
    check_parent(parent);
    loop {
        // SAFETY: no changes are supplied, and event is writable for one result.
        let count = unsafe { libc::kevent(queue.as_raw_fd(), null(), 0, &mut event, 1, null()) };
        if count > 0 && event.flags & libc::EV_ERROR == 0 && event.fflags & libc::NOTE_EXIT != 0 {
            exit_after_parent_death();
        }
        if count >= 0 || io::Error::last_os_error().kind() != io::ErrorKind::Interrupted {
            return;
        }
    }
}

#[cfg(not(any(
    target_os = "linux",
    target_os = "macos",
    target_os = "freebsd",
    target_os = "netbsd",
    target_os = "openbsd",
    target_os = "dragonfly",
)))]
fn wait_for_parent(_: libc::pid_t) {}

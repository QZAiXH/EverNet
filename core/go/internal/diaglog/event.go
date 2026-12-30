// Package diaglog validates and stores closed-vocabulary desktop diagnostics.
package diaglog

import (
	"encoding/json"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

// Packagers set buildVersion with -X. Validate both the linked value and
// historical headers before they cross the diagnostic boundary.
var buildVersion string

// Match the bounded Debian version grammar in tools/packaging/common.py.
var releaseVersion = regexp.MustCompile(`^[0-9][0-9A-Za-z.+~]*(?:-[0-9A-Za-z.+~]+)*$`)

func validVersion(version string) bool {
	return len(version) <= 64 && releaseVersion.MatchString(version)
}

func AppVersion() string {
	if validVersion(buildVersion) {
		return buildVersion
	}
	return "0.1.0-s0a"
}

type Event struct {
	Op         string `json:"op"`
	Stage      string `json:"stage"`
	Outcome    string `json:"outcome"`
	ErrKind    string `json:"err_kind,omitempty"`
	DurMS      int64  `json:"dur_ms"`
	OSErrno    uint32 `json:"os_errno,omitempty"`
	Win32Err   uint32 `json:"win32_err,omitempty"`
	RPCCode    int32  `json:"rpc_code,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	Backend    string `json:"backend,omitempty"`
	ArgKind    string `json:"arg_kind,omitempty"`
	Attempt    uint64 `json:"attempt,omitempty"`
}

func (e *Event) SetErrno(code syscall.Errno) {
	if runtime.GOOS == "windows" {
		e.Win32Err = uint32(code)
	} else {
		e.OSErrno = uint32(code)
	}
}

type Line struct {
	TS   time.Time `json:"ts"`
	Comp string    `json:"comp"`
	Gen  uint64    `json:"gen"`
	Event
	App           string `json:"app,omitempty"`
	OS            string `json:"os,omitempty"`
	Arch          string `json:"arch,omitempty"`
	StartupReason string `json:"startup_reason,omitempty"`
	PreviousCrash *bool  `json:"previous_crash,omitempty"`
}

var stages = map[string][]string{
	"config":           {"load"},
	"session":          {"startup", "shutdown"},
	"helper":           {"path", "pipe", "spawn", "ping", "capabilities", "exit", "watch", "close"},
	"probe_homeserver": {"validate", "request", "state", "keyring"},
	"tier":             {"validate", "directory", "verify", "config", "spawn", "unix_socket", "named_pipe", "exit", "job", "stop", "cleanup", "recover"},
	"mesh":             strings.Fields("open recover lease elevate auth device route dns dns_rollback drop_privileges configure relay close cleanup service job startup_cleanup pipe parent_exit wintun_verify wintun_load nrpt nrpt_rollback route_rollback shutdown_cleanup"),
	"desktop_log":      {"read"},
	"service_log":      {"read"},
	"stderr":           strings.Fields("started stdin_closed shutdown frame_too_large io_error parent_watch_error stdout_write_error stdout_stalled profile_cleanup_failed log_redacted"),
	"probe":            {"operation", "client_build", "versions_request", "register_request"},
	"restore":          {"operation", "storage_open", "session_check"},
	"logout":           {"operation", "remote_logout", "profile_cleanup"},
	"gateway":          {"gateway_start", "accept", "parse", "forward", "response_body", "reply", "drain"},
}

var states = strings.Fields("on off mesh_unavailable mesh_cancelled mesh_denied mesh_device mesh_install mesh_busy ready starting stopped healthy unconfigured degraded error paused awaiting_unlock probing_keyring crash LOGIN_RESET_UNCONFIRMED DEVICE_SIGN_OUT_FAILED DEVICE_SIGN_OUT_PENDING DEVICE_PASSWORD_REQUIRED KEYRING_LOCKED stale_session exported uploaded export_failed upload_failed cancelled unknown")

func State(value string) Event {
	if !slices.Contains(states, value) && v1.Reason_value[value] == 0 {
		value = "unknown"
	}
	return Event{Op: "state", Stage: value, Outcome: "ok"}
}

var rustErrors = strings.Fields("rpc ipc timeout rejected upstream capacity canceled")
var otherErrors = strings.Fields("keyring_locked helper_unavailable config_invalid config_unreadable cancelled denied device install setup busy helper_path_missing pipe_create_error spawn_error not_running ipc_error unexpected_exit invalid_url state_changed invalid_reply unavailable failed unsafe missing unreadable")

func (e Event) Valid() bool {
	if e.DurMS < 0 || e.HTTPStatus != 0 && (e.HTTPStatus < 100 || e.HTTPStatus > 599) {
		return false
	}
	switch e.Outcome {
	case "ok", "start", "error", "healthy":
	default:
		return false
	}
	if e.Protocol != "" && e.Protocol != "0.2.0" {
		return false
	}
	switch e.ArgKind {
	case "", "private_config", "node_info", "connector_list", "route_list", "forward_add", "forward_remove", "unknown":
	default:
		return false
	}
	switch e.Backend {
	case "", "macos-keychain", "windows-dpapi", "linux-secret-service", "unsupported", "linux-fixture-vault":
	default:
		return false
	}
	if e.ErrKind != "" && !slices.Contains(rustErrors, e.ErrKind) && !slices.Contains(otherErrors, e.ErrKind) {
		return false
	}
	if e.Op == "state" {
		return State(e.Stage).Stage == e.Stage
	}
	return slices.Contains(stages[e.Op], e.Stage)
}

func (l Line) valid(component string) bool {
	if l.Comp != component || l.TS.IsZero() || !l.Valid() {
		return false
	}
	if l.App != "" && (l.Op != "session" || l.Stage != "startup" || !validVersion(l.App)) {
		return false
	}
	switch l.StartupReason {
	case "", "unknown", "first_launch", "clean_restart", "crash_restart":
	default:
		return false
	}
	switch l.OS {
	case "", "linux", "windows", "darwin":
	default:
		return false
	}
	switch l.Arch {
	case "", "amd64", "arm64", "386", "arm":
	default:
		return false
	}
	return true
}

// RustEvent projects a stderr frame onto the helper vocabulary. Extra fields
// are ignored for compatibility with the original single-field protocol.
func RustEvent(raw []byte) Event {
	redacted := Event{Op: "stderr", Stage: "log_redacted", Outcome: "error"}
	var wire struct {
		Name       string `json:"event"`
		Stage      string `json:"stage"`
		Outcome    string `json:"outcome"`
		ErrKind    string `json:"err_kind"`
		DurMS      *int64 `json:"dur_ms"`
		OSErrno    uint32 `json:"os_errno"`
		Win32Err   uint32 `json:"win32_err"`
		RPCCode    int32  `json:"rpc_code"`
		HTTPStatus int    `json:"http_status"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return redacted
	}
	if slices.Contains(stages["stderr"], wire.Name) {
		outcome := "error"
		switch wire.Name {
		case "started", "stdin_closed", "shutdown":
			outcome = "ok"
		}
		return Event{Op: "stderr", Stage: wire.Name, Outcome: outcome}
	}
	switch wire.Name {
	case "probe", "restore", "logout", "gateway":
	default:
		return redacted
	}
	if wire.DurMS == nil || wire.Outcome == "healthy" || wire.ErrKind != "" && (wire.Outcome != "error" || !slices.Contains(rustErrors, wire.ErrKind)) {
		return redacted
	}
	event := Event{Op: wire.Name, Stage: wire.Stage, Outcome: wire.Outcome, ErrKind: wire.ErrKind, DurMS: *wire.DurMS, OSErrno: wire.OSErrno, Win32Err: wire.Win32Err, RPCCode: wire.RPCCode, HTTPStatus: wire.HTTPStatus}
	if !event.Valid() {
		return redacted
	}
	return event
}

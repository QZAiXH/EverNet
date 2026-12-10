import json
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import uuid
from contextlib import ExitStack

from run import ROOT, Stack, child_environment, command, interrupted, prepare_helper


SCENARIOS = (
    "first_device_setup",
    "two_device_restart",
    "sas_verification",
    "recovery_key_verification",
    "device_revocation_and_signout",
)
LOGIN = '[data-auth="logged-out"]'
LOGIN_FORM = f'{LOGIN} form[aria-labelledby="welcome-heading"]'
LOGIN_READY = f'{LOGIN} button[type="submit"]:not(:disabled):not([aria-disabled="true"])'
GATE = '[data-auth="verification-required"]'
WORKSPACE = '[data-auth="logged-in"]'
SETTINGS = "dialog.settings-dialog[open]"
SECURITY_DIALOG = "dialog.security-dialog[open]"
KEY = "[data-recovery-key-value]"


class StageFailure(Exception):
    pass


def require(value, phase):
    if not value:
        raise StageFailure(phase)
    return value


class WebView:
    def __init__(self, executable, env, profile):
        self.socket, child = socket.socketpair()
        try:
            with child:
                self.process = subprocess.Popen(
                    [str(executable)], cwd=executable.parent, pass_fds=(child.fileno(),),
                    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                    env={
                        **env,
                        "EVERNET_VERIFY_DESKTOP_FD": str(child.fileno()),
                        "EVERNET_PROFILE_ID": profile,
                        "EVERNET_DATA_DIR": str(executable.parent / profile),
                        "EVERNET_KEYCHAIN_SERVICE": f"com.evernet.verify.{env['EVERNET_VERIFY_RUN']}.{profile}",
                    },
                )
        except BaseException:
            self.socket.close()
            raise
        self.socket.settimeout(8)
        self.responses = self.socket.makefile("rb")

    def close(self):
        if self.socket.fileno() == -1:
            return
        self.responses.close()
        self.socket.close()
        try:
            require(self.process.wait(timeout=10) == 0, "desktop_process_exit")
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait()
            raise StageFailure("desktop_process_shutdown") from None

    def wait(self, phase, expression, *args):
        script = """((args) => {
            if (location.href !== 'mygo://localhost/') return null;
            const $ = (selector) => document.querySelector(selector);
            const all = (selector) => Array.from(document.querySelectorAll(selector));
            return (EXPRESSION);
        })(ARGUMENTS)"""
        script = script.replace("EXPRESSION", expression).replace("ARGUMENTS", json.dumps(args))
        payload = (json.dumps(script) + "\n").encode()
        deadline = time.monotonic() + 45
        while time.monotonic() < deadline:
            try:
                self.socket.sendall(payload)
                response = json.loads(self.responses.readline(16384))
            except (OSError, ValueError):
                raise StageFailure(phase) from None
            if value := response.get("value"):
                return value
            time.sleep(0.15)
        raise StageFailure(phase)

    def shown(self, phase, selector):
        self.wait(phase, "Boolean($(args[0])?.getClientRects().length)", selector)

    def click(self, phase, selector, label):
        self.wait(phase, """(() => {
            const control = all(args[0]).find(element =>
                element.getClientRects().length &&
                !element.disabled && element.getAttribute('aria-disabled') !== 'true' &&
                (element.getAttribute('aria-label') === args[1] || element.textContent.trim() === args[1]));
            if (!control) return false;
            if (control.getAttribute('role') === 'tab') {
                control.dispatchEvent(new MouseEvent('mousedown', {bubbles: true, button: 0}));
            } else {
                control.click();
            }
            return true;
        })()""", selector, label)

    def fill(self, phase, selector, value):
        self.wait(phase, """(() => {
            const input = $(args[0]);
            if (!input?.getClientRects().length || input.readOnly || input.disabled) return false;
            Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, args[1]);
            input.dispatchEvent(new Event('input', {bubbles: true}));
            return true;
        })()""", selector, value)

    def auth_state(self, phase, selector):
        self.wait(phase, """Boolean($(args[0])?.getClientRects().length) &&
            (args[0] === args[1] || !$(args[1]))""", selector, WORKSPACE)

    def login_ready(self, phase, *, expected=True):
        self.wait(phase, """Boolean($(args[0])?.getClientRects().length) && !$(args[2]) &&
            Boolean($(args[1])?.getClientRects().length && $(args[1]).textContent.trim() === '登录') === args[3]""",
                  LOGIN_FORM, LOGIN_READY, WORKSPACE, expected)

    def authenticate(self, username, password, *, register=False):
        self.login_ready("auth_login_screen")
        if register:
            self.click("auth_open_registration", f"{LOGIN} button", "创建新账号")
            self.shown("auth_open_form", f'{LOGIN} input[name="displayName"]')
        self.fill("auth_fill_username", f'{LOGIN} input[name="username"]', username)
        self.fill("auth_fill_password", f'{LOGIN} input[name="password"]', password)
        self.click("auth_submit", f'{LOGIN} button[type="submit"]', "创建并登录" if register else "登录")

    def settings(self, tab):
        self.click("settings_open", f"{WORKSPACE} button", "设置")
        self.click("settings_select_tab", f'{SETTINGS} [role="tab"]', tab)

    def close_settings(self):
        self.click("settings_close", f"{SETTINGS} button", "关闭设置")
        self.wait("settings_closed", "!$(args[0])", SETTINGS)

    def current_device(self):
        device = self.wait("current_device_row", """all(args[0]).find(row =>
            Array.from(row.querySelectorAll('span')).some(span =>
                span.textContent.trim() === '当前设备 · 已验证'))?.dataset.deviceId ?? null""",
                           f"{SETTINGS} [data-device-id]")
        return checked_device(device)

    def gated_device(self, mxid):
        self.auth_state("verification_gate", GATE)
        device = self.wait("gated_device_identity", """(() => {
            const label = $(args[0])?.textContent;
            return label?.startsWith(args[1]) ? label.slice(args[1].length) : null;
        })()""", f"{GATE} .homeserver-address", f"{mxid} · ")
        return checked_device(device)


def checked_device(device):
    require(re.fullmatch(r"[A-Za-z0-9_-]+", device), "device_id_format")
    return device


def device_row(device):
    return f'{SETTINGS} [data-device-id="{device}"]'


def build_desktop(directory):
    source = directory / "source"
    for name in ("packages/shared-ts", "apps/desktop/web"):
        shutil.copytree(ROOT / name, source / name,
                        ignore=shutil.ignore_patterns("node_modules", "dist", "coverage", "junit.xml"))
    web = source / "apps/desktop/web"
    env = {**child_environment(), "GOWORK": "off", "PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD": "1"}
    command("desktop_web_dependencies", ["npm", "ci", "--prefer-offline", "--no-audit", "--no-fund"],
            cwd=web, env=env)
    command("desktop_web_build", ["npm", "run", "build"], cwd=web, env=env)
    shutil.copytree(web / "dist", directory / "web/dist")
    executable = directory / "evernet-verify-desktop"
    command("desktop_host_build", ["go", "build", "-tags", "verify_s1_desktop",
                                   "-o", str(executable), "./apps/desktop"], env=env)
    return executable


def first_device(view, username, password):
    view.authenticate(username, password, register=True)
    view.auth_state("first_device_workspace", WORKSPACE)
    view.click("first_device_recovery_prompt", '[aria-label="首次设置恢复密钥"] button', "立即设置")
    view.click("first_device_generate_key", f"{SECURITY_DIALOG} button", "生成恢复密钥")
    key = view.wait("first_device_key_shown", "$(args[0])?.value", f"{SECURITY_DIALOG} {KEY}")
    view.click("first_device_key_saved", f"{SECURITY_DIALOG} button", "我已保存")
    view.wait("first_device_key_cleared", "!$(args[0]) && !$(args[1])", KEY, SECURITY_DIALOG)
    view.settings("安全与设备")
    view.shown("first_device_backup_enabled", f'{SETTINGS} [data-backup-state="enabled"]')
    device = view.current_device()
    view.click("first_device_reopen_key_dialog", f"{SETTINGS} button", "轮换恢复密钥")
    view.wait("first_device_key_not_revealed_again",
              "Boolean($(args[0])) && !$(args[1])", f'{SECURITY_DIALOG} [data-recovery-key-step="confirm"]', KEY)
    view.click("first_device_close_key_dialog", f"{SECURITY_DIALOG} button", "取消")
    return device, key


def verify_sas(first, second, second_id):
    second.click("sas_request", f"{GATE} button", "请求设备验证")
    first.click("sas_accept", '[data-verification-stage="requested"] button', "接受验证")
    second.click("sas_start", '[data-verification-stage="ready"] button', "开始比对")
    values = """all('[data-verification-stage="keys_exchanged"] ol[aria-label="比对表情"] li, ' +
        '[data-verification-stage="keys_exchanged"] ol[aria-label="比对数字"] li')
        .map(item => item.textContent.trim()).filter(Boolean)"""
    first_values = first.wait("sas_first_values", values)
    second_values = second.wait("sas_second_values", values)
    require(first_values == second_values, "sas_compare")
    for view in (first, second):
        view.click("sas_confirm", '[data-verification-stage="keys_exchanged"] button', "比对一致")
    second.auth_state("sas_unlock", WORKSPACE)
    second.settings("安全与设备")
    require(second.current_device() == second_id, "sas_device_unchanged")


def sign_out(view):
    view.click("signout_open", f'{SETTINGS} [role="tab"]', "账号")
    view.click("signout_request", f"{SETTINGS} button", "退出登录")
    view.click("signout_confirm", f"{SETTINGS} button", "确认退出")
    view.login_ready("signout_login_screen")


def scenarios(start, passed):
    username = "s1c_" + secrets.token_hex(8)
    password = secrets.token_urlsafe(32)
    mxid = f"@{username}:evernet.localhost"
    first, second = start("a"), start("b")

    first_id, recovery_key = first_device(first, username, password)
    passed("first_device_setup")

    second.authenticate(username, password)
    second_id = second.gated_device(mxid)
    require(second_id != first_id, "distinct_devices")
    first.close()
    second.close()
    first, second = start("a"), start("b")
    first.auth_state("restart_first_workspace", WORKSPACE)
    first.wait("restart_key_cleared", "!$(args[0]) && !$(args[1])", KEY, '[aria-label="首次设置恢复密钥"]')
    first.settings("安全与设备")
    require(first.current_device() == first_id, "restart_first_device_unchanged")
    first.shown("restart_shared_account_device_list", device_row(second_id))
    first.close_settings()
    require(second.gated_device(mxid) == second_id, "restart_second_device_unchanged")
    passed("two_device_restart")

    verify_sas(first, second, second_id)
    passed("sas_verification")

    sign_out(second)
    second.authenticate(username, password)
    recovery_id = second.gated_device(mxid)
    require(recovery_id not in (first_id, second_id), "recovery_fresh_device")
    second.click("recovery_open", f"{GATE} button", "使用恢复密钥")
    second.fill("recovery_fill", '[data-security-form="recover"] input[name="recoveryKey"]', recovery_key)
    del recovery_key
    second.click("recovery_submit", f"{SECURITY_DIALOG} button", "验证恢复密钥")
    second.auth_state("recovery_unlock", WORKSPACE)
    second.wait("recovery_form_cleared", '!$("[data-security-form]")')
    second.settings("安全与设备")
    require(second.current_device() == recovery_id, "recovery_device_unchanged")
    second.shown("recovery_backup_enabled", f'{SETTINGS} [data-backup-state="enabled"]')
    second.close_settings()
    passed("recovery_key_verification")

    first.settings("安全与设备")
    first.click("revoke_select_device", f"{device_row(recovery_id)} button", "注销设备")
    first.click("revoke_continue", f"{SECURITY_DIALOG} button", "继续注销")
    first.fill("revoke_fill", '[data-security-form="delete"] input[name="password"]', password)
    first.click("revoke_submit", f"{SECURITY_DIALOG} button", "确认注销设备")
    first.wait("revoke_device_removed", "!$(args[0]) && !$(args[1])", device_row(recovery_id), SECURITY_DIALOG)
    require(first.current_device() == first_id, "revoke_first_device_retained")
    second.login_ready("revoke_second_login_screen")
    second.close()
    second = start("b")
    second.login_ready("revoke_second_restart_login_screen")
    sign_out(first)
    first.close()
    first = start("a")
    first.login_ready("signout_first_restart_login_screen")
    first.close()
    second.close()

    unavailable = start("unavailable", EVERNET_CONTROL_PLANE_URL="invalid")
    unavailable.shown("unavailable_login_disabled", f'{LOGIN_FORM} button[aria-disabled="true"]')
    unavailable.login_ready("unavailable_is_not_a_ready_login", expected=False)
    unavailable.close()
    passed("device_revocation_and_signout")


def write_report(report, results):
    if report is None:
        return
    with tempfile.NamedTemporaryFile(mode="w", dir=report.parent, delete=False, encoding="utf-8") as output:
        temporary = Path(output.name)
        try:
            json.dump(results, output, indent=2)
            output.write("\n")
            output.close()
            temporary.replace(report)
        finally:
            temporary.unlink(missing_ok=True)


def run_desktop():
    results = dict.fromkeys(SCENARIOS, False)
    report = os.environ.get("EVERNET_VERIFY_S1_DESKTOP_REPORT")
    report = Path(report) if report else None
    project = "evernet-s1-" + uuid.uuid4().hex
    server = Path(os.environ.get("EVERNET_SERVER_DIR", ROOT.parent / "EverNet-server")).resolve()

    def passed(scenario):
        results[scenario] = True
        print(f"verify-s1-desktop passed: {scenario}", flush=True)

    phase = "report_init"
    try:
        write_report(report, results)
        phase = "macos_required"
        require(platform.system() == "Darwin", phase)
        with tempfile.TemporaryDirectory(prefix=project + "-") as temporary:
            directory = Path(temporary)
            phase = "native_keychain_fixture"
            env = prepare_helper(project, temporary)
            phase = "build_desktop"
            executable = build_desktop(directory)
            phase = "compose_fixture"
            image = os.environ.get("EVERNET_CONTROL_PLANE_IMAGE")
            stack = Stack(project, server / "deploy", image, directory)
            try:
                control, _, _ = stack.start()
                env.update(EVERNET_CONTROL_PLANE_URL=control, EVERNET_DESKTOP_DEV="0", MYGO_GENERATE="")
                with ExitStack() as views:
                    def start(profile, **overrides):
                        view = WebView(executable, {**env, **overrides}, profile)
                        views.callback(view.close)
                        return view

                    phase = "desktop_scenarios"
                    scenarios(start, passed)
            finally:
                stack.call("down", "--volumes", "--remove-orphans")
        phase = "report_write"
        write_report(report, results)
    except (Exception, KeyboardInterrupt) as error:
        label = str(error) if isinstance(error, StageFailure) else phase
        print(f"verify-s1-desktop failed: {label}", flush=True)
        try:
            write_report(report, results)
        except OSError:
            print("verify-s1-desktop failed: report_write", flush=True)
        return 1
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    raise SystemExit(run_desktop())

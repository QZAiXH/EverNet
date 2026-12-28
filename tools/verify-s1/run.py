import hashlib
import hmac
import json
import os
from pathlib import Path
import platform
import re
import secrets
import shutil
import signal
import subprocess
import tempfile
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
import uuid


ROOT = Path(__file__).resolve().parents[2]


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def request(base, path, body=None, token=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    data = None if body is None else json.dumps(body).encode()
    with build_opener(ProxyHandler({}), NoRedirect()).open(
        Request(base + path, data, headers), timeout=10
    ) as response:
        return json.load(response)


def interrupted(_signal, _frame):
    raise KeyboardInterrupt()


def command(label, args, *, env=None, cwd=ROOT, data=None, visible=False, driver=False, stderr_path=None,
            timeout=600):
    try:
        result = subprocess.run(
            args, cwd=cwd, env=env, input=data.encode() if data is not None else None, timeout=timeout,
            stdout=None if visible else subprocess.PIPE, stderr=None if visible else subprocess.PIPE,
            **({"stdin": subprocess.DEVNULL} if data is None else {}),
        )
    except (OSError, subprocess.TimeoutExpired):
        raise RuntimeError(f"{label}: command could not complete") from None
    if stderr_path is not None:
        with os.fdopen(os.open(stderr_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as raw:
            raw.write(result.stderr)
    if driver:
        lines = result.stderr.decode(errors="replace").splitlines()
        for line in lines:
            if re.fullmatch(r"verify-s1 passed: [A-Za-z0-9 /_-]{1,100}", line):
                print(line, flush=True)
    if result.returncode:
        if driver:
            for line in reversed(lines):
                if re.fullmatch(r"verify-s1 driver: [A-Za-z0-9_.(): -]{1,180}", line):
                    raise RuntimeError(line)
        raise RuntimeError(f"{label}: exit {result.returncode}")
    return result.stdout.decode() if result.stdout is not None else None


class Stack:
    def __init__(self, project, deploy, image, directory):
        if image and not re.fullmatch(r"(?:[^@\s]+:v0\.2\.0@)?sha256:[a-f0-9]{64}", image):
            raise RuntimeError("Expected a local image ID or a v0.2.0 control-plane release digest")
        self.args = [
            "docker", "compose", "--env-file", "/dev/null", "-p", project,
            "-f", str(deploy / "docker-compose.yml"),
        ]
        if image:
            self.args.extend(("-f", str(deploy / "docker-compose.release.yml")))
        self.config = directory / "homeserver.yaml"
        self.config.write_bytes((deploy / "synapse/homeserver.yaml").read_bytes() + b"""
rc_login:
  address:
    per_second: 0.003
    burst_count: 12
  account:
    per_second: 0.003
    burst_count: 12
""")
        override = directory / "compose.verify-s1.json"
        override.write_text(json.dumps({
            "services": {"synapse": {"volumes": [{
                "type": "bind", "source": str(self.config),
                "target": "/etc/evernet/synapse/homeserver.yaml", "read_only": True,
            }]}},
        }), encoding="utf-8")
        self.args.extend(("-f", str(override)))
        self.env = docker_environment(directory)
        self.image = image
        self.local_image = image if image and image.startswith("sha256:") else None
        if image:
            self.env["EVERNET_CONTROL_PLANE_IMAGE"] = image
        self.env.update(
            COMPOSE_PROFILES="bundled-db", EVERNET_DATABASE_URL="", EVERNET_DB_CA_DIR="",
            SYNAPSE_DB_HOST="", SYNAPSE_DB_PORT="", SYNAPSE_DB_NAME="", SYNAPSE_DB_USER="",
            SYNAPSE_DB_SSLMODE="", SYNAPSE_DB_SSLROOTCERT="",
            EVERNET_HTTP_PORT="0", SYNAPSE_HTTP_PORT="0",
            SYNAPSE_REGISTRATION_MODE="open", EVERNET_DEFAULT_HOMESERVER_URL="",
            EVERNET_SERVER_DISPLAY_NAME="EverNet S1 verification",
            EVERNET_ACCOUNT_RECOVERY_GUIDANCE="Synthetic verification account",
            **{key: secrets.token_hex(24) for key in (
                "POSTGRES_PASSWORD", "EVERNET_DB_PASSWORD", "SYNAPSE_DB_PASSWORD",
                "SYNAPSE_REGISTRATION_SHARED_SECRET",
            )},
        )

    def call(self, *args, env=None):
        return command("Compose " + args[0], [*self.args, *args], env=env or self.env)

    def up(self, *args):
        pull = ("--pull", "never") if self.local_image else ()
        self.call("up", "-d", "--wait", "--wait-timeout", "120", *pull, *args)

    def start(self):
        self.check_local_image()
        self.up("postgres", "synapse")
        synapse = self.endpoint("synapse", "8008")
        postgres = self.call("exec", "-T", "postgres", "psql", "-U", "postgres",
                             "-Atqc", "SHOW server_version").split()[0]
        if postgres != "19.0":
            raise RuntimeError("Unexpected PostgreSQL server version")
        self.env["EVERNET_DEFAULT_HOMESERVER_URL"] = synapse
        if not self.image:
            self.build()
        self.up("--no-build", "control-plane")
        self.check_running_image()
        return self.endpoint("control-plane", "8080"), synapse, postgres

    def check_local_image(self):
        if self.local_image:
            self.docker_image_id("image", self.local_image)

    def check_running_image(self):
        if self.local_image:
            container = self.call("ps", "-q", "control-plane").strip()
            self.docker_image_id("container", container)

    def docker_image_id(self, kind, name):
        field = "{{.Id}}" if kind == "image" else "{{.Image}}"
        actual = command(
            "Local control-plane image check",
            ["docker", kind, "inspect", "--format", field, name], env=self.env,
        ).strip()
        if actual != self.local_image:
            raise RuntimeError("Control-plane image does not match the requested local ID")

    def build(self):
        netrc = os.environ.get("EVERNET_BUILD_NETRC")
        if not netrc:
            raise RuntimeError("Source build requires explicit EVERNET_BUILD_NETRC")
        self.call("build", "control-plane", env={**self.env, "EVERNET_BUILD_NETRC": netrc})

    def endpoint(self, service, port):
        address = self.call("port", service, port).strip()
        if not re.fullmatch(r"127\.0\.0\.1:[1-9][0-9]{0,4}", address):
            raise RuntimeError("Compose service lacks an isolated loopback binding")
        return "http://" + address

    def token(self, base):
        key = self.env["SYNAPSE_REGISTRATION_SHARED_SECRET"]
        username = "s1_verify_admin"
        password = secrets.token_hex(24)
        path = "/_synapse/admin/v1/register"
        nonce = request(base, path)["nonce"]
        payload = "\0".join((nonce, username, password, "admin")).encode()
        digest = hmac.new(key.encode(), payload, hashlib.sha1).hexdigest()
        admin = request(base, path, {
            "nonce": nonce, "username": username, "password": password, "admin": True, "mac": digest,
        })
        result = request(base, "/_synapse/admin/v1/registration_tokens/new",
                         {"uses_allowed": 1, "token": secrets.token_hex(3)}, admin["access_token"])
        if not result["token"] or result["uses_allowed"] != 1:
            raise RuntimeError("Synapse failed to issue a single-use registration token")
        return result["token"]


def child_environment():
    env = os.environ.copy()
    for name in (
        "EVERNET_BUILD_NETRC", "EVERNET_VERIFY_REGISTRATION_TOKEN", "EVERNET_VERIFY_KEYCHAIN_PASSWORD",
        "GH_TOKEN", "GITHUB_TOKEN", "GIT_CONFIG_PARAMETERS",
    ):
        env.pop(name, None)
    env.update(
        GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="credential.helper", GIT_CONFIG_VALUE_0="",
        GIT_TERMINAL_PROMPT="0", GIT_ASKPASS="/usr/bin/false", SSH_ASKPASS="/usr/bin/false",
        SSH_ASKPASS_REQUIRE="never",
    )
    return env


def docker_environment(directory):
    executable = shutil.which("docker")
    if not executable:
        raise RuntimeError("Docker CLI is unavailable")
    env = child_environment()
    host = env.get("DOCKER_HOST")
    if not host or env.get("DOCKER_CONTEXT"):
        host = command(
            "Docker local context lookup",
            ["docker", "context", "inspect", "--format", '{{(index .Endpoints "docker").Host}}'],
            env=env,
        ).strip()
    if not host.startswith("unix:///") or any(char.isspace() for char in host):
        raise RuntimeError("Compose verification requires a local Docker Unix socket")
    config = directory / "docker-config"
    config.mkdir(mode=0o700)
    plugins = [str(Path(executable).resolve().parent), str(Path.home() / ".docker/cli-plugins")]
    (config / "config.json").write_text(json.dumps({
        "auths": {"https://unconfigured.invalid": {}}, "cliPluginsExtraDirs": plugins,
    }), encoding="utf-8")
    for name in ("DOCKER_CONTEXT", "DOCKER_AUTH_CONFIG", "REGISTRY_AUTH_FILE",
                 "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "BUILDX_CONFIG"):
        env.pop(name, None)
    env.update(DOCKER_HOST=host, DOCKER_CONFIG=str(config))
    return env


def prepare_helper(project, directory, *, driver_logs=False):
    rust = ROOT / "core/rust"
    target = Path(os.environ.get("CARGO_TARGET_DIR", rust / "target")).resolve() / "verify-s1"
    env = child_environment()
    env.update(CARGO_TARGET_DIR=str(target))
    command("Helper build", ["cargo", "build", "--locked", "-p", "evernet-matrix-helper",
                             "--features", "verify-s1"],
            cwd=rust, env=env, visible=driver_logs)
    helper = Path(directory) / "evernet-matrix-helper"
    shutil.copy2(target / "debug/evernet-matrix-helper", helper)
    env.update(
        EVERNET_VERIFY_ROOT=directory, EVERNET_VERIFY_RUN=project,
        EVERNET_VERIFY_HELPER=str(helper), EVERNET_VERIFY_KEYCHAIN_PASSWORD=secrets.token_hex(32),
    )
    for mode in ("keychain-preflight", "keychain-reopen"):
        command("Native Keychain preflight", [str(helper), mode], env=env, driver=driver_logs,
                stderr_path=(Path(directory) / f"{mode}.stderr") if driver_logs else None, timeout=15)
    return env


def run():
    if platform.system() != "Darwin":
        raise RuntimeError("verify-s1 requires macOS Keychain")
    if os.environ.get("EVERNET_VERIFY_KEYCHAIN_ONLY") == "1":
        raise RuntimeError("verify-s1 requires all scenarios; unset EVERNET_VERIFY_KEYCHAIN_ONLY")
    project = "evernet-s1-" + uuid.uuid4().hex
    report = Path(os.environ.get("EVERNET_VERIFY_S1_REPORT", str(Path(tempfile.gettempdir()) / f"{project}.json")))
    server = Path(os.environ.get("EVERNET_SERVER_DIR", ROOT.parent / "EverNet-server")).resolve()
    endpoints = [os.environ.get(name) for name in (
        "EVERNET_VERIFY_CONTROL_URL", "EVERNET_VERIFY_OPEN_URL", "EVERNET_VERIFY_TOKEN_URL",
    )]
    if any(endpoints) and (
        not all(url and re.fullmatch(r"http://127\.0\.0\.1:[1-9][0-9]{0,4}", url) for url in endpoints)
        or not os.environ.get("EVERNET_VERIFY_REGISTRATION_TOKEN")
    ):
        raise RuntimeError("External mode requires three loopback fixture URLs and a synthetic registration token")
    with tempfile.TemporaryDirectory(prefix=project + "-") as directory:
        print("verify-s1: building Helper and verification drivers", flush=True)
        env = prepare_helper(project, directory, driver_logs=True)
        print("verify-s1 passed: native Keychain interaction disabled and scoped reopen verified", flush=True)
        driver = str(Path(directory) / "verify-s1")
        command("Go driver build", ["go", "build", "-o", driver, "./tools/verify-s1"],
                env={**child_environment(), "GOWORK": "off"}, visible=True)
        stack = None
        own_stack = False
        try:
            if all(endpoints):
                control, synapse, token_url = endpoints
                token = os.environ["EVERNET_VERIFY_REGISTRATION_TOKEN"]
            else:
                print("verify-s1: starting isolated PostgreSQL, Synapse and control plane", flush=True)
                image = os.environ.get("EVERNET_CONTROL_PLANE_IMAGE")
                stack = Stack(project, server / "deploy", image, Path(directory))
                own_stack = True
                control, synapse, postgres = stack.start()
            env.update(EVERNET_VERIFY_CONTROL_URL=control, EVERNET_VERIFY_HOMESERVER=synapse)
            result = command("Open Synapse verification", [driver, "open"], env=env,
                             driver=True, timeout=420, data="")
            evidence = json.loads(result)
            evidence["environment"]["keychain"] = {
                "temporaryNative": True, "interactionDisabled": True,
                "lockedReadRejected": True, "scopedDeletion": True, "crossProcessReopen": True,
            }
            if stack:
                evidence["environment"]["postgres"] = postgres
                evidence["environment"]["isolatedCompose"] = True
                if stack.local_image:
                    evidence["environment"]["controlPlaneImage"] = stack.local_image
            if stack:
                stack.env["SYNAPSE_REGISTRATION_MODE"] = "token"
                stack.up("--force-recreate", "--no-deps", "synapse")
                token_url = stack.endpoint("synapse", "8008")
                token = stack.token(token_url)
            env["EVERNET_VERIFY_HOMESERVER"] = token_url
            evidence.update(json.loads(command("Token Synapse verification", [driver, "token"], env=env,
                                              driver=True, timeout=90, data=json.dumps(token))))
            if stack:
                with stack.config.open("ab") as config:
                    config.write(b"\nui_auth:\n  session_timeout: 10m\n")
                stack.env["SYNAPSE_REGISTRATION_MODE"] = "open"
                stack.up("--force-recreate", "--no-deps", "synapse")
                env["EVERNET_VERIFY_HOMESERVER"] = stack.endpoint("synapse", "8008")
                evidence.update(json.loads(command("Cached Synapse UIAA verification", [driver, "cached"],
                                                  env=env, driver=True, timeout=90, data="")))
        finally:
            if own_stack:
                stack.call("down", "--volumes", "--remove-orphans")
        report.write_text(json.dumps(evidence, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    print(f"verify-s1: evidence {report}", flush=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    try:
        run()
    except (KeyboardInterrupt, RuntimeError, OSError, ValueError, KeyError) as error:
        print(f"verify-s1: {error if type(error) is RuntimeError else type(error).__name__}", flush=True)
        raise SystemExit(1) from None

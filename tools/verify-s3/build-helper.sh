#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    printf '%s\n' '用法 /bin/sh tools/verify-s3/build-helper.sh /absolute/path/to/target' >&2
    exit 2
fi
case "$1" in /*) ;; *) exit 2 ;; esac
target=$1
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
source_root=$(CDPATH='' cd -- "$here/../../core/rust" && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/evernet-s3-sdk.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

for path in Cargo.toml Cargo.lock crates; do
    cp -R "$source_root/$path" "$scratch/"
done
probe="$scratch/crates/evernet-matrix-helper/src/verify_s1.rs"
awk '
    /^struct Input \{/ {
        print
        print "    #[serde(default)]"
        print "    s3_events: Vec<Value>,"
        print "    #[serde(default)]"
        print "    s3_peers: Vec<String>,"
        print "    #[serde(default)]"
        print "    s3_forbidden: Vec<String>,"
        ++input
        next
    }
    /^async fn run\(fixture:/ {
        print
        print "    if mode == \"s3-inspect\" {"
        print "        return s3_inspect(fixture, input).await;"
        print "    }"
        ++run
        next
    }
    { print }
    END { if (input != 1 || run != 1) exit 1 }
' "$probe" > "$scratch/probe.rs"
cat "$scratch/probe.rs" "$here/sdk_probe.rs" > "$probe"
cat >> "$scratch/crates/evernet-matrix-core/src/storage.rs" <<'RUST'

#[cfg(feature = "verify-s1")]
impl MatrixStorage {
    pub async fn s3_fixture_machine(&self) -> Option<matrix_sdk_crypto::OlmMachine> {
        self.olm_machine().await
    }
}
RUST
local_store="$scratch/crates/evernet-matrix-core/src/local.rs"
awk '
    /^    pub fn enqueue\(/ { enqueue = 1 }
    enqueue && /transaction.commit\(\)\?;/ {
        print "        #[cfg(feature = \"verify-s1\")]"
        print "        s3_fixture_crash(operation_id, \"before_commit\");"
        print
        print "        #[cfg(feature = \"verify-s1\")]"
        print "        s3_fixture_crash(operation_id, \"after_commit\");"
        enqueue = 0
        ++hooks
        next
    }
    { print }
    END { if (hooks != 1) exit 1 }
' "$local_store" > "$scratch/local.rs"
cat "$scratch/local.rs" > "$local_store"
cat >> "$local_store" <<'RUST'

#[cfg(feature = "verify-s1")]
fn s3_fixture_crash(operation_id: &str, phase: &str) {
    let Some(profile) = std::env::var_os("EVERNET_DATA_DIR") else { return };
    let path = std::path::PathBuf::from(profile).join(".verify-s3-crash");
    let hit = path.with_extension("hit");
    if std::fs::read_to_string(&path).ok().as_deref()
        == Some(format!("{operation_id}\n{phase}").as_str())
        && std::fs::rename(&path, hit).is_ok()
    {
        std::process::exit(86);
    }
}
RUST
helper_main="$scratch/crates/evernet-matrix-helper/src/main.rs"
awk '
    /if let Some\(response\) = reply.response \{/ {
        print
        print "            #[cfg(feature = \"verify-s1\")]"
        print "            if s3_fixture_drop_reply(&frame, &response) { continue; }"
        ++hooks
        next
    }
    { print }
    END { if (hooks != 1) exit 1 }
' "$helper_main" > "$scratch/helper-main.rs"
cat "$scratch/helper-main.rs" > "$helper_main"
cat >> "$helper_main" <<'RUST'

#[cfg(feature = "verify-s1")]
fn s3_fixture_drop_reply(frame: &[u8], response: &serde_json::Value) -> bool {
    let Some(profile) = std::env::var_os("EVERNET_DATA_DIR") else { return false };
    let path = std::path::PathBuf::from(profile).join(".verify-s3-ipc");
    let Ok(operation) = std::fs::read_to_string(&path) else { return false };
    let Ok(request) = serde_json::from_slice::<serde_json::Value>(frame) else { return false };
    request["method"] == "message.enqueue"
        && request["params"]["operation_id"].as_str() == Some(operation.as_str())
        && response["result"]["operation_id"].as_str() == Some(operation.as_str())
        && std::fs::rename(&path, path.with_extension("hit")).is_ok()
}
RUST
cd "$scratch"
cargo build --locked --target-dir "$target" -p evernet-matrix-helper --features verify-s1

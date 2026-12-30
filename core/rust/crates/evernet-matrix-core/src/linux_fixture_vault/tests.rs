use super::*;
use crate::{profile::Profile, secrets::MatrixSession, storage::MatrixStorage};
use matrix_sdk::ruma::serde::{
    Base64,
    base64::{Standard, UrlSafe},
};
use std::os::unix::fs::PermissionsExt;

const RUN: &str = "evernet-s4-0123456789abcdef0123456789abcdef";

fn root() -> tempfile::TempDir {
    private_root(&env::temp_dir())
}

pub(crate) fn private_root(parent: &Path) -> tempfile::TempDir {
    let dir = tempfile::Builder::new()
        .prefix(&format!("{RUN}-"))
        .tempdir_in(parent)
        .unwrap();
    fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).unwrap();
    dir
}

pub(crate) fn open(root: &Path, profile: &str, master: &[u8; 32]) -> LinuxFixtureVault {
    LinuxFixtureVault::open(root, RUN, profile, &root.join(profile), master).unwrap()
}

#[test]
fn profiles_are_independent_and_corruption_never_looks_empty() {
    let dir = root();
    let root = dir.path();
    let mut master = Zeroizing::new([0u8; 32]);
    getrandom::fill(master.as_mut()).unwrap();
    std::thread::scope(|scope| {
        for id in ["alice", "bob"] {
            let key = &master;
            scope.spawn(move || {
                let vault = open(root, id, key);
                let path = root.join(format!(".vault/{id}.vault"));
                let value = Zeroizing::new(id.as_bytes().to_vec());
                vault.set_secret("item", &value).unwrap();
                let first = fs::read(&path).unwrap();
                vault.set_secret("item", &value).unwrap();
                assert_ne!(&first[..12], &fs::read(&path).unwrap()[..12]);
                assert_eq!(
                    fs::metadata(path).unwrap().permissions().mode() & 0o777,
                    0o600
                );
            });
        }
    });
    let path = root.join(".vault/alice.vault");
    assert_eq!(
        fs::metadata(root.join(".vault"))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o700
    );
    let vault = open(root, "alice", &master);
    assert_eq!(
        vault.get_secret("item").unwrap().unwrap().as_slice(),
        b"alice"
    );
    assert!(open(root, "alice", &[0; 32]).get_secret("item").is_err());
    fs::copy(&path, root.join(".vault/bob.vault")).unwrap();
    assert!(open(root, "bob", &master).get_secret("item").is_err());
    let mut bytes = fs::read(&path).unwrap();
    bytes[12] ^= 1;
    fs::write(&path, &bytes).unwrap();
    assert!(vault.get_secret("item").is_err());
    assert!(vault.delete_secret("item").is_err());
    assert!(vault.set_secret("item", &Zeroizing::new(vec![1])).is_err());
    assert_eq!(fs::read(&path).unwrap(), bytes);
    fs::write(path, []).unwrap();
    assert!(vault.get_secret("item").is_err());
}

fn scan(path: &Path, secrets: &[&[u8]]) {
    for entry in fs::read_dir(path).unwrap() {
        let file = entry.unwrap().path();
        if file.is_dir() {
            scan(&file, secrets);
            continue;
        }
        let bytes = fs::read(&file).unwrap();
        for secret in secrets {
            let hex = secret
                .iter()
                .map(|b| format!("{b:02x}"))
                .collect::<String>();
            let standard = Base64::<Standard>::new(secret.to_vec()).encode();
            let url = Base64::<UrlSafe>::new(secret.to_vec()).encode();
            for needle in [
                *secret,
                hex.as_bytes(),
                hex.to_uppercase().as_bytes(),
                standard.as_bytes(),
                url.as_bytes(),
            ] {
                assert!(
                    !bytes.windows(needle.len()).any(|w| w == needle),
                    "plaintext in {file:?}"
                );
            }
        }
    }
}

#[tokio::test]
async fn sqlcipher_reopens_and_profile_clear_removes_last_entry() {
    const CHILD: &str = "EVERNET_TEST_VAULT_WRITER";
    let endpoint = "http://127.0.0.1:19999";
    let token = "fake-matrix-access-token";
    let secret = Zeroizing::new(b"fixture-private-value".to_vec());
    if env::var_os(CHILD).is_some() {
        let vault = LinuxFixtureVault::from_env().unwrap();
        let profile = Profile::from_env("alice").unwrap();
        let storage = MatrixStorage::open(profile, endpoint, &vault)
            .await
            .unwrap();
        let profile = storage.close().await.unwrap();

        vault.set_secret("item", &Zeroizing::new(vec![1])).unwrap();
        vault.set_secret("item", &secret).unwrap();

        profile
            .save_session(
                &vault,
                &MatrixSession {
                    access_token: Zeroizing::new(token.into()),
                    refresh_token: None,
                    user_id: "@alice:example.org".into(),
                    device_id: "TEST".into(),
                },
            )
            .unwrap();

        // Exit without running destructors; the next process must recover committed data.
        std::process::exit(42);
    }
    let dir = root();
    let root = dir.path();
    let mut master = Zeroizing::new([0u8; 32]);
    getrandom::fill(master.as_mut()).unwrap();

    let encoded = Zeroizing::new(
        master
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect::<String>(),
    );
    let output = std::process::Command::new(env::current_exe().unwrap())
        .args([
            "--exact",
            "linux_fixture_vault::tests::sqlcipher_reopens_and_profile_clear_removes_last_entry",
        ])
        .env(CHILD, "1")
        .env("EVERNET_VERIFY_ROOT", root)
        .env("EVERNET_VERIFY_RUN", RUN)
        .env("EVERNET_VERIFY_VAULT_KEY", encoded.as_str())
        .env("EVERNET_PROFILE_ID", "alice")
        .env("EVERNET_DATA_DIR", root.join("alice"))
        .output()
        .unwrap();
    if output.status.code() != Some(42) {
        panic!(
            "expected exit code 42, got {}\nstdout:\n| {}\nstderr:\n| {}",
            output.status,
            String::from_utf8_lossy(&output.stdout).replace('\n', "\n| "),
            String::from_utf8_lossy(&output.stderr).replace('\n', "\n| "),
        );
    }
    let profile = Profile::open(&root.join("alice"), "alice").unwrap();
    let vault = open(root, "alice", &master);
    let db_key = profile.database_key(&vault).unwrap();
    assert_eq!(
        vault.get_secret("item").unwrap().unwrap().as_slice(),
        secret.as_slice()
    );
    assert_eq!(
        profile
            .load_session(&vault)
            .unwrap()
            .unwrap()
            .access_token
            .as_str(),
        token
    );
    let storage = MatrixStorage::open(profile, endpoint, &vault)
        .await
        .unwrap();
    scan(
        root,
        &[master.as_slice(), &secret, &db_key, token.as_bytes()],
    );
    let profile = storage.close().await.unwrap();
    vault.delete_secret("item").unwrap();
    vault.delete_secret("item").unwrap();
    assert!(vault.get_secret("item").unwrap().is_none());
    profile.clear(&vault).await.unwrap();
    assert!(!root.join(".vault/alice.vault").exists());
}

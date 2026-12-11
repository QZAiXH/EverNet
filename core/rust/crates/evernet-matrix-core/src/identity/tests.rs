use std::{
    collections::BTreeMap,
    io::{BufRead, BufReader, Read, Write},
    net::{SocketAddr, TcpListener, TcpStream},
    sync::Mutex,
    thread,
};

use super::*;
use crate::{
    dispatch,
    secrets::{MemorySecretStore, SecretError},
};

const USER: &str = "@alice:example.test";
const PASSWORD: &str = "fixture-matrix-password";
const TOKEN: &str = "fixture-registration-token";

#[tokio::test]
async fn restore_reports_unavailable_secure_storage_before_a_profile_error() {
    let root = tempfile::tempdir().unwrap();
    let unusable_data_dir = root.path().join("unusable");
    std::fs::write(&unusable_data_dir, b"fixture").unwrap();
    let (output, _events) = mpsc::channel(1);
    let mut service = MatrixService::new(
        output,
        "default".to_owned(),
        Some(unusable_data_dir),
        Err(UNSUPPORTED_STORAGE),
    );
    let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["error"]["code"], -32011);
}

struct ReadOnlyKeychainFixture {
    error: Option<i32>,
    queried: Arc<AtomicBool>,
}

impl SecretStore for ReadOnlyKeychainFixture {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        assert!(!account.starts_with("profile:"), "queried a Profile secret");
        assert!(
            !self.queried.swap(true, Ordering::Relaxed),
            "queried the Keychain more than once"
        );
        match self.error {
            Some(code) => Err(SecretError::Keychain(code)),
            None => Ok(None),
        }
    }

    fn set_secret(&self, _account: &str, _value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        panic!("unexpected Keychain write")
    }

    fn delete_secret(&self, _account: &str) -> Result<(), SecretError> {
        panic!("unexpected Keychain deletion")
    }
}

#[tokio::test]
async fn restore_checks_keychain_on_directory_failure_but_preserves_lock_errors() {
    let root = tempfile::tempdir().unwrap();
    let unavailable = root.path().join("unusable");
    std::fs::write(&unavailable, b"fixture").unwrap();
    let _locked = Profile::open(root.path(), "locked").unwrap();
    let bad_lock = root.path().join("profiles/bad-lock/.profile.lock");
    std::fs::create_dir_all(&bad_lock).unwrap();

    let (output, _events) = mpsc::channel(1);
    for (data_dir, profile_id, status, expected, should_query) in [
        (unavailable.as_path(), "default", Some(-25291), -32011, true),
        (unavailable.as_path(), "default", None, -32003, true),
        (unavailable.as_path(), "default", Some(-25308), -32003, true),
        (root.path(), "locked", None, -32003, false),
        (root.path(), "locked", Some(-25291), -32003, false),
        (root.path(), "bad-lock", Some(-25291), -32003, false),
    ] {
        let queried = Arc::new(AtomicBool::new(false));
        let secrets = ReadOnlyKeychainFixture {
            error: status,
            queried: queried.clone(),
        };
        let mut service = MatrixService::new(
            output.clone(),
            profile_id.into(),
            Some(data_dir.to_owned()),
            Ok(Box::new(secrets)),
        );
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(
            restored["error"]["code"], expected,
            "Profile {profile_id}, Keychain status {status:?}"
        );
        assert_eq!(
            queried.load(Ordering::Relaxed),
            should_query,
            "Profile {profile_id}, Keychain status {status:?}"
        );
    }
}

#[tokio::test]
async fn restore_distinguishes_unavailable_keychain_from_profile_and_session_errors() {
    const SESSION: &str = "profile:default:matrix-session";
    const DB_KEY: &str = "profile:default:db-key";
    let root = tempfile::tempdir().unwrap();
    let profile = Profile::open(root.path(), "default").unwrap();
    profile
        .save_metadata(&crate::profile::ProfileMetadata {
            profile_id: "default".into(),
            homeserver_url: "http://127.0.0.1:1".into(),
            mxid: USER.into(),
            device_id: "A".into(),
        })
        .unwrap();
    let saved = FailingSecretStore::default();
    profile
        .save_session(
            &saved,
            &crate::secrets::MatrixSession {
                access_token: Zeroizing::new("access-fixture-A".into()),
                refresh_token: None,
                user_id: USER.into(),
                device_id: "A".into(),
            },
        )
        .unwrap();
    drop(profile);

    let unusable_data_dir = root.path().join("unusable");
    std::fs::write(&unusable_data_dir, b"fixture").unwrap();
    let invalid_session = MemorySecretStore::default();
    invalid_session
        .set_secret(SESSION, &Zeroizing::new(b"not a session".to_vec()))
        .unwrap();
    let (output, _events) = mpsc::channel(1);
    for (name, data_dir, secrets, expected) in [
        (
            "session read",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((SESSION, -25291)),
                ..saved.clone()
            }) as Box<dyn SecretStore>,
            -32011,
        ),
        (
            "database key read",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((DB_KEY, -25291)),
                ..saved.clone()
            }),
            -32011,
        ),
        (
            "other Keychain error",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((SESSION, -25308)),
                ..saved
            }),
            -32003,
        ),
        (
            "invalid saved session",
            root.path(),
            Box::new(invalid_session),
            -32003,
        ),
        (
            "unusable Profile directory",
            &unusable_data_dir,
            Box::new(MemorySecretStore::default()),
            -32003,
        ),
    ] {
        let mut service = MatrixService::new(
            output.clone(),
            "default".into(),
            Some(data_dir.to_owned()),
            Ok(secrets),
        );
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(restored["error"]["code"], expected, "{name}");
    }
}

#[tokio::test]
async fn register_drives_token_then_dummy_login_keeps_the_existing_identity_and_restore_keeps_the_device()
 {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let (mut first, mut events) = session(root.path().to_owned(), "first");
    let (mut second, _events) = session(root.path().to_owned(), "second");
    let homeserver = format!("http://{}", server.address);

    let probe = rpc(
        &mut first,
        "auth.probe_homeserver",
        json!({"homeserverUrl": homeserver}),
    )
    .await;
    assert_eq!(
        probe["result"],
        json!({
            "registrationMode": "token",
            "uiaaStages": [["m.login.registration_token", "m.login.dummy"]],
        })
    );
    server.state.lock().unwrap().accept_incomplete_probe = true;
    let probe = rpc(
        &mut first,
        "auth.probe_homeserver",
        json!({"homeserverUrl": homeserver}),
    )
    .await;
    assert_eq!(probe["error"]["code"], UNSUPPORTED_AUTH.0);
    let mut credentials = json!({
        "username": "alice", "password": PASSWORD, "homeserverUrl": homeserver,
    });
    let missing = rpc(&mut first, "auth.register", credentials.clone()).await;
    assert_eq!(missing["error"]["code"], REGISTRATION_TOKEN_REQUIRED.0);
    credentials["registrationToken"] = json!(TOKEN);
    let first_login = rpc(&mut first, "auth.register", credentials.clone()).await;
    let account = &first_login["result"];
    assert_eq!(account["deviceId"], "A", "{first_login}");
    assert_eq!(account["isFirstDevice"], true);
    assert_eq!(account["crossSigningReady"], true);
    let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
    assert_eq!(event["method"], "event.session_changed");
    assert!(event.get("id").is_none());
    assert_eq!(event["params"]["deviceId"], "A");
    assert!(!event.to_string().contains(PASSWORD));
    assert!(!event.to_string().contains(TOKEN));
    assert!(!event.to_string().contains("access-fixture-A"));
    let first_keys = server.state.lock().unwrap().signing_keys.clone();

    let login = rpc(&mut second, "auth.login", credentials).await;
    let new_account = &login["result"];
    assert_eq!(new_account["deviceId"], "B", "{login}");
    assert_eq!(new_account["isFirstDevice"], false);
    assert_eq!(new_account["verificationState"], "unverified");
    assert_eq!(new_account["backupState"], "disabled");
    {
        let mut state = server.state.lock().unwrap();
        assert_eq!(
            state.registrations,
            [
                "probe",
                "probe",
                "",
                "",
                "m.login.registration_token",
                "m.login.dummy",
            ]
        );
        assert_eq!(state.signing_uploads, 1);
        assert_eq!(state.signing_keys, first_keys);
        state.backup = Some(json!({
            "algorithm": "m.megolm_backup.v1.curve25519-aes-sha2",
            "auth_data": {"public_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
            "version": "1", "etag": "empty", "count": 0,
        }));
    }
    assert_eq!(
        rpc(&mut second, "session.status", Value::Null).await["result"]["backupState"],
        "incomplete"
    );

    first.close().await.unwrap();
    server.state.lock().unwrap().whoami_unavailable = true;
    let unavailable = rpc(&mut first, "auth.restore_session", Value::Null).await;
    assert_eq!(unavailable["result"]["deviceId"], "A", "{unavailable}");
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    server.state.lock().unwrap().whoami_unavailable = false;
    let restored = rpc(&mut first, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["result"]["deviceId"], "A", "{restored}");
    assert_eq!(restored["result"]["isFirstDevice"], true);
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    assert!(rpc(&mut first, "devices.list", Value::Null).await["result"].is_array());
    first.close().await.unwrap();
    server.state.lock().unwrap().whoami_disconnected = true;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "A"
    );
    server.state.lock().unwrap().whoami_disconnected = false;
    server.state.lock().unwrap().soft_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    assert!(
        first
            .profile()
            .unwrap()
            .load_session(first.secrets().unwrap())
            .unwrap()
            .is_some()
    );
    server.state.lock().unwrap().soft_logout = false;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "A"
    );

    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "A", "password": PASSWORD})
        )
        .await["error"]["code"],
        -32602
    );
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": "wrong"})
        )
        .await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(server.state.lock().unwrap().deleted_devices.is_empty());
    server.state.lock().unwrap().skip_delete_uiaa = true;
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": PASSWORD})
        )
        .await["error"]["code"],
        UNSUPPORTED_AUTH.0
    );
    assert!(server.state.lock().unwrap().deleted_devices.is_empty());
    {
        let mut state = server.state.lock().unwrap();
        state.skip_delete_uiaa = false;
        state.cache_delete_uiaa = true;
    }
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": PASSWORD})
        )
        .await["error"]["code"],
        UNSUPPORTED_AUTH.0
    );
    {
        let mut state = server.state.lock().unwrap();
        assert!(state.target_deletion_auth.is_empty());
        state.skip_delete_uiaa = false;
        state.cache_delete_uiaa = false;
    }
    let devices = rpc(
        &mut first,
        "devices.delete",
        json!({"deviceId": "B", "password": PASSWORD}),
    )
    .await;
    assert_eq!(devices["result"].as_array().unwrap().len(), 1, "{devices}");
    assert_eq!(devices["result"][0]["deviceId"], "A");
    {
        let state = server.state.lock().unwrap();
        assert_eq!(state.deleted_devices, ["B"]);
        assert_eq!(state.target_deletion_auth, ["m.login.password"]);
        assert_eq!(state.login_attempts, 1);
        assert_eq!(state.logout_attempts, 0);
    }

    server.state.lock().unwrap().reject_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["error"]["code"],
        MATRIX_ERROR.0
    );
    assert_eq!(
        rpc(&mut first, "session.status", Value::Null).await["result"]["deviceId"],
        "A"
    );
    server.state.lock().unwrap().soft_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    server.state.lock().unwrap().soft_logout = false;
    server.state.lock().unwrap().reject_logout = false;
    server.state.lock().unwrap().revoked_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert!(!root.path().join("profiles/first/matrix-store").exists());
    for suffix in ["db-key", "matrix-session"] {
        assert!(
            first
                .secrets()
                .unwrap()
                .get_secret(&format!("profile:first:{suffix}"))
                .unwrap()
                .is_none()
        );
    }
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"],
        Value::Null
    );
    assert!(root.path().join("profiles/second/matrix-store").is_dir());
    second.close().await.unwrap();
}

#[tokio::test]
async fn offline_and_soft_logout_sync_keep_the_profile() {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let (mut service, _events) = session(root.path().to_owned(), "first");
    register_fixture_device(&mut service, server.address).await;
    service.close().await.unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.whoami_disconnected = true;
        state.sync_disconnected = true;
    }
    let initial = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(initial["result"]["deviceId"], "A");
    for mode in ["disconnected", "wrong_status", "soft_logout"] {
        {
            let mut state = server.state.lock().unwrap();
            state.sync_disconnected = mode == "disconnected";
            state.sync_rejection = match mode {
                "wrong_status" => Some((
                    "403 Forbidden",
                    json!({"errcode":"M_UNKNOWN_TOKEN","error":"fixture non-401"}),
                )),
                "soft_logout" => Some((
                    "401 Unauthorized",
                    json!({"errcode":"M_UNKNOWN_TOKEN","error":"expired","soft_logout":true}),
                )),
                _ => None,
            };
            state.rejected_syncs = 0;
        }
        tokio::time::timeout(Duration::from_secs(10), async {
            while server.state.lock().unwrap().rejected_syncs == 0 {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap_or_else(|_| panic!("no sync request in {mode} mode"));
        assert!(
            tokio::time::timeout(
                Duration::from_millis(200),
                service.wait_for_session_cleanup()
            )
            .await
            .is_err(),
            "{mode} scheduled persistent cleanup"
        );
        assert_eq!(
            rpc(&mut service, "session.status", Value::Null).await["result"]["deviceId"],
            "A"
        );
        assert!(root.path().join("profiles/first/matrix-store").is_dir());
    }
    service.close().await.unwrap();
    let profile = service.profile().unwrap();
    assert!(!profile.logout_pending().unwrap());
    assert!(
        profile
            .load_session(service.secrets().unwrap())
            .unwrap()
            .is_some()
    );
}

#[derive(Clone, Default)]
struct FailingSecretStore {
    inner: Arc<MemorySecretStore>,
    read_error: Option<(&'static str, i32)>,
    failing: Arc<AtomicBool>,
}

impl SecretStore for FailingSecretStore {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        if let Some((failed_account, code)) = self.read_error
            && account == failed_account
        {
            return Err(SecretError::Keychain(code));
        }
        self.inner.get_secret(account)
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        self.inner.set_secret(account, value)
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        if self.failing.load(Ordering::Relaxed) {
            return Err(SecretError::Keychain(-25291));
        }
        self.inner.delete_secret(account)
    }
}

#[tokio::test]
async fn active_logout_cleanup_excludes_other_owners() {
    pending_cleanup_excludes_other_owners(false).await;
}

#[tokio::test]
async fn recovered_logout_cleanup_excludes_other_owners() {
    pending_cleanup_excludes_other_owners(true).await;
}

async fn pending_cleanup_excludes_other_owners(recover_marker: bool) {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let secrets = FailingSecretStore::default();
    let (sender, mut events) = mpsc::channel(128);
    let open = || {
        MatrixService::new(
            sender.clone(),
            "first".to_owned(),
            Some(root.path().to_owned()),
            Ok(Box::new(secrets.clone())),
        )
    };
    let mut old = open();
    register_fixture_device(&mut old, server.address).await;
    secrets.failing.store(true, Ordering::Relaxed);
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["error"]["code"],
        -32014
    );
    let ended = std::iter::from_fn(|| events.try_recv().ok())
        .map(|frame| serde_json::from_slice::<Value>(&frame).unwrap())
        .find(|event| event["params"]["loggedOut"] == true)
        .unwrap();
    assert_eq!(ended["params"]["cleanupPending"], true);
    if recover_marker {
        drop(old);
        old = open();
        assert_eq!(
            rpc(&mut old, "auth.restore_session", Value::Null).await["error"]["code"],
            -32014
        );
    }
    for _ in 0..2 {
        assert_eq!(
            rpc(&mut old, "auth.logout", Value::Null).await["error"]["code"],
            -32014
        );
    }

    secrets.failing.store(false, Ordering::Relaxed);
    let mut next = open();
    let credentials = json!({
        "homeserverUrl": format!("http://{}", server.address),
        "username": "alice",
        "password": PASSWORD,
    });
    let attempted = rpc(&mut next, "auth.login", credentials.clone()).await;
    if attempted["result"]["deviceId"] == "B" {
        next.close().await.unwrap();
        let _ = rpc(&mut old, "auth.logout", Value::Null).await;
        let reopened = rpc(&mut next, "auth.restore_session", Value::Null).await;
        assert_eq!(
            reopened["result"]["deviceId"], "B",
            "old owner erased the new session (recover_marker={recover_marker})"
        );
    }
    assert_eq!(attempted["error"]["code"], STORAGE_ERROR.0);
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
    assert_eq!(
        rpc(&mut next, "auth.login", credentials).await["result"]["deviceId"],
        "B"
    );
    next.close().await.unwrap();
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert_eq!(
        rpc(&mut next, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "B"
    );
    next.close().await.unwrap();
}

#[tokio::test]
async fn permanent_revocation_cannot_wait_forever_for_a_full_output_queue() {
    revocation_under_output_pressure(false).await;
}

#[tokio::test]
async fn permanent_revocation_delivers_when_the_output_queue_drains() {
    revocation_under_output_pressure(true).await;
}

#[tokio::test]
async fn active_logout_stops_a_batch_when_the_output_queue_stays_full() {
    active_logout_under_output_pressure(false).await;
}

#[tokio::test]
async fn active_logout_delivers_the_notification_and_batch_when_reading_resumes() {
    active_logout_under_output_pressure(true).await;
}

async fn active_logout_under_output_pressure(resume_reading: bool) {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let (sender, mut events) = mpsc::channel(16);
    let mut service = MatrixService::new(
        sender.clone(),
        "first".to_owned(),
        Some(root.path().to_owned()),
        Ok(Box::new(MemorySecretStore::default())),
    );
    register_fixture_device(&mut service, server.address).await;
    let status = rpc(&mut service, "session.status", Value::Null).await;
    let generation = &status["result"]["sessionGeneration"];
    while events.try_recv().is_ok() {}
    while sender.try_send(Zeroizing::new(Vec::new())).is_ok() {}
    assert_eq!(sender.capacity(), 0);
    let next = if resume_reading {
        json!({"jsonrpc":"2.0","id":2,"method":"session.status"})
    } else {
        json!({"jsonrpc":"2.0","id":2,"method":"auth.login","params":{
            "homeserverUrl": format!("http://{}", server.address),
            "username": "alice", "password": PASSWORD,
        }})
    };
    let batch = Zeroizing::new(
        serde_json::to_vec(&json!([{"jsonrpc":"2.0","id":1,"method":"auth.logout"}, next]))
            .unwrap(),
    );
    let store = root.path().join("profiles/first/matrix-store");
    let release_output = async {
        if resume_reading {
            while store.exists() {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
            assert!(events.recv().await.unwrap().is_empty());
        }
    };
    let dispatched = tokio::time::timeout(Duration::from_secs(2), async {
        tokio::join!(dispatch(&mut service, &batch), release_output).0
    })
    .await;
    assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
    assert!(!store.exists());
    let dispatched = dispatched.expect("auth.logout remained blocked on event enqueue");
    if resume_reading {
        let frame = std::iter::from_fn(|| events.try_recv().ok())
            .find(|frame| !frame.is_empty())
            .expect("auth.logout lost the termination notification");
        let event: Value = serde_json::from_slice(&frame).unwrap();
        assert_eq!(event["method"], "event.session_changed");
        assert_eq!(&event["params"]["sessionGeneration"], generation);
        assert_eq!(event["params"]["loggedOut"], true);
        assert_eq!(event["params"]["cleanupPending"], false);
        assert_eq!(
            dispatched.response.unwrap(),
            json!([
                {"jsonrpc":"2.0","id":1,"result":{"loggedOut":true}},
                {"jsonrpc":"2.0","id":2,"result":null},
            ])
        );
    } else {
        assert!(dispatched.response.is_none());
        assert_eq!(server.state.lock().unwrap().login_attempts, 0);
    }
    service.close().await.unwrap();
}

async fn revocation_under_output_pressure(resume_reading: bool) {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let (sender, mut events) = mpsc::channel(16);
    let mut service = MatrixService::new(
        sender.clone(),
        "first".to_owned(),
        Some(root.path().to_owned()),
        Ok(Box::new(MemorySecretStore::default())),
    );
    register_fixture_device(&mut service, server.address).await;
    service.close().await.unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.whoami_disconnected = true;
        state.sync_rejection = Some((
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
        ));
    }
    let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
    let generation = restored["result"]["sessionGeneration"].as_u64().unwrap();
    let rejected =
        tokio::time::timeout(Duration::from_secs(10), service.wait_for_session_cleanup())
            .await
            .unwrap();
    assert_eq!(rejected, Some(generation));
    while events.try_recv().is_ok() {}
    while sender.try_send(Zeroizing::new(Vec::new())).is_ok() {}
    assert_eq!(sender.capacity(), 0);

    let store = root.path().join("profiles/first/matrix-store");
    let release_output = async {
        if resume_reading {
            while store.exists() {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
            assert!(events.recv().await.unwrap().is_empty());
        }
    };
    let cleanup = tokio::time::timeout(Duration::from_secs(2), async {
        let (cleanup, ()) = tokio::join!(service.handle_session_cleanup(rejected), release_output);
        cleanup
    })
    .await;
    assert!(
        !store.exists(),
        "revocation did not reach the event enqueue after cleaning the Profile"
    );
    let cleanup = cleanup.expect("revocation remained blocked on event enqueue");
    if resume_reading {
        cleanup.unwrap();
        let frame = std::iter::from_fn(|| events.try_recv().ok())
            .find(|frame| !frame.is_empty())
            .expect("revocation notification was lost under backpressure");
        let event: Value = serde_json::from_slice(&frame).unwrap();
        assert_eq!(event["method"], "event.session_changed");
        assert_eq!(event["params"]["sessionGeneration"], generation);
        assert_eq!(event["params"]["loggedOut"], true);
    } else {
        assert_eq!(cleanup, Err(SessionCleanupError::OutputStalled));
    }
    service.close().await.unwrap();
}

#[tokio::test]
async fn permanent_sync_revocation_retries_cleanup_and_survives_close() {
    for restart in [false, true] {
        let server = MatrixFixture::start();
        let root = tempfile::tempdir().unwrap();
        let secrets = FailingSecretStore::default();
        let (sender, mut events) = mpsc::channel(128);
        let open = || {
            MatrixService::new(
                sender.clone(),
                "first".to_owned(),
                Some(root.path().to_owned()),
                Ok(Box::new(secrets.clone())),
            )
        };
        let mut service = open();
        register_fixture_device(&mut service, server.address).await;
        service.close().await.unwrap();
        {
            let mut state = server.state.lock().unwrap();
            state.whoami_disconnected = true;
            state.sync_rejection = Some((
                "401 Unauthorized",
                json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
            ));
        }
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(restored["result"]["deviceId"], "A");
        let generation = restored["result"]["sessionGeneration"].as_u64().unwrap();
        secrets.failing.store(true, Ordering::Relaxed);
        let rejected =
            tokio::time::timeout(Duration::from_secs(10), service.wait_for_session_cleanup())
                .await
                .unwrap();
        assert_eq!(rejected, Some(generation));
        assert_eq!(
            service.handle_session_cleanup(rejected).await,
            Err(SessionCleanupError::Profile(STORAGE_ERROR))
        );
        let ended = tokio::time::timeout(Duration::from_secs(5), async {
            loop {
                let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
                if event["params"]["loggedOut"] == true {
                    return event;
                }
            }
        })
        .await
        .unwrap();
        assert_eq!(ended["method"], "event.session_changed");
        assert_eq!(ended["params"]["sessionGeneration"], generation);
        assert_eq!(ended["params"]["cleanupPending"], true);
        assert_eq!(
            rpc(&mut service, "session.status", Value::Null).await["result"],
            Value::Null
        );
        assert!(root.path().join("profiles/first/.logout-pending").is_file());
        assert!(
            secrets
                .get_secret("profile:first:matrix-session")
                .unwrap()
                .is_some()
        );

        if restart {
            assert_eq!(service.close().await, Err(STORAGE_ERROR));
            drop(service);
            service = open();
            let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
            assert_eq!(restored["error"]["code"], -32014);
            assert_eq!(
                rpc(&mut service, "session.status", Value::Null).await["result"],
                Value::Null
            );
        }
        secrets.failing.store(false, Ordering::Relaxed);
        let retry =
            tokio::time::timeout(Duration::from_secs(3), service.wait_for_session_cleanup())
                .await
                .unwrap();
        assert_eq!(retry, None);
        service.handle_session_cleanup(retry).await.unwrap();
        let profile = service.profile().unwrap();
        assert!(!profile.logout_pending().unwrap());
        assert!(!profile.store_directory().exists());
        assert!(profile.load_metadata().unwrap().is_none());
        assert!(profile.load_session(&secrets).unwrap().is_none());
        assert!(
            secrets
                .get_secret("profile:first:db-key")
                .unwrap()
                .is_none()
        );
        drop(profile);

        if !restart {
            assert_eq!(
                rpc(&mut service, "auth.logout", Value::Null).await["result"]["loggedOut"],
                true
            );
            assert_eq!(server.state.lock().unwrap().logout_attempts, 0);
            server.state.lock().unwrap().sync_rejection = None;
            let logged_in = rpc(
                &mut service,
                "auth.login",
                json!({"homeserverUrl":format!("http://{}", server.address),"username":"alice","password":PASSWORD}),
            )
            .await;
            assert_eq!(logged_in["result"]["deviceId"], "B");
            service
                .handle_session_cleanup(Some(generation))
                .await
                .unwrap();
            assert_eq!(
                rpc(&mut service, "session.status", Value::Null).await["result"]["deviceId"],
                "B"
            );
        }
        service.close().await.unwrap();
    }
}

async fn register_fixture_device(service: &mut MatrixService, address: SocketAddr) {
    let result = rpc(
        service,
        "auth.register",
        json!({"homeserverUrl":format!("http://{address}"),"username":"alice","password":PASSWORD,"registrationToken":TOKEN}),
    )
    .await;
    assert_eq!(result["result"]["deviceId"], "A", "{result}");
}

#[tokio::test]
async fn sdk_transports_sas_and_encrypts_single_key_recovery_through_matrix_endpoints() {
    let server = MatrixFixture::start();
    let root = tempfile::tempdir().unwrap();
    let (mut first, mut first_events) = session(root.path().to_owned(), "first");
    let (mut second, mut second_events) = session(root.path().to_owned(), "second");
    let credentials = json!({
        "username": "alice", "password": PASSWORD, "registrationToken": TOKEN,
        "homeserverUrl": format!("http://{}", server.address),
    });
    let first_login = rpc(&mut first, "auth.register", credentials.clone()).await;
    assert_eq!(first_login["result"]["deviceId"], "A", "{first_login}");
    await_verified(&mut first).await;
    let setup = rpc(&mut first, "recovery.setup", Value::Null).await;
    assert_eq!(
        setup["result"].as_object().map(|fields| fields.len()),
        Some(1),
        "{setup}"
    );
    let claim = json!({"revealToken": setup["result"]["revealToken"]});
    let key_response = rpc(&mut first, "recovery.claim_one_time_key", claim.clone()).await;
    let original_key = Zeroizing::new(
        key_response["result"]["recoveryKey"]
            .as_str()
            .unwrap()
            .to_owned(),
    );
    assert_eq!(
        rpc(&mut first, "recovery.claim_one_time_key", claim).await["error"]["code"],
        REVEAL_ERROR.0
    );
    assert_eq!(
        rpc(&mut first, "session.status", Value::Null).await["result"]["backupState"],
        "enabled"
    );
    {
        let state = server.state.lock().unwrap();
        assert!(state.backup.is_some());
        assert!(state.account_data["m.cross_signing.master"]["encrypted"].is_object());
        assert!(
            !state
                .account_data
                .values()
                .any(|value| value.to_string().contains(original_key.as_str()))
        );
    }
    let rotated = rpc(&mut first, "recovery.reset_key", Value::Null).await;
    let claimed = rpc(
        &mut first,
        "recovery.claim_one_time_key",
        json!({
            "revealToken": rotated["result"]["revealToken"],
        }),
    )
    .await;
    let key = Zeroizing::new(
        claimed["result"]["recoveryKey"]
            .as_str()
            .unwrap()
            .to_owned(),
    );
    assert_ne!(key.as_str(), original_key.as_str());

    assert_eq!(
        rpc(&mut second, "auth.login", credentials).await["result"]["verificationState"],
        "unverified"
    );
    tokio::time::timeout(Duration::from_secs(5), async {
        let client = first.client().unwrap();
        loop {
            if client
                .encryption()
                .get_device(client.user_id().unwrap(), "B".into())
                .await
                .unwrap()
                .is_some()
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
    })
    .await
    .expect("device A did not sync the new device B");
    let request = rpc(&mut second, "verification.request_self", Value::Null).await;
    let flow = request["result"]["flowId"]
        .as_str()
        .unwrap_or_else(|| panic!("{request}"));
    await_verification(&mut first_events, flow, "requested").await;
    let flow_params = json!({"flowId": flow});
    assert_eq!(
        rpc(&mut first, "verification.accept", flow_params.clone()).await["result"]["stage"],
        "ready"
    );
    await_verification(&mut second_events, flow, "ready").await;
    assert_eq!(
        rpc(&mut second, "verification.start_sas", flow_params.clone()).await["result"]["stage"],
        "started"
    );
    let (first_sas, second_sas) = tokio::join!(
        await_verification(&mut first_events, flow, "keys_exchanged"),
        await_verification(&mut second_events, flow, "keys_exchanged"),
    );
    assert_eq!(first_sas["emojis"].as_array().unwrap().len(), 7);
    assert_eq!(first_sas["decimals"].as_array().unwrap().len(), 3);
    assert_eq!(first_sas["emojis"], second_sas["emojis"]);
    assert_eq!(first_sas["decimals"], second_sas["decimals"]);
    assert!(
        rpc(&mut first, "verification.confirm_sas", flow_params.clone())
            .await
            .get("result")
            .is_some()
    );
    assert!(
        rpc(&mut second, "verification.confirm_sas", flow_params)
            .await
            .get("result")
            .is_some()
    );
    await_verification(&mut first_events, flow, "done").await;
    await_verification(&mut second_events, flow, "done").await;
    await_verified(&mut second).await;

    assert_eq!(
        rpc(
            &mut second,
            "recovery.recover_with_key",
            json!({"recoveryKey": original_key.as_str()})
        )
        .await["error"]["code"],
        CRYPTO_ERROR.0,
    );
    let recovered = rpc(
        &mut second,
        "recovery.recover_with_key",
        json!({"recoveryKey": key.as_str()}),
    )
    .await;
    assert_eq!(
        recovered["result"]["recoveryState"], "enabled",
        "{recovered}"
    );
    let original_identity = server.state.lock().unwrap().signing_keys.clone();
    for challenge in [
        json!({"flows":[{"stages":["m.login.sso"]}], "params":{}, "session":"sso"}),
        json!({"flows":[{"stages":["m.login.password"]}], "params":{}}),
        json!({"flows":[{"stages":["m.login.password"]}], "params":{}, "session":"done",
               "completed":["m.login.password"]}),
    ] {
        server.state.lock().unwrap().password_challenge_override = Some(challenge);
        for (method, params) in [
            (
                "devices.delete",
                json!({"deviceId": "B", "password": PASSWORD}),
            ),
            ("recovery.reset_identity", json!({"password": PASSWORD})),
        ] {
            assert_eq!(
                rpc(&mut first, method, params).await["error"]["code"],
                UNSUPPORTED_AUTH.0
            );
        }
    }
    {
        let mut state = server.state.lock().unwrap();
        state.password_challenge_override = None;
        assert!(state.target_deletion_auth.is_empty());
        assert_eq!(state.signing_keys, original_identity);
    }
    server.state.lock().unwrap().skip_signing_uiaa = true;
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": PASSWORD}),
    )
    .await;
    assert_eq!(reset["error"]["code"], UNSUPPORTED_AUTH.0);
    server.state.lock().unwrap().skip_signing_uiaa = false;
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": "wrong"}),
    )
    .await;
    assert_eq!(reset["error"]["code"], AUTH_ERROR.0);
    {
        let state = server.state.lock().unwrap();
        assert_eq!(state.signing_keys, original_identity);
        assert_eq!(state.signing_uploads, 1);
        assert!(state.backup.is_some());
        assert!(state.account_data["m.secret_storage.default_key"]["key"].is_string());
    }
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": PASSWORD}),
    )
    .await;
    assert!(reset.get("result").is_some(), "{reset}");
    {
        let state = server.state.lock().unwrap();
        assert_ne!(
            state.signing_keys["master_key"],
            original_identity["master_key"]
        );
        assert_eq!(state.signing_uploads, 2);
        assert_eq!(state.login_attempts, 1);
        assert_eq!(state.logout_attempts, 0);
        assert!(state.backup.is_none());
        assert_eq!(
            state.account_data["m.secret_storage.default_key"],
            json!({})
        );
    }
    assert_eq!(
        rpc(
            &mut second,
            "recovery.recover_with_key",
            json!({"recoveryKey": key.as_str()})
        )
        .await["error"]["code"],
        CRYPTO_ERROR.0
    );
    first.close().await.unwrap();
    second.close().await.unwrap();
}

async fn await_verified(service: &mut MatrixService) {
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            if rpc(service, "session.status", Value::Null).await["result"]["verificationState"]
                == "verified"
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
    })
    .await
    .expect("device did not become cross-signed");
}

async fn await_verification(events: &mut mpsc::Receiver<Frame>, flow: &str, stage: &str) -> Value {
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
            if event["method"] == "event.verification_updated" && event["params"]["flowId"] == flow
            {
                assert_ne!(event["params"]["stage"], "cancelled", "{event}");
                if event["params"]["stage"] == stage {
                    return event["params"].clone();
                }
            }
        }
    })
    .await
    .unwrap_or_else(|_| panic!("verification did not reach {stage}"))
}

fn session(path: PathBuf, profile: &str) -> (MatrixService, mpsc::Receiver<Frame>) {
    let (sender, receiver) = mpsc::channel(128);
    (
        MatrixService::new(
            sender,
            profile.to_owned(),
            Some(path),
            Ok(Box::<MemorySecretStore>::default()),
        ),
        receiver,
    )
}

pub(super) async fn rpc(service: &mut MatrixService, method: &str, params: Value) -> Value {
    let mut request = json!({"jsonrpc": "2.0", "id": 1, "method": method});
    if !params.is_null() {
        request["params"] = params;
    }
    let frame = Zeroizing::new(serde_json::to_vec(&request).unwrap());
    tokio::time::timeout(Duration::from_secs(20), dispatch(service, &frame))
        .await
        .unwrap_or_else(|_| panic!("RPC {method} timed out"))
        .response
        .unwrap()
}

#[derive(Default)]
struct FixtureState {
    registrations: Vec<String>,
    signing_uploads: usize,
    signing_keys: Value,
    device_keys: BTreeMap<String, Value>,
    to_device: BTreeMap<String, Vec<Value>>,
    account_data: BTreeMap<String, Value>,
    backup: Option<Value>,
    sync_generation: u64,
    deleted_devices: Vec<String>,
    reject_logout: bool,
    revoked_logout: bool,
    skip_signing_uiaa: bool,
    skip_delete_uiaa: bool,
    cache_delete_uiaa: bool,
    target_deletion_auth: Vec<String>,
    login_attempts: usize,
    logout_attempts: usize,
    accept_incomplete_probe: bool,
    whoami_unavailable: bool,
    whoami_disconnected: bool,
    soft_logout: bool,
    sync_disconnected: bool,
    sync_rejection: Option<(&'static str, Value)>,
    rejected_syncs: usize,
    password_challenge_override: Option<Value>,
}

struct MatrixFixture {
    address: SocketAddr,
    state: Arc<Mutex<FixtureState>>,
    stopped: Arc<AtomicBool>,
    thread: Option<thread::JoinHandle<()>>,
}

impl MatrixFixture {
    fn start() -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let address = listener.local_addr().unwrap();
        let state = Arc::new(Mutex::new(FixtureState::default()));
        let stopped = Arc::new(AtomicBool::new(false));
        let state_for_thread = state.clone();
        let stop_for_thread = stopped.clone();
        let thread = thread::spawn(move || {
            for connection in listener.incoming() {
                if stop_for_thread.load(Ordering::Relaxed) {
                    break;
                }
                respond(connection.unwrap(), &state_for_thread);
            }
        });
        Self {
            address,
            state,
            stopped,
            thread: Some(thread),
        }
    }
}

impl Drop for MatrixFixture {
    fn drop(&mut self) {
        self.stopped.store(true, Ordering::Relaxed);
        drop(TcpStream::connect(self.address));
        self.thread.take().unwrap().join().unwrap();
    }
}

fn respond(mut stream: TcpStream, state: &Mutex<FixtureState>) {
    stream
        .set_read_timeout(Some(Duration::from_secs(2)))
        .unwrap();
    let mut reader = BufReader::new(&mut stream);
    let mut start = String::new();
    if !reader.read_line(&mut start).is_ok_and(|count| count > 0) {
        return;
    }
    let mut length = 0;
    let mut device = "";
    let mut auth = String::new();
    for line in reader.by_ref().lines() {
        let Ok(line) = line else { return };
        if line.is_empty() {
            break;
        }
        let Some((name, value)) = line.split_once(':') else {
            continue;
        };
        if name.eq_ignore_ascii_case("content-length") {
            length = value.trim().parse().unwrap();
        } else if name.eq_ignore_ascii_case("authorization") {
            auth = value.trim().to_owned();
        }
    }
    if let Some(value) = auth.strip_prefix("Bearer access-fixture-") {
        device = value;
    }
    let mut body = vec![0; length];
    if reader.read_exact(&mut body).is_err() {
        return;
    }
    let body = serde_json::from_slice(&body).unwrap_or(Value::Null);
    let mut request = start.split_ascii_whitespace();
    let method = request.next().unwrap();
    let path = request.next().unwrap().split('?').next().unwrap();
    if path.ends_with("/sync") {
        thread::sleep(Duration::from_millis(25));
    }
    let mut state = state.lock().unwrap();
    if path.ends_with("/account/whoami") && state.whoami_disconnected {
        return;
    }
    if path.ends_with("/sync") && state.sync_disconnected {
        state.rejected_syncs += 1;
        return;
    }
    let (status, data) = response(method, path, device, body, &mut state);
    let data = data.to_string();
    let _ = write!(
        stream,
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{data}",
        data.len()
    );
}

fn response(
    method: &str,
    path: &str,
    device: &str,
    body: Value,
    state: &mut FixtureState,
) -> (&'static str, Value) {
    let session = |device| json!({"user_id": USER, "device_id": device, "access_token": format!("access-fixture-{device}")});
    let registration = |completed: &[&str]| {
        json!({
            "session": "register-session",
            "flows": [{"stages": ["m.login.registration_token", "m.login.dummy"]}],
            "completed": completed,
            "params": {},
        })
    };
    let challenge_override = state.password_challenge_override.clone();
    let password_challenge = || {
        challenge_override.clone().unwrap_or_else(|| json!({"session": "passwd-session", "flows":[{"stages":["m.login.password"]}], "params":{}}))
    };
    let not_found = || {
        (
            "404 Not Found",
            json!({"errcode":"M_NOT_FOUND","error":"not found"}),
        )
    };
    let denied = || {
        (
            "403 Forbidden",
            json!({"errcode":"M_FORBIDDEN","error":"fixture failure"}),
        )
    };
    let path = path.strip_prefix("/_matrix/client/v3").unwrap_or(path);
    if path == "/login" && method == "POST" {
        state.login_attempts += 1;
    }
    if path == "/logout" {
        state.logout_attempts += 1;
    }
    let password_ok = body["auth"]["type"] == "m.login.password"
        && body["auth"]["identifier"] == json!({"type": "m.id.user", "user": USER})
        && body["auth"]["password"] == PASSWORD;
    match (method, path) {
        ("GET", "/_matrix/client/versions") => ("200 OK", json!({"versions": ["v1.16"]})),
        ("POST", "/register") => {
            if body["auth"] == json!({"session": ""}) {
                assert!(body.get("username").is_none() && body.get("password").is_none());
                state.registrations.push("probe".to_owned());
                if state.accept_incomplete_probe {
                    return ("200 OK", json!({"user_id": USER}));
                }
                return ("401 Unauthorized", registration(&[]));
            }
            let stage = body["auth"]["type"].as_str().unwrap_or_default();
            state.registrations.push(stage.to_owned());
            match stage {
                "" => ("401 Unauthorized", registration(&[])),
                "m.login.registration_token"
                    if body["auth"]["token"] == TOKEN
                        && body["auth"]["session"] == "register-session" =>
                {
                    (
                        "401 Unauthorized",
                        registration(&["m.login.registration_token"]),
                    )
                }
                "m.login.dummy" if body["auth"]["session"] == "register-session" => {
                    ("200 OK", session("A"))
                }
                _ => denied(),
            }
        }
        ("POST", "/login") if body["password"] == PASSWORD => {
            if body.get("device_id").is_some() {
                let mut altered = session("unexpected");
                altered["well_known"] = json!({"m.homeserver":{"base_url":"http://127.0.0.1:1"}});
                ("200 OK", altered)
            } else {
                ("200 OK", session("B"))
            }
        }
        ("GET", "/account/whoami") | ("POST", "/logout") if state.soft_logout => (
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"expired","soft_logout":true}),
        ),
        ("GET", "/account/whoami") if state.whoami_unavailable => (
            "503 Service Unavailable",
            json!({"errcode":"M_UNKNOWN","error":"fixture unavailable"}),
        ),
        ("GET", "/account/whoami") => ("200 OK", json!({"user_id": USER, "device_id":device})),
        ("POST", "/logout") if state.revoked_logout => (
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
        ),
        ("POST", "/logout") if !state.reject_logout => ("200 OK", json!({})),
        ("POST", "/logout") => denied(),
        ("GET", "/devices") => {
            let devices = ["A", "B"]
                .into_iter()
                .filter(|device| {
                    !state
                        .deleted_devices
                        .iter()
                        .any(|deleted| deleted == *device)
                })
                .map(|device| json!({"device_id":device}))
                .collect::<Vec<_>>();
            ("200 OK", json!({"devices": devices}))
        }
        ("POST", "/delete_devices") => {
            let devices = body["devices"].as_array().unwrap();
            if !devices.is_empty() {
                state
                    .target_deletion_auth
                    .push(body["auth"]["type"].as_str().unwrap_or_default().to_owned());
            }
            if !state.skip_delete_uiaa {
                if body.get("auth").is_none() {
                    return ("401 Unauthorized", password_challenge());
                }
                let session_matches = if devices.is_empty() {
                    body["auth"]["session"] == "passwd-session"
                } else {
                    body["auth"]["session"].is_null()
                };
                if !password_ok || !session_matches {
                    return denied();
                }
                state.skip_delete_uiaa = state.cache_delete_uiaa;
            }
            state
                .deleted_devices
                .extend(devices.iter().map(|id| id.as_str().unwrap().to_owned()));
            ("200 OK", json!({}))
        }
        ("GET", _) if path.ends_with("/displayname") => ("200 OK", json!({"displayname": "Alice"})),
        ("POST", "/keys/query") => {
            let mut output = json!({"device_keys": {USER: state.device_keys}, "failures":{}});
            for key in ["master_key", "self_signing_key", "user_signing_key"] {
                if let Some(value) = state.signing_keys.get(key) {
                    output[format!("{key}s")] = json!({USER: value});
                }
            }
            ("200 OK", output)
        }
        ("POST", "/keys/upload") => {
            if let Some(keys) = body.get("device_keys") {
                state.device_keys.insert(device.to_owned(), keys.clone());
            }
            (
                "200 OK",
                json!({"one_time_key_counts":{"signed_curve25519":50}}),
            )
        }
        ("POST", "/keys/device_signing/upload") => {
            let probe = body["master_key"] == json!({});
            let session_matches = if probe {
                body["auth"]["session"] == "passwd-session"
            } else {
                body["auth"]["session"].is_null()
            };
            if state.signing_uploads > 0
                && !state.skip_signing_uiaa
                && (!password_ok || !session_matches)
            {
                let mut challenge = password_challenge();
                if body.get("auth").is_some() {
                    challenge["errcode"] = json!("M_FORBIDDEN");
                    challenge["error"] = json!("incorrect fixture password");
                }
                return ("401 Unauthorized", challenge);
            }
            if probe {
                return (
                    "400 Bad Request",
                    json!({"errcode":"M_INVALID_PARAM","error":"invalid master key"}),
                );
            }
            state.signing_uploads += 1;
            state.signing_keys = body;
            state.signing_keys.as_object_mut().unwrap().remove("auth");
            ("200 OK", json!({}))
        }
        ("POST", "/keys/signatures/upload") => {
            if let Some(signed) = body[USER].as_object() {
                for (target, document) in signed {
                    if let Some(keys) = state.device_keys.get_mut(target)
                        && let Some(signatures) = document["signatures"][USER].as_object()
                    {
                        keys["signatures"][USER]
                            .as_object_mut()
                            .unwrap()
                            .extend(signatures.clone());
                    }
                }
            }
            ("200 OK", json!({"failures":{}}))
        }
        ("PUT", _) if path.starts_with("/sendToDevice/") => {
            let event_type = path.split('/').nth(2).unwrap();
            if let Some(messages) = body["messages"][USER].as_object() {
                for (recipient, content) in messages {
                    state
                        .to_device
                        .entry(recipient.clone())
                        .or_default()
                        .push(json!({"type":event_type, "sender":USER, "content":content}));
                }
            }
            ("200 OK", json!({}))
        }
        (_, _) if path.contains("/account_data/") => {
            let key = path.rsplit_once("/account_data/").unwrap().1;
            match method {
                "PUT" => {
                    state.account_data.insert(key.to_owned(), body);
                    ("200 OK", json!({}))
                }
                "GET" => state
                    .account_data
                    .get(key)
                    .cloned()
                    .map_or_else(not_found, |data| ("200 OK", data)),
                _ => not_found(),
            }
        }
        ("POST", "/room_keys/version") => {
            let mut backup = body;
            backup["version"] = json!("1");
            backup["etag"] = json!("empty");
            backup["count"] = json!(0);
            state.backup = Some(backup);
            ("200 OK", json!({"version":"1"}))
        }
        ("GET", "/room_keys/version" | "/room_keys/version/1") => state
            .backup
            .clone()
            .map_or_else(not_found, |backup| ("200 OK", backup)),
        ("GET", "/room_keys/keys") => ("200 OK", json!({"rooms":{}})),
        ("DELETE", "/room_keys/version/1") => {
            state.backup = None;
            ("200 OK", json!({}))
        }
        ("GET", "/sync") if state.sync_rejection.is_some() => {
            state.rejected_syncs += 1;
            state.sync_rejection.clone().unwrap()
        }
        ("GET", "/sync") => {
            state.sync_generation += 1;
            (
                "200 OK",
                json!({
                    "next_batch": format!("sync-{}", state.sync_generation),
                    "device_one_time_keys_count": {"signed_curve25519":50},
                    "device_lists": {"changed":[USER]},
                    "to_device": {"events": state.to_device.remove(device).unwrap_or_default()},
                }),
            )
        }
        _ => not_found(),
    }
}

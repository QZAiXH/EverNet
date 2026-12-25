use std::{
    collections::HashMap,
    ffi::{CStr, c_char, c_int},
    fs::{self, OpenOptions},
    io,
    path::{Path, PathBuf},
    sync::{Arc, LazyLock, Mutex, OnceLock, Weak},
    time::Duration,
};

#[cfg(unix)]
use std::os::unix::{
    ffi::OsStrExt,
    fs::{OpenOptionsExt, PermissionsExt},
};

use matrix_sdk::{
    Client, EVENT_CACHE_STORE_DATABASE_NAME, MEDIA_STORE_DATABASE_NAME, STATE_STORE_DATABASE_NAME,
    SqliteStoreConfig, ThreadingSupport,
    config::{RequestConfig, StoreConfig},
    cross_process_lock::CrossProcessLockConfig,
    encryption::{BackupDownloadStrategy, EncryptionSettings},
};
use matrix_sdk_base::{BaseClient, DmRoomDefinition};
use matrix_sdk_crypto::CollectStrategy;
use matrix_sdk_sqlite::{
    SqliteCryptoStore, SqliteEventCacheStore, SqliteMediaStore, SqliteStateStore,
};
use rusqlite::{Connection, OptionalExtension, auto_extension, ffi};
use thiserror::Error;
use zeroize::Zeroizing;

use crate::{
    network::{NetworkError, parse_homeserver_url},
    profile::{Profile, ProfileError, private_directory},
    secrets::SecretStore,
};

const LOCAL_DATABASE: &str = "evernet-local.sqlite3";
const DATABASE_FILES: [&str; 5] = [
    STATE_STORE_DATABASE_NAME,
    EVENT_CACHE_STORE_DATABASE_NAME,
    MEDIA_STORE_DATABASE_NAME,
    "matrix-sdk-crypto.sqlite3",
    LOCAL_DATABASE,
];

type DatabaseKey = Zeroizing<Vec<u8>>;
static STORE_KEYS: LazyLock<Mutex<HashMap<PathBuf, Weak<DatabaseKey>>>> =
    LazyLock::new(|| Mutex::new(HashMap::new()));
static EXTENSION: OnceLock<Result<(), ()>> = OnceLock::new();

#[derive(Debug, Error)]
pub enum StorageError {
    #[error("SQLCipher is unavailable")]
    SqlCipherUnavailable,
    #[error("unable to install SQLCipher connection initialization")]
    ConnectionInitialization,
    #[error("unable to open encrypted Matrix storage")]
    OpenEncryptedStore,
    #[error("unable to close encrypted Matrix storage")]
    CloseEncryptedStore,
    #[error("unable to prepare Matrix store files")]
    Filesystem(#[from] io::Error),
    #[error(transparent)]
    Network(#[from] NetworkError),
    #[error(transparent)]
    Profile(#[from] ProfileError),
}

pub fn sqlcipher_version() -> Result<String, StorageError> {
    Connection::open_in_memory()
        .and_then(|connection| {
            connection.query_row("PRAGMA cipher_version", [], |row| row.get::<_, String>(0))
        })
        .ok()
        .filter(|version| !version.trim().is_empty())
        .ok_or(StorageError::SqlCipherUnavailable)
}

pub(crate) fn sha256(bytes: &[u8]) -> Option<[u8; 32]> {
    // The bundled-sqlcipher-vendored-openssl feature makes libsqlite3-sys
    // link OpenSSL through openssl-sys. Keep this ABI binding with that backend.
    unsafe extern "C" {
        fn SHA256(data: *const u8, len: usize, digest: *mut u8) -> *mut u8;
    }

    let mut digest = [0; 32];
    // SAFETY: SHA256 reads `bytes.len()` bytes and writes the 32-byte digest.
    let result = unsafe { SHA256(bytes.as_ptr(), bytes.len(), digest.as_mut_ptr()) };
    (!result.is_null()).then_some(digest)
}

pub struct MatrixStorage {
    client: Client,
    gateway: crate::matrix_transport::Gateway,
    base_client: BaseClient,
    local: Arc<crate::local::LocalStore>,
    key_registration: RegisteredKey,
    profile: Profile,
}

impl MatrixStorage {
    pub async fn open(
        profile: Profile,
        homeserver: &str,
        secrets: &dyn SecretStore,
    ) -> Result<Self, StorageError> {
        let homeserver = parse_homeserver_url(homeserver)?;
        if !crate::matrix_transport::valid_base(&homeserver) {
            return Err(NetworkError::InvalidHomeserverUrl.into());
        }
        let (gateway, homeserver, http_client) =
            crate::matrix_transport::Gateway::start(homeserver)?;
        sqlcipher_version()?;
        let directory = profile.store_directory();
        private_directory(&directory)?;
        let key = profile.database_key(secrets)?;
        let directory = directory.canonicalize()?;
        let key_registration = RegisteredKey::new(directory.clone(), key)?;
        for name in DATABASE_FILES {
            prepare_database(&directory.join(name))?;
        }
        let local = Arc::new(
            crate::local::LocalStore::open(&directory.join(LOCAL_DATABASE))
                .map_err(|_| StorageError::OpenEncryptedStore)?,
        );
        let config = SqliteStoreConfig::new(&directory);
        let (state, event_cache, media, crypto) = tokio::try_join!(
            SqliteStateStore::open_with_config(&config),
            SqliteEventCacheStore::open_with_config(&config),
            SqliteMediaStore::open_with_config(&config),
            SqliteCryptoStore::open_with_config(&config),
        )
        .map_err(|_| StorageError::OpenEncryptedStore)?;
        let stores = StoreConfig::new(CrossProcessLockConfig::multi_process("main"))
            .state_store(state)
            .event_cache_store(event_cache)
            .media_store(media)
            .crypto_store(crypto);
        let mut base_client = BaseClient::new(
            stores,
            ThreadingSupport::Disabled,
            DmRoomDefinition::MatrixSpec,
        );
        base_client.room_key_recipient_strategy = CollectStrategy::OnlyTrustedDevices;
        let client = Client::builder()
            .homeserver_url(homeserver)
            .base_client(base_client.clone())
            .http_client(http_client)
            .disable_well_known_lookup(true)
            .respect_login_well_known(false)
            .request_config(
                RequestConfig::new()
                    .timeout(Duration::from_secs(12))
                    .disable_retry(),
            )
            .with_encryption_settings(EncryptionSettings {
                backup_download_strategy: BackupDownloadStrategy::OneShot,
                ..Default::default()
            })
            .with_event_cache(false)
            .with_enable_share_history_on_invite(false)
            .build()
            .await
            .map_err(|_| StorageError::OpenEncryptedStore)?;
        gateway.bind_account(&client);
        client
            .set_presence(
                matrix_sdk::ruma::presence::PresenceState::Offline,
                None,
                false,
            )
            .await
            .map_err(|_| StorageError::OpenEncryptedStore)?;
        Ok(Self {
            client,
            gateway,
            base_client,
            local,
            key_registration,
            profile,
        })
    }

    pub fn client(&self) -> &Client {
        &self.client
    }

    #[cfg(all(test, unix))]
    pub(crate) fn test_base_client(&self) -> &BaseClient {
        &self.base_client
    }

    #[cfg(test)]
    pub(crate) fn test_swap_base_client(&mut self, other: &mut BaseClient) {
        std::mem::swap(&mut self.base_client, other);
    }

    pub(crate) async fn olm_machine(&self) -> Option<matrix_sdk_crypto::OlmMachine> {
        self.base_client.olm_machine().await.clone()
    }

    pub(crate) async fn messaging_olm(&self) -> Option<matrix_sdk_crypto::OlmMachine> {
        let olm = self.olm_machine().await?;
        olm.set_room_key_forwarding_enabled(false);
        olm.set_room_key_requests_enabled(true);
        Some(olm)
    }

    pub(crate) fn shared_local(&self) -> Arc<crate::local::LocalStore> {
        Arc::clone(&self.local)
    }

    pub fn profile(&self) -> &Profile {
        &self.profile
    }

    pub async fn close(self) -> Result<Profile, StorageError> {
        self.pause().await?;
        Ok(self.into_profile())
    }

    pub(crate) async fn pause(&self) -> Result<(), StorageError> {
        self.client
            .pause()
            .await
            .map_err(|_| StorageError::CloseEncryptedStore)
    }

    pub(crate) fn into_profile(self) -> Profile {
        let Self {
            client,
            gateway,
            base_client,
            local,
            key_registration,
            profile,
        } = self;
        drop(client);
        drop(gateway);
        drop(base_client);
        drop(local);
        drop(key_registration);
        profile
    }
}

fn prepare_database(path: &Path) -> io::Result<()> {
    if let Ok(metadata) = path.symlink_metadata() {
        if !metadata.is_file() {
            return Err(io::Error::from(io::ErrorKind::InvalidData));
        }
    }
    let mut options = OpenOptions::new();
    options.write(true).create(true).truncate(false);
    #[cfg(unix)]
    options.mode(0o600);
    let file = options.open(path)?;
    #[cfg(unix)]
    file.set_permissions(fs::Permissions::from_mode(0o600))?;
    Ok(())
}

struct RegisteredKey {
    directory: PathBuf,
    _key: Arc<DatabaseKey>,
}

impl RegisteredKey {
    fn new(directory: PathBuf, key: DatabaseKey) -> Result<Self, StorageError> {
        (*EXTENSION.get_or_init(|| {
            unsafe { auto_extension::register_auto_extension(configure_matrix_connection) }
                .map_err(|_| ())
        }))
        .map_err(|_| StorageError::ConnectionInitialization)?;
        let key = Arc::new(key);
        let mut keys = STORE_KEYS
            .lock()
            .map_err(|_| StorageError::ConnectionInitialization)?;
        let paths = DATABASE_FILES.map(|name| directory.join(name));
        if paths.iter().any(|path| keys.contains_key(path)) {
            return Err(StorageError::ConnectionInitialization);
        }
        keys.extend(paths.into_iter().map(|path| (path, Arc::downgrade(&key))));
        Ok(Self {
            directory,
            _key: key,
        })
    }
}

impl Drop for RegisteredKey {
    fn drop(&mut self) {
        if let Ok(mut keys) = STORE_KEYS.lock() {
            for name in DATABASE_FILES {
                keys.remove(&self.directory.join(name));
            }
        }
    }
}

unsafe extern "C" fn configure_matrix_connection(
    connection: *mut ffi::sqlite3,
    error: *mut *mut c_char,
    _api: *const ffi::sqlite3_api_routines,
) -> c_int {
    unsafe { auto_extension::init_auto_extension(connection, error, initialize_connection) }
}

fn initialize_connection(connection: Connection) -> rusqlite::Result<()> {
    let filename = unsafe { ffi::sqlite3_db_filename(connection.handle(), c"main".as_ptr()) };
    if filename.is_null() {
        return Ok(());
    }
    let filename = unsafe { CStr::from_ptr(filename) };
    #[cfg(unix)]
    let path = Path::new(std::ffi::OsStr::from_bytes(filename.to_bytes()));
    #[cfg(not(unix))]
    let path = Path::new(
        filename
            .to_str()
            .map_err(|_| sqlite_failure(ffi::SQLITE_CANTOPEN))?,
    );
    if !DATABASE_FILES
        .iter()
        .any(|name| path.file_name().is_some_and(|file| file == *name))
    {
        return Ok(());
    }
    let key = STORE_KEYS
        .lock()
        .map_err(|_| sqlite_failure(ffi::SQLITE_CANTOPEN))?
        .get(path)
        .and_then(Weak::upgrade)
        .ok_or_else(|| sqlite_failure(ffi::SQLITE_CANTOPEN))?;
    let version: Option<String> = connection
        .query_row("PRAGMA cipher_version", [], |row| row.get(0))
        .optional()?;
    if version.is_none_or(|version| version.trim().is_empty()) {
        return Err(sqlite_failure(ffi::SQLITE_CANTOPEN));
    }
    let result =
        unsafe { ffi::sqlite3_key(connection.handle(), key.as_ptr().cast(), key.len() as c_int) };
    if result != ffi::SQLITE_OK {
        return Err(sqlite_failure(result));
    }
    connection.busy_timeout(Duration::from_secs(5))?;
    connection.execute_batch("PRAGMA secure_delete = ON; PRAGMA temp_store = MEMORY;")?;
    connection.query_row("SELECT count(*) FROM sqlite_schema", [], |_| Ok(()))
}

fn sqlite_failure(code: c_int) -> rusqlite::Error {
    rusqlite::Error::SqliteFailure(ffi::Error::new(code), None)
}

#[cfg(test)]
// On busy WSL disks, syncing the five encrypted databases during initial
// migrations alone can exhaust the RPC deadline. tmpfs keeps real files,
// WALs and process locks across child termination without disk contention.
pub(crate) fn rpc_profile_root() -> tempfile::TempDir {
    #[cfg(target_os = "linux")]
    {
        // Leave room for concurrent profiles and their WALs. In particular,
        // skip the small shared-memory mounts common in containers.
        const MIN_FREE: u64 = 128 * 1024 * 1024;
        let shared_root = || -> std::io::Result<tempfile::TempDir> {
            let stats = rustix::fs::statvfs("/dev/shm")?;
            let free = stats.f_bavail.saturating_mul(stats.f_frsize);
            if free < MIN_FREE {
                return Err(std::io::Error::other(format!("only {free} bytes free")));
            }
            tempfile::tempdir_in("/dev/shm")
        };
        match shared_root() {
            Ok(root) => return root,
            Err(err) => eprintln!("RPC profile: falling back from /dev/shm to temp dir: {err}"),
        }
    }
    tempfile::tempdir().expect("create temporary RPC profile directory")
}

#[cfg(test)]
pub(crate) fn test_local_database(directory: &Path) -> (PathBuf, impl Drop) {
    let path = directory.canonicalize().unwrap();
    let key = RegisteredKey::new(path.clone(), Zeroizing::new(vec![42; 32])).unwrap();
    (path.join(LOCAL_DATABASE), key)
}

#[cfg(test)]
mod file_tests {
    use super::*;
    use crate::local::{LocalStore, Scope};
    use serde_json::json;

    const MARKER: &str = "s4-local-file-secret-wal-check";
    const AGE_KEY: &str = "FxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxcXFxc";

    #[test]
    fn file_database_and_wal_are_opaque_and_recover_after_unclean_exit() {
        const CHILD: &str = "EVERNET_TEST_S4_FILE_WAL_PATH";
        let scope = Scope {
            mxid: "@file:test",
            device: "device",
        };
        let source = json!({"resource_ref":"priv:wal","source_id":"wal"});
        if let Some(path) = std::env::var_os(CHILD) {
            let directory = std::path::PathBuf::from(path).canonicalize().unwrap();
            let (database, _key) = test_local_database(&directory);
            let local = LocalStore::open(&database).unwrap();
            local.file_identity(&scope).unwrap();
            local
                .file_state(
                    "file.put_revocation_state",
                    &scope,
                    &json!({
                        "stream":"visitor","cursor":"2","snapshot_cursor":"2","head_cursor":"3",
                        "snapshot":{"marker":MARKER},
                    }),
                )
                .unwrap();
            local.file_state("file.put_key",&scope,&json!({
                "resource_ref":"priv:wal","source_id":"wal","content_id":"ab".repeat(32),"age_key":AGE_KEY,"access":{"grant_id":"G","permit_id":"","space_id":""},
            })).unwrap();
            std::process::exit(77);
        }

        let directory = rpc_profile_root();
        let path = directory.path().canonicalize().unwrap();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "storage::file_tests::file_database_and_wal_are_opaque_and_recover_after_unclean_exit",
            ])
            .env(CHILD, &path)
            .output()
            .unwrap();
        if output.status.code() != Some(77) {
            panic!(
                "expected exit code 77, got {}\nstdout:\n| {}\nstderr:\n| {}",
                output.status,
                String::from_utf8_lossy(&output.stdout).replace('\n', "\n| "),
                String::from_utf8_lossy(&output.stderr).replace('\n', "\n| "),
            );
        }
        let scan = |bytes: &[u8], seed: &[u8; 32]| {
            assert!(!bytes.is_empty());
            for plaintext in [
                b"SQLite format 3".as_slice(),
                MARKER.as_bytes(),
                AGE_KEY.as_bytes(),
                seed.as_slice(),
            ] {
                assert!(
                    !bytes
                        .windows(plaintext.len())
                        .any(|window| window == plaintext)
                );
            }
        };
        let database = fs::read(path.join(LOCAL_DATABASE)).unwrap();
        let wal = fs::read(path.join("evernet-local.sqlite3-wal")).unwrap();
        let (database_path, _key) = test_local_database(&path);
        let local = LocalStore::open(&database_path).unwrap();
        assert_eq!(
            local
                .file_state(
                    "file.get_revocation_state",
                    &scope,
                    &json!({"stream":"visitor"})
                )
                .unwrap()["snapshot"]["marker"],
            MARKER
        );
        assert_eq!(
            local.file_state("file.get_key", &scope, &source).unwrap()["age_key"],
            AGE_KEY
        );
        let secret = local.file_identity(&scope).unwrap();
        let public = x25519_dalek::PublicKey::from(&secret);
        scan(&database, secret.as_bytes());
        scan(&wal, secret.as_bytes());
        local
            .file_state(
                "file.revoke_key",
                &scope,
                &json!({
                    "resource_ref":"priv:wal","source_id":"wal","content_id":"ab".repeat(32),
                }),
            )
            .unwrap();
        drop(local);
        scan(
            &fs::read(path.join(LOCAL_DATABASE)).unwrap(),
            secret.as_bytes(),
        );
        match fs::read(path.join("evernet-local.sqlite3-wal")) {
            Ok(bytes) if !bytes.is_empty() => scan(&bytes, secret.as_bytes()),
            Ok(_) => {}
            Err(error) => assert_eq!(error.kind(), std::io::ErrorKind::NotFound),
        }
        let reopened = LocalStore::open(&path.join(LOCAL_DATABASE)).unwrap();
        assert_eq!(
            x25519_dalek::PublicKey::from(&reopened.file_identity(&scope).unwrap()),
            public
        );
        assert_eq!(
            reopened
                .file_state("file.get_key", &scope, &source)
                .unwrap()["revoked"],
            true
        );
        assert!(reopened.file_state("file.put_key",&scope,&json!({
            "resource_ref":"priv:wal","source_id":"wal","content_id":"ab".repeat(32),"age_key":AGE_KEY,"access":{"grant_id":"G","permit_id":"","space_id":""},
        })).is_err());
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        local::{LocalError, Message, Prepared, Scope, SendState, Watermark},
        profile::DATABASE_KEY_BYTES,
        secrets::MemorySecretStore,
    };

    #[tokio::test]
    async fn sdk_store_is_encrypted_and_reopens_with_the_profile_key() {
        println!("PRAGMA cipher_version = {}", sqlcipher_version().unwrap());
        let root = rpc_profile_root();
        let secrets = MemorySecretStore::default();
        let endpoint = "http://127.0.0.1:19999";
        let first = Profile::open(root.path(), "first").unwrap();
        let second = Profile::open(root.path(), "second").unwrap();
        let first_path = first.store_directory();
        let second_path = second.store_directory();
        let first = MatrixStorage::open(first, endpoint, &secrets)
            .await
            .unwrap();
        let second = MatrixStorage::open(second, endpoint, &secrets)
            .await
            .unwrap();
        let marker = b"evernet-state-store-cleartext-marker-5fd2";
        first
            .client()
            .state_store()
            .set_custom_value(b"test-key", marker.to_vec())
            .await
            .unwrap();
        let queue_marker = "evernet-queued-message-cleartext-marker-c83f";
        let scope = Scope {
            mxid: "@alice:example.test",
            device: "DEVICE",
        };
        let room = "!room:example.test";
        let payload = Message::Text {
            body: queue_marker.into(),
        };
        {
            let local = first.shared_local();
            let accepted = local.enqueue(&scope, "send-one", room, &payload).unwrap();
            assert_eq!(accepted.txn_id, "send-one");
            assert_eq!(accepted.state, SendState::Queued);
            assert_eq!(
                local
                    .enqueue(&scope, "send-one", room, &payload)
                    .unwrap()
                    .txn_id,
                "send-one"
            );
            assert_eq!(
                local
                    .enqueue(&scope, "send-one", "!different:example.test", &payload)
                    .unwrap_err(),
                LocalError::Conflict,
            );
            for (operation_id, action) in [
                (
                    "reply",
                    Message::Reply {
                        target: "$parent".into(),
                        body: "reply".into(),
                    },
                ),
                (
                    "edit",
                    Message::Edit {
                        target: "$parent".into(),
                        body: "edit".into(),
                    },
                ),
                (
                    "redact",
                    Message::Redact {
                        target: "$parent".into(),
                    },
                ),
            ] {
                let accepted = local.enqueue(&scope, operation_id, room, &action).unwrap();
                let duplicate = local.enqueue(&scope, operation_id, room, &action).unwrap();
                assert_eq!(accepted.txn_id, duplicate.txn_id);
                assert_eq!(
                    local
                        .enqueue(&scope, operation_id, room, &payload)
                        .unwrap_err(),
                    LocalError::Conflict,
                );
                assert_eq!(
                    local.cancel(&scope, operation_id).unwrap().state,
                    SendState::Cancelled
                );
                assert_eq!(
                    local
                        .enqueue(&scope, operation_id, room, &action)
                        .unwrap()
                        .state,
                    SendState::Cancelled
                );
            }
            local
                .prepare(
                    &scope,
                    "send-one",
                    &Prepared {
                        generation: "generation-one".into(),
                        trust_digest: "digest".into(),
                        ciphertext: serde_json::json!({"ciphertext": "fixture"}),
                    },
                )
                .unwrap();
            assert_eq!(
                local.cancel(&scope, "send-one").unwrap_err(),
                LocalError::Conflict
            );
            local
                .clear(
                    &scope,
                    room,
                    &Watermark {
                        event_id: Some("$older".into()),
                        token: "checkpoint".into(),
                        join_event_id: "$join".into(),
                    },
                )
                .unwrap();
        }
        assert_eq!(
            second.shared_local().get(&scope, "send-one").unwrap_err(),
            LocalError::Missing,
        );
        assert!(
            second
                .client()
                .state_store()
                .get_custom_value(b"test-key")
                .await
                .unwrap()
                .is_none()
        );
        first.client().pause().await.unwrap();
        first.client().resume().await.unwrap();
        assert_eq!(
            first
                .client()
                .state_store()
                .get_custom_value(b"test-key")
                .await
                .unwrap()
                .unwrap(),
            marker
        );
        {
            let connection = Connection::open(first_path.join(STATE_STORE_DATABASE_NAME)).unwrap();
            for (pragma, expected) in [("secure_delete", 1), ("temp_store", 2)] {
                assert_eq!(
                    connection
                        .pragma_query_value(None, pragma, |row| row.get::<_, i32>(0))
                        .unwrap(),
                    expected
                );
            }
        }

        for directory in [&first_path, &second_path] {
            for name in DATABASE_FILES {
                let path = directory.join(name);
                let bytes = fs::read(&path).unwrap();
                assert!(!bytes.is_empty());
                assert!(!bytes.starts_with(b"SQLite format 3\0"));
                #[cfg(unix)]
                assert_eq!(
                    fs::metadata(path).unwrap().permissions().mode() & 0o777,
                    0o600
                );
            }
            for entry in directory.read_dir().unwrap() {
                let entry = entry.unwrap();
                let bytes = fs::read(entry.path()).unwrap();
                assert!(!bytes.windows(marker.len()).any(|window| window == marker));
                assert!(
                    !bytes
                        .windows(queue_marker.len())
                        .any(|window| window == queue_marker.as_bytes())
                );
                #[cfg(unix)]
                assert_eq!(
                    entry.metadata().unwrap().permissions().mode() & 0o777,
                    0o600
                );
            }
        }
        let first_profile = first.close().await.unwrap();
        assert!(matches!(
            Profile::open(root.path(), "first"),
            Err(ProfileError::InUse)
        ));
        assert!(Connection::open(first_path.join(STATE_STORE_DATABASE_NAME)).is_err());
        assert!(Connection::open(first_path.join(LOCAL_DATABASE)).is_err());
        let unregistered = root.path().join(STATE_STORE_DATABASE_NAME);
        assert!(Connection::open(&unregistered).is_err());
        assert!(fs::read(unregistered).unwrap_or_default().is_empty());

        let wrong_secrets = MemorySecretStore::default();
        let key = secrets.get_secret("profile:first:db-key").unwrap().unwrap();
        let mut wrong_key = Zeroizing::new(key.to_vec());
        assert_eq!(wrong_key.len(), DATABASE_KEY_BYTES);
        wrong_key[0] ^= 1;
        wrong_secrets
            .set_secret("profile:first:db-key", &wrong_key)
            .unwrap();
        assert!(matches!(
            MatrixStorage::open(first_profile, endpoint, &wrong_secrets).await,
            Err(StorageError::OpenEncryptedStore)
        ));
        let first = Profile::open(root.path(), "first").unwrap();
        let first = MatrixStorage::open(first, endpoint, &secrets)
            .await
            .unwrap();
        {
            let local = first.shared_local();
            let resumed = local.get(&scope, "send-one").unwrap();
            assert_eq!(resumed.state, SendState::InFlight);
            assert_eq!(resumed.prepared.unwrap().generation, "generation-one");
            assert_eq!(
                local.boundary(&scope, room).unwrap().unwrap().token,
                "checkpoint"
            );
            local
                .confirm(&scope, "send-one", room, "$confirmed")
                .unwrap();
            assert_eq!(
                local
                    .enqueue(&scope, "send-one", room, &payload)
                    .unwrap()
                    .state,
                SendState::Sent
            );
            assert_eq!(
                local
                    .confirm(&scope, "send-one", room, "$other")
                    .unwrap_err(),
                LocalError::Conflict
            );
            local.restore(&scope, room).unwrap();
            assert!(local.boundary(&scope, room).unwrap().is_none());
        }
        assert_eq!(
            first
                .client()
                .state_store()
                .get_custom_value(b"test-key")
                .await
                .unwrap()
                .unwrap(),
            marker
        );
        first.close().await.unwrap();
        second.close().await.unwrap();
    }
}

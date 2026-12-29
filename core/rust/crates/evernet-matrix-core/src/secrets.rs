use std::fmt;

use serde::{Deserialize, Deserializer, Serialize, Serializer};
use thiserror::Error;
use zeroize::Zeroizing;

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::LinuxSecretServiceStore;

#[cfg(windows)]
mod windows;
#[cfg(windows)]
pub(crate) use windows::WindowsDpapiStore;

impl SecretError {
    pub(crate) fn from_keychain_status(status: i32) -> Self {
        match status {
            -25308 | -25293 => Self::KeyringLocked, // errSecInteractionNotAllowed, errSecAuthFailed
            -25291 => Self::UnsupportedPlatform,    // errSecNotAvailable
            _ => Self::Keychain(status),
        }
    }
}

#[derive(Debug, Error)]
pub enum SecretError {
    #[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
    #[error("verification vault unavailable")]
    FixtureVault,
    #[error("native secure storage is unsupported on this platform")]
    UnsupportedPlatform,
    #[error("keyring is locked")]
    KeyringLocked,
    #[error("invalid Keychain service name")]
    InvalidService,
    #[error("Keychain operation failed (OSStatus {0})")]
    Keychain(i32),
    #[cfg(windows)]
    #[error("Windows protected storage operation failed")]
    WindowsStorage,
    #[error("invalid saved Matrix session")]
    InvalidSession,
}

pub trait SecretStore: Send + Sync {
    fn capability_name(&self) -> &'static str {
        "unsupported"
    }

    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError>;
    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError>;
    fn delete_secret(&self, account: &str) -> Result<(), SecretError>;
}

pub struct MacOsKeychainStore {
    #[cfg(target_os = "macos")]
    service: String,
}

impl MacOsKeychainStore {
    #[cfg(target_os = "macos")]
    pub fn from_env() -> Result<Self, SecretError> {
        match std::env::var("EVERNET_KEYCHAIN_SERVICE") {
            Ok(service) => Self::new(service),
            Err(std::env::VarError::NotPresent) => Self::new("com.evernet.desktop"),
            Err(_) => Err(SecretError::InvalidService),
        }
    }

    #[cfg(not(target_os = "macos"))]
    pub fn from_env() -> Result<Self, SecretError> {
        Err(SecretError::UnsupportedPlatform)
    }

    #[cfg(target_os = "macos")]
    pub fn new(service: impl Into<String>) -> Result<Self, SecretError> {
        let service = service.into();
        if service.is_empty() || service.chars().any(char::is_control) {
            return Err(SecretError::InvalidService);
        }
        Ok(Self { service })
    }

    #[cfg(not(target_os = "macos"))]
    pub fn new(_service: impl Into<String>) -> Result<Self, SecretError> {
        Err(SecretError::UnsupportedPlatform)
    }
}

#[cfg(target_os = "macos")]
impl SecretStore for MacOsKeychainStore {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        use security_framework::passwords::get_generic_password;

        match get_generic_password(&self.service, account) {
            Ok(value) => Ok(Some(Zeroizing::new(value))),
            Err(err) if err.code() == ITEM_NOT_FOUND => Ok(None),
            Err(err) => Err(SecretError::from_keychain_status(err.code())),
        }
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        security_framework::passwords::set_generic_password(&self.service, account, value)
            .map_err(|err| SecretError::from_keychain_status(err.code()))
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        match security_framework::passwords::delete_generic_password(&self.service, account) {
            Ok(()) => Ok(()),
            Err(err) if err.code() == ITEM_NOT_FOUND => Ok(()),
            Err(err) => Err(SecretError::from_keychain_status(err.code())),
        }
    }
}

#[cfg(target_os = "macos")]
const ITEM_NOT_FOUND: i32 = -25300;

#[cfg(not(target_os = "macos"))]
impl SecretStore for MacOsKeychainStore {
    fn get_secret(&self, _account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        Err(SecretError::UnsupportedPlatform)
    }

    fn set_secret(&self, _account: &str, _value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        Err(SecretError::UnsupportedPlatform)
    }

    fn delete_secret(&self, _account: &str) -> Result<(), SecretError> {
        Err(SecretError::UnsupportedPlatform)
    }
}

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MatrixSession {
    #[serde(
        serialize_with = "serialize_token",
        deserialize_with = "deserialize_token"
    )]
    pub access_token: Zeroizing<String>,
    #[serde(
        default,
        serialize_with = "serialize_refresh_token",
        deserialize_with = "deserialize_refresh_token"
    )]
    pub refresh_token: Option<Zeroizing<String>>,
    pub user_id: String,
    pub device_id: String,
}

impl fmt::Debug for MatrixSession {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("MatrixSession")
            .finish_non_exhaustive()
    }
}

fn serialize_token<S: Serializer>(value: &str, serializer: S) -> Result<S::Ok, S::Error> {
    serializer.serialize_str(value)
}

fn deserialize_token<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Zeroizing<String>, D::Error> {
    String::deserialize(deserializer).map(Zeroizing::new)
}

fn serialize_refresh_token<S: Serializer>(
    value: &Option<Zeroizing<String>>,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    value.as_deref().serialize(serializer)
}

fn deserialize_refresh_token<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<Zeroizing<String>>, D::Error> {
    Option::<String>::deserialize(deserializer).map(|value| value.map(Zeroizing::new))
}

#[cfg(test)]
#[derive(Default)]
pub(crate) struct MemorySecretStore(
    std::sync::Mutex<std::collections::HashMap<String, Zeroizing<Vec<u8>>>>,
);

#[cfg(test)]
impl SecretStore for MemorySecretStore {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        Ok(self.0.lock().unwrap().get(account).cloned())
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        self.0
            .lock()
            .unwrap()
            .insert(account.to_owned(), value.clone());
        Ok(())
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        self.0.lock().unwrap().remove(account);
        Ok(())
    }
}

#[cfg(all(test, windows))]
mod windows_tests {
    use super::*;
    use std::{fs, path::Path};

    fn audit(dir: &Path, markers: &[&[u8]]) {
        for entry in fs::read_dir(dir).unwrap() {
            let path = entry.unwrap().path();
            if path.is_dir() {
                audit(&path, markers);
            } else {
                let data = fs::read(path).unwrap();
                for marker in markers {
                    assert!(!data.windows(marker.len()).any(|window| window == *marker));
                }
            }
        }
    }

    #[test]
    fn dpapi_entry_access_denied_is_a_storage_failure() {
        let root = tempfile::tempdir().unwrap();
        let store = WindowsDpapiStore::new(Some(root.path()));
        let account = "profile:alice:db-key";
        let key = Zeroizing::new(vec![42; 32]);
        store.set_secret(account, &key).unwrap();
        assert!(store.get_secret(account).unwrap().unwrap() == key);
        let entry = fs::read_dir(root.path().join("secrets"))
            .unwrap()
            .next()
            .unwrap()
            .unwrap()
            .path();
        fs::remove_file(&entry).unwrap();
        fs::create_dir(&entry).unwrap();
        assert_eq!(
            fs::File::open(entry).unwrap_err().kind(),
            std::io::ErrorKind::PermissionDenied
        );
        assert!(matches!(
            store.get_secret(account),
            Err(SecretError::WindowsStorage)
        ));
    }

    #[test]
    fn dpapi_refuses_a_preexisting_directory_with_inherited_permissions() {
        let root = tempfile::tempdir().unwrap();
        let dir = root.path().join("secrets");
        fs::create_dir(&dir).unwrap();
        let store = WindowsDpapiStore::new(Some(root.path()));
        assert!(
            store
                .set_secret("profile:alice:db-key", &Zeroizing::new(vec![42; 32]))
                .is_err()
        );
        assert_eq!(fs::read_dir(dir).unwrap().count(), 0);
    }

    #[test]
    fn dpapi_roundtrips_large_sessions_and_rejects_account_and_profile_swaps() {
        let root = tempfile::tempdir().unwrap();
        let store = WindowsDpapiStore::new(Some(root.path()));
        assert_eq!(store.capability_name(), "windows-dpapi");
        assert!(
            store
                .get_secret("evernet:unwritten-keychain-availability-probe")
                .unwrap()
                .is_none()
        );
        assert_eq!(fs::read_dir(root.path()).unwrap().count(), 0);

        let db = "profile:alice:db-key";
        let session = "profile:alice:matrix-session";
        let other = "profile:bob:matrix-session";
        let key = Zeroizing::new(vec![0x56; 32]);
        let profile = crate::profile::Profile::open(root.path(), "alice").unwrap();
        let saved = MatrixSession {
            access_token: Zeroizing::new("long-test-session.".repeat(512)),
            refresh_token: Some(Zeroizing::new("refresh-marker".into())),
            user_id: "@alice:example.com".into(),
            device_id: "DEVICE".into(),
        };
        store.set_secret(db, &key).unwrap();
        store.set_secret(session, &key).unwrap();
        profile.save_session(&store, &saved).unwrap();
        // A killed writer leaves its pending ciphertext beside the committed entries.
        let orphan = root.path().join("secrets/.tmpDEF456");
        fs::write(&orphan, [0xff]).unwrap();
        let reopened = WindowsDpapiStore::new(Some(root.path()));
        assert!(reopened.get_secret(db).unwrap().unwrap() == key);
        let restored = profile.load_session(&reopened).unwrap().unwrap();
        assert!(restored.access_token == saved.access_token);
        assert!(restored.refresh_token == saved.refresh_token);
        assert!(reopened.get_secret(other).unwrap().is_none());
        fs::remove_file(orphan).unwrap();
        // Release the mandatory Windows profile lock before scanning every file.
        drop(profile);
        audit(
            root.path(),
            &[
                &key,
                &saved.access_token.as_bytes()[..32],
                b"refresh-marker",
            ],
        );
        let files: Vec<_> = fs::read_dir(root.path().join("secrets"))
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .collect();
        assert_eq!(files.len(), 2);
        let encrypted_session = fs::read(
            files
                .iter()
                .find(|file| file.metadata().unwrap().len() > 4096)
                .unwrap(),
        )
        .unwrap();
        store.delete_secret(session).unwrap();
        store.delete_secret(session).unwrap();
        assert!(store.get_secret(session).unwrap().is_none());
        for account in [db, other] {
            store.set_secret(account, &key).unwrap();
            assert!(store.get_secret(account).unwrap().unwrap() == key);
            let entry = fs::read_dir(root.path().join("secrets"))
                .unwrap()
                .next()
                .unwrap()
                .unwrap()
                .path();
            fs::write(entry, &encrypted_session).unwrap();
            assert!(store.get_secret(account).is_err());
            store.delete_secret(account).unwrap();
        }
    }
}

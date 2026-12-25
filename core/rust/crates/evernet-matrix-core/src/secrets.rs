use std::fmt;

use serde::{Deserialize, Deserializer, Serialize, Serializer};
use thiserror::Error;
use zeroize::Zeroizing;

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::LinuxSecretServiceStore;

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

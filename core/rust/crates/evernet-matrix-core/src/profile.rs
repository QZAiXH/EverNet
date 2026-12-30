use std::{
    fs::{self, DirBuilder, File, OpenOptions},
    io,
    path::{Path, PathBuf},
};

#[cfg(unix)]
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt, PermissionsExt};

use serde::{Deserialize, Serialize};
use tempfile::NamedTempFile;
use thiserror::Error;
use zeroize::Zeroizing;

use crate::{
    network::validate_homeserver_url,
    secrets::{MatrixSession, SecretError, SecretStore},
};

pub(crate) const DATABASE_KEY_BYTES: usize = 32;
pub(crate) const MATRIX_STORE_DIRECTORY: &str = "matrix-store";

#[derive(Debug, Error)]
pub enum ProfileError {
    #[error("invalid profile identifier")]
    InvalidProfileId,
    #[error("profile storage directory is unavailable")]
    MissingDataDirectory,
    #[error("profile storage directory is unavailable")]
    Directory(#[source] io::Error),
    #[error("profile is already open")]
    InUse,
    #[error("invalid profile metadata")]
    InvalidMetadata,
    #[error("missing or invalid profile database key")]
    InvalidDatabaseKey,
    #[error("unable to generate a profile database key")]
    KeyGeneration,
    #[error("profile filesystem operation failed")]
    Filesystem(#[from] io::Error),
    #[error(transparent)]
    Secret(#[from] SecretError),
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
pub struct ProfileMetadata {
    pub profile_id: String,
    pub homeserver_url: String,
    pub mxid: String,
    pub device_id: String,
}

pub struct Profile {
    id: String,
    directory: PathBuf,
    _lock: File,
}

impl Profile {
    pub fn from_env(id: &str) -> Result<Self, ProfileError> {
        Self::open(&Self::data_root()?, id)
    }

    pub(crate) fn data_root() -> Result<PathBuf, ProfileError> {
        let root = match std::env::var_os("EVERNET_DATA_DIR") {
            Some(root) if !root.is_empty() => PathBuf::from(root),
            Some(_) => return Err(ProfileError::MissingDataDirectory),
            #[cfg(windows)]
            None => std::env::var_os("LOCALAPPDATA")
                .filter(|local| !local.is_empty())
                .map(|local| PathBuf::from(local).join("EverNet"))
                .ok_or(ProfileError::MissingDataDirectory)?,
            #[cfg(not(windows))]
            None => std::env::home_dir()
                .map(|home| {
                    if cfg!(target_os = "macos") {
                        home.join("Library/Application Support/EverNet")
                    } else {
                        home.join(".evernet")
                    }
                })
                .ok_or(ProfileError::MissingDataDirectory)?,
        };
        Ok(root)
    }

    pub fn open(root: &Path, id: &str) -> Result<Self, ProfileError> {
        if id.is_empty()
            || id.len() > 128
            || !id.bytes().all(|byte| {
                byte.is_ascii_lowercase() || byte.is_ascii_digit() || matches!(byte, b'_' | b'-')
            })
        {
            return Err(ProfileError::InvalidProfileId);
        }
        let mut builder = DirBuilder::new();
        builder.recursive(true);
        #[cfg(unix)]
        builder.mode(0o700);
        builder.create(root).map_err(ProfileError::Directory)?;
        let profiles = root
            .canonicalize()
            .map_err(ProfileError::Directory)?
            .join("profiles");
        private_directory(&profiles).map_err(ProfileError::Directory)?;
        let directory = profiles.join(id);
        private_directory(&directory).map_err(ProfileError::Directory)?;

        let lock_path = directory.join(".profile.lock");
        let mut options = OpenOptions::new();
        options.read(true).write(true).create(true).truncate(false);
        #[cfg(unix)]
        options.mode(0o600);
        if lock_path.is_symlink() {
            return Err(io::Error::from(io::ErrorKind::InvalidData).into());
        }
        let lock = options.open(lock_path)?;
        match lock.try_lock() {
            Ok(()) => {}
            Err(std::fs::TryLockError::WouldBlock) => return Err(ProfileError::InUse),
            Err(std::fs::TryLockError::Error(err)) => return Err(err.into()),
        }
        #[cfg(unix)]
        lock.set_permissions(fs::Permissions::from_mode(0o600))?;
        Ok(Self {
            id: id.to_owned(),
            directory,
            _lock: lock,
        })
    }

    pub fn id(&self) -> &str {
        &self.id
    }

    pub fn load_metadata(&self) -> Result<Option<ProfileMetadata>, ProfileError> {
        let path = self.directory.join("profile-meta.json");
        match fs::symlink_metadata(&path) {
            Ok(metadata) if metadata.is_file() => {}
            Ok(_) => return Err(ProfileError::InvalidMetadata),
            Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(None),
            Err(err) => return Err(err.into()),
        }
        let metadata = serde_json::from_reader(File::open(path)?)
            .map_err(|_| ProfileError::InvalidMetadata)?;
        self.validate_metadata(&metadata)?;
        Ok(Some(metadata))
    }

    pub fn save_metadata(&self, metadata: &ProfileMetadata) -> Result<(), ProfileError> {
        self.validate_metadata(metadata)?;
        let mut pending = NamedTempFile::new_in(&self.directory)?;
        serde_json::to_writer(pending.as_file_mut(), metadata)
            .map_err(|_| ProfileError::InvalidMetadata)?;
        pending.as_file().sync_all()?;
        pending
            .persist(self.directory.join("profile-meta.json"))
            .map_err(|err| err.error)?;
        #[cfg(unix)]
        File::open(&self.directory)?.sync_all()?;
        Ok(())
    }

    fn validate_metadata(&self, metadata: &ProfileMetadata) -> Result<(), ProfileError> {
        if metadata.profile_id != self.id
            || validate_homeserver_url(&metadata.homeserver_url).is_err()
        {
            return Err(ProfileError::InvalidMetadata);
        }
        Ok(())
    }

    pub fn store_directory(&self) -> PathBuf {
        self.directory.join(MATRIX_STORE_DIRECTORY)
    }

    pub(crate) fn database_key(
        &self,
        store: &dyn SecretStore,
    ) -> Result<Zeroizing<Vec<u8>>, ProfileError> {
        let account = format!("profile:{}:db-key", self.id);
        if let Some(key) = store.get_secret(&account)? {
            return (key.len() == DATABASE_KEY_BYTES)
                .then_some(key)
                .ok_or(ProfileError::InvalidDatabaseKey);
        }
        match self.store_directory().read_dir() {
            Ok(mut entries) => {
                if entries.next().is_some() {
                    return Err(ProfileError::InvalidDatabaseKey);
                }
            }
            Err(err) if err.kind() == io::ErrorKind::NotFound => {}
            Err(err) => return Err(err.into()),
        }
        let mut key = Zeroizing::new(vec![0; DATABASE_KEY_BYTES]);
        getrandom::fill(&mut key).map_err(|_| ProfileError::KeyGeneration)?;
        store.set_secret(&account, &key)?;
        Ok(key)
    }

    pub fn load_session(
        &self,
        store: &dyn SecretStore,
    ) -> Result<Option<MatrixSession>, SecretError> {
        store
            .get_secret(&self.session_account())?
            .map(|json| serde_json::from_slice(&json).map_err(|_| SecretError::InvalidSession))
            .transpose()
    }

    pub fn save_session(
        &self,
        store: &dyn SecretStore,
        session: &MatrixSession,
    ) -> Result<(), SecretError> {
        let mut json = Zeroizing::new(Vec::new());
        serde_json::to_writer(&mut *json, session).map_err(|_| SecretError::InvalidSession)?;
        store.set_secret(&self.session_account(), &json)
    }

    pub fn delete_session(&self, store: &dyn SecretStore) -> Result<(), SecretError> {
        store.delete_secret(&self.session_account())
    }

    pub(crate) fn logout_pending(&self) -> io::Result<bool> {
        match self.directory.join(".logout-pending").symlink_metadata() {
            Ok(metadata) if metadata.is_file() => Ok(true),
            Ok(_) => Err(io::ErrorKind::InvalidData.into()),
            Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(false),
            Err(error) => Err(error),
        }
    }

    pub(crate) fn mark_logout_pending(&self) -> io::Result<()> {
        if !self.logout_pending()? {
            let pending = NamedTempFile::new_in(&self.directory)?;
            pending.as_file().sync_all()?;
            pending
                .persist(self.directory.join(".logout-pending"))
                .map_err(|error| error.error)?;
        }
        #[cfg(unix)]
        File::open(&self.directory)?.sync_all()?;
        Ok(())
    }

    async fn remove_store(&self) -> io::Result<()> {
        let directory = self.store_directory();
        // SQLite connections may finish closing on background tasks after pause.
        // On Windows only ERROR_SHARING_VIOLATION warrants waiting for them.
        #[cfg(windows)]
        for delay_ms in [10, 20, 40, 80, 160, 320] {
            match fs::remove_dir_all(&directory) {
                Err(error) if error.raw_os_error() == Some(32) => {
                    tokio::time::sleep(std::time::Duration::from_millis(delay_ms)).await;
                }
                result => return result,
            }
        }
        fs::remove_dir_all(directory)
    }

    pub(crate) async fn clear(&self, store: &dyn SecretStore) -> Result<(), ProfileError> {
        match self.remove_store().await {
            Ok(()) => {}
            Err(error) if error.kind() == io::ErrorKind::NotFound => {}
            Err(error) => return Err(error.into()),
        }
        store.delete_secret(&format!("profile:{}:db-key", self.id))?;
        self.delete_session(store)?;
        for name in ["profile-meta.json", ".logout-pending"] {
            match fs::remove_file(self.directory.join(name)) {
                Ok(()) => {}
                Err(error) if error.kind() == io::ErrorKind::NotFound => {}
                Err(error) => return Err(error.into()),
            }
        }
        #[cfg(unix)]
        File::open(&self.directory)?.sync_all()?;
        Ok(())
    }

    fn session_account(&self) -> String {
        format!("profile:{}:matrix-session", self.id)
    }
}

pub(crate) fn private_directory(path: &Path) -> io::Result<()> {
    let mut builder = DirBuilder::new();
    #[cfg(unix)]
    builder.mode(0o700);
    match builder.create(path) {
        Ok(()) => {}
        Err(err) if err.kind() == io::ErrorKind::AlreadyExists => {}
        Err(err) => return Err(err),
    }
    if !fs::symlink_metadata(path)?.is_dir() {
        return Err(io::Error::from(io::ErrorKind::InvalidData));
    }
    #[cfg(unix)]
    fs::set_permissions(path, fs::Permissions::from_mode(0o700))?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::secrets::MemorySecretStore;

    #[test]
    fn profiles_isolate_metadata_database_keys_and_session_crud() {
        let root = tempfile::tempdir().unwrap();
        let secrets = MemorySecretStore::default();
        let first = Profile::open(root.path(), "first").unwrap();
        let second = Profile::open(root.path(), "second").unwrap();
        for invalid in ["", "..", "first/second", "FIRST", "first\\second"] {
            assert!(matches!(
                Profile::open(root.path(), invalid),
                Err(ProfileError::InvalidProfileId)
            ));
        }
        assert!(matches!(
            Profile::open(root.path(), "first"),
            Err(ProfileError::InUse)
        ));
        assert_ne!(
            *first.database_key(&secrets).unwrap(),
            *second.database_key(&secrets).unwrap()
        );

        let mut session = MatrixSession {
            access_token: Zeroizing::new("secret-access-token".into()),
            refresh_token: Some(Zeroizing::new("secret-refresh-token".into())),
            user_id: "@alice:example.com".into(),
            device_id: "DEVICE".into(),
        };
        assert!(!format!("{session:?}").contains("secret-"));
        first.save_session(&secrets, &session).unwrap();
        assert!(second.load_session(&secrets).unwrap().is_none());
        assert_eq!(
            &*first.load_session(&secrets).unwrap().unwrap().access_token,
            "secret-access-token"
        );
        session.access_token = Zeroizing::new("new-access-token".into());
        first.save_session(&secrets, &session).unwrap();
        assert_eq!(
            &*first.load_session(&secrets).unwrap().unwrap().access_token,
            "new-access-token"
        );
        first.delete_session(&secrets).unwrap();
        assert!(first.load_session(&secrets).unwrap().is_none());

        first
            .save_metadata(&ProfileMetadata {
                profile_id: "first".into(),
                homeserver_url: "https://example.com".into(),
                mxid: session.user_id,
                device_id: session.device_id,
            })
            .unwrap();
        assert!(second.load_metadata().unwrap().is_none());
        assert_eq!(first.load_metadata().unwrap().unwrap().device_id, "DEVICE");
        let metadata_path = first.directory.join("profile-meta.json");
        let metadata: serde_json::Value =
            serde_json::from_slice(&fs::read(&metadata_path).unwrap()).unwrap();
        assert_eq!(
            metadata.as_object().unwrap().keys().collect::<Vec<_>>(),
            ["device_id", "homeserver_url", "mxid", "profile_id"]
        );
        #[cfg(unix)]
        {
            assert_eq!(
                fs::metadata(&first.directory).unwrap().permissions().mode() & 0o777,
                0o700
            );
            assert_eq!(
                fs::metadata(metadata_path).unwrap().permissions().mode() & 0o777,
                0o600
            );
        }
    }
}

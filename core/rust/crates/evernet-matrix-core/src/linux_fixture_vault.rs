//! Linux verification only. The helper holds the Profile lock while modifying its entries.
use std::{
    collections::BTreeMap,
    env,
    fs::{self, DirBuilder, File},
    io::{ErrorKind, Write},
    os::unix::fs::{DirBuilderExt, MetadataExt, PermissionsExt},
    path::{Path, PathBuf},
};

use chacha20poly1305::{AeadInOut, ChaCha20Poly1305, KeyInit, Nonce, Tag};
use hkdf::Hkdf;
use serde::{Deserialize, Serialize};
use sha2::Sha256;
use tempfile::NamedTempFile;
use zeroize::{Zeroize, Zeroizing};

use crate::secrets::{SecretError, SecretStore};
use SecretError::FixtureVault;

#[cfg(test)]
pub(crate) mod tests;

pub struct LinuxFixtureVault {
    directory: PathBuf,
    path: PathBuf,
    key: Zeroizing<[u8; 32]>,
    aad: String,
}

type Entries = BTreeMap<String, Entry>;

#[derive(Serialize, Deserialize)]
#[serde(transparent)]
struct Entry(#[serde(with = "secret_bytes")] Zeroizing<Vec<u8>>);

mod secret_bytes {
    use super::*;
    pub fn serialize<S: serde::Serializer>(value: &[u8], serializer: S) -> Result<S::Ok, S::Error> {
        value.serialize(serializer)
    }
    pub fn deserialize<'de, D: serde::Deserializer<'de>>(
        deserializer: D,
    ) -> Result<Zeroizing<Vec<u8>>, D::Error> {
        Vec::deserialize(deserializer).map(Zeroizing::new)
    }
}

fn valid_hex(value: &str, len: usize) -> bool {
    value.len() == len && value.bytes().all(|b| b.is_ascii_hexdigit())
}

fn check_directory(path: &Path) -> Result<(), SecretError> {
    let meta = path.symlink_metadata().map_err(|_| FixtureVault)?;
    if !meta.is_dir() || meta.mode() & 0o777 != 0o700 {
        return Err(FixtureVault);
    }
    Ok(())
}

impl LinuxFixtureVault {
    pub fn from_env() -> Result<Self, SecretError> {
        let read = |name| env::var(name).map_err(|_| FixtureVault);
        let encoded = Zeroizing::new(read("EVERNET_VERIFY_VAULT_KEY")?);
        if !valid_hex(&encoded, 64) {
            return Err(FixtureVault);
        }
        let mut master = Zeroizing::new([0u8; 32]);
        for (i, byte) in master.iter_mut().enumerate() {
            *byte = u8::from_str_radix(&encoded[2 * i..2 * i + 2], 16).map_err(|_| FixtureVault)?;
        }
        Self::open(
            Path::new(&read("EVERNET_VERIFY_ROOT")?),
            &read("EVERNET_VERIFY_RUN")?,
            &read("EVERNET_PROFILE_ID")?,
            Path::new(&read("EVERNET_DATA_DIR")?),
            &master,
        )
    }

    fn open(
        root: &Path,
        run: &str,
        profile: &str,
        data: &Path,
        master: &[u8; 32],
    ) -> Result<Self, SecretError> {
        if !run
            .strip_prefix("evernet-s4-")
            .is_some_and(|s| valid_hex(s, 32))
            || profile.is_empty()
            || profile.len() > 128
            || !profile
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'_' | b'-'))
            || !root.is_absolute()
            || !root
                .file_name()
                .and_then(|s| s.to_str())
                .is_some_and(|s| s.starts_with(&format!("{run}-")))
            || root.canonicalize().map_err(|_| FixtureVault)?.as_os_str() != root.as_os_str()
            || data.as_os_str() != root.join(profile).as_os_str()
        {
            return Err(FixtureVault);
        }
        check_directory(root)?;
        match data.symlink_metadata() {
            Ok(meta) if meta.is_dir() => (),
            Err(e) if e.kind() == ErrorKind::NotFound => (),
            _ => return Err(FixtureVault),
        }
        let directory = root.join(".vault");
        if let Err(e) = DirBuilder::new().mode(0o700).create(&directory)
            && e.kind() != ErrorKind::AlreadyExists
        {
            return Err(FixtureVault);
        }
        check_directory(&directory)?;
        let path = directory.join(format!("{profile}.vault"));
        let info = format!("evernet.verify-linux-vault.v1:{profile}");
        let mut key = Zeroizing::new([0; 32]);
        let (mut prk, hkdf) = Hkdf::<Sha256>::extract(Some(run.as_bytes()), master);
        prk.as_mut_slice().zeroize();
        hkdf.expand(info.as_bytes(), key.as_mut())
            .map_err(|_| FixtureVault)?;
        let vault = Self {
            directory,
            path,
            key,
            aad: format!("{info}:{run}"),
        };
        vault.file_exists()?;
        Ok(vault)
    }

    fn file_exists(&self) -> Result<bool, SecretError> {
        check_directory(&self.directory)?;
        match self.path.symlink_metadata() {
            Ok(meta) if meta.is_file() && meta.mode() & 0o777 == 0o600 && meta.nlink() == 1 => {
                Ok(true)
            }
            Err(e) if e.kind() == ErrorKind::NotFound => Ok(false),
            _ => Err(FixtureVault),
        }
    }

    fn cipher(&self) -> Result<ChaCha20Poly1305, SecretError> {
        ChaCha20Poly1305::new_from_slice(self.key.as_slice()).map_err(|_| FixtureVault)
    }

    // Wire format: 12-byte nonce, encrypted JSON table, 16-byte authentication tag.
    fn load(&self) -> Result<Entries, SecretError> {
        if !self.file_exists()? {
            return Ok(Entries::new());
        }
        let mut bytes = Zeroizing::new(fs::read(&self.path).map_err(|_| FixtureVault)?);
        if bytes.len() < 28 {
            return Err(FixtureVault);
        }
        let (nonce, rest) = bytes.split_at_mut(12);
        let (payload, tag) = rest.split_at_mut(rest.len() - 16);
        self.cipher()?
            .decrypt_inout_detached(
                Nonce::try_from(&*nonce)
                    .as_ref()
                    .map_err(|_| FixtureVault)?,
                self.aad.as_bytes(),
                (&mut *payload).into(),
                Tag::try_from(&*tag).as_ref().map_err(|_| FixtureVault)?,
            )
            .map_err(|_| FixtureVault)?;
        serde_json::from_slice(payload).map_err(|_| FixtureVault)
    }

    fn save(&self, entries: &Entries) -> Result<(), SecretError> {
        if entries.is_empty() {
            fs::remove_file(&self.path).map_err(|_| FixtureVault)?;
        } else {
            let mut payload = Zeroizing::new(Vec::new());
            serde_json::to_writer(&mut *payload, entries).map_err(|_| FixtureVault)?;
            let mut nonce = [0; 12];
            getrandom::fill(&mut nonce).map_err(|_| FixtureVault)?;
            let tag = self
                .cipher()?
                .encrypt_inout_detached(
                    &Nonce::from(nonce),
                    self.aad.as_bytes(),
                    payload.as_mut_slice().into(),
                )
                .map_err(|_| FixtureVault)?;
            let mut pending = NamedTempFile::new_in(&self.directory).map_err(|_| FixtureVault)?;
            let file = pending.as_file_mut();
            file.set_permissions(fs::Permissions::from_mode(0o600))
                .and_then(|_| file.write_all(&nonce))
                .and_then(|_| file.write_all(&payload))
                .and_then(|_| file.write_all(&tag))
                .and_then(|_| file.sync_all())
                .map_err(|_| FixtureVault)?;
            pending.persist(&self.path).map_err(|_| FixtureVault)?;
        }
        // Directory sync is best effort. The rename or removal has already committed.
        let _ = File::open(&self.directory).and_then(|dir| dir.sync_all());
        Ok(())
    }
}

impl SecretStore for LinuxFixtureVault {
    fn capability_name(&self) -> &'static str {
        "linux-fixture-vault"
    }

    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        Ok(self.load()?.remove(account).map(|entry| entry.0))
    }
    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        let mut entries = self.load()?;
        entries.insert(account.to_owned(), Entry(value.clone()));
        self.save(&entries)
    }
    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        let mut entries = self.load()?;
        if entries.remove(account).is_some() {
            self.save(&entries)?
        }
        Ok(())
    }
}

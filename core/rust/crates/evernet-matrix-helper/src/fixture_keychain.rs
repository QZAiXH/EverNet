use std::{
    env, fs,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
};

use core_foundation::base::TCFType;
use evernet_matrix_core::secrets::{SecretError, SecretStore};
use security_framework::os::macos::keychain::{
    CreateOptions, KeychainUserInteractionLock, SecKeychain,
};
use security_framework_sys::{
    base::{SecKeychainRef, errSecAuthFailed as AUTH_FAILED, errSecItemNotFound as ITEM_NOT_FOUND},
    keychain_item::SecKeychainItemDelete,
};
use zeroize::Zeroizing;

const FIXTURE: &str = "fixture.keychain";
const CONTROL: &str = "control.keychain";
const SENTINEL: &str = "preflight";
const MARKER: &[u8] = b"native-keychain-test";
const INTERACTION_NOT_ALLOWED: i32 = -25308;
const INTERACTION_REQUIRED: i32 = -25315;

unsafe extern "C" {
    fn SecKeychainLock(keychain: SecKeychainRef) -> i32;
}

pub struct FixtureKeychain {
    root: PathBuf,
    run: String,
    password: Zeroizing<String>,
    _interaction: KeychainUserInteractionLock,
}

impl FixtureKeychain {
    pub fn from_env() -> Result<Self, &'static str> {
        let interaction = SecKeychain::disable_user_interaction()
            .map_err(|_| "disable fixture Keychain interaction")?;
        if !matches!(SecKeychain::user_interaction_allowed(), Ok(false)) {
            return Err("fixture Keychain interaction was not disabled");
        }
        let root = PathBuf::from(env::var_os("EVERNET_VERIFY_ROOT").ok_or("missing fixture root")?);
        let run = env::var("EVERNET_VERIFY_RUN").map_err(|_| "missing fixture run")?;
        let Some(id) = run.strip_prefix("evernet-s1-") else {
            return Err("invalid fixture run");
        };
        if id.len() != 32 || !id.bytes().all(|byte| byte.is_ascii_hexdigit()) {
            return Err("invalid fixture run");
        }
        if !root.is_absolute()
            || !root
                .file_name()
                .and_then(|name| name.to_str())
                .is_some_and(|name| {
                    name.strip_prefix(&run)
                        .is_some_and(|suffix| suffix.starts_with('-'))
                })
        {
            return Err("invalid fixture root");
        }
        let metadata = fs::symlink_metadata(&root).map_err(|_| "missing fixture root")?;
        if !metadata.is_dir() || metadata.permissions().mode() & 0o077 != 0 {
            return Err("fixture root must be a private directory");
        }
        let password = Zeroizing::new(
            env::var("EVERNET_VERIFY_KEYCHAIN_PASSWORD").map_err(|_| "missing fixture password")?,
        );
        if password.len() != 64 || !password.bytes().all(|byte| byte.is_ascii_hexdigit()) {
            return Err("invalid fixture password");
        }
        Ok(Self {
            root,
            run,
            password,
            _interaction: interaction,
        })
    }

    pub fn root(&self) -> &Path {
        &self.root
    }

    fn path(&self, name: &str, create: bool) -> Result<PathBuf, &'static str> {
        let path = self.root.join(name);
        let mut present = false;
        for file in [&path, &self.root.join(format!("{name}-db"))] {
            match fs::symlink_metadata(file) {
                Ok(metadata) if !create && metadata.is_file() => present = true,
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
                _ => return Err("unexpected fixture Keychain path"),
            }
        }
        if !create && !present {
            return Err("fixture Keychain file is missing");
        }
        Ok(path)
    }

    fn create(&self, name: &str) -> Result<SecKeychain, &'static str> {
        CreateOptions::new()
            .password(&self.password)
            .prompt_user(false)
            .create(self.path(name, true)?)
            .map_err(|_| "create fixture Keychain")
    }

    fn open(&self, name: &str) -> Result<SecKeychain, &'static str> {
        let mut keychain =
            SecKeychain::open(self.path(name, false)?).map_err(|_| "open fixture Keychain")?;
        keychain
            .unlock(Some(&self.password))
            .map_err(|_| "unlock fixture Keychain")?;
        Ok(keychain)
    }

    fn service(&self, profile: &str) -> Result<String, &'static str> {
        if !matches!(
            profile,
            "a" | "b"
                | "c"
                | "token"
                | "cache-a"
                | "cache-b"
                | "revoke-a"
                | "revoke-b"
                | "revoke-other"
                | "logout-retry"
        ) {
            return Err("unknown fixture profile");
        }
        Ok(format!("com.evernet.verify.{}.{profile}", self.run))
    }

    pub fn store(&self, profile: &str) -> Result<FixtureSecretStore, &'static str> {
        Ok(FixtureSecretStore {
            service: self.service(profile)?,
            keychain: self.open(FIXTURE)?,
        })
    }

    pub fn helper_store(&self) -> Result<FixtureSecretStore, &'static str> {
        let profile = env::var("EVERNET_PROFILE_ID").map_err(|_| "missing fixture profile")?;
        let service = self.service(&profile)?;
        if env::var("EVERNET_KEYCHAIN_SERVICE").as_deref() != Ok(service.as_str())
            || env::var_os("EVERNET_DATA_DIR").map(PathBuf::from) != Some(self.root.join(&profile))
        {
            return Err("Helper fixture scope does not match its profile");
        }
        self.store(&profile)
    }

    pub fn preflight(&self, mode: &str) -> Result<(), String> {
        let store = |keychain| FixtureSecretStore {
            keychain,
            service: "com.evernet.verify.preflight".into(),
        };
        if mode == "keychain-preflight" {
            let fixture = store(self.create(FIXTURE)?);
            let control = store(self.create(CONTROL)?);
            let marker = Zeroizing::new(MARKER.to_vec());
            let control_marker = Zeroizing::new(b"isolated-control-item".to_vec());
            fixture
                .set_secret(SENTINEL, &control_marker)
                .and_then(|()| fixture.set_secret(SENTINEL, &marker))
                .map_err(|_| "write and update fixture Keychain item")?;
            control
                .set_secret(SENTINEL, &control_marker)
                .map_err(|_| "write control Keychain item")?;
            if !matches!(fixture.get_secret(SENTINEL), Ok(Some(value)) if value.as_slice() == MARKER)
            {
                return Err("fixture Keychain did not return its updated item".into());
            }
            // SAFETY: the retained reference is to a test keychain created above.
            if unsafe { SecKeychainLock(fixture.keychain.as_concrete_TypeRef()) } != 0 {
                return Err("lock fixture Keychain".into());
            }
            return match fixture.get_secret(SENTINEL) {
                Err(SecretError::Keychain(
                    INTERACTION_NOT_ALLOWED | INTERACTION_REQUIRED | AUTH_FAILED,
                )) => Ok(()),
                Err(error) => Err(format!("locked fixture Keychain read: {error}")),
                Ok(_) => Err("locked fixture Keychain returned success".into()),
            };
        }
        let fixture = store(self.open(FIXTURE)?);
        let control = store(self.open(CONTROL)?);
        if !matches!(fixture.get_secret(SENTINEL), Ok(Some(value)) if value.as_slice() == MARKER) {
            return Err("reopened fixture Keychain lost its item".into());
        }
        fixture
            .delete_secret(SENTINEL)
            .map_err(|_| "delete fixture Keychain item")?;
        if !matches!(fixture.get_secret(SENTINEL), Ok(None))
            || !matches!(control.get_secret(SENTINEL), Ok(Some(value)) if value.as_slice() == b"isolated-control-item")
        {
            return Err("fixture Keychain deletion escaped its scope".into());
        }
        control
            .delete_secret(SENTINEL)
            .map_err(|_| "delete control Keychain item".into())
    }
}

pub struct FixtureSecretStore {
    keychain: SecKeychain,
    service: String,
}

impl SecretStore for FixtureSecretStore {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        match self.keychain.find_generic_password(&self.service, account) {
            Ok((value, _)) => Ok(Some(Zeroizing::new(value.to_vec()))),
            Err(error) if error.code() == ITEM_NOT_FOUND => Ok(None),
            Err(error) => Err(SecretError::Keychain(error.code())),
        }
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        match self.keychain.find_generic_password(&self.service, account) {
            Ok((_, mut item)) => item.set_password(value),
            Err(error) if error.code() == ITEM_NOT_FOUND => {
                self.keychain
                    .add_generic_password(&self.service, account, value)
            }
            Err(error) => Err(error),
        }
        .map_err(|error| SecretError::Keychain(error.code()))
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        match self.keychain.find_generic_password(&self.service, account) {
            Ok((_, item)) => {
                // SAFETY: item comes from the explicitly scoped keychain and is retained.
                match unsafe { SecKeychainItemDelete(item.as_concrete_TypeRef()) } {
                    0 | ITEM_NOT_FOUND => Ok(()),
                    status => Err(SecretError::Keychain(status)),
                }
            }
            Err(error) if error.code() == ITEM_NOT_FOUND => Ok(()),
            Err(error) => Err(SecretError::Keychain(error.code())),
        }
    }
}

use super::Helper;
use evernet_matrix_core::secrets::{LinuxSecretServiceStore, SecretError, SecretStore};
use std::{
    collections::HashMap,
    process::Command,
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
};
use zbus::{
    blocking::connection::Builder,
    zvariant::{OwnedObjectPath, OwnedValue},
};
use zeroize::Zeroizing;

const COLLECTION: &str = "/org/freedesktop/secrets/collection/login";
const ITEM: &str = "/org/freedesktop/secrets/collection/login/i1";
const SESSION: &str = "/org/freedesktop/secrets/session/s1";

fn path(value: &str) -> OwnedObjectPath {
    value.try_into().unwrap()
}

struct Service;

#[zbus::interface(name = "org.freedesktop.Secret.Service")]
impl Service {
    fn read_alias(&self, alias: &str) -> OwnedObjectPath {
        assert_eq!(alias, "default");
        path(COLLECTION)
    }

    fn open_session(&self, algorithm: &str, input: OwnedValue) -> (OwnedValue, OwnedObjectPath) {
        assert_eq!(algorithm, "plain");
        assert_eq!(<&str>::try_from(&input).unwrap(), "");
        (input, path(SESSION))
    }
}

type Attributes = HashMap<String, String>;
type Secret = (OwnedObjectPath, Vec<u8>, Vec<u8>, String);
type Entry = Arc<Mutex<Option<(Attributes, Zeroizing<Vec<u8>>)>>>;
struct Collection {
    locked: Arc<AtomicBool>,
    entry: Entry,
}

#[zbus::interface(name = "org.freedesktop.Secret.Collection")]
impl Collection {
    #[zbus(property)]
    fn locked(&self) -> bool {
        self.locked.load(Ordering::SeqCst)
    }

    fn search_items(&self, attributes: Attributes) -> Vec<OwnedObjectPath> {
        assert!(!self.locked());
        match &*self.entry.lock().unwrap() {
            Some((saved, _)) if *saved == attributes => vec![path(ITEM)],
            _ => vec![],
        }
    }

    fn create_item(
        &self,
        mut properties: HashMap<String, OwnedValue>,
        secret: Secret,
        replace: bool,
    ) -> (OwnedObjectPath, OwnedObjectPath) {
        assert!(replace && !self.locked());
        assert_eq!(secret.0.as_str(), SESSION);
        assert!(secret.1.is_empty());
        assert_eq!(secret.3, "application/octet-stream");
        let attributes = properties
            .remove("org.freedesktop.Secret.Item.Attributes")
            .unwrap();
        *self.entry.lock().unwrap() =
            Some((attributes.try_into().unwrap(), Zeroizing::new(secret.2)));
        (path(ITEM), path("/"))
    }
}

struct Item(Entry);

#[zbus::interface(name = "org.freedesktop.Secret.Item")]
impl Item {
    fn get_secret(&self, session: OwnedObjectPath) -> (Secret,) {
        assert_eq!(session.as_str(), SESSION);
        let entry = self.0.lock().unwrap();
        ((
            session,
            vec![],
            entry.as_ref().unwrap().1.to_vec(),
            "application/octet-stream".into(),
        ),)
    }

    fn delete(&self) -> OwnedObjectPath {
        self.0.lock().unwrap().take();
        path("/")
    }
}

#[test]
fn secret_service_bus() {
    if std::env::var_os("EVERNET_INSIDE_TEST_BUS").is_none() {
        let output = Command::new("dbus-run-session")
            .arg("--")
            .arg(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "secret_service::secret_service_bus",
                "--nocapture",
            ])
            .env("EVERNET_INSIDE_TEST_BUS", "1")
            .env("XDG_DATA_DIRS", "/nonexistent/evernet-test")
            .output()
            .unwrap();
        if !output.status.success() {
            panic!(
                "expected dbus-run-session to succeed, got {}\nstdout:\n| {}\nstderr:\n| {}",
                output.status,
                String::from_utf8_lossy(&output.stdout).replace('\n', "\n| "),
                String::from_utf8_lossy(&output.stderr).replace('\n', "\n| "),
            );
        }
        return;
    }

    let mut absent = Helper::start();
    assert_eq!(
        absent.rpc("system.capabilities", 1)["result"]["secretStore"],
        "unsupported"
    );
    assert_eq!(
        absent.rpc("auth.restore_session", 2)["error"]["code"],
        -32011
    );
    drop(absent);

    let locked = Arc::new(AtomicBool::new(true));
    let entry = Entry::default();
    let _daemon = Builder::session()
        .unwrap()
        .serve_at("/org/freedesktop/secrets", Service)
        .unwrap()
        .serve_at(
            COLLECTION,
            Collection {
                locked: locked.clone(),
                entry: entry.clone(),
            },
        )
        .unwrap()
        .serve_at(ITEM, Item(entry))
        .unwrap()
        .name("org.freedesktop.secrets")
        .unwrap()
        .build()
        .unwrap();

    let mut helper = Helper::start();
    assert_eq!(
        helper.rpc("system.capabilities", 1)["result"]["secretStore"],
        "linux-secret-service"
    );
    let restore = helper.rpc("auth.restore_session", 2);
    assert_eq!(restore["error"]["code"], -32022);
    assert_eq!(restore["error"]["message"], "KEYRING_LOCKED");
    locked.store(false, Ordering::SeqCst);
    assert_eq!(
        helper.rpc("auth.restore_session", 3).get("result"),
        Some(&serde_json::Value::Null)
    );

    let account = "profile:alice:matrix-session";
    let value = Zeroizing::new(vec![0, 255, 9, 0]);
    {
        let store = LinuxSecretServiceStore::from_env().unwrap();
        store.set_secret(account, &Zeroizing::new(vec![1])).unwrap();
        store.set_secret(account, &value).unwrap();
        assert!(
            store
                .get_secret("profile:bob:matrix-session")
                .unwrap()
                .is_none()
        );
        assert!(store.get_secret(account).unwrap().unwrap() == value);
    }
    drop(helper);
    let mut restarted = Helper::start();
    // A binary key in the session slot must be reported as corrupt, not absent.
    assert_eq!(
        restarted.rpc("auth.restore_session", 1)["error"]["code"],
        -32003
    );
    let store = LinuxSecretServiceStore::from_env().unwrap();
    locked.store(true, Ordering::SeqCst);
    assert!(matches!(
        store.get_secret(account),
        Err(SecretError::KeyringLocked)
    ));
    assert!(matches!(
        store.set_secret(account, &Zeroizing::new(vec![2])),
        Err(SecretError::KeyringLocked)
    ));
    assert!(matches!(
        store.delete_secret(account),
        Err(SecretError::KeyringLocked)
    ));
    locked.store(false, Ordering::SeqCst);
    assert!(store.get_secret(account).unwrap().unwrap() == value);
    store.delete_secret(account).unwrap();
    store.delete_secret(account).unwrap();
    assert!(store.get_secret(account).unwrap().is_none());
    assert_eq!(
        restarted.rpc("auth.restore_session", 2).get("result"),
        Some(&serde_json::Value::Null)
    );
}

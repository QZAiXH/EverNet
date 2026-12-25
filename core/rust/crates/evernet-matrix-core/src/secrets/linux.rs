use std::{collections::HashMap, time::Duration};

use zbus::{
    Address,
    address::Transport,
    blocking::{Proxy, connection::Builder},
    zvariant::{OwnedObjectPath, OwnedValue, Value},
};
use zeroize::Zeroizing;

use super::{SecretError, SecretStore};

const SERVICE: &str = "org.freedesktop.secrets";
const ROOT: &str = "/org/freedesktop/secrets";

pub struct LinuxSecretServiceStore {
    address: Address,
}

impl LinuxSecretServiceStore {
    pub fn from_env() -> Result<Self, SecretError> {
        let address = Address::session().map_err(bus_error)?;
        // The Secret Service plain session is local to the user's Unix bus.
        if !matches!(address.transport(), Transport::Unix(_)) {
            return Err(SecretError::UnsupportedPlatform);
        }
        let store = Self { address };
        match store.collection() {
            Ok(_) | Err(SecretError::KeyringLocked) => Ok(store),
            Err(error) => Err(error),
        }
    }

    // Scope each session to one connection. Re-resolve the default collection
    // after unlock or daemon restart and never ask the daemon to show a prompt.
    fn collection(&self) -> Result<Proxy<'static>, SecretError> {
        let connection = Builder::address(self.address.clone())
            .map_err(bus_error)?
            .method_timeout(Duration::from_secs(3))
            .build()
            .map_err(bus_error)?;
        let service = Proxy::new(&connection, SERVICE, ROOT, "org.freedesktop.Secret.Service")
            .map_err(bus_error)?;
        let path: OwnedObjectPath = service
            .call("ReadAlias", &("default",))
            .map_err(bus_error)?;
        if path.as_str() == "/" {
            return Err(SecretError::UnsupportedPlatform);
        }
        let collection = Proxy::new(
            &connection,
            SERVICE,
            path,
            "org.freedesktop.Secret.Collection",
        )
        .map_err(bus_error)?;
        if collection
            .get_property::<bool>("Locked")
            .map_err(bus_error)?
        {
            return Err(SecretError::KeyringLocked);
        }
        Ok(collection)
    }
}

fn bus_error(error: zbus::Error) -> SecretError {
    match error {
        zbus::Error::MethodError(name, _, _)
            if name.as_str() == "org.freedesktop.Secret.Error.IsLocked" =>
        {
            SecretError::KeyringLocked
        }
        _ => SecretError::UnsupportedPlatform,
    }
}

fn attributes(account: &str) -> HashMap<&str, &str> {
    HashMap::from([("service", "com.evernet.desktop"), ("account", account)])
}

fn item(collection: &Proxy<'_>, account: &str) -> Result<Option<Proxy<'static>>, SecretError> {
    let mut matches: Vec<OwnedObjectPath> = collection
        .call("SearchItems", &(attributes(account),))
        .map_err(bus_error)?;
    if matches.len() > 1 {
        return Err(SecretError::InvalidSession);
    }
    matches
        .pop()
        .map(|path| {
            Proxy::new(
                collection.connection(),
                SERVICE,
                path,
                "org.freedesktop.Secret.Item",
            )
            .map_err(bus_error)
        })
        .transpose()
}

fn session(collection: &Proxy<'_>) -> Result<OwnedObjectPath, SecretError> {
    let service = Proxy::new(
        collection.connection(),
        SERVICE,
        ROOT,
        "org.freedesktop.Secret.Service",
    )
    .map_err(bus_error)?;
    let (output, path): (OwnedValue, OwnedObjectPath) = service
        .call("OpenSession", &("plain", Value::from("")))
        .map_err(bus_error)?;
    if path.as_str() == "/" || <&str>::try_from(&output).ok() != Some("") {
        return Err(SecretError::UnsupportedPlatform);
    }
    Ok(path)
}

impl SecretStore for LinuxSecretServiceStore {
    fn capability_name(&self) -> &'static str {
        "linux-secret-service"
    }

    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        let collection = self.collection()?;
        let Some(item) = item(&collection, account)? else {
            return Ok(None);
        };
        let path = session(&collection)?;
        type Secret = (OwnedObjectPath, Vec<u8>, Vec<u8>, String);
        let ((returned, parameters, bytes, _),): (Secret,) =
            item.call("GetSecret", &(&path,)).map_err(bus_error)?;
        let value = Zeroizing::new(bytes);
        if returned != path || !parameters.is_empty() {
            return Err(SecretError::InvalidSession);
        }
        Ok(Some(value))
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        let collection = self.collection()?;
        let properties = HashMap::from([
            ("org.freedesktop.Secret.Item.Label", Value::from("EverNet")),
            (
                "org.freedesktop.Secret.Item.Attributes",
                Value::from(attributes(account)),
            ),
        ]);
        let secret = (
            session(&collection)?,
            &[] as &[u8],
            value.as_slice(),
            "application/octet-stream",
        );
        let (created, prompt): (OwnedObjectPath, OwnedObjectPath) = collection
            .call("CreateItem", &(properties, secret, true))
            .map_err(bus_error)?;
        if prompt.as_str() != "/" {
            return Err(SecretError::KeyringLocked);
        }
        if created.as_str() == "/" {
            return Err(SecretError::UnsupportedPlatform);
        }
        Ok(())
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        let collection = self.collection()?;
        if let Some(item) = item(&collection, account)? {
            let prompt: OwnedObjectPath = item.call("Delete", &()).map_err(bus_error)?;
            if prompt.as_str() != "/" {
                return Err(SecretError::KeyringLocked);
            }
        }
        Ok(())
    }
}

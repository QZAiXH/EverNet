use std::{collections::BTreeMap, iter};

use matrix_sdk::{
    encryption::identities::UserIdentity,
    ruma::{
        OwnedDeviceId, OwnedUserId, TransactionId, UserId,
        api::client::keys::get_keys,
        canonical_json::to_canonical_value,
        encryption::KeyUsage,
        serde::{Base64, base64::UrlSafe},
    },
};
use matrix_sdk_crypto::types::{CrossSigningKey, SelfSigningPubkey};
use percent_encoding::{NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use serde::{Deserialize, Serialize};
use serde_json::json;

use super::{CRYPTO_ERROR, INVALID_PARAMS, Messaging, RpcError, RpcResult, TRUST_REQUIRED, local};
use crate::{network::parse_homeserver_url, storage::sha256};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct VerifyContact {
    contact: Contact,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Contact {
    mxid: OwnedUserId,
    master_key_fingerprint: String,
    homeserver: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct InspectContact {
    uri: String,
}

#[derive(PartialEq, Eq, Serialize)]
pub(super) struct Peer {
    pub fingerprint: String,
    pub devices: BTreeMap<OwnedDeviceId, DeviceKeys>,
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
pub(super) enum PendingReason {
    Unverified,
    KeyChanged,
    NoTrustedDevice,
}

#[derive(PartialEq, Eq, Serialize)]
pub(super) struct DeviceKeys {
    pub curve: String,
    pub ed: String,
}

struct LiveIdentity {
    identity: UserIdentity,
    fingerprint: String,
    listed_devices: BTreeMap<OwnedDeviceId, DeviceKeys>,
    signature_confirmed: bool,
}

pub(super) fn signed_by(signer: &CrossSigningKey, signed: &CrossSigningKey) -> bool {
    let Some((id, key)) = signer.get_first_key_and_id() else {
        return false;
    };
    let Some(signature) = signed.signatures.get_signature(&signer.user_id, id) else {
        return false;
    };
    let Ok(mut value) = to_canonical_value(signed) else {
        return false;
    };
    let Some(object) = value.as_object_mut() else {
        return false;
    };
    object.remove("signatures");
    object.remove("unsigned");
    key.verify(value.to_string().as_bytes(), &signature).is_ok()
}

impl Messaging {
    pub(super) async fn contact_card(&self) -> RpcResult {
        self.server_capabilities().await?;
        let mxid = self.olm.user_id();
        let current = self.live_identity(mxid).await?;
        let encoded = utf8_percent_encode(mxid.as_str(), NON_ALPHANUMERIC);
        Ok(json!({
            "mxid": mxid,
            "fingerprint": current.fingerprint,
            "card": format!("evernet://contact?v=1&mxid={encoded}&mk={}", current.fingerprint),
        }))
    }

    pub(super) async fn contact_verify(&self, request: VerifyContact) -> RpcResult {
        let Contact {
            mxid: user,
            master_key_fingerprint: expected,
            homeserver,
        } = request.contact;
        if !valid_fingerprint(&expected)
            || homeserver.is_some_and(|hint| {
                parse_homeserver_url(&hint).ok()
                    != parse_homeserver_url(&self.account.homeserver_url).ok()
            })
        {
            return Err(INVALID_PARAMS);
        }
        if user == self.olm.user_id() {
            return Err(INVALID_PARAMS);
        }
        self.server_capabilities().await?;
        let before = self.live_identity(&user).await?;
        if before.fingerprint != expected {
            return Err(TRUST_REQUIRED);
        }
        before.identity.verify().await.map_err(|_| TRUST_REQUIRED)?;
        self.confirm_contact_signature(&user, &expected).await
    }

    pub(super) async fn confirm_contact_signature(
        &self,
        user: &UserId,
        expected: &str,
    ) -> RpcResult {
        let after = self.live_identity(user).await?;
        if after.fingerprint != expected
            || !after.identity.is_verified()
            || !after.signature_confirmed
        {
            return Err(TRUST_REQUIRED);
        }
        self.local
            .set_contact(&self.scope(), user.as_str(), expected)
            .map_err(local)?;
        self.wake.notify_one();
        Ok(json!({"mxid": user, "master_key_fingerprint": expected, "verified": true}))
    }

    pub(super) async fn contact_inspect(&self, request: InspectContact) -> RpcResult {
        let homeserver =
            parse_homeserver_url(&self.account.homeserver_url).map_err(|_| INVALID_PARAMS)?;
        let (mxid, master_key_fingerprint) = parse_card(&request.uri, &homeserver)?;
        Ok(json!(Contact {
            mxid,
            master_key_fingerprint,
            homeserver: None
        }))
    }

    pub(super) async fn own_peer(&self) -> Result<Peer, RpcError> {
        let own = self.olm.user_id();
        let identity = self.live_identity(own).await?;
        self.check_own_identity(identity).await
    }

    async fn check_own_identity(&self, identity: LiveIdentity) -> Result<Peer, RpcError> {
        if !identity.identity.is_verified() {
            return Err(TRUST_REQUIRED);
        }
        let peer = self.trusted_devices(self.olm.user_id(), identity).await?;
        if !peer.devices.contains_key(self.olm.device_id()) {
            return Err(TRUST_REQUIRED);
        }
        Ok(peer)
    }

    pub(super) async fn trusted_peer(&self, user: &UserId) -> Result<Peer, RpcError> {
        let expected = self
            .local
            .contact(&self.scope(), user.as_str())
            .map_err(local)?;
        if expected.is_none() {
            self.own_peer().await?;
        }
        let identity = self.live_identity(user).await?;
        let peer = self
            .check_peer_identity(user, expected.as_deref(), identity)
            .await
            .map_err(|_| TRUST_REQUIRED)?;
        if expected.is_none() {
            self.local
                .restore_contact(&self.scope(), user.as_str(), &peer.fingerprint)
                .map_err(|_| TRUST_REQUIRED)?;
        }
        Ok(peer)
    }

    async fn check_peer_identity(
        &self,
        user: &UserId,
        expected: Option<&str>,
        identity: LiveIdentity,
    ) -> Result<Peer, PendingReason> {
        if expected.is_some_and(|root| root != identity.fingerprint) {
            return Err(PendingReason::KeyChanged);
        }
        if !identity.identity.is_verified() || !identity.signature_confirmed {
            return Err(PendingReason::Unverified);
        }
        self.trusted_devices(user, identity)
            .await
            .map_err(|_| PendingReason::NoTrustedDevice)
    }

    pub(super) async fn joined_peers(
        &self,
        state: &super::Admission,
    ) -> Result<BTreeMap<OwnedUserId, Result<Peer, PendingReason>>, RpcError> {
        let own = self.olm.user_id();
        let (request_id, query) = self
            .olm
            .query_keys_for_users(state.joined.keys().map(AsRef::as_ref));
        let mut request = get_keys::v3::Request::new();
        request.device_keys = query.device_keys;
        let response = crate::matrix_transport::send_sdk(&self.client, request)
            .await
            .map_err(|_| TRUST_REQUIRED)?;
        let identity = self
            .apply_key_query(own, Some(&request_id), &response)
            .await?;
        let mut peers =
            BTreeMap::from([(own.to_owned(), Ok(self.check_own_identity(identity).await?))]);
        for user in state.joined.keys().filter(|user| *user != own) {
            let expected = self
                .local
                .contact(&self.scope(), user.as_str())
                .map_err(local)?;
            let result = match self.apply_key_query(user, None, &response).await {
                Ok(identity) => {
                    self.check_peer_identity(user, expected.as_deref(), identity)
                        .await
                }
                Err(_) => Err(PendingReason::Unverified),
            };
            peers.insert(user.clone(), result);
        }
        Ok(peers)
    }

    async fn trusted_devices(&self, user: &UserId, live: LiveIdentity) -> Result<Peer, RpcError> {
        let devices = self
            .olm
            .get_user_devices(user, None)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .devices()
            .filter(|device| device.is_cross_signing_trusted() && !device.is_dehydrated())
            .filter_map(|device| {
                let keys = DeviceKeys {
                    curve: device.curve25519_key()?.to_base64(),
                    ed: device.ed25519_key()?.to_base64(),
                };
                (live.listed_devices.get(device.device_id()) == Some(&keys))
                    .then(|| (device.device_id().to_owned(), keys))
            })
            .collect::<BTreeMap<_, _>>();
        if devices.is_empty() {
            return Err(TRUST_REQUIRED);
        }
        Ok(Peer {
            fingerprint: live.fingerprint,
            devices,
        })
    }

    async fn live_identity(&self, user: &UserId) -> Result<LiveIdentity, RpcError> {
        self.validate_session().await?;
        let (request_id, query) = self.olm.query_keys_for_users(iter::once(user));
        let mut request = get_keys::v3::Request::new();
        request.device_keys = query.device_keys;
        let response = crate::matrix_transport::send_sdk(&self.client, request)
            .await
            .map_err(|_| TRUST_REQUIRED)?;
        self.apply_key_query(user, Some(&request_id), &response)
            .await
    }

    async fn apply_key_query(
        &self,
        user: &UserId,
        request_id: Option<&TransactionId>,
        response: &get_keys::v3::Response,
    ) -> Result<LiveIdentity, RpcError> {
        let master = response
            .master_keys
            .get(user)
            .ok_or(TRUST_REQUIRED)?
            .deserialize_as::<CrossSigningKey>()
            .map_err(|_| TRUST_REQUIRED)?;
        let self_signing = response
            .self_signing_keys
            .get(user)
            .ok_or(TRUST_REQUIRED)?
            .deserialize_as::<CrossSigningKey>()
            .map_err(|_| TRUST_REQUIRED)?;
        if !response.failures.is_empty()
            || master.user_id != user
            || self_signing.user_id != user
            || master.usage != [KeyUsage::Master]
            || self_signing.usage != [KeyUsage::SelfSigning]
            || master.keys.iter().count() != 1
            || self_signing.keys.iter().count() != 1
            || !signed_by(&master, &self_signing)
        {
            return Err(TRUST_REQUIRED);
        }
        let (_, live_key) = master.get_first_key_and_id().ok_or(TRUST_REQUIRED)?;
        let self_signing = SelfSigningPubkey::try_from(self_signing).map_err(|_| TRUST_REQUIRED)?;
        let signing_key = self_signing.get_first_key().ok_or(TRUST_REQUIRED)?;
        let listed_devices = response
            .device_keys
            .get(user)
            .into_iter()
            .flatten()
            .filter_map(|(device, raw)| {
                let raw = raw
                    .deserialize_as::<matrix_sdk_crypto::types::DeviceKeys>()
                    .ok()?;
                if raw.user_id != user
                    || raw.device_id != *device
                    || raw.check_self_signature().is_err()
                    || self_signing.verify_device_keys(&raw).is_err()
                {
                    return None;
                }
                let curve = raw.curve25519_key()?.to_base64();
                let ed = raw.ed25519_key()?.to_base64();
                Some((device.clone(), DeviceKeys { curve, ed }))
            })
            .collect();
        if let Some(request_id) = request_id {
            self.olm
                .mark_request_as_sent(request_id, response)
                .await
                .map_err(|_| TRUST_REQUIRED)?;
        }
        let identity = self
            .client
            .encryption()
            .get_user_identity(user)
            .await
            .map_err(|_| TRUST_REQUIRED)?
            .ok_or(TRUST_REQUIRED)?;
        let master_key = identity
            .master_key()
            .get_first_key()
            .ok_or(TRUST_REQUIRED)?;
        let sdk_signing_key = self
            .olm
            .get_identity(user, None)
            .await
            .map_err(|_| TRUST_REQUIRED)?
            .ok_or(TRUST_REQUIRED)?;
        let sdk_signing_key = match sdk_signing_key {
            matrix_sdk_crypto::UserIdentity::Own(identity) => {
                identity.self_signing_key().get_first_key()
            }
            matrix_sdk_crypto::UserIdentity::Other(identity) => {
                identity.self_signing_key().get_first_key()
            }
        };
        if master_key.as_bytes() != live_key.as_bytes()
            || sdk_signing_key.is_none_or(|key| key.as_bytes() != signing_key.as_bytes())
        {
            return Err(TRUST_REQUIRED);
        }
        let fingerprint =
            Base64::<UrlSafe>::new(sha256(master_key.as_bytes()).ok_or(CRYPTO_ERROR)?.to_vec())
                .encode();
        let signature_confirmed = if user == self.olm.user_id() {
            false
        } else {
            match self
                .olm
                .get_identity(self.olm.user_id(), None)
                .await
                .map_err(|_| TRUST_REQUIRED)?
            {
                Some(matrix_sdk_crypto::UserIdentity::Own(own)) => {
                    signed_by(own.user_signing_key().as_ref(), &master)
                }
                _ => false,
            }
        };
        Ok(LiveIdentity {
            identity,
            fingerprint,
            listed_devices,
            signature_confirmed,
        })
    }
}

fn parse_card(card: &str, homeserver: &reqwest::Url) -> Result<(OwnedUserId, String), RpcError> {
    if card.len() > 8192 {
        return Err(INVALID_PARAMS);
    }
    let query = card
        .strip_prefix("evernet://contact?")
        .ok_or(INVALID_PARAMS)?;
    let mut fields = std::collections::BTreeMap::new();
    for pair in query.split('&') {
        let (name, value) = pair.split_once('=').ok_or(INVALID_PARAMS)?;
        if !matches!(name, "v" | "mxid" | "mk" | "hs")
            || !value.is_ascii()
            || value.contains(['+', '#', '?'])
            || value.match_indices('%').any(|(index, _)| {
                !value
                    .as_bytes()
                    .get(index + 1..index + 3)
                    .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
            })
        {
            return Err(INVALID_PARAMS);
        }
        let decoded = percent_decode_str(value)
            .decode_utf8()
            .map_err(|_| INVALID_PARAMS)?;
        if decoded
            .chars()
            .any(|character| character.is_control() || character.is_whitespace())
            || fields.insert(name, decoded).is_some()
        {
            return Err(INVALID_PARAMS);
        }
    }
    if fields.get("v").is_none_or(|version| version != "1")
        || fields
            .get("hs")
            .is_some_and(|hint| parse_homeserver_url(hint).as_ref().ok() != Some(homeserver))
    {
        return Err(INVALID_PARAMS);
    }
    let user = UserId::parse(fields.get("mxid").ok_or(INVALID_PARAMS)?.as_ref())
        .map_err(|_| INVALID_PARAMS)?;
    let key = fields.get("mk").ok_or(INVALID_PARAMS)?;
    if !valid_fingerprint(key) {
        return Err(INVALID_PARAMS);
    }
    Ok((user, key.to_string()))
}

pub(super) fn valid_fingerprint(value: &str) -> bool {
    Base64::<UrlSafe>::parse(value)
        .is_ok_and(|bytes| bytes.as_bytes().len() == 32 && bytes.encode() == value)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[tokio::test]
    async fn fresh_sdk_readback_rejects_missing_signatures_tampered_devices_and_new_roots() {
        use crate::identity::tests::add_contact_keys;
        use matrix_sdk::ruma::{api::IncomingResponseExt, device_id, exports::http, user_id};
        use matrix_sdk_crypto::OlmMachine;
        use serde_json::Value;

        async fn readback(
            account: &Messaging,
            user: &UserId,
            keys: &Value,
        ) -> Result<LiveIdentity, RpcError> {
            let (request_id, _) = account.olm.query_keys_for_users(iter::once(user));
            let response = get_keys::v3::Response::try_from_http_response(http::Response::new(
                serde_json::to_vec(keys).unwrap().as_slice(),
            ))
            .unwrap();
            account
                .apply_key_query(user, Some(&request_id), &response)
                .await
        }

        let alice = super::super::tests::offline_messaging("@alice:example.test", "ALICE").await;
        let user = user_id!("@bob:example.test");
        let bob = OlmMachine::new(user, device_id!("BOB")).await;
        let mut keys = json!({"failures":{}});
        add_contact_keys(&alice.olm, &mut keys).await;
        add_contact_keys(&bob, &mut keys).await;
        let own = readback(&alice, alice.olm.user_id(), &keys).await.unwrap();
        assert!(own.identity.is_verified());
        assert!(own.listed_devices.contains_key(alice.olm.device_id()));
        let initial = readback(&alice, user, &keys).await.unwrap();
        assert!(!initial.identity.is_verified());
        assert!(!initial.signature_confirmed);
        let matrix_sdk_crypto::UserIdentity::Other(identity) =
            alice.olm.get_identity(user, None).await.unwrap().unwrap()
        else {
            panic!("missing peer identity");
        };
        let signed = json!(identity.verify().await.unwrap().signed_keys);
        let missing = readback(&alice, user, &keys).await.unwrap();
        assert!(!missing.identity.is_verified());
        assert!(!missing.signature_confirmed);
        keys["master_keys"][user.as_str()] = signed[user.as_str()]
            .as_object()
            .unwrap()
            .values()
            .next()
            .unwrap()
            .clone();
        let verified = readback(&alice, user, &keys).await.unwrap();
        assert_eq!(verified.fingerprint, initial.fingerprint);
        assert!(verified.identity.is_verified());
        assert!(verified.signature_confirmed);
        let trusted = alice.trusted_devices(user, verified).await.unwrap();
        assert!(trusted.devices.contains_key(bob.device_id()));
        let mut broken = keys.clone();
        broken["self_signing_keys"][user.as_str()]["signatures"] = json!({});
        assert!(readback(&alice, user, &broken).await.is_err());
        broken = keys.clone();
        broken["device_keys"][user.as_str()]["BOB"]["signatures"] = json!({});
        let tampered = readback(&alice, user, &broken).await.unwrap();
        assert!(alice.trusted_devices(user, tampered).await.is_err());
        let replacement = OlmMachine::new(user, device_id!("NEW")).await;
        add_contact_keys(&replacement, &mut keys).await;
        let replaced = readback(&alice, user, &keys).await.unwrap();
        assert_ne!(replaced.fingerprint, initial.fingerprint);
        assert!(!replaced.signature_confirmed);
        assert!(!replaced.identity.is_verified());
    }

    #[test]
    fn contact_card_is_bound_to_the_configured_homeserver_and_exact_fields() {
        let endpoint = reqwest::Url::parse("https://matrix.example.test").unwrap();
        let valid = "evernet://contact?v=1&mxid=%40alice%3Aexample.test&mk=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
        assert_eq!(
            parse_card(valid, &endpoint).unwrap().0,
            "@alice:example.test"
        );
        for suffix in [
            "&v=1",
            "&mxid=%40bob%3Aexample.test",
            "&hs=https%3A%2F%2Fother.test",
            "#extra",
            "&key=x",
        ] {
            assert!(parse_card(&format!("{valid}{suffix}"), &endpoint).is_err());
        }
        assert!(parse_card(&valid.replace("%40", "%4x"), &endpoint).is_err());
        assert!(parse_card(&valid.replace("mk=A", "mk=+"), &endpoint).is_err());
    }
}

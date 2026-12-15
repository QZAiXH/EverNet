use std::time::{SystemTime, UNIX_EPOCH};

use matrix_sdk::ruma::serde::{Base64, base64::UrlSafe};
use matrix_sdk_crypto::{
    olm::Account,
    vodozemac::{Ed25519SecretKey, Ed25519Signature},
};
use serde::Deserialize;

use super::files::{file_resource, hex_digest, text_field, token};
use super::*;
use crate::{network::parse_homeserver_url, storage::sha256};

#[cfg(test)]
mod tests;

const BUSINESS_KEY: &[u8] = b"evernet.business-key.v1";
const SEED_LEN: usize = Ed25519SecretKey::LENGTH;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RegistrationChallenge<'a> {
    aud: &'a str,
    challenge_id: &'a str,
    nonce: &'a str,
    expires_at: u64,
    operation_digest: &'a str,
    mxid: &'a str,
    device_id: &'a str,
    device_pub: &'a str,
}

#[derive(Deserialize)]
#[serde(tag = "purpose", rename_all = "snake_case", deny_unknown_fields)]
enum SigningRequest<'a> {
    ControlRequest {
        aud: &'a str,
        mxid: &'a str,
        device_id: &'a str,
        method: &'a str,
        path_and_query: &'a str,
        body_sha256: &'a str,
        timestamp: u64,
        nonce: &'a str,
    },
    TcpPop {
        aud: &'a str,
        resource_ref: &'a str,
        challenge_nonce: &'a str,
        permit_sha256: &'a str,
    },
    FileManifest {
        resource_ref: &'a str,
        content_id: &'a str,
        plaintext_sha256: &'a str,
        plaintext_size: u64,
        ciphertext_size: u64,
        filename: &'a str,
        mime_type: &'a str,
        origin_mxid: &'a str,
        origin_device_ref: &'a str,
        origin_master_key_fingerprint: &'a str,
        published_at: u64,
    },
    FilePop {
        seeder_device_ref: &'a str,
        content_id: &'a str,
        resource_ref: &'a str,
        challenge_nonce: &'a str,
        permit_sha256: &'a str,
    },
}

impl MatrixService {
    pub(super) async fn business_key(
        &self,
    ) -> Result<(&AccountIdentity, Ed25519SecretKey), RpcError> {
        let account = self.account.as_deref().ok_or(NO_SESSION)?;
        let store = self.client()?.state_store();
        let binding = format!("{}\n{}\n", b64(&account.mxid), b64(&account.device_id));
        let stored = store
            .get_custom_value(BUSINESS_KEY)
            .await
            .map_err(|_| STORAGE_ERROR)?;
        let key = if let Some(stored) = stored {
            let stored = Zeroizing::new(stored);
            Ed25519SecretKey::from_slice(bound_seed(&stored, &binding)?)
        } else {
            let mut seed = Zeroizing::new([0; SEED_LEN]);
            getrandom::fill(seed.as_mut()).map_err(|_| CRYPTO_ERROR)?;
            let mut record = Vec::with_capacity(SEED_LEN + binding.len());
            record.extend_from_slice(seed.as_ref());
            record.extend_from_slice(binding.as_bytes());
            store
                .set_custom_value_no_read(BUSINESS_KEY, record)
                .await
                .map_err(|_| STORAGE_ERROR)?;
            Ed25519SecretKey::from_slice(&seed)
        };
        Ok((account, key))
    }

    pub(super) async fn business_public_key(&self) -> RpcResult {
        let (account, key) = self.business_key().await?;
        Ok(json!({
            "mxid": account.mxid,
            "device_id": account.device_id,
            "device_pub": b64(key.public_key().as_bytes()),
        }))
    }

    pub(super) async fn sign_registration_challenge(&self, params: &Value) -> RpcResult {
        let challenge = RegistrationChallenge::deserialize(params).map_err(|_| INVALID_PARAMS)?;
        let identity = self.account.as_deref().ok_or(NO_SESSION)?;
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_err(|_| CRYPTO_ERROR)?
            .as_secs();
        let message = challenge.signing_message(&identity.mxid, &identity.device_id, now)?;
        let (_, key) = self.business_key().await?;
        if challenge.device_pub != b64(key.public_key().as_bytes()) {
            return Err(INVALID_PARAMS);
        }
        let olm = self.storage()?.olm_machine().await.ok_or(CRYPTO_ERROR)?;
        let device = olm
            .store()
            .load_account()
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .ok_or(CRYPTO_ERROR)?;
        if device.identity_keys().ed25519 != olm.identity_keys().ed25519 {
            return Err(CRYPTO_ERROR);
        }
        let matrix_signature = sign_matrix_device(&device, &challenge, &message)?;
        Ok(json!({
            "matrix_signature": b64(matrix_signature.to_bytes()),
            "business_signature": b64(key.sign(message.as_bytes()).to_bytes()),
        }))
    }

    pub(super) async fn sign_business_request(&self, params: &Value) -> RpcResult {
        let request = SigningRequest::deserialize(params).map_err(|_| INVALID_PARAMS)?;
        let identity = self.account.as_deref().ok_or(NO_SESSION)?;
        let message = request.signing_message(&identity.mxid, &identity.device_id)?;
        let (_, key) = self.business_key().await?;
        Ok(json!({"business_signature": b64(key.sign(message.as_bytes()).to_bytes())}))
    }
}

fn bound_seed<'a>(record: &'a [u8], binding: &str) -> Result<&'a [u8; SEED_LEN], RpcError> {
    let (seed, stored_binding) = record.split_first_chunk().ok_or(STORAGE_ERROR)?;
    if stored_binding != binding.as_bytes() {
        return Err(STORAGE_ERROR);
    }
    Ok(seed)
}

fn sign_matrix_device(
    account: &Account,
    challenge: &RegistrationChallenge<'_>,
    message: &str,
) -> Result<Ed25519Signature, RpcError> {
    if account.user_id().as_str() != challenge.mxid
        || account.device_id().as_str() != challenge.device_id
    {
        return Err(CRYPTO_ERROR);
    }
    Ok(account.sign(message))
}

impl RegistrationChallenge<'_> {
    fn signing_message(&self, mxid: &str, device_id: &str, now: u64) -> Result<String, RpcError> {
        if self.mxid != mxid
            || self.device_id != device_id
            || self.expires_at <= now
            || !control_origin(self.aud)
            || self.challenge_id.is_empty()
            || !canonical_b64_32(self.nonce)
            || !canonical_b64_32(self.device_pub)
        {
            return Err(INVALID_PARAMS);
        }
        let mxid = b64(mxid);
        let device_id = b64(device_id);
        let device_pub = self.device_pub;
        let operation =
            format!("evernet.s2.register-device.v1\n{mxid}\n{device_id}\n{device_pub}\n");
        if self.operation_digest != sha256_b64(operation.as_bytes())? {
            return Err(INVALID_PARAMS);
        }
        Ok(format!(
            "evernet.s2.registration.v1\n{}\n{}\n{}\n{}\n{}\n{mxid}\n{device_id}\n{device_pub}\n",
            b64(self.aud),
            b64(self.challenge_id),
            self.nonce,
            self.expires_at,
            self.operation_digest,
        ))
    }
}

impl SigningRequest<'_> {
    fn signing_message(
        &self,
        session_mxid: &str,
        session_device_id: &str,
    ) -> Result<String, RpcError> {
        match self {
            Self::ControlRequest {
                aud,
                mxid,
                device_id,
                method,
                path_and_query,
                body_sha256,
                timestamp,
                nonce,
            } => {
                if *mxid != session_mxid
                    || *device_id != session_device_id
                    || !control_origin(aud)
                    || !http_method(method)
                    || !path_and_query.starts_with('/')
                    || path_and_query.contains('#')
                    || path_and_query
                        .bytes()
                        .any(|byte| byte.is_ascii_control() || byte == b' ')
                    || !canonical_b64_32(body_sha256)
                    || !canonical_b64_32(nonce)
                    || *timestamp == 0
                {
                    return Err(INVALID_PARAMS);
                }
                Ok(format!(
                    "evernet.s2.control-request.v1\n{}\n{}\n{}\n{method}\n{}\n{body_sha256}\n{timestamp}\n{nonce}\n",
                    b64(aud),
                    b64(mxid),
                    b64(device_id),
                    b64(path_and_query),
                ))
            }
            Self::TcpPop {
                aud,
                resource_ref,
                challenge_nonce,
                permit_sha256,
            } => {
                if aud.is_empty()
                    || resource_ref.is_empty()
                    || !canonical_b64_32(challenge_nonce)
                    || !canonical_b64_32(permit_sha256)
                {
                    return Err(INVALID_PARAMS);
                }
                Ok(format!(
                    "evernet.s2.tcp-pop.v1\n{}\n{}\n{challenge_nonce}\n{permit_sha256}\n",
                    b64(aud),
                    b64(resource_ref),
                ))
            }
            Self::FileManifest {
                resource_ref,
                content_id,
                plaintext_sha256,
                plaintext_size,
                ciphertext_size,
                filename,
                mime_type,
                origin_mxid,
                origin_device_ref,
                origin_master_key_fingerprint,
                published_at,
            } => {
                if !file_resource(resource_ref)
                    || !hex_digest(content_id)
                    || !(hex_digest(plaintext_sha256) || canonical_b64_32(plaintext_sha256))
                    || *ciphertext_size == 0
                    || !text_field(filename)
                    || !text_field(mime_type)
                    || *origin_mxid != session_mxid
                    || !token(origin_device_ref)
                    || !canonical_b64_32(origin_master_key_fingerprint)
                    || *published_at == 0
                {
                    return Err(INVALID_PARAMS);
                }
                Ok(format!(
                    "evernet.s4.file-manifest.v1\n{}\n{}\n{plaintext_sha256}\n{plaintext_size}\n{ciphertext_size}\n{}\n{}\n{}\n{}\n{origin_master_key_fingerprint}\n{published_at}\n",
                    b64(resource_ref),
                    b64(content_id),
                    b64(filename),
                    b64(mime_type),
                    b64(origin_mxid),
                    b64(origin_device_ref),
                ))
            }
            Self::FilePop {
                seeder_device_ref,
                content_id,
                resource_ref,
                challenge_nonce,
                permit_sha256,
            } => {
                if !token(seeder_device_ref)
                    || !hex_digest(content_id)
                    || !file_resource(resource_ref)
                    || !canonical_b64_32(challenge_nonce)
                    || !canonical_b64_32(permit_sha256)
                {
                    return Err(INVALID_PARAMS);
                }
                Ok(format!(
                    "evernet.s4.file-pop.v1\n{}\n{}\n{}\n{challenge_nonce}\n{permit_sha256}\n",
                    b64(seeder_device_ref),
                    b64(content_id),
                    b64(resource_ref),
                ))
            }
        }
    }
}

pub(super) fn control_origin(aud: &str) -> bool {
    aud.split_once("://")
        .is_some_and(|(_, authority)| !authority.contains('/'))
        && parse_homeserver_url(aud).is_ok()
}

fn http_method(method: &str) -> bool {
    !method.is_empty()
        && method.bytes().all(|byte| {
            byte.is_ascii_uppercase() || byte.is_ascii_digit() || b"!#$%&'*+-.^_`|~".contains(&byte)
        })
}

pub(super) fn b64(bytes: impl AsRef<[u8]>) -> String {
    Base64::<UrlSafe, _>::new(bytes).encode()
}

pub(super) fn canonical_b64_32(encoded: &str) -> bool {
    encoded.len() == 43
        && Base64::<UrlSafe, [u8; 32]>::parse(encoded)
            .is_ok_and(|decoded| decoded.encode() == encoded)
}

fn sha256_b64(bytes: &[u8]) -> Result<String, RpcError> {
    sha256(bytes).map(b64).ok_or(CRYPTO_ERROR)
}

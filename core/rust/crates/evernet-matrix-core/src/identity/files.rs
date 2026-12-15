mod envelope;

use matrix_sdk::ruma::{
    OwnedDeviceId, OwnedUserId,
    serde::{Base64, base64::UrlSafe},
};
use matrix_sdk_crypto::vodozemac::{Ed25519PublicKey, Ed25519Signature};
use serde::Deserialize;
use x25519_dalek::PublicKey;

use super::{
    business::{b64, canonical_b64_32, control_origin},
    *,
};
use crate::local::{LocalError, Scope};

pub(crate) const METHODS: &[&str] = &[
    "file.get_encryption_key",
    "file.sign_encryption_key_binding",
    "file.verify_peer_device_binding",
    "file.unwrap_key_envelope",
    "file.put_transfer",
    "file.get_transfer",
    "file.list_transfers",
    "file.delete_transfer",
    "file.put_cache",
    "file.touch_cache",
    "file.list_cache",
    "file.delete_cache",
    "file.put_key",
    "file.get_key",
    "file.revoke_key",
    "file.put_revocation_state",
    "file.get_revocation_state",
    "file.put_policy",
    "file.get_policy",
];

const UNTRUSTED_BINDING: RpcError = (-32017, "Matrix identity or device requires verification");

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SignBinding<'a> {
    aud: &'a str,
    device_ref: &'a str,
    bound_at: u64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PeerBinding<'a> {
    aud: &'a str,
    mxid: OwnedUserId,
    device_id: OwnedDeviceId,
    device_ref: &'a str,
    device_pub: &'a str,
    device_age_pub: &'a str,
    bound_at: u64,
    matrix_signature: &'a str,
    business_signature: &'a str,
}

fn binding_message(
    aud: &str,
    mxid: &str,
    device_id: &str,
    device_ref: &str,
    device_pub: &str,
    device_age_pub: &str,
    bound_at: u64,
) -> Result<String, RpcError> {
    if !control_origin(aud)
        || !token(device_id)
        || !token(device_ref)
        || !canonical_b64_32(device_pub)
        || !canonical_b64_32(device_age_pub)
        || bound_at == 0
        || bound_at > i64::MAX as u64
    {
        return Err(INVALID_PARAMS);
    }
    Ok(format!(
        "evernet.s4.file-enc-key.v1\n{}\n{}\n{}\n{}\n{device_pub}\n{device_age_pub}\n{bound_at}\n",
        b64(aud),
        b64(mxid),
        b64(device_id),
        b64(device_ref)
    ))
}

fn check_signatures(
    binding: &PeerBinding<'_>,
    matrix_key: &str,
    message: &str,
) -> Result<(), RpcError> {
    let matrix = Ed25519PublicKey::from_base64(matrix_key).map_err(|_| UNTRUSTED_BINDING)?;
    let business = Ed25519PublicKey::from_slice(&decode_url::<32>(binding.device_pub)?)
        .map_err(|_| UNTRUSTED_BINDING)?;
    for (key, signature) in [
        (matrix, binding.matrix_signature),
        (business, binding.business_signature),
    ] {
        let signature = Ed25519Signature::from_slice(&decode_url::<64>(signature)?)
            .map_err(|_| UNTRUSTED_BINDING)?;
        key.verify(message.as_bytes(), &signature)
            .map_err(|_| UNTRUSTED_BINDING)?;
    }
    Ok(())
}

impl MatrixService {
    pub(super) async fn file_call(&self, method: &str, params: &Value, empty: bool) -> RpcResult {
        let account = self.account.as_deref().ok_or(NO_SESSION)?;
        let scope = Scope {
            mxid: &account.mxid,
            device: &account.device_id,
        };
        let local = self.storage()?.shared_local();
        let identity = || local.file_identity(&scope).map_err(file_error);
        match method {
            "file.get_encryption_key" if empty => Ok(json!({
                "mxid": scope.mxid,
                "device_id": scope.device,
                "device_age_pub": b64(PublicKey::from(&identity()?).as_bytes())
            })),
            "file.get_encryption_key" => Err(INVALID_PARAMS),
            "file.sign_encryption_key_binding" => {
                let params = SignBinding::deserialize(params).map_err(|_| INVALID_PARAMS)?;
                let device_age_pub = b64(PublicKey::from(&identity()?).as_bytes());
                let (_, business) = self.business_key().await?;
                let device_pub = b64(business.public_key().as_bytes());
                let message = binding_message(
                    params.aud,
                    scope.mxid,
                    scope.device,
                    params.device_ref,
                    &device_pub,
                    &device_age_pub,
                    params.bound_at,
                )?;
                let olm = self.storage()?.olm_machine().await.ok_or(CRYPTO_ERROR)?;
                let device = olm
                    .store()
                    .load_account()
                    .await
                    .map_err(|_| CRYPTO_ERROR)?
                    .ok_or(CRYPTO_ERROR)?;
                if device.identity_keys().ed25519 != olm.identity_keys().ed25519
                    || device.user_id().as_str() != scope.mxid
                    || device.device_id().as_str() != scope.device
                {
                    return Err(CRYPTO_ERROR);
                }
                Ok(json!({
                    "mxid": scope.mxid, "device_id": scope.device, "device_ref": params.device_ref,
                    "device_pub": device_pub, "device_age_pub": device_age_pub, "bound_at": params.bound_at,
                    "matrix_signature": b64(device.sign(&message).to_bytes()),
                    "business_signature": b64(business.sign(message.as_bytes()).to_bytes()),
                }))
            }
            "file.verify_peer_device_binding" => {
                let binding = PeerBinding::deserialize(params).map_err(|_| INVALID_PARAMS)?;
                let message = binding_message(
                    binding.aud,
                    binding.mxid.as_str(),
                    binding.device_id.as_str(),
                    binding.device_ref,
                    binding.device_pub,
                    binding.device_age_pub,
                    binding.bound_at,
                )?;
                let (matrix_key, fingerprint) = self
                    .messaging
                    .as_ref()
                    .ok_or(NO_SESSION)?
                    .file_peer_device(&binding.mxid, &binding.device_id)
                    .await?;
                check_signatures(&binding, &matrix_key, &message)?;
                Ok(json!({"verified": true, "master_key_fingerprint": fingerprint}))
            }
            "file.unwrap_key_envelope" => {
                envelope::unwrap(params, &identity()?, |resource, source, content| {
                    local
                        .file_key_revoked(&scope, resource, source, content)
                        .map_err(file_error)
                })
            }
            _ => local.file_state(method, &scope, params),
        }
    }
}

pub(crate) fn file_error(error: LocalError) -> RpcError {
    match error {
        LocalError::Storage => STORAGE_ERROR,
        LocalError::Conflict => (-32018, "File state conflicts with its stored state"),
        LocalError::Missing => (-32019, "File state is unavailable"),
    }
}

pub(crate) fn token(value: &str) -> bool {
    (1..=128).contains(&value.len())
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || b"-_:.~".contains(&byte))
}

pub(crate) fn file_resource(value: &str) -> bool {
    token(value.strip_prefix("chat:").unwrap_or(value))
}

pub(crate) fn hex_digest(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

pub(crate) fn text_field(value: &str) -> bool {
    (1..=255).contains(&value.len()) && !value.chars().any(char::is_control)
}

pub(crate) fn decode_url<const LEN: usize>(value: &str) -> Result<[u8; LEN], RpcError> {
    let parsed = Base64::<UrlSafe, [u8; LEN]>::parse(value).map_err(|_| INVALID_PARAMS)?;
    if parsed.encode() != value {
        return Err(INVALID_PARAMS);
    }
    Ok(parsed.into_inner())
}

pub(crate) fn canonical_file_key(value: &str) -> bool {
    let bytes = value.as_bytes();
    bytes.len() == 43
        && bytes[..42]
            .iter()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_'))
        && b"AEIMQUYcgkosw048".contains(&bytes[42])
}

pub(crate) const ATTACHMENT_TYPE: &str = "org.evernet.attachment.v1";

#[derive(Clone, Deserialize, serde::Serialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct Attachment {
    pub media_kind: MediaKind,
    pub filename: String,
    pub mime_type: String,
    pub plaintext_size: u64,
    pub plaintext_sha256: String,
    pub ciphertext_size: u64,
    pub content_id: String,
    pub source_id: String,
    #[serde(default)]
    pub source_secret: String,
    #[serde(default)]
    pub age_key: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub thumbnail: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub duration_ms: Option<u64>,
}

#[derive(Clone, Copy, Debug, Deserialize, serde::Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum MediaKind {
    Image,
    File,
    Audio,
}

impl std::fmt::Debug for Attachment {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter
            .debug_struct("Attachment")
            .field("media_kind", &self.media_kind)
            .field("source_id", &self.source_id)
            .finish_non_exhaustive()
    }
}

impl Attachment {
    pub(crate) fn valid(&self) -> bool {
        if !text_field(&self.filename)
            || !text_field(&self.mime_type)
            || !(hex_digest(&self.plaintext_sha256) || canonical_b64_32(&self.plaintext_sha256))
            || !hex_digest(&self.content_id)
            || !token(&self.source_id)
            || !canonical_file_key(&self.source_secret)
            || !canonical_file_key(&self.age_key)
            || self.ciphertext_size <= self.plaintext_size
            || self.ciphertext_size > (1 << 53) - 1
        {
            return false;
        }
        match self.media_kind {
            MediaKind::Image => {
                self.duration_ms.is_none()
                    && self.thumbnail.as_ref().is_none_or(|data| {
                        const MAX_THUMBNAIL: usize = 24 * 1024;
                        !data.is_empty()
                            && data.len() <= MAX_THUMBNAIL * 4 / 3
                            && Base64::<UrlSafe, Vec<u8>>::parse(data).is_ok_and(|decoded| {
                                decoded.as_bytes().len() <= MAX_THUMBNAIL
                                    && decoded.encode() == *data
                            })
                    })
            }
            MediaKind::Audio => {
                self.thumbnail.is_none()
                    && self
                        .duration_ms
                        .is_some_and(|ms| (1..(1 << 53)).contains(&ms))
            }
            MediaKind::File => self.thumbnail.is_none() && self.duration_ms.is_none(),
        }
    }

    pub(crate) fn resource_ref(&self) -> String {
        format!("chat:{}", self.source_id)
    }
}

impl Drop for Attachment {
    fn drop(&mut self) {
        use zeroize::Zeroize;
        self.age_key.zeroize();
        self.source_secret.zeroize();
    }
}

#[cfg(test)]
pub(super) fn vectors() -> Value {
    serde_json::from_str(include_str!("files/test_vectors.json")).unwrap()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn file_binding_matches_the_f2_shared_vector() {
        let mut vector = vectors()["file_enc_key_bind"].clone();
        let matrix = vector
            .as_object_mut()
            .unwrap()
            .remove("matrix_public_key")
            .unwrap();
        let expected = vector
            .as_object_mut()
            .unwrap()
            .remove("signing_text")
            .unwrap();
        let binding = PeerBinding::deserialize(&vector).unwrap();
        let message = binding_message(
            binding.aud,
            binding.mxid.as_str(),
            binding.device_id.as_str(),
            binding.device_ref,
            binding.device_pub,
            binding.device_age_pub,
            binding.bound_at,
        )
        .unwrap();
        assert_eq!(message, expected.as_str().unwrap());
        assert_eq!(
            check_signatures(&binding, matrix.as_str().unwrap(), &message),
            Ok(())
        );
    }
}

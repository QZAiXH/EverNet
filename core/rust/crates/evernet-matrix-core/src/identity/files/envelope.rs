use chacha20poly1305::{AeadInOut, ChaCha20Poly1305, KeyInit, Nonce, Tag};
use hkdf::Hkdf;
use hmac::{Hmac, Mac};
use matrix_sdk::ruma::serde::base64::Standard;
use sha2::Sha256;
use x25519_dalek::{PublicKey, StaticSecret};

use super::*;

const INVALID_ENVELOPE: RpcError = (-32006, "Invalid file key envelope");
const MAX_ENVELOPE: usize = 4096;

#[derive(Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
struct GrantContext<'a> {
    v: u8,
    grant_id: &'a str,
    source_id: &'a str,
    resource_ref: &'a str,
    content_id: &'a str,
    visitor_device_ref: &'a str,
    visitor_device_age_pub: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Unwrap<'a> {
    key_envelope: &'a str,
    #[serde(borrow)]
    context: GrantContext<'a>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Grant<'a> {
    v: u8,
    grant_id: &'a str,
    source_id: &'a str,
    resource_ref: &'a str,
    content_id: &'a str,
    visitor_device_ref: &'a str,
    visitor_device_age_pub: &'a str,
    file_key: &'a str,
}

impl Grant<'_> {
    fn context(&self) -> GrantContext<'_> {
        GrantContext {
            v: self.v,
            grant_id: self.grant_id,
            source_id: self.source_id,
            resource_ref: self.resource_ref,
            content_id: self.content_id,
            visitor_device_ref: self.visitor_device_ref,
            visitor_device_age_pub: self.visitor_device_age_pub,
        }
    }
}

pub(super) fn unwrap(
    params: &Value,
    secret: &StaticSecret,
    revoked: impl FnOnce(&str, &str, &str) -> Result<bool, RpcError>,
) -> RpcResult {
    let params = Unwrap::deserialize(params).map_err(|_| INVALID_PARAMS)?;
    let context = params.context;
    let public = PublicKey::from(secret);
    if context.v != 1
        || !token(context.grant_id)
        || !token(context.source_id)
        || !file_resource(context.resource_ref)
        || !hex_digest(context.content_id)
        || !token(context.visitor_device_ref)
        || context.visitor_device_age_pub != b64(public.as_bytes())
        || params.key_envelope.len() > MAX_ENVELOPE * 4 / 3
    {
        return Err(INVALID_PARAMS);
    }
    if revoked(context.resource_ref, context.source_id, context.content_id)? {
        return Err(INVALID_ENVELOPE);
    }
    let encoded =
        Base64::<UrlSafe, Vec<u8>>::parse(params.key_envelope).map_err(|_| INVALID_PARAMS)?;
    if encoded.encode() != params.key_envelope {
        return Err(INVALID_PARAMS);
    }
    let plaintext = decrypt(encoded.as_bytes(), secret, &public).ok_or(INVALID_ENVELOPE)?;
    let grant: Grant<'_> = serde_json::from_slice(&plaintext).map_err(|_| INVALID_ENVELOPE)?;
    if grant.context() != context || !canonical_file_key(grant.file_key) {
        return Err(INVALID_ENVELOPE);
    }
    Ok(json!({"file_key": grant.file_key}))
}

fn decrypt(
    envelope: &[u8],
    secret: &StaticSecret,
    public: &PublicKey,
) -> Option<Zeroizing<Vec<u8>>> {
    if envelope.len() > MAX_ENVELOPE {
        return None;
    }
    let header = envelope.strip_prefix(b"age-encryption.org/v1\n-> X25519 ")?;
    let (sender, rest) = split_line(header)?;
    let (wrapped, rest) = split_line(rest)?;
    let (mac, payload) = split_line(rest.strip_prefix(b"--- ")?)?;
    let sender = decode_standard::<32>(sender)?;
    let wrapped = decode_standard::<32>(wrapped)?;
    let mac = decode_standard::<32>(mac)?;
    let shared = secret.diffie_hellman(&PublicKey::from(sender));
    if !shared.was_contributory() {
        return None;
    }
    let mut salt = [0; 64];
    salt[..32].copy_from_slice(&sender);
    salt[32..].copy_from_slice(public.as_bytes());
    let wrap_key = derive(
        Some(&salt),
        shared.as_bytes(),
        b"age-encryption.org/v1/X25519",
    )?;
    let mut file_key = Zeroizing::new(<[u8; 16]>::try_from(&wrapped[..16]).ok()?);
    open(
        &wrap_key,
        [0; 12],
        file_key.as_mut(),
        wrapped[16..].try_into().ok()?,
    )?;

    let mac_key = derive(None, file_key.as_ref(), b"header")?;
    let mut authenticator = Hmac::<Sha256>::new_from_slice(mac_key.as_ref()).ok()?;
    let header_size = envelope.len().checked_sub(payload.len() + 1 + 1 + 43)?;
    authenticator.update(&envelope[..header_size]);
    authenticator.verify_slice(&mac).ok()?;

    let (nonce, encrypted) = payload.split_at_checked(16)?;
    let (ciphertext, tag) = encrypted.split_at_checked(encrypted.len().checked_sub(16)?)?;
    let stream_key = derive(Some(nonce), file_key.as_ref(), b"payload")?;
    let mut plaintext = Zeroizing::new(ciphertext.to_vec());
    let mut stream_nonce = [0; 12];
    stream_nonce[11] = 1;
    open(
        &stream_key,
        stream_nonce,
        plaintext.as_mut(),
        tag.try_into().ok()?,
    )?;
    Some(plaintext)
}

fn split_line(bytes: &[u8]) -> Option<(&[u8], &[u8])> {
    let delimiter = bytes.iter().position(|byte| *byte == b'\n')?;
    Some((&bytes[..delimiter], &bytes[delimiter + 1..]))
}

fn decode_standard<const LEN: usize>(bytes: &[u8]) -> Option<[u8; LEN]> {
    let decoded = Base64::<Standard, [u8; LEN]>::parse(std::str::from_utf8(bytes).ok()?).ok()?;
    (decoded.encode().as_bytes() == bytes).then(|| decoded.into_inner())
}

fn derive(salt: Option<&[u8]>, secret: &[u8], label: &[u8]) -> Option<Zeroizing<[u8; 32]>> {
    let mut key = Zeroizing::new([0; 32]);
    let (mut prk, expand) = Hkdf::<Sha256>::extract(salt, secret);
    use zeroize::Zeroize;
    prk.as_mut_slice().zeroize();
    expand.expand(label, key.as_mut()).ok()?;
    Some(key)
}

fn open(key: &[u8; 32], nonce: [u8; 12], data: &mut [u8], tag: [u8; 16]) -> Option<()> {
    ChaCha20Poly1305::new_from_slice(key)
        .ok()?
        .decrypt_inout_detached(&Nonce::from(nonce), b"", data.into(), &Tag::from(tag))
        .ok()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn go_age_vector_rejects_every_mismatched_context_field_and_forged_ciphertext() {
        let fixture = super::super::vectors();
        let fixture = &fixture["key_envelope"];
        let secret = StaticSecret::from(
            decode_url::<32>(fixture["recipient_x25519_private_key"].as_str().unwrap()).unwrap(),
        );
        let vector = fixture["ciphertext"].as_str().unwrap();
        let mut context = fixture["plaintext"].clone();
        let file_key = context.as_object_mut().unwrap().remove("file_key").unwrap();
        let request = json!({"key_envelope":vector, "context":context});
        let active = |_: &str, _: &str, _: &str| Ok(false);
        assert_eq!(
            unwrap(&request, &secret, active),
            Ok(json!({"file_key":file_key}))
        );
        assert_eq!(
            unwrap(&request, &secret, |_, _, _| Ok(true)),
            Err(INVALID_ENVELOPE)
        );
        for (field, changed) in [
            ("v", json!(2)),
            ("grant_id", json!("grant-2")),
            ("source_id", json!("source-2")),
            ("resource_ref", json!("priv:different")),
            ("content_id", json!("cd".repeat(32))),
            ("visitor_device_ref", json!("visitor-2")),
            ("visitor_device_age_pub", json!(b64([5; 32]))),
        ] {
            let mut wrong = request.clone();
            wrong["context"][field] = changed;
            assert!(unwrap(&wrong, &secret, active).is_err(), "{field}");
        }
        assert!(unwrap(&request, &StaticSecret::from([11; 32]), active).is_err());
        let raw = Base64::<UrlSafe, Vec<u8>>::parse(vector)
            .unwrap()
            .into_inner();
        let plaintext = decrypt(&raw, &secret, &PublicKey::from(&secret)).unwrap();
        assert_eq!(
            plaintext.as_slice(),
            fixture["plaintext_json"].as_str().unwrap().as_bytes()
        );
        let body = std::str::from_utf8(&plaintext)
            .unwrap()
            .strip_prefix('{')
            .unwrap();
        for field in [r#""grant_id":"other","#, r#""v":1,"#, r#""extra":null,"#] {
            let ambiguous = format!("{{{field}{body}");
            assert!(
                serde_json::from_str::<Grant<'_>>(&ambiguous).is_err(),
                "{field}"
            );
        }
        for offset in [0, 34, 80, 160, raw.len() - 1] {
            let mut corrupt = raw.clone();
            corrupt[offset] ^= 1;
            assert!(
                decrypt(&corrupt, &secret, &PublicKey::from(&secret)).is_none(),
                "{offset}"
            );
        }
        assert!(decrypt(&raw[..raw.len() - 1], &secret, &PublicKey::from(&secret)).is_none());
    }
}

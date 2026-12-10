use std::sync::atomic::Ordering;

use matrix_sdk::{
    encryption::VerificationState,
    ruma::{
        api::{client::keys::upload_signing_keys, error::ErrorKind},
        events::GlobalAccountDataEventType,
        serde::Raw,
    },
};
use tokio::{
    sync::{Mutex, Notify},
    time::Instant,
};

use super::*;

const REVEAL_LIFETIME: Duration = Duration::from_secs(120);

#[derive(Clone, Default)]
pub(super) struct OneTimeRecoverySlot(Arc<RevealState>);

#[derive(Default)]
struct RevealState {
    ticket: Mutex<Option<Reveal>>,
    wake: Notify,
}

struct Reveal {
    token: Zeroizing<String>,
    key: Zeroizing<String>,
    expires: Instant,
}

impl OneTimeRecoverySlot {
    async fn issue(&self, key: Zeroizing<String>) -> RpcResult {
        use std::fmt::Write;

        let mut random = Zeroizing::new([0; 32]);
        getrandom::fill(random.as_mut()).map_err(|_| CRYPTO_ERROR)?;
        let mut token = Zeroizing::new(String::with_capacity(64));
        for byte in random.iter() {
            write!(token, "{byte:02x}").map_err(|_| CRYPTO_ERROR)?;
        }
        let response = json!({"revealToken": token.as_str()});
        *self.0.ticket.lock().await = Some(Reveal {
            token,
            key,
            expires: Instant::now() + REVEAL_LIFETIME,
        });
        self.0.wake.notify_one();
        Ok(response)
    }

    pub(super) async fn claim(&self, token: &str) -> RpcResult {
        let mut ticket = self.0.ticket.lock().await;
        if ticket
            .as_ref()
            .is_some_and(|reveal| Instant::now() >= reveal.expires)
        {
            ticket.take();
        }
        if ticket
            .as_ref()
            .is_none_or(|reveal| reveal.token.as_str() != token)
        {
            return Err(REVEAL_ERROR);
        }
        let reveal = ticket.take().ok_or(REVEAL_ERROR)?;
        Ok(json!({"recoveryKey": reveal.key.as_str()}))
    }

    pub(super) async fn clear(&self) {
        self.0.ticket.lock().await.take();
        self.0.wake.notify_one();
    }

    pub(super) async fn expire(self) {
        loop {
            let next = self
                .0
                .ticket
                .lock()
                .await
                .as_ref()
                .map(|ticket| ticket.expires);
            if let Some(next) = next {
                tokio::select! {
                    _ = self.0.wake.notified() => {}
                    _ = tokio::time::sleep_until(next) => {
                        let mut ticket = self.0.ticket.lock().await;
                        if ticket.as_ref().is_some_and(|reveal| Instant::now() >= reveal.expires) {
                            ticket.take();
                        }
                    }
                }
            } else {
                self.0.wake.notified().await;
            }
        }
    }
}

impl MatrixService {
    pub(super) async fn reveal_recovery_key(&self, method: &str) -> RpcResult {
        let client = self.client()?;
        if client.encryption().verification_state().get() != VerificationState::Verified {
            return Err(VERIFICATION_ERROR);
        }
        let recovery = client.encryption().recovery();
        self.reveal.clear().await;
        let result = if method == "recovery.setup" {
            recovery.enable().await
        } else {
            recovery.reset_key().await
        };
        if result.is_err() {
            self.set_backup_error(true).await?;
        }
        let key = Zeroizing::new(result.map_err(|_| CRYPTO_ERROR)?);
        self.set_backup_error(false).await?;
        self.reveal.issue(key).await
    }

    pub(super) async fn recover(&self, params: &Value) -> RpcResult {
        let key = secret(params, "recoveryKey")?;
        let client = self.client()?;
        let encryption = client.encryption();
        encryption
            .recovery()
            .recover(&key)
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        self.set_backup_error(false).await?;
        Ok(self.status().await)
    }

    pub(super) async fn reset_identity(&self, params: &Value) -> RpcResult {
        let password = secret(params, "password")?;
        let client = self.client()?;
        let encryption = client.encryption();
        let user = client.user_id().ok_or(NO_SESSION)?;
        if encryption
            .request_user_identity(user)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .is_none()
        {
            return Err(CRYPTO_ERROR);
        }
        let mut probe = upload_signing_keys::v3::Request::new();
        probe.master_key = Some(Raw::from_json_string("{}".into()).map_err(|_| CRYPTO_ERROR)?);
        let challenge = client
            .send(probe.clone())
            .await
            .err()
            .ok_or(UNSUPPORTED_AUTH)?;
        probe.auth = Some(password_auth(
            client,
            auth::password_challenge(&challenge)?,
            &password,
        )?);
        match client.send(probe).await {
            Err(error)
                if matches!(error.client_api_error_kind(), Some(ErrorKind::InvalidParam)) => {}
            Err(error) => return Err(auth::password_request_error(error)),
            Ok(_) => return Err(UNSUPPORTED_AUTH),
        }
        let olm = self.storage()?.olm_machine().await.ok_or(CRYPTO_ERROR)?;
        let reset = olm.reset_cross_signing().await.map_err(|_| CRYPTO_ERROR)?;
        let mut request: upload_signing_keys::v3::Request = reset.upload_signing_keys_req().into();
        request.auth = Some(direct_password_auth(client, &password, None)?);
        client
            .send(request)
            .await
            .map_err(auth::password_request_error)?;
        client
            .send(reset.commit().await.map_err(|_| CRYPTO_ERROR)?)
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        if let Some((transaction, request)) =
            olm.upload_device_keys().await.map_err(|_| CRYPTO_ERROR)?
        {
            let response = client.send(request).await.map_err(|_| CRYPTO_ERROR)?;
            olm.mark_request_as_sent(&transaction, &response)
                .await
                .map_err(|_| CRYPTO_ERROR)?;
        }
        let _ = encryption.request_user_identity(user).await;
        self.reveal.clear().await;
        if clear_old_recovery(client).await.is_err() {
            self.set_backup_error(true).await?;
            return Err(CRYPTO_ERROR);
        }
        self.set_backup_error(false).await?;
        Ok(self.status().await)
    }

    async fn set_backup_error(&self, failed: bool) -> Result<(), RpcError> {
        if let Some(account) = &self.account {
            account.backup_error.store(failed, Ordering::Relaxed);
            let current = self.status().await;
            self.events
                .send_bounded(
                    "event.backup_state_changed",
                json!({"backupState": current["backupState"], "sessionGeneration": account.session_generation}),
                )
                .await?;
            self.events
                .send_bounded("event.session_changed", current)
                .await?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test(start_paused = true)]
    async fn reveal_slot_claims_once_and_clears_expired_key_without_a_claim() {
        let slot = OneTimeRecoverySlot::default();
        let expiry = tokio::spawn(slot.clone().expire());
        let ticket = slot
            .issue(Zeroizing::new("fixture-recovery-key".into()))
            .await
            .unwrap();
        assert_eq!(ticket.as_object().unwrap().len(), 1);
        let token = ticket["revealToken"].as_str().unwrap();
        assert_eq!(slot.claim("wrong").await, Err(REVEAL_ERROR));
        let (first, second) = tokio::join!(slot.claim(token), slot.claim(token));
        assert_eq!(first.unwrap()["recoveryKey"], "fixture-recovery-key");
        assert_eq!(second, Err(REVEAL_ERROR));

        let ticket = slot
            .issue(Zeroizing::new("expired-recovery-key".into()))
            .await
            .unwrap();
        tokio::task::yield_now().await;
        tokio::time::advance(REVEAL_LIFETIME).await;
        tokio::task::yield_now().await;
        assert!(slot.0.ticket.lock().await.is_none());
        assert_eq!(
            slot.claim(ticket["revealToken"].as_str().unwrap()).await,
            Err(REVEAL_ERROR)
        );
        expiry.abort();
    }
}

async fn clear_old_recovery(client: &Client) -> Result<(), RpcError> {
    let encryption = client.encryption();
    let account = client.account();
    for event_type in [
        "m.secret_storage.default_key",
        "m.cross_signing.master",
        "m.cross_signing.self_signing",
        "m.cross_signing.user_signing",
        "m.megolm_backup.v1",
    ] {
        let data = Raw::new(&json!({})).map_err(|_| CRYPTO_ERROR)?;
        account
            .set_account_data_raw(
                GlobalAccountDataEventType::from(event_type),
                data.cast_unchecked(),
            )
            .await
            .map_err(|_| CRYPTO_ERROR)?;
    }
    encryption
        .backups()
        .disable_and_delete()
        .await
        .map_err(|_| CRYPTO_ERROR)
}

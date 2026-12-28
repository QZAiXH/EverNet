mod auth;
mod business;
pub(crate) mod files;
pub(crate) mod messaging;
mod recovery;
#[cfg(test)]
mod tests;
mod verification;

use std::{
    path::PathBuf,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

use matrix_sdk::{
    Client, LoopCtrl,
    encryption::{VerificationState, backups::BackupState, recovery::RecoveryState},
    ruma::{OwnedDeviceId, api::client::uiaa},
};
use serde::Serialize;
use serde_json::{Value, json};
use tokio::sync::mpsc;
use tokio::time::Instant;
use zeroize::Zeroizing;

use crate::{
    Events, Frame, INVALID_PARAMS, OUTPUT_STALLED, RpcError, RpcResult,
    profile::{Profile, ProfileError},
    secrets::SecretStore,
    session_runtime::SessionRuntime,
    storage::MatrixStorage,
};

const MATRIX_ERROR: RpcError = (-32001, "Matrix request failed");
const NO_SESSION: RpcError = (-32002, "Matrix session is unavailable");
const STORAGE_ERROR: RpcError = (-32003, "Encrypted profile operation failed");
const AUTH_ERROR: RpcError = (-32004, "Matrix authentication failed");
const UNSUPPORTED_AUTH: RpcError = (-32005, "Unsupported Matrix authentication flow");
const CRYPTO_ERROR: RpcError = (-32006, "Matrix encryption operation failed");
const VERIFICATION_ERROR: RpcError = (-32007, "Matrix verification could not proceed");
const REVEAL_ERROR: RpcError = (-32008, "Recovery key ticket is invalid or expired");
const SESSION_EXISTS: RpcError = (-32009, "Sign out before starting another Matrix session");
const UNSUPPORTED_STORAGE: RpcError = (-32011, "Native secure storage is unavailable");
const REGISTRATION_TOKEN_REQUIRED: RpcError = (-32012, "Matrix registration token is required");
const REGISTRATION_DISABLED: RpcError = (-32013, "Matrix registration is disabled");
const LOGOUT_CLEANUP_PENDING: RpcError = (-32014, "Local logout cleanup is pending");
const KEYRING_LOCKED: RpcError = (-32022, "KEYRING_LOCKED");
const FIRST_DEVICE_KEY: &[u8] = b"evernet.first-device";

enum DeviceOperation {
    ConfirmPassword,
    DeleteWithPassword,
    RetryWithSession,
}

pub struct MatrixService {
    events: Events,
    profile_id: String,
    data_dir: Option<PathBuf>,
    secrets: Result<Box<dyn SecretStore>, RpcError>,
    storage: Option<MatrixStorage>,
    pending_login: Option<auth::PendingLogin>,
    account: Option<Arc<AccountIdentity>>,
    runtime: SessionRuntime,
    reveal: recovery::OneTimeRecoverySlot,
    verification: verification::Flows,
    revocations: (mpsc::UnboundedSender<u64>, mpsc::UnboundedReceiver<u64>),
    logout: LogoutState,
    cleanup_profile: Option<Profile>,
    messaging: Option<messaging::Messaging>,
}

#[derive(Debug, PartialEq, Eq)]
pub enum SessionCleanupError {
    Profile(RpcError),
    OutputStalled,
}

enum LogoutState {
    Idle,
    RestoreLocked,
    Pending(Instant),
    Complete,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct AccountIdentity {
    mxid: String,
    device_id: String,
    display_name: String,
    homeserver_url: String,
    is_first_device: bool,
    session_generation: u64,
    #[serde(skip)]
    backup_error: AtomicBool,
    #[serde(skip)]
    needs_validation: AtomicBool,
}

impl MatrixService {
    pub fn from_env(output: mpsc::Sender<Frame>) -> Self {
        #[cfg(target_os = "linux")]
        use crate::secrets::LinuxSecretServiceStore as NativeStore;
        #[cfg(not(any(target_os = "linux", windows)))]
        use crate::secrets::MacOsKeychainStore as NativeStore;
        #[cfg(windows)]
        use crate::secrets::WindowsDpapiStore as NativeStore;

        #[cfg(windows)]
        let secrets = Ok(Box::new(NativeStore::from_env()) as Box<dyn SecretStore>);
        #[cfg(not(windows))]
        let secrets = NativeStore::from_env()
            .map(|store| Box::new(store) as Box<dyn SecretStore>)
            .map_err(|_| UNSUPPORTED_STORAGE);
        Self::with_environment_profile(output, secrets)
    }

    #[cfg(any(feature = "verify-s1", feature = "verify-linux-vault"))]
    pub fn with_fixture_secrets(
        output: mpsc::Sender<Frame>,
        secrets: impl SecretStore + 'static,
    ) -> Self {
        Self::with_environment_profile(output, Ok(Box::new(secrets)))
    }

    fn with_environment_profile(
        output: mpsc::Sender<Frame>,
        secrets: Result<Box<dyn SecretStore>, RpcError>,
    ) -> Self {
        let profile = std::env::var("EVERNET_PROFILE_ID").unwrap_or_else(|error| match error {
            std::env::VarError::NotPresent => "default".to_owned(),
            _ => String::new(),
        });
        Self::new(output, profile, None, secrets)
    }

    fn new(
        output: mpsc::Sender<Frame>,
        profile_id: String,
        data_dir: Option<PathBuf>,
        secrets: Result<Box<dyn SecretStore>, RpcError>,
    ) -> Self {
        Self {
            events: Events(output),
            profile_id,
            data_dir,
            secrets,
            storage: None,
            pending_login: None,
            account: None,
            runtime: SessionRuntime::default(),
            reveal: recovery::OneTimeRecoverySlot::default(),
            verification: verification::Flows::default(),
            revocations: mpsc::unbounded_channel(),
            logout: LogoutState::Idle,
            cleanup_profile: None,
            messaging: None,
        }
    }

    pub async fn close(&mut self) -> Result<(), (i32, &'static str)> {
        let stopped = self.runtime.shutdown().await.map_err(|_| CRYPTO_ERROR);
        while let Ok(generation) = self.revocations.1.try_recv() {
            if self.is_current_generation(generation) {
                return stopped.and(self.clean_logged_out_profile().await);
            }
        }
        if matches!(self.logout, LogoutState::Pending(_)) {
            return stopped.and(self.clean_logged_out_profile().await);
        }
        self.reveal.clear().await;
        self.verification.clear().await;
        self.account = None;
        let closed = self.release_storage().await.map(|_| ());
        stopped.and(closed)
    }

    pub async fn wait_for_session_cleanup(&mut self) -> Option<u64> {
        if let LogoutState::Pending(retry_at) = self.logout {
            tokio::time::sleep_until(retry_at).await;
            None
        } else {
            self.revocations.1.recv().await
        }
    }

    pub async fn handle_session_cleanup(
        &mut self,
        generation: Option<u64>,
    ) -> Result<(), SessionCleanupError> {
        let result = match generation {
            Some(generation) if self.is_current_generation(generation) => self.end_session().await,
            None if matches!(self.logout, LogoutState::Pending(_)) => {
                self.clean_logged_out_profile().await
            }
            _ => Ok(()),
        };
        result.map_err(|error| match error {
            OUTPUT_STALLED => SessionCleanupError::OutputStalled,
            _ => SessionCleanupError::Profile(error),
        })
    }

    fn is_current_generation(&self, generation: u64) -> bool {
        self.account
            .as_ref()
            .is_some_and(|account| account.session_generation == generation)
    }

    async fn release_storage(&mut self) -> Result<Option<Profile>, RpcError> {
        self.pending_login = None;
        self.messaging = None;
        if let Some(storage) = self.storage.as_ref() {
            storage
                .client()
                .encryption()
                .wait_for_e2ee_initialization_tasks()
                .await;
            storage.pause().await.map_err(|_| STORAGE_ERROR)?;
        }
        Ok(self.storage.take().map(MatrixStorage::into_profile))
    }

    fn profile(&self) -> Result<Profile, ProfileError> {
        match &self.data_dir {
            Some(directory) => Profile::open(directory, &self.profile_id),
            None => Profile::from_env(&self.profile_id),
        }
    }

    pub(crate) fn secret_store_name(&self) -> &'static str {
        if cfg!(target_os = "macos") {
            return "macos-keychain";
        }
        self.secrets()
            .map_or("unsupported", SecretStore::capability_name)
    }

    fn secrets(&self) -> Result<&dyn SecretStore, RpcError> {
        self.secrets.as_deref().map_err(|error| *error)
    }

    fn storage(&self) -> Result<&MatrixStorage, RpcError> {
        self.storage.as_ref().ok_or(NO_SESSION)
    }

    fn client(&self) -> Result<&Client, RpcError> {
        self.account.as_ref().ok_or(NO_SESSION)?;
        Ok(self.storage()?.client())
    }

    pub(crate) async fn call(&mut self, method: &str, params: &Value, empty: bool) -> RpcResult {
        let result = match method {
            "auth.probe_homeserver" => auth::probe(required(params, "homeserverUrl", 8192)?).await,
            "auth.restore_session" if empty => {
                let result = self.restore().await;
                if result == Err(KEYRING_LOCKED)
                    && self.storage.is_none()
                    && matches!(self.logout, LogoutState::Idle)
                {
                    self.logout = LogoutState::RestoreLocked;
                }
                result
            }
            "auth.login" | "auth.register" => self.authenticate(method, params).await,
            "auth.logout" if empty => self.logout().await,
            "session.status" if empty => Ok(self.status().await),
            "devices.list" if empty => self.devices().await,
            "devices.confirm_password" => {
                self.device_operation(params, DeviceOperation::ConfirmPassword)
                    .await
            }
            "devices.delete" => {
                self.device_operation(params, DeviceOperation::DeleteWithPassword)
                    .await
            }
            "devices.retry_delete" => {
                self.device_operation(params, DeviceOperation::RetryWithSession)
                    .await
            }
            "business.getPublicKey" if empty => self.business_public_key().await,
            "business.signRegistrationChallenge" => self.sign_registration_challenge(params).await,
            "business.sign" => self.sign_business_request(params).await,
            method if files::METHODS.contains(&method) => {
                self.file_call(method, params, empty).await
            }
            "verification.request_self" if empty => self.request_self().await,
            "verification.accept"
            | "verification.start_sas"
            | "verification.confirm_sas"
            | "verification.mismatch_sas"
            | "verification.cancel" => {
                self.verification_action(method, required(params, "flowId", 512)?)
                    .await
            }
            "recovery.setup" | "recovery.reset_key" if empty => {
                self.reveal_recovery_key(method).await
            }
            "recovery.claim_one_time_key" => {
                self.reveal
                    .claim(required(params, "revealToken", 64)?)
                    .await
            }
            "recovery.recover_with_key" => self.recover(params).await,
            "recovery.reset_identity" => self.reset_identity(params).await,
            method if messaging::METHODS.contains(&method) => {
                self.messaging
                    .as_ref()
                    .ok_or(NO_SESSION)?
                    .call(method, params)
                    .await
            }
            _ => Err(INVALID_PARAMS),
        };
        if empty
            && matches!(method, "auth.restore_session" | "auth.logout")
            && matches!(self.logout, LogoutState::Pending(_))
            && matches!(result, Err(error) if !matches!(error, OUTPUT_STALLED | KEYRING_LOCKED | UNSUPPORTED_STORAGE))
        {
            return Err(LOGOUT_CLEANUP_PENDING);
        }
        result
    }

    async fn activate(
        &mut self,
        display_name: String,
        homeserver_url: String,
        is_first_device: bool,
        online: bool,
    ) -> RpcResult {
        let client = self.storage()?.client().clone();
        let meta = client.session_meta().ok_or(NO_SESSION)?;
        let mxid = meta.user_id.clone();
        let generation = self.runtime.start().await.map_err(|_| CRYPTO_ERROR)?;
        self.logout = LogoutState::Idle;
        let account = Arc::new(AccountIdentity {
            mxid: mxid.to_string(),
            device_id: meta.device_id.to_string(),
            display_name,
            homeserver_url,
            is_first_device,
            session_generation: generation,
            backup_error: AtomicBool::new(false),
            needs_validation: AtomicBool::new(!online),
        });
        let messaging = self.prepare_messaging(account.clone()).await?;
        let initial = account_status(&client, &account, online).await;
        self.events
            .send_bounded("event.session_changed", initial.clone())
            .await?;
        self.start_messaging(messaging.clone());
        self.install_verification_handler(&client, &mxid);
        self.runtime.spawn(
            generation,
            project_session(client.clone(), account, self.events.clone()),
        );
        self.runtime.spawn(
            generation,
            self.verification
                .clone()
                .project(self.events.clone(), generation),
        );
        self.runtime.spawn(generation, self.reveal.clone().expire());
        let revoked = self.revocations.0.clone();
        self.runtime.spawn(generation, async move {
            let settings = loop {
                match crate::matrix_transport::sdk_sync_settings(&client).await {
                    Ok(settings) => break settings,
                    Err(crate::matrix_transport::TransportError::InvalidRequest) => return,
                    Err(
                        crate::matrix_transport::TransportError::Unavailable
                        | crate::matrix_transport::TransportError::ResponseTooLarge,
                    ) => {
                        tokio::time::sleep(Duration::from_secs(2)).await;
                    }
                }
            };
            let _ = client
                .sync_with_result_callback(settings, |result| async {
                    if let Ok(sync) = result {
                        while messaging.record_sync_redactions(&sync.rooms).is_err() {
                            tokio::time::sleep(Duration::from_secs(2)).await;
                        }
                        messaging.ingest_sync(sync.to_device).await;
                        return Ok(LoopCtrl::Continue);
                    }
                    let rejected = result
                        .err()
                        .and_then(|error| auth::token_rejection(error.as_client_api_error()));
                    if rejected == Some(false) {
                        let _ = revoked.send(generation);
                    }
                    Ok(if rejected.is_some() {
                        LoopCtrl::Break
                    } else {
                        LoopCtrl::Continue
                    })
                })
                .await;
        });
        Ok(initial)
    }

    async fn status(&self) -> Value {
        match (self.client(), &self.account) {
            (Ok(client), Some(account)) => account_status(client, account, true).await,
            _ => Value::Null,
        }
    }

    async fn devices(&self) -> RpcResult {
        let client = self.client()?;
        let meta = client.session_meta().ok_or(NO_SESSION)?;
        let encryption = client.encryption();
        let response = client.devices().await.map_err(|_| MATRIX_ERROR)?;
        let mut devices = Vec::with_capacity(response.devices.len());
        for device in response.devices {
            let verified = encryption
                .get_device(&meta.user_id, &device.device_id)
                .await
                .map_err(|_| CRYPTO_ERROR)?
                .is_some_and(|device| device.is_cross_signed_by_owner());
            devices.push(json!({
                "deviceId": device.device_id,
                "displayName": device.display_name,
                "isCurrent": device.device_id == meta.device_id,
                "verified": verified,
                "lastSeenTs": device.last_seen_ts,
            }));
        }
        Ok(json!(devices))
    }

    async fn device_operation(&self, params: &Value, operation: DeviceOperation) -> RpcResult {
        if let Some(generation) = params.get("sessionGeneration")
            && !self.is_current_generation(generation.as_u64().ok_or(INVALID_PARAMS)?)
        {
            return Err(NO_SESSION);
        }
        let device: OwnedDeviceId = required(params, "deviceId", 255)?.into();
        let client = self.client()?;
        let meta = client.session_meta().ok_or(NO_SESSION)?;
        if device == meta.device_id {
            return Err(INVALID_PARAMS);
        }
        let auth = match operation {
            DeviceOperation::RetryWithSession => {
                if params.get("sessionGeneration").is_none() || params.get("password").is_some() {
                    return Err(INVALID_PARAMS);
                }
                None
            }
            DeviceOperation::ConfirmPassword | DeviceOperation::DeleteWithPassword => {
                let password = secret(params, "password")?;
                let auth = auth::device_deletion_auth(client, &password).await?;
                if matches!(operation, DeviceOperation::ConfirmPassword) {
                    return Ok(json!(true));
                }
                Some(auth)
            }
        };
        if let Err(error) = client.delete_devices(&[device], auth).await {
            if matches!(operation, DeviceOperation::RetryWithSession) {
                let challenge = error.as_uiaa_response().ok_or(MATRIX_ERROR)?;
                password_session(challenge)?;
                return Err(AUTH_ERROR);
            }
            return Err(auth::password_request_error(error));
        }
        self.events
            .send_bounded("event.devices_changed", json!({}))
            .await?;
        self.devices().await
    }
}

async fn project_session(client: Client, account: Arc<AccountIdentity>, events: Events) {
    use futures_util::StreamExt;

    let encryption = client.encryption();
    let mut devices = std::pin::pin!(
        futures_util::stream::iter(encryption.devices_stream().await.ok()).flatten()
    );
    let mut verification = std::pin::pin!(encryption.verification_state());
    let mut backups = std::pin::pin!(encryption.backups().state_stream());
    let mut recovery = std::pin::pin!(encryption.recovery().state_stream());
    let mut latest = Value::Null;
    loop {
        let device_update = tokio::select! {
            Some(_) = devices.next() => true,
            Some(_) = verification.next() => false,
            Some(_) = backups.next() => false,
            Some(_) = recovery.next() => false,
            else => break,
        };
        if device_update {
            events.send("event.devices_changed", json!({})).await;
        }
        let current = account_status(&client, &account, true).await;
        if latest["backupState"] != current["backupState"] {
            events
                .send(
                    "event.backup_state_changed",
                    json!({"backupState": current["backupState"], "sessionGeneration": account.session_generation}),
                )
                .await;
        }
        if latest != current {
            events.send("event.session_changed", current.clone()).await;
            latest = current;
        }
    }
}

async fn account_status(client: &Client, account: &AccountIdentity, fetch_backup: bool) -> Value {
    let encryption = client.encryption();
    let recovery = encryption.recovery().state();
    let backups = encryption.backups();
    let backup = if account.backup_error.load(Ordering::Relaxed) {
        "error"
    } else {
        match backups.state() {
            BackupState::Creating
            | BackupState::Enabling
            | BackupState::Resuming
            | BackupState::Downloading => "enabling",
            BackupState::Enabled => "enabled",
            BackupState::Unknown if fetch_backup => match backups.fetch_exists_on_server().await {
                Ok(true) => "incomplete",
                Ok(false) => "disabled",
                Err(_) => "error",
            },
            BackupState::Unknown => "error",
            _ => "disabled",
        }
    };
    let recovery = match recovery {
        RecoveryState::Enabled => "enabled",
        RecoveryState::Incomplete => "incomplete",
        RecoveryState::Disabled => "disabled",
        RecoveryState::Unknown => "unknown",
    };
    let verified = encryption.verification_state().get() == VerificationState::Verified;
    let cross_signing_ready = if let Some(user) = client.user_id() {
        encryption
            .get_user_identity(user)
            .await
            .is_ok_and(|identity| identity.is_some())
    } else {
        false
    };
    let mut status = json!(account);
    status["crossSigningReady"] = json!(cross_signing_ready);
    status["verificationState"] = json!(if verified { "verified" } else { "unverified" });
    status["recoveryState"] = json!(recovery);
    status["backupState"] = json!(backup);
    status["needsRecoveryPrompt"] = json!(account.is_first_device && recovery != "enabled");
    status
}

fn required<'a>(params: &'a Value, field: &str, limit: usize) -> Result<&'a str, RpcError> {
    params
        .get(field)
        .and_then(Value::as_str)
        .filter(|value| !value.is_empty() && value.len() <= limit)
        .ok_or(INVALID_PARAMS)
}

fn optional<'a>(params: &'a Value, field: &str, limit: usize) -> Result<&'a str, RpcError> {
    match params.get(field) {
        None => Ok(""),
        Some(value) => value
            .as_str()
            .filter(|value| value.len() <= limit)
            .ok_or(INVALID_PARAMS),
    }
}

fn secret(params: &Value, field: &str) -> Result<Zeroizing<String>, RpcError> {
    Ok(Zeroizing::new(required(params, field, 4096)?.to_owned()))
}

fn password_auth(
    client: &Client,
    challenge: &uiaa::UiaaInfo,
    password: &str,
) -> Result<uiaa::AuthData, RpcError> {
    direct_password_auth(client, password, Some(password_session(challenge)?))
}

fn password_session(challenge: &uiaa::UiaaInfo) -> Result<&str, RpcError> {
    if challenge.completed.contains(&uiaa::AuthType::Password)
        || challenge.auth_error.is_some()
        || !challenge
            .flows
            .iter()
            .any(|flow| flow.stages == [uiaa::AuthType::Password])
    {
        return Err(UNSUPPORTED_AUTH);
    }
    challenge
        .session
        .as_deref()
        .filter(|session| !session.is_empty())
        .ok_or(UNSUPPORTED_AUTH)
}

fn direct_password_auth(
    client: &Client,
    password: &str,
    session: Option<&str>,
) -> Result<uiaa::AuthData, RpcError> {
    let user = client.user_id().ok_or(NO_SESSION)?;
    let mut auth = uiaa::Password::new(
        uiaa::UserIdentifier::Matrix(uiaa::MatrixUserIdentifier::new(user.to_string())),
        password.to_owned(),
    );
    auth.session = session.map(str::to_owned);
    Ok(uiaa::AuthData::Password(auth))
}

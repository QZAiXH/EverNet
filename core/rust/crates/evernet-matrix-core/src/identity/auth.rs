use matrix_sdk::ruma::api::error::ErrorKind;
use matrix_sdk::{
    Client, HttpError, SessionMeta,
    authentication::{SessionTokens, matrix::MatrixSession as SdkSession},
    config::RequestConfig,
    deserialized_responses::ProcessedToDeviceEvent,
    ruma::{
        UserId,
        api::client::{account::register, uiaa},
    },
};

use super::*;
use crate::{
    diagnostics::{Event, Span, Stage},
    network::parse_homeserver_url,
    profile::ProfileMetadata,
    secrets::{MatrixSession, SecretError},
    storage::StorageError,
};

const KEYCHAIN_AVAILABILITY_PROBE: &str = "evernet:unwritten-keychain-availability-probe";

pub(super) async fn probe(homeserver: &str) -> RpcResult {
    Span::start(Event::Probe, Stage::Operation)
        .rpc(probe_inner(homeserver))
        .await
}

async fn probe_inner(homeserver: &str) -> RpcResult {
    let url = parse_homeserver_url(homeserver).map_err(|_| INVALID_PARAMS)?;
    if !crate::matrix_transport::valid_base(&url) {
        return Err(INVALID_PARAMS);
    }
    let (gateway, url, http) =
        crate::matrix_transport::Gateway::start(url).map_err(|_| MATRIX_ERROR)?;
    // Keep all SDK exits inside the client scope so even a failed versions
    // request drops its client before the gateway drains accepted replies.
    let result = probe_via_gateway(url, http).await;
    gateway.finish_probe().await;
    result
}

async fn probe_via_gateway(url: reqwest::Url, http: reqwest::Client) -> RpcResult {
    let client = Span::start(Event::Probe, Stage::ClientBuild)
        .rpc(async {
            Client::builder()
                .homeserver_url(url)
                .http_client(http)
                .disable_well_known_lookup(true)
                .request_config(
                    RequestConfig::new()
                        .timeout(Duration::from_secs(5))
                        .disable_retry(),
                )
                .build()
                .await
                .map_err(|_| MATRIX_ERROR)
        })
        .await?;
    Span::start(Event::Probe, Stage::VersionsRequest)
        .rpc(async { client.server_versions().await.map_err(|_| MATRIX_ERROR) })
        .await?;
    Span::start(Event::Probe, Stage::RegisterRequest)
        .rpc(probe_registration(&client))
        .await
}

async fn probe_registration(client: &Client) -> RpcResult {
    let mut request = register::v3::Request::new();
    request.inhibit_login = true;
    request.auth = Some(uiaa::AuthData::fallback_acknowledgement(String::new()));
    let (mode, stages) = match client.send(request).await {
        Ok(_) => return Err(UNSUPPORTED_AUTH),
        Err(error) => match error.as_uiaa_response() {
            Some(challenge) => {
                let stages = challenge
                    .flows
                    .iter()
                    .map(|flow| flow.stages.clone())
                    .collect::<Vec<_>>();
                let mode = if registration_flow(challenge, false).is_some() {
                    "open"
                } else if registration_flow(challenge, true).is_some() {
                    "token"
                } else {
                    "disabled"
                };
                (mode, stages)
            }
            None if matches!(error.client_api_error_kind(), Some(ErrorKind::Forbidden)) => {
                ("disabled", Vec::new())
            }
            None => return Err(MATRIX_ERROR),
        },
    };
    Ok(json!({"registrationMode": mode, "uiaaStages": stages}))
}

// Until the keyring accepts the session, the authenticated SDK client owns
// the tokens. Keep only the inputs needed to finish activation after unlock.
pub(super) struct PendingLogin {
    display_name: String,
    homeserver: String,
    first: bool,
    to_device: Vec<ProcessedToDeviceEvent>,
}

impl MatrixService {
    pub(super) async fn authenticate(&mut self, method: &str, params: &Value) -> RpcResult {
        if self.storage.is_some() || matches!(self.logout, LogoutState::Pending(_)) {
            return Err(SESSION_EXISTS);
        }
        let homeserver = required(params, "homeserverUrl", 8192)?;
        parse_homeserver_url(homeserver).map_err(|_| INVALID_PARAMS)?;
        let username = required(params, "username", 512)?;
        let password = secret(params, "password")?;
        let display_name = optional(params, "displayName", 512)?;
        let registration_token =
            Zeroizing::new(optional(params, "registrationToken", 4096)?.to_owned());
        self.secrets()?;
        let mut profile = self.profile().map_err(|_| STORAGE_ERROR)?;
        if profile.logout_pending().map_err(|_| STORAGE_ERROR)? {
            profile = self.resume_profile_cleanup(profile).await?;
        }
        let secrets = self.secrets()?;
        if profile
            .load_session(secrets)
            .map_err(secret_error)?
            .is_some()
        {
            return Err(SESSION_EXISTS);
        }
        if profile.store_directory().exists()
            || profile
                .load_metadata()
                .map_err(|_| STORAGE_ERROR)?
                .is_some()
        {
            profile.clear(secrets).await.map_err(profile_error)?;
        }
        self.storage = Some(
            MatrixStorage::open(profile, homeserver, secrets)
                .await
                .map_err(storage_error)?,
        );
        let result = self
            .establish(
                method,
                username,
                &password,
                display_name,
                &registration_token,
                homeserver,
            )
            .await;
        if !matches!(result, Ok(_) | Err(OUTPUT_STALLED | KEYRING_LOCKED)) {
            if let Ok(storage) = self.storage() {
                let client = storage.client();
                if client.user_id().is_some() {
                    let _ = client.logout().await;
                }
            }
            if let Some(profile) = self.release_storage().await? {
                // Activation can fail after save_session. Keep the pending marker
                // and ownership across cancellation, even during SQLite teardown.
                let previous = std::mem::replace(&mut self.logout, LogoutState::Idle);
                self.resume_profile_cleanup(profile).await?;
                self.logout = previous;
            }
        }
        result
    }

    async fn establish(
        &mut self,
        method: &str,
        username: &str,
        password: &str,
        display_name: &str,
        registration_token: &str,
        homeserver: &str,
    ) -> RpcResult {
        let storage = self.storage()?;
        let client = storage.client();
        if method == "auth.register" {
            register(client, username, password, registration_token).await?;
        } else {
            client
                .matrix_auth()
                .login_username(username, password)
                .send()
                .await
                .map_err(|_| AUTH_ERROR)?;
        }
        storage.messaging_olm().await.ok_or(CRYPTO_ERROR)?;
        let settings = crate::matrix_transport::sdk_sync_settings(client)
            .await
            .map_err(|_| MATRIX_ERROR)?;
        let initial_sync = client
            .sync_once(settings.timeout(Duration::ZERO))
            .await
            .map_err(|_| MATRIX_ERROR)?;
        let first = initialize_identity(client, password).await?;
        if method == "auth.register" && !display_name.is_empty() {
            client
                .account()
                .set_display_name(Some(display_name))
                .await
                .map_err(|_| MATRIX_ERROR)?;
        }
        let meta = client.session_meta().ok_or(AUTH_ERROR)?;
        let display_name = current_display_name(client).await;
        client
            .state_store()
            .set_custom_value(FIRST_DEVICE_KEY, vec![u8::from(first)])
            .await
            .map_err(|_| STORAGE_ERROR)?;
        storage
            .profile()
            .save_metadata(&ProfileMetadata {
                profile_id: self.profile_id.clone(),
                homeserver_url: homeserver.to_owned(),
                mxid: meta.user_id.to_string(),
                device_id: meta.device_id.to_string(),
            })
            .map_err(|_| STORAGE_ERROR)?;
        self.pending_login = Some(PendingLogin {
            display_name,
            homeserver: homeserver.to_owned(),
            first,
            to_device: initial_sync.to_device,
        });
        self.logout = LogoutState::Idle;
        self.finish_login().await
    }

    async fn finish_login(&mut self) -> RpcResult {
        let storage = self.storage()?;
        let client = storage.client();
        let sdk_session = client.matrix_auth().session().ok_or(AUTH_ERROR)?;
        let session = MatrixSession {
            access_token: Zeroizing::new(sdk_session.tokens.access_token),
            refresh_token: sdk_session.tokens.refresh_token.map(Zeroizing::new),
            user_id: sdk_session.meta.user_id.to_string(),
            device_id: sdk_session.meta.device_id.to_string(),
        };
        storage
            .profile()
            .save_session(self.secrets()?, &session)
            .map_err(secret_error)?;
        drop(session);
        // A successful keyring write can still be followed by a failed
        // messaging startup. Keep the initial sync available for the retry.
        let login = self.pending_login.as_ref().ok_or(NO_SESSION)?;
        let result = self
            .activate(
                login.display_name.clone(),
                login.homeserver.clone(),
                login.first,
                true,
            )
            .await?;
        let login = self.pending_login.take().ok_or(NO_SESSION)?;
        self.messaging
            .as_ref()
            .ok_or(NO_SESSION)?
            .ingest_sync(login.to_device)
            .await;
        Ok(result)
    }

    pub(super) async fn restore(&mut self) -> RpcResult {
        Span::start(Event::Restore, Stage::Operation)
            .rpc(self.restore_inner())
            .await
    }

    async fn restore_inner(&mut self) -> RpcResult {
        if self.pending_login.is_some() {
            return self.finish_login().await;
        }
        if let Some(account) = &self.account {
            if account.needs_validation.load(Ordering::Relaxed) {
                match Span::start(Event::Restore, Stage::SessionCheck)
                    .rpc(async { check_session(self.client()?).await })
                    .await
                {
                    Ok(SessionCheck::Verified) => {
                        account.needs_validation.store(false, Ordering::Relaxed);
                    }
                    Ok(SessionCheck::Unavailable) => {
                        return Ok(account_status(self.client()?, account, false).await);
                    }
                    Ok(SessionCheck::Revoked) => {
                        self.end_session().await?;
                        return Ok(Value::Null);
                    }
                    Err(error) => {
                        let generation = account.session_generation;
                        let closed = self.close().await;
                        self.announce_session_end(generation).await?;
                        closed?;
                        return Err(error);
                    }
                }
            }
            return Ok(self.status().await);
        }
        if matches!(self.logout, LogoutState::Pending(_)) {
            self.clean_logged_out_profile().await?;
            return Ok(Value::Null);
        }
        let Some((sdk_session, homeserver)) = Span::start(Event::Restore, Stage::StorageOpen)
            .rpc(self.open_saved_session())
            .await?
        else {
            return Ok(Value::Null);
        };
        let result = self.resume(sdk_session, homeserver).await;
        if result.is_err()
            && result != Err(OUTPUT_STALLED)
            && !matches!(self.logout, LogoutState::Pending(_))
        {
            self.release_storage().await?;
        }
        result
    }

    async fn open_saved_session(&mut self) -> Result<Option<(SdkSession, String)>, RpcError> {
        let secrets = self.secrets()?;
        let profile = self.profile().map_err(|error| match error {
            ProfileError::MissingDataDirectory | ProfileError::Directory(_) => secrets
                .get_secret(KEYCHAIN_AVAILABILITY_PROBE)
                .err()
                .map_or(STORAGE_ERROR, secret_error),
            _ => STORAGE_ERROR,
        })?;
        if profile.logout_pending().map_err(|_| STORAGE_ERROR)? {
            self.resume_profile_cleanup(profile).await?;
            return Ok(None);
        }
        let Some(session) = profile.load_session(secrets).map_err(secret_error)? else {
            return Ok(None);
        };
        let meta = profile
            .load_metadata()
            .map_err(|_| STORAGE_ERROR)?
            .ok_or(STORAGE_ERROR)?;
        if session.user_id != meta.mxid || session.device_id != meta.device_id {
            return Err(STORAGE_ERROR);
        }
        let sdk_session = SdkSession {
            meta: SessionMeta {
                user_id: UserId::parse(&session.user_id).map_err(|_| STORAGE_ERROR)?,
                device_id: session.device_id.into(),
            },
            tokens: SessionTokens {
                access_token: session.access_token.to_string(),
                refresh_token: session.refresh_token.as_deref().cloned(),
            },
        };
        self.storage = Some(
            MatrixStorage::open(profile, &meta.homeserver_url, secrets)
                .await
                .map_err(storage_error)?,
        );
        Ok(Some((sdk_session, meta.homeserver_url)))
    }

    async fn resume(&mut self, sdk_session: SdkSession, homeserver: String) -> RpcResult {
        let client = self.storage()?.client();
        client
            .restore_session(sdk_session)
            .await
            .map_err(|_| STORAGE_ERROR)?;
        let online = match Span::start(Event::Restore, Stage::SessionCheck)
            .rpc(check_session(client))
            .await?
        {
            SessionCheck::Verified => true,
            SessionCheck::Unavailable => false,
            SessionCheck::Revoked => {
                self.clean_logged_out_profile().await?;
                return Ok(Value::Null);
            }
        };
        let first = client
            .state_store()
            .get_custom_value(FIRST_DEVICE_KEY)
            .await
            .map_err(|_| STORAGE_ERROR)?
            .as_deref()
            == Some(&[1]);
        let display_name = if online {
            current_display_name(client).await
        } else {
            client
                .user_id()
                .ok_or(STORAGE_ERROR)?
                .localpart()
                .to_owned()
        };
        self.activate(display_name, homeserver, first, online).await
    }

    pub(super) async fn logout(&mut self) -> RpcResult {
        Span::start(Event::Logout, Stage::Operation)
            .rpc(self.logout_inner())
            .await
    }

    async fn logout_inner(&mut self) -> RpcResult {
        if matches!(self.logout, LogoutState::RestoreLocked) {
            // Prefer remote logout if the keyring has become accessible since startup.
            match self.restore().await {
                Err(KEYRING_LOCKED) => {
                    let profile = self.profile().map_err(|_| STORAGE_ERROR)?;
                    profile.mark_logout_pending().map_err(|_| STORAGE_ERROR)?;
                    self.cleanup_profile = Some(profile);
                    return match self.clean_logged_out_profile().await {
                        Err(KEYRING_LOCKED) => Err(LOGOUT_CLEANUP_PENDING),
                        result => result.map(|_| json!({"loggedOut": true})),
                    };
                }
                Err(error) => return Err(error),
                Ok(Value::Null) => return Ok(json!({"loggedOut": true})),
                Ok(_) => {}
            }
        }
        match self.logout {
            LogoutState::Idle if self.pending_login.is_some() => {
                logout_remote(self.storage()?.client()).await?;
            }
            LogoutState::Idle | LogoutState::RestoreLocked => logout_remote(self.client()?).await?,
            LogoutState::Pending(_) => {}
            LogoutState::Complete => return Ok(json!({"loggedOut": true})),
        }
        self.end_session().await?;
        Ok(json!({"loggedOut": true}))
    }

    pub(super) async fn end_session(&mut self) -> Result<(), RpcError> {
        let generation = self
            .account
            .as_ref()
            .map(|account| account.session_generation);
        let result = self.clean_logged_out_profile().await;
        if let Some(generation) = generation {
            self.announce_session_end(generation).await?;
        }
        result
    }

    async fn announce_session_end(&self, generation: u64) -> Result<(), RpcError> {
        self.events
            .send_bounded(
                "event.session_changed",
                json!({
                    "sessionGeneration": generation,
                    "loggedOut": true,
                    "cleanupPending": matches!(self.logout, LogoutState::Pending(_)),
                }),
            )
            .await
    }

    pub(super) async fn clean_logged_out_profile(&mut self) -> Result<(), RpcError> {
        self.logout = LogoutState::Pending(Instant::now() + Duration::from_secs(1));
        self.account = None;
        if let Some(storage) = &self.storage {
            let _ = storage.profile().mark_logout_pending();
        }
        self.reveal.clear().await;
        let stopped = self.runtime.shutdown().await.map_err(|_| CRYPTO_ERROR);
        self.verification.clear().await;
        if let Some(profile) = self.release_storage().await? {
            self.cleanup_profile = Some(profile);
        }
        self.clear_pending_profile().await?;
        stopped
    }

    async fn resume_profile_cleanup(&mut self, profile: Profile) -> Result<Profile, RpcError> {
        self.logout = LogoutState::Pending(Instant::now());
        self.cleanup_profile = Some(profile);
        self.clear_pending_profile().await
    }

    async fn clear_pending_profile(&mut self) -> Result<Profile, RpcError> {
        Span::start(Event::Logout, Stage::ProfileCleanup)
            .rpc(self.clear_pending_profile_inner())
            .await
    }

    async fn clear_pending_profile_inner(&mut self) -> Result<Profile, RpcError> {
        let profile = self.cleanup_profile.as_ref().ok_or(STORAGE_ERROR)?;
        let secrets = self.secrets()?;
        profile.mark_logout_pending().map_err(|_| STORAGE_ERROR)?;
        profile.clear(secrets).await.map_err(profile_error)?;
        self.logout = LogoutState::Complete;
        self.cleanup_profile.take().ok_or(STORAGE_ERROR)
    }
}

fn storage_error(error: StorageError) -> RpcError {
    match error {
        StorageError::Profile(error) => profile_error(error),
        _ => STORAGE_ERROR,
    }
}

fn profile_error(error: ProfileError) -> RpcError {
    match error {
        ProfileError::Secret(error) => secret_error(error),
        _ => STORAGE_ERROR,
    }
}

fn secret_error(error: SecretError) -> RpcError {
    // The verify-s1 keychain also passes raw OSStatus values through this boundary.
    let error = match error {
        SecretError::Keychain(status) => SecretError::from_keychain_status(status),
        other => other,
    };
    match error {
        SecretError::KeyringLocked => KEYRING_LOCKED,
        SecretError::UnsupportedPlatform => UNSUPPORTED_STORAGE,
        _ => STORAGE_ERROR,
    }
}

async fn logout_remote(client: &Client) -> Result<(), RpcError> {
    Span::start(Event::Logout, Stage::RemoteLogout)
        .rpc(async {
            match client.logout().await {
                Ok(()) => Ok(()),
                Err(error) => match token_rejection(error.as_client_api_error()) {
                    Some(false) => Ok(()),
                    Some(true) => Err(AUTH_ERROR),
                    None => Err(MATRIX_ERROR),
                },
            }
        })
        .await
}

pub(super) fn token_rejection(
    response: Option<&matrix_sdk::ruma::api::error::Error>,
) -> Option<bool> {
    let response = response?;
    if response.status_code == reqwest::StatusCode::UNAUTHORIZED
        && let Some(ErrorKind::UnknownToken(data)) = response.error_kind()
    {
        return Some(data.soft_logout);
    }
    None
}

pub(super) fn password_request_error(error: HttpError) -> RpcError {
    if error.as_uiaa_response().is_some()
        || matches!(error.client_api_error_kind(), Some(ErrorKind::Forbidden))
    {
        AUTH_ERROR
    } else {
        MATRIX_ERROR
    }
}

pub(super) fn password_challenge(error: &HttpError) -> Result<&uiaa::UiaaInfo, RpcError> {
    match error.as_uiaa_response() {
        Some(challenge) => Ok(challenge),
        None if temporarily_unavailable(error) => Err(MATRIX_ERROR),
        None => Err(UNSUPPORTED_AUTH),
    }
}

pub(super) async fn device_deletion_auth(
    client: &Client,
    password: &str,
) -> Result<uiaa::AuthData, RpcError> {
    let probe = client
        .delete_devices(&[], None)
        .await
        .err()
        .ok_or(UNSUPPORTED_AUTH)?;
    let auth = password_auth(client, password_challenge(&probe)?, password)?;
    client
        .delete_devices(&[], Some(auth))
        .await
        .map_err(password_request_error)?;

    let fresh_probe = client
        .delete_devices(&[], None)
        .await
        .err()
        .ok_or(UNSUPPORTED_AUTH)?;
    password_auth(client, password_challenge(&fresh_probe)?, password)?;
    direct_password_auth(client, password, None)
}

pub(super) enum SessionCheck {
    Verified,
    Unavailable,
    Revoked,
}

pub(super) async fn check_session(client: &Client) -> Result<SessionCheck, RpcError> {
    match client.whoami().await {
        Ok(user)
            if Some(user.user_id.as_ref()) == client.user_id()
                && user.device_id.as_deref() == client.device_id() =>
        {
            Ok(SessionCheck::Verified)
        }
        Ok(_) => Err(AUTH_ERROR),
        Err(error) => match token_rejection(error.as_client_api_error()) {
            Some(true) => Err(AUTH_ERROR),
            Some(false) => Ok(SessionCheck::Revoked),
            None if temporarily_unavailable(&error) => Ok(SessionCheck::Unavailable),
            None => Err(MATRIX_ERROR),
        },
    }
}

fn temporarily_unavailable(error: &HttpError) -> bool {
    error
        .as_client_api_error()
        .is_some_and(|response| response.status_code.is_server_error())
        || matches!(error, HttpError::Reqwest(cause) if cause.is_connect()
            || cause.is_timeout() || cause.is_body() || cause.is_request() && !cause.is_redirect())
}

async fn current_display_name(client: &Client) -> String {
    client
        .account()
        .get_display_name()
        .await
        .ok()
        .flatten()
        .filter(|name| !name.is_empty())
        .or_else(|| client.user_id().map(|user| user.localpart().to_owned()))
        .unwrap_or_default()
}

async fn initialize_identity(client: &Client, password: &str) -> Result<bool, RpcError> {
    let encryption = client.encryption();
    let user = client.user_id().ok_or(NO_SESSION)?;
    if encryption
        .request_user_identity(user)
        .await
        .map_err(|_| CRYPTO_ERROR)?
        .is_some()
    {
        return Ok(false);
    }
    if let Err(error) = encryption.bootstrap_cross_signing_if_needed(None).await {
        let challenge = error.as_uiaa_response().ok_or(CRYPTO_ERROR)?;
        let auth = password_auth(client, challenge, password)?;
        if encryption
            .request_user_identity(user)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .is_some()
        {
            return Ok(false);
        }
        encryption
            .bootstrap_cross_signing(Some(auth))
            .await
            .map_err(|_| AUTH_ERROR)?;
    }
    Ok(true)
}

fn registration_flow(challenge: &uiaa::UiaaInfo, has_token: bool) -> Option<&uiaa::AuthFlow> {
    challenge
        .flows
        .iter()
        .filter(|flow| {
            !flow.stages.is_empty()
                && flow.stages.iter().all(|stage| match stage {
                    uiaa::AuthType::Dummy => true,
                    uiaa::AuthType::RegistrationToken => has_token,
                    _ => false,
                })
        })
        .min_by_key(|flow| {
            (
                flow.stages.contains(&uiaa::AuthType::RegistrationToken),
                flow.stages.len(),
            )
        })
}

async fn register(
    client: &Client,
    username: &str,
    password: &str,
    token: &str,
) -> Result<(), RpcError> {
    let mut auth = None;
    let mut stage_sent = None;
    let mut session_id = None;
    for _ in 0..3 {
        let mut request = register::v3::Request::new();
        request.username = Some(username.to_owned());
        request.password = Some(password.to_owned());
        request.auth = auth.take();
        let result = client.matrix_auth().register(request).await;
        let Err(error) = result else {
            return client.user_id().map(|_| ()).ok_or(AUTH_ERROR);
        };
        let challenge = match error.as_uiaa_response() {
            Some(challenge) => challenge,
            None if stage_sent.is_none()
                && matches!(error.client_api_error_kind(), Some(ErrorKind::Forbidden)) =>
            {
                return Err(REGISTRATION_DISABLED);
            }
            None => return Err(AUTH_ERROR),
        };
        let session = challenge.session.clone().ok_or(UNSUPPORTED_AUTH)?;
        if session_id
            .as_ref()
            .is_some_and(|previous| previous != &session)
            || stage_sent
                .as_ref()
                .is_some_and(|stage| !challenge.completed.contains(stage))
        {
            return Err(AUTH_ERROR);
        }
        session_id = Some(session.clone());
        let flow = registration_flow(challenge, !token.is_empty()).ok_or_else(|| {
            if token.is_empty() && registration_flow(challenge, true).is_some() {
                REGISTRATION_TOKEN_REQUIRED
            } else {
                UNSUPPORTED_AUTH
            }
        })?;
        let stage = flow
            .stages
            .iter()
            .find(|stage| !challenge.completed.contains(stage))
            .ok_or(AUTH_ERROR)?;
        auth = Some(match stage {
            uiaa::AuthType::RegistrationToken => {
                let mut data = uiaa::RegistrationToken::new(token.to_owned());
                data.session = Some(session);
                uiaa::AuthData::RegistrationToken(data)
            }
            uiaa::AuthType::Dummy => {
                let mut data = uiaa::Dummy::new();
                data.session = Some(session);
                uiaa::AuthData::Dummy(data)
            }
            _ => return Err(UNSUPPORTED_AUTH),
        });
        stage_sent = Some(stage.clone());
    }
    Err(AUTH_ERROR)
}

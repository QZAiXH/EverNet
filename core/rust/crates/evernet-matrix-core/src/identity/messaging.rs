mod contacts;
mod sending;
mod timeline;

use std::{
    collections::BTreeMap,
    sync::{
        Arc, Mutex, Weak,
        atomic::{AtomicU64, Ordering},
    },
};

use matrix_sdk::{
    Client,
    ruma::{OwnedRoomId, OwnedUserId, RoomId},
};
use matrix_sdk_crypto::OlmMachine;
use reqwest::Method;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::sync::Mutex as AsyncMutex;

use super::{AccountIdentity, CRYPTO_ERROR, MATRIX_ERROR, MatrixService, STORAGE_ERROR, auth};
use crate::{
    INVALID_PARAMS, RpcError, RpcResult,
    local::{LocalError, LocalStore, Scope},
    matrix_transport::{self, is_event},
};

pub(crate) const METHODS: &[&str] = &[
    "matrix.capabilities",
    "contact.card",
    "contact.inspect",
    "contact.verify",
    "rooms.list",
    "room.members",
    "room.invites",
    "room.create",
    "room.invite",
    "room.accept",
    "room.decline",
    "room.leave",
    "room.kick",
    "room.revoke_invite",
    "room.confirm_members",
    "room.read_markers",
    "room.timeline",
    "room.clear_local",
    "room.restore_local",
    "message.enqueue",
    "message.list",
    "message.status",
    "message.retry",
    "message.cancel",
];

const ADMISSION_REQUIRED: RpcError = (-32016, "Controlled Matrix room admission is unavailable");
const TRUST_REQUIRED: RpcError = (-32017, "Matrix identity or device requires verification");
const OPERATION_CONFLICT: RpcError = (-32018, "Matrix operation conflicts with its stored state");
const OPERATION_MISSING: RpcError = (-32019, "Matrix operation is unavailable");
const TIMELINE_UNPROVEN: RpcError = (-32020, "Matrix timeline could not be verified");
const STALE_SESSION: RpcError = (-32021, "Matrix session generation has changed");

type RoomAdmissionLocks = BTreeMap<OwnedRoomId, Weak<AsyncMutex<()>>>;

#[derive(Clone)]
pub(super) struct Messaging {
    client: Client,
    olm: OlmMachine,
    local: Arc<LocalStore>,
    account: Arc<AccountIdentity>,
    generation: u64,
    revision: Arc<AtomicU64>,
    wake: Arc<tokio::sync::Notify>,
    cursors: Arc<Mutex<timeline::Cursors>>,
    rotations: Arc<Mutex<BTreeMap<OwnedRoomId, (String, String)>>>,
    sending: Arc<AsyncMutex<()>>,
    admission_locks: Arc<Mutex<RoomAdmissionLocks>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RoomParam {
    room_id: OwnedRoomId,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct MemberParam {
    room_id: OwnedRoomId,
    #[serde(rename = "mxid")]
    user_id: OwnedUserId,
    departure_id: Option<String>,
    invite_event_id: Option<String>,
    join_event_id: Option<String>,
    binding_id: Option<String>,
    membership_id: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct MembershipParam {
    room_id: OwnedRoomId,
    departure_id: Option<String>,
    invite_event_id: Option<String>,
    join_event_id: Option<String>,
    binding_id: Option<String>,
    membership_id: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CreateRoom {
    name: Option<String>,
    direct_user: Option<OwnedUserId>,
    space_id: Option<String>,
    owner_credential: Option<String>,
}

#[derive(Deserialize)]
struct Admission {
    room_id: OwnedRoomId,
    generation: String,
    frozen: bool,
    #[serde(default)]
    departure_ids: Vec<String>,
    encrypted: bool,
    owner: OwnedUserId,
    permissions: RoomPermissions,
    history_visibility: String,
    #[serde(flatten)]
    kind: RoomKind,
    joined: std::collections::BTreeMap<OwnedUserId, Member>,
    invited: std::collections::BTreeMap<OwnedUserId, Invite>,
}

impl Admission {
    fn matches_send_state(&self, current: &Admission) -> bool {
        !current.frozen
            && current.generation == self.generation
            && current.joined == self.joined
            && current.owner == self.owner
            && current.kind == self.kind
            && current.permissions == self.permissions
    }
}

#[derive(Deserialize, PartialEq, Eq)]
struct RoomPermissions {
    can_invite: bool,
    can_kick: bool,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
enum RoomKind {
    Dm {
        direct_invitee_mxid: OwnedUserId,
    },
    TemporaryGroup,
    SpaceRoom {
        space_id: String,
        binding_id: String,
    },
}

impl RoomKind {
    fn binding_id(&self) -> Option<&str> {
        match self {
            Self::SpaceRoom { binding_id, .. } => Some(binding_id),
            _ => None,
        }
    }
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
struct Member {
    join_event_id: String,
    invite_event_id: Option<String>,
    invite_roots: Option<InviteRoots>,
}

#[derive(Clone, Deserialize, Serialize, PartialEq, Eq)]
struct InviteRoots {
    inviter: String,
    invitee: String,
}

#[derive(Clone, Deserialize, PartialEq, Eq)]
struct Invite {
    invite_event_id: String,
    inviter: OwnedUserId,
    inviter_fingerprint: String,
    invitee_fingerprint: String,
}

impl MatrixService {
    pub(super) async fn prepare_messaging(
        &self,
        account: Arc<AccountIdentity>,
    ) -> Result<Messaging, RpcError> {
        let storage = self.storage()?;
        let olm = storage.messaging_olm().await.ok_or(CRYPTO_ERROR)?;
        Ok(Messaging {
            client: storage.client().clone(),
            olm,
            local: storage.shared_local(),
            generation: account.session_generation,
            account,
            revision: Arc::new(AtomicU64::new(0)),
            wake: Default::default(),
            cursors: Default::default(),
            rotations: Default::default(),
            sending: Default::default(),
            admission_locks: Default::default(),
        })
    }

    pub(super) fn start_messaging(&mut self, messaging: Messaging) {
        self.runtime
            .spawn(messaging.generation, messaging.clone().run());
        self.account = Some(messaging.account.clone());
        self.messaging = Some(messaging);
    }
}

impl Messaging {
    pub(in crate::identity) async fn file_peer_device(
        &self,
        user: &matrix_sdk::ruma::UserId,
        device: &matrix_sdk::ruma::DeviceId,
    ) -> Result<(String, String), RpcError> {
        let peer = if user == self.olm.user_id() {
            self.own_peer().await?
        } else {
            self.trusted_peer(user).await?
        };
        let key = peer.devices.get(device).ok_or(TRUST_REQUIRED)?;
        Ok((key.ed.clone(), peer.fingerprint))
    }

    pub(super) async fn call(&self, method: &str, params: &Value) -> RpcResult {
        let mut params = params.as_object().cloned().ok_or(INVALID_PARAMS)?;
        if params
            .remove("session_generation")
            .and_then(|value| value.as_u64())
            != Some(self.generation)
        {
            return Err(STALE_SESSION);
        }
        let params = crate::SensitiveJson(Value::Object(params));
        let params = &params.0;
        let result = match method {
            "matrix.capabilities" if params.as_object().is_some_and(|params| params.is_empty()) => {
                self.capabilities().await
            }
            "contact.card" if params.as_object().is_some_and(|params| params.is_empty()) => {
                self.contact_card().await
            }
            "contact.inspect" => self.contact_inspect(parse(params)?).await,
            "contact.verify" => self.contact_verify(parse(params)?).await,
            "rooms.list" => self.rooms(parse(params)?).await,
            "room.members" => self.room_members(parse(params)?).await,
            "room.invites" => self.room_invites(parse(params)?).await,
            "room.create" => self.create(parse(params)?).await,
            "room.invite" | "room.kick" | "room.revoke_invite" => {
                self.change_member(method, parse(params)?).await
            }
            "room.accept" | "room.decline" | "room.leave" => {
                self.change_own_membership(method, parse(params)?).await
            }
            "room.confirm_members" => {
                let params: RoomParam = parse(params)?;
                self.confirm_members(&params.room_id).await
            }
            "room.read_markers" => self.read_markers(parse(params)?).await,
            "room.timeline" => self.timeline(parse(params)?).await,
            "room.clear_local" => {
                let params: RoomParam = parse(params)?;
                self.clear_local(&params.room_id).await
            }
            "room.restore_local" => self.restore_local(parse(params)?).await,
            "message.enqueue" => self.enqueue(params).await,
            "message.list" => self.list_operations(parse(params)?),
            "message.status" | "message.retry" | "message.cancel" => {
                self.operation(method, parse(params)?).await
            }
            _ => Err(INVALID_PARAMS),
        }?;
        if !result.is_object() {
            return Err(MATRIX_ERROR);
        }
        Ok(self.version(result))
    }

    async fn server_capabilities(&self) -> RpcResult {
        let (status, capabilities) = self
            .request(
                Method::GET,
                &["_evernet", "matrix", "v1", "capabilities"],
                None,
                None,
            )
            .await
            .map_err(|_| ADMISSION_REQUIRED)?;
        if !status.is_success() || capabilities["room_admission"] != true {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(capabilities)
    }

    async fn capabilities(&self) -> RpcResult {
        let capabilities = self.server_capabilities().await?;
        Ok(json!({
            "api_version": 1,
            "room_admission": true,
            "transaction_request_binding": capabilities["transaction_request_binding"] == true,
        }))
    }

    fn version(&self, mut value: Value) -> Value {
        let revision = self.revision.fetch_add(1, Ordering::SeqCst) + 1;
        value["session_generation"] = json!(self.generation);
        value["revision"] = json!(revision);
        value
    }

    fn scope(&self) -> Scope<'_> {
        Scope {
            mxid: self.olm.user_id().as_str(),
            device: self.olm.device_id().as_str(),
        }
    }

    async fn validate_session(&self) -> Result<(), RpcError> {
        if self.account.needs_validation.load(Ordering::Acquire) {
            match auth::check_session(&self.client).await? {
                auth::SessionCheck::Verified => {
                    self.account
                        .needs_validation
                        .store(false, Ordering::Release);
                }
                _ => return Err(ADMISSION_REQUIRED),
            }
        }
        Ok(())
    }

    async fn create(&self, params: CreateRoom) -> RpcResult {
        if params.name.as_ref().is_some_and(|value| value.len() > 512)
            || params.space_id.is_some() != params.owner_credential.is_some()
            || (params.space_id.is_some() && params.direct_user.is_some())
            || params
                .space_id
                .as_ref()
                .is_some_and(|value| !is_token(value))
            || params.owner_credential.as_ref().is_some_and(|value| {
                value.is_empty() || value.len() > 8192 || value.chars().any(char::is_control)
            })
            || params.direct_user.as_deref() == Some(self.olm.user_id())
        {
            return Err(INVALID_PARAMS);
        }
        self.server_capabilities().await?;
        if let Some(user) = &params.direct_user {
            self.trusted_peer(user).await?;
        }
        let mut body = json!({
            "visibility": "private",
            "preset": "private_chat",
            "is_direct": params.direct_user.is_some(),
            "creation_content": {"m.federate": false},
            "initial_state": [
                {"type": "m.room.join_rules", "state_key": "", "content": {"join_rule": "invite"}},
                {"type": "m.room.encryption", "state_key": "", "content": {"algorithm": "m.megolm.v1.aes-sha2"}},
                {"type": "m.room.history_visibility", "state_key": "", "content": {"history_visibility": "joined"}}
            ],
        });
        if let Some(name) = params.name {
            body["name"] = json!(name);
        }
        if let Some(user) = &params.direct_user {
            body["org.evernet.direct_invitee_mxid"] = json!(user);
        }
        let associated = params.space_id.is_some();
        if let (Some(space), Some(credential)) = (params.space_id, params.owner_credential) {
            body["org.evernet.space_id"] = json!(space);
            body["org.evernet.owner_credential"] = json!(credential);
        }
        let (status, created) = self
            .request(
                Method::POST,
                &["_matrix", "client", "v3", "createRoom"],
                Some(&body),
                None,
            )
            .await?;
        if !status.is_success() {
            return Err(MATRIX_ERROR);
        }
        let room = RoomId::parse(created["room_id"].as_str().ok_or(MATRIX_ERROR)?)
            .map_err(|_| MATRIX_ERROR)?;
        if associated {
            let evidence = created["org.evernet.creation_receipt"]
                .as_str()
                .filter(|receipt| !receipt.is_empty() && receipt.len() <= 8192)
                .ok_or(ADMISSION_REQUIRED)?;
            return Ok(json!({"room_id": room, "creation_receipt": evidence}));
        }
        let expected_kind = params
            .direct_user
            .as_ref()
            .map_or(RoomKind::TemporaryGroup, |user| RoomKind::Dm {
                direct_invitee_mxid: user.clone(),
            });
        let state = self.admission(&room).await?;
        if state.kind != expected_kind
            || state.owner != self.olm.user_id()
            || state.joined.len() != 1
            || !state.joined.contains_key(self.olm.user_id())
            || !state.invited.is_empty()
        {
            return Err(ADMISSION_REQUIRED);
        }
        if let Some(user) = params.direct_user {
            return match self
                .change_member(
                    "room.invite",
                    MemberParam {
                        room_id: room.clone(),
                        user_id: user,
                        departure_id: None,
                        invite_event_id: None,
                        join_event_id: None,
                        binding_id: None,
                        membership_id: None,
                    },
                )
                .await
            {
                Ok(invitation) => Ok(invitation),
                Err(_) => Ok(json!({"room_id": room, "invite_state": "pending"})),
            };
        }
        Ok(json!({"room_id": room}))
    }

    async fn change_member(&self, method: &str, params: MemberParam) -> RpcResult {
        let _guard = self.mutation_lock().await?;
        if params.user_id == self.olm.user_id()
            || params
                .departure_id
                .as_deref()
                .is_some_and(|id| !is_token(id) || method == "room.invite")
            || (method == "room.kick"
                && params.departure_id.is_none()
                && params.join_event_id.is_none())
            || params
                .join_event_id
                .as_deref()
                .is_some_and(|id| !is_event(id))
            || !valid_departure_fields(
                params.departure_id.as_deref(),
                params.binding_id.as_deref(),
                params.membership_id.as_deref(),
            )
        {
            return Err(INVALID_PARAMS);
        }
        let operation = match method {
            "room.invite" => "invite",
            "room.kick" | "room.revoke_invite" => "kick",
            _ => return Err(INVALID_PARAMS),
        };
        let prior = self.room_state(&params.room_id).await?;
        if prior.owner != self.olm.user_id()
            || !prior.joined.contains_key(self.olm.user_id())
            || (prior.frozen && params.departure_id.is_none())
            || (method == "room.invite" && !prior.permissions.can_invite)
            || (method != "room.invite" && !prior.permissions.can_kick)
            || (params.departure_id.is_some() && params.binding_id.is_none())
            || params
                .binding_id
                .as_deref()
                .is_some_and(|id| prior.kind.binding_id() != Some(id))
        {
            return Err(ADMISSION_REQUIRED);
        }
        let mut content = json!({"user_id": params.user_id});
        if let Some(departure_id) = &params.departure_id {
            content["org.evernet.departure_id"] = json!(departure_id);
            content["org.evernet.membership_id"] = json!(params.membership_id);
        }
        if let Some(binding_id) = prior.kind.binding_id() {
            content["org.evernet.binding_id"] = json!(binding_id);
        }
        match method {
            "room.invite" => {
                if params.invite_event_id.is_some()
                    || params.join_event_id.is_some()
                    || prior.joined.contains_key(&params.user_id)
                    || prior.invited.contains_key(&params.user_id)
                    || matches!(&prior.kind, RoomKind::Dm { direct_invitee_mxid } if direct_invitee_mxid != &params.user_id)
                {
                    return Err(ADMISSION_REQUIRED);
                }
                let peer = self.trusted_peer(&params.user_id).await?;
                let own = self.own_peer().await?;
                content["org.evernet.invite_roots"] = json!({
                    "inviter": own.fingerprint, "invitee": peer.fingerprint,
                });
            }
            "room.kick" => {
                let member = prior
                    .joined
                    .get(&params.user_id)
                    .map(|member| &member.join_event_id);
                if params
                    .join_event_id
                    .as_ref()
                    .is_some_and(|id| Some(id) != member)
                    || params.invite_event_id.is_some()
                    || (member.is_none()
                        && (params.departure_id.is_none()
                            || prior.invited.contains_key(&params.user_id)))
                {
                    return Err(ADMISSION_REQUIRED);
                }
                content["org.evernet.membership_event_id"] = json!(member);
            }
            "room.revoke_invite" => {
                let invite = prior
                    .invited
                    .get(&params.user_id)
                    .ok_or(ADMISSION_REQUIRED)?;
                if params.join_event_id.is_some()
                    || params.invite_event_id.as_deref() != Some(&invite.invite_event_id)
                {
                    return Err(ADMISSION_REQUIRED);
                }
                content["org.evernet.membership_event_id"] = json!(invite.invite_event_id);
            }
            _ => {}
        }
        let (status, result) = self
            .request(
                Method::POST,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    params.room_id.as_str(),
                    operation,
                ],
                Some(&content),
                Some(&prior.generation),
            )
            .await?;
        if !status.is_success() {
            return Err(MATRIX_ERROR);
        }
        if let Some(departure) = params.departure_id.as_deref() {
            return departure_evidence(
                result,
                departure,
                &prior,
                &params.user_id,
                params.membership_id.as_deref(),
            );
        }
        let state = self.room_state(&params.room_id).await?;
        if state.kind != prior.kind || state.owner != prior.owner {
            return Err(ADMISSION_REQUIRED);
        }
        if method == "room.invite" {
            let invite = state
                .invited
                .get(&params.user_id)
                .ok_or(ADMISSION_REQUIRED)?;
            if invite.inviter != self.olm.user_id()
                || result["invite_event_id"] != invite.invite_event_id
            {
                return Err(ADMISSION_REQUIRED);
            }
            if content["org.evernet.invite_roots"]["inviter"] != invite.inviter_fingerprint
                || content["org.evernet.invite_roots"]["invitee"] != invite.invitee_fingerprint
            {
                return Err(ADMISSION_REQUIRED);
            }
            self.wake.notify_one();
            Ok(json!({
                "room_id": params.room_id,
                "inviter_mxid": invite.inviter,
                "invitee_mxid": params.user_id,
                "invite_event_id": invite.invite_event_id,
            }))
        } else {
            if state.invited.contains_key(&params.user_id)
                || state.joined.contains_key(&params.user_id)
                || (prior.joined.contains_key(&params.user_id)
                    && prior.generation == state.generation)
            {
                return Err(ADMISSION_REQUIRED);
            }
            self.wake.notify_one();
            Ok(result)
        }
    }

    async fn change_own_membership(&self, method: &str, params: MembershipParam) -> RpcResult {
        let _guard = self.mutation_lock().await?;
        if params
            .departure_id
            .as_deref()
            .is_some_and(|id| !is_token(id) || method == "room.accept")
            || !valid_departure_fields(
                params.departure_id.as_deref(),
                params.binding_id.as_deref(),
                params.membership_id.as_deref(),
            )
            || (method != "room.leave" && params.join_event_id.is_some())
            || (method == "room.leave"
                && params.departure_id.is_none()
                && (params.join_event_id.is_none() || params.invite_event_id.is_some()))
            || (params.invite_event_id.is_some() && params.join_event_id.is_some())
            || params
                .join_event_id
                .as_deref()
                .is_some_and(|id| !is_event(id))
        {
            return Err(INVALID_PARAMS);
        }
        let room = &params.room_id;
        let admission = self.room_state(room).await?;
        if (params.departure_id.is_some() && params.binding_id.is_none())
            || params
                .binding_id
                .as_deref()
                .is_some_and(|id| admission.kind.binding_id() != Some(id))
        {
            return Err(ADMISSION_REQUIRED);
        }
        let own = self.olm.user_id();
        let mut endpoint = vec!["_matrix", "client", "v3"];
        let membership_event = if method == "room.accept" {
            let invite = admission.invited.get(own).ok_or(ADMISSION_REQUIRED)?;
            if admission.frozen
                || params.invite_event_id.as_deref() != Some(&invite.invite_event_id)
            {
                return Err(ADMISSION_REQUIRED);
            }
            let inviter = self.trusted_peer(&invite.inviter).await?;
            let recipient = self.own_peer().await?;
            if inviter.fingerprint != invite.inviter_fingerprint
                || recipient.fingerprint != invite.invitee_fingerprint
            {
                return Err(TRUST_REQUIRED);
            }
            endpoint.extend(["join", room.as_str()]);
            Some(&invite.invite_event_id)
        } else {
            endpoint.extend(["rooms", room.as_str(), "leave"]);
            if self.olm.user_id() == admission.owner && admission.kind.binding_id().is_some() {
                return Err(ADMISSION_REQUIRED);
            }
            if method == "room.decline" || params.invite_event_id.is_some() {
                let invite = admission.invited.get(own).ok_or(ADMISSION_REQUIRED)?;
                if params.invite_event_id.as_deref() != Some(&invite.invite_event_id) {
                    return Err(ADMISSION_REQUIRED);
                }
                Some(&invite.invite_event_id)
            } else {
                if admission.invited.contains_key(own) {
                    return Err(ADMISSION_REQUIRED);
                }
                let member = admission
                    .joined
                    .get(own)
                    .map(|member| &member.join_event_id);
                if params
                    .join_event_id
                    .as_ref()
                    .is_some_and(|id| Some(id) != member)
                {
                    return Err(ADMISSION_REQUIRED);
                }
                member
            }
        };
        if membership_event.is_none() && params.departure_id.is_none() {
            return Err(ADMISSION_REQUIRED);
        }
        let mut content = json!({"org.evernet.membership_event_id": membership_event});
        if let Some(departure_id) = &params.departure_id {
            content["org.evernet.departure_id"] = json!(departure_id);
            content["org.evernet.membership_id"] = json!(params.membership_id);
        }
        if let Some(binding_id) = admission.kind.binding_id() {
            content["org.evernet.binding_id"] = json!(binding_id);
        }
        let (status, mut result) = self
            .request(
                Method::POST,
                &endpoint,
                Some(&content),
                Some(&admission.generation),
            )
            .await?;
        if !status.is_success() || !result.is_object() {
            return Err(MATRIX_ERROR);
        }
        if let Some(departure) = params.departure_id.as_deref() {
            return departure_evidence(
                result,
                departure,
                &admission,
                own,
                params.membership_id.as_deref(),
            );
        }
        let _guard = self.lock_admission(room).await?;
        let current = self
            .observe_room_state(room)
            .await?
            .ok_or(ADMISSION_REQUIRED)?;
        if current.kind != admission.kind || current.owner != admission.owner {
            return Err(ADMISSION_REQUIRED);
        }
        if method == "room.accept" {
            let invite = admission.invited.get(own).ok_or(ADMISSION_REQUIRED)?;
            let joined = current
                .joined
                .get(own)
                .filter(|member| member.invite_event_id.as_ref() == membership_event)
                .ok_or(ADMISSION_REQUIRED)?;
            if current.generation == admission.generation
                || (matches!(admission.kind, RoomKind::Dm { .. }) && joined.invite_roots.is_none())
                || joined.invite_roots.as_ref().is_some_and(|roots| {
                    roots.inviter != invite.inviter_fingerprint
                        || roots.invitee != invite.invitee_fingerprint
                })
            {
                return Err(ADMISSION_REQUIRED);
            }
            self.record_queue_membership(room, Some(&current))?;
            result["join_event_id"] = json!(joined.join_event_id);
        } else if current.joined.contains_key(own)
            || current.invited.contains_key(own)
            || (admission.joined.contains_key(own) && current.generation == admission.generation)
        {
            return Err(ADMISSION_REQUIRED);
        }
        self.wake.notify_one();
        result["room_id"] = json!(room);
        Ok(result)
    }

    async fn room_state(&self, room: &RoomId) -> Result<Admission, RpcError> {
        self.lookup_room_state(room)
            .await?
            .ok_or(ADMISSION_REQUIRED)
    }

    async fn lock_admission(
        &self,
        room: &RoomId,
    ) -> Result<tokio::sync::OwnedMutexGuard<()>, RpcError> {
        let admission_lock = {
            let mut locks = self
                .admission_locks
                .lock()
                .map_err(|_| ADMISSION_REQUIRED)?;
            locks.retain(|_, lock| lock.strong_count() > 0);
            match locks.get(room).and_then(Weak::upgrade) {
                Some(lock) => lock,
                None => {
                    let lock = Arc::new(AsyncMutex::new(()));
                    locks.insert(room.to_owned(), Arc::downgrade(&lock));
                    lock
                }
            }
        };
        Ok(admission_lock.lock_owned().await)
    }

    async fn lookup_room_state(&self, room: &RoomId) -> Result<Option<Admission>, RpcError> {
        let _guard = self.lock_admission(room).await?;
        self.observe_room_state(room).await
    }

    async fn observe_room_state(&self, room: &RoomId) -> Result<Option<Admission>, RpcError> {
        let state = self.fetch_room_state(room).await?;
        if !self.observe_membership(room, state.as_ref())?
            && state
                .as_ref()
                .is_some_and(|value| value.joined.contains_key(self.olm.user_id()))
        {
            self.record_queue_membership(room, state.as_ref())?;
        }
        Ok(state)
    }

    fn observe_membership(
        &self,
        room: &RoomId,
        state: Option<&Admission>,
    ) -> Result<bool, RpcError> {
        let Some(member) = state.and_then(|state| state.joined.get(self.olm.user_id())) else {
            self.record_queue_membership(room, None)?;
            return Ok(false);
        };
        self.local
            .observe_join(&self.scope(), room.as_str(), &member.join_event_id)
            .map_err(local)
    }

    fn record_queue_membership(
        &self,
        room: &RoomId,
        state: Option<&Admission>,
    ) -> Result<(), RpcError> {
        let sender = state.and_then(|state| state.joined.get(self.olm.user_id()));
        self.local
            .record_queue_membership(
                &self.scope(),
                room.as_str(),
                sender.map(|member| member.join_event_id.as_str()),
            )
            .map_err(local)
    }

    async fn fetch_room_state(&self, room: &RoomId) -> Result<Option<Admission>, RpcError> {
        let (status, response) = self
            .request(
                Method::GET,
                &[
                    "_evernet",
                    "matrix",
                    "v1",
                    "rooms",
                    room.as_str(),
                    "admission",
                ],
                None,
                None,
            )
            .await
            .map_err(|_| ADMISSION_REQUIRED)?;
        if matches!(
            status,
            reqwest::StatusCode::FORBIDDEN | reqwest::StatusCode::NOT_FOUND
        ) {
            return Ok(None);
        }
        if !status.is_success() {
            return Err(ADMISSION_REQUIRED);
        }
        if response["kind"] != "space_room"
            && (response
                .get("space_id")
                .is_some_and(|space| !space.is_null())
                || response
                    .get("binding_id")
                    .is_some_and(|binding| !binding.is_null()))
        {
            return Err(ADMISSION_REQUIRED);
        }
        let response: Admission =
            serde_json::from_value(response).map_err(|_| ADMISSION_REQUIRED)?;
        if response.room_id != room
            || !is_token(&response.generation)
            || !response.encrypted
            || response.history_visibility != "joined"
            || response.departure_ids.len() > 256
            || response
                .departure_ids
                .iter()
                .any(|departure| !is_token(departure))
            || match &response.kind {
                RoomKind::Dm {
                    direct_invitee_mxid,
                } => {
                    *direct_invitee_mxid == response.owner
                        || response
                            .joined
                            .keys()
                            .chain(response.invited.keys())
                            .any(|user| user != &response.owner && user != direct_invitee_mxid)
                        || response.invited.iter().any(|(user, invite)| {
                            user != direct_invitee_mxid || invite.inviter != response.owner
                        })
                }
                RoomKind::SpaceRoom {
                    space_id,
                    binding_id,
                } => !is_token(space_id) || !is_token(binding_id),
                RoomKind::TemporaryGroup => false,
            }
            || response.joined.len() > 256
            || response.invited.len() > 256
            || response.joined.iter().any(|(user, member)| {
                response.invited.contains_key(user)
                    || !is_event(&member.join_event_id)
                    || member
                        .invite_event_id
                        .as_deref()
                        .is_some_and(|invite| !is_event(invite))
                    || member.invite_roots.as_ref().is_some_and(|roots| {
                        !contacts::valid_fingerprint(&roots.inviter)
                            || !contacts::valid_fingerprint(&roots.invitee)
                    })
            })
            || response.invited.values().any(|invite| {
                !is_event(&invite.invite_event_id)
                    || !contacts::valid_fingerprint(&invite.inviter_fingerprint)
                    || !contacts::valid_fingerprint(&invite.invitee_fingerprint)
            })
        {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(Some(response))
    }

    async fn admission(&self, room: &RoomId) -> Result<Admission, RpcError> {
        let _guard = self.lock_admission(room).await?;
        let state = self
            .observe_room_state(room)
            .await?
            .ok_or(ADMISSION_REQUIRED)?;
        if state.frozen {
            return Err(ADMISSION_REQUIRED);
        }
        self.record_queue_membership(room, Some(&state))?;
        Ok(state)
    }

    async fn current_admission(&self, room: &RoomId) -> Result<Admission, RpcError> {
        let state = self.room_state(room).await?;
        if state.frozen {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(state)
    }

    async fn mutation_lock(&self) -> Result<tokio::sync::MutexGuard<'_, ()>, RpcError> {
        tokio::time::timeout(std::time::Duration::from_millis(500), self.sending.lock())
            .await
            .map_err(|_| OPERATION_CONFLICT)
    }

    async fn request(
        &self,
        method: Method,
        segments: &[&str],
        body: Option<&Value>,
        generation: Option<&str>,
    ) -> Result<(reqwest::StatusCode, Value), RpcError> {
        self.validate_session().await?;
        matrix_transport::request(&self.client, method, segments, &[], body, generation)
            .await
            .map_err(|error| match error {
                matrix_transport::TransportError::InvalidRequest => INVALID_PARAMS,
                matrix_transport::TransportError::Unavailable
                | matrix_transport::TransportError::ResponseTooLarge => MATRIX_ERROR,
            })
    }
}

fn parse<'de, T: Deserialize<'de>>(params: &'de Value) -> Result<T, RpcError> {
    T::deserialize(params).map_err(|_| INVALID_PARAMS)
}

fn is_token(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.'))
        && !matches!(value, "." | "..")
}

fn valid_departure_fields(
    departure: Option<&str>,
    binding: Option<&str>,
    membership: Option<&str>,
) -> bool {
    if departure.is_some() {
        binding.is_some_and(is_token) && membership.is_some_and(is_token)
    } else {
        membership.is_none() && binding.is_none_or(is_token)
    }
}

fn departure_evidence(
    result: Value,
    departure: &str,
    prior: &Admission,
    target: &matrix_sdk::ruma::UserId,
    membership_id: Option<&str>,
) -> RpcResult {
    let evidence = &result["org.evernet.departure_receipt"];
    if evidence["departure_id"] != departure
        || evidence["room_id"] != prior.room_id.as_str()
        || evidence["target_mxid"] != target.as_str()
        || evidence["binding_id"].as_str() != prior.kind.binding_id()
        || evidence["membership_id"].as_str() != membership_id
        || !matches!(evidence["state"].as_str(), Some("left" | "absent"))
        || !evidence["receipt"]
            .as_str()
            .is_some_and(|receipt| !receipt.is_empty() && receipt.len() <= 8192)
    {
        return Err(ADMISSION_REQUIRED);
    }
    Ok(result)
}

fn local(error: LocalError) -> RpcError {
    match error {
        LocalError::Storage => STORAGE_ERROR,
        LocalError::Conflict => OPERATION_CONFLICT,
        LocalError::Missing => OPERATION_MISSING,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[tokio::test]
    async fn uncontrolled_server_cannot_read_or_write_contact_trust() {
        use crate::matrix_transport::TEST_SERVER;
        use reqwest::StatusCode;

        let account = offline_messaging("@alice:example.test", "ALICE").await;
        let peer = "@bob:example.test";
        let operation = json!({
            "session_generation":1,"room_id":"!room:example.test","operation_id":"offline",
            "action":{"kind":"text","text":"queued"},
        });
        account.call("message.enqueue", &operation).await.unwrap();
        TEST_SERVER
            .scope(
                Box::new(|request| {
                    assert_eq!(request.method(), Method::GET);
                    assert!(request.url().path().ends_with("/capabilities"));
                    Ok((StatusCode::NOT_FOUND, json!({"errcode":"M_UNRECOGNIZED"})))
                }),
                async {
                    assert_eq!(
                        account
                            .call("contact.card", &json!({"session_generation":1}))
                            .await,
                        Err(ADMISSION_REQUIRED)
                    );
                    assert_eq!(account.call("contact.verify", &json!({
                "session_generation":1,"contact":{"mxid":peer,
                    "master_key_fingerprint":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
            })).await, Err(ADMISSION_REQUIRED));
                    assert_eq!(account.local.contact(&account.scope(), peer).unwrap(), None);
                    let item = account
                        .call(
                            "message.status",
                            &json!({"session_generation":1,"operation_id":"offline"}),
                        )
                        .await
                        .unwrap();
                    assert_eq!(item["action"]["text"], "queued");
                },
            )
            .await;
    }

    #[cfg(unix)]
    pub(super) async fn sign_peer(signer: &Messaging, peer: &Messaging, keys: &mut Value) {
        use matrix_sdk::ruma::{
            TransactionId,
            api::{IncomingResponseExt, client::keys::get_keys},
            exports::http,
        };

        let response = get_keys::v3::Response::try_from_http_response(http::Response::new(
            serde_json::to_vec(&keys).unwrap().as_slice(),
        ))
        .unwrap();
        signer
            .olm
            .mark_request_as_sent(&TransactionId::new(), &response)
            .await
            .unwrap();
        let user = peer.olm.user_id();
        let matrix_sdk_crypto::UserIdentity::Other(identity) =
            signer.olm.get_identity(user, None).await.unwrap().unwrap()
        else {
            panic!("no peer identity");
        };
        let upload = json!(identity.verify().await.unwrap().signed_keys);
        let signed = upload[user.as_str()]
            .as_object()
            .unwrap()
            .values()
            .next()
            .unwrap();
        assert_eq!(signed["keys"], keys["master_keys"][user.as_str()]["keys"]);
        let author = signer.olm.user_id().as_str();
        keys["master_keys"][user.as_str()]["signatures"][author] =
            signed["signatures"][author].clone();
    }

    #[cfg(unix)]
    pub(super) async fn stored_messaging(
        root: &std::path::Path,
        secrets: &crate::secrets::MemorySecretStore,
        mxid: &str,
        device: &str,
    ) -> (Messaging, crate::storage::MatrixStorage) {
        stored_messaging_at(root, secrets, mxid, device, "http://127.0.0.1:1").await
    }

    #[cfg(unix)]
    pub(super) async fn stored_messaging_at(
        root: &std::path::Path,
        secrets: &crate::secrets::MemorySecretStore,
        mxid: &str,
        device: &str,
        origin: &str,
    ) -> (Messaging, crate::storage::MatrixStorage) {
        use matrix_sdk::{
            SessionMeta, SessionTokens, authentication::matrix::MatrixSession, ruma::UserId,
        };
        let profile = crate::profile::Profile::open(root, &device.to_ascii_lowercase()).unwrap();
        let store = crate::storage::MatrixStorage::open(profile, origin, secrets)
            .await
            .unwrap();
        store
            .client()
            .restore_session(MatrixSession {
                meta: SessionMeta {
                    user_id: UserId::parse(mxid).unwrap(),
                    device_id: device.into(),
                },
                tokens: SessionTokens {
                    access_token: "fixture".into(),
                    refresh_token: None,
                },
            })
            .await
            .unwrap();
        store
            .client()
            .encryption()
            .wait_for_e2ee_initialization_tasks()
            .await;
        let mut account = offline_messaging(mxid, device).await;
        account.client = store.client().clone();
        account.olm = store.messaging_olm().await.unwrap();
        account.local = store.shared_local();
        (account, store)
    }

    #[cfg(unix)]
    pub(super) async fn offline_messaging(mxid: &str, device: &str) -> Messaging {
        use matrix_sdk::{
            SessionMeta, SessionTokens, ThreadingSupport,
            authentication::matrix::MatrixSession,
            config::{RequestConfig, StoreConfig},
            cross_process_lock::CrossProcessLockConfig,
            ruma::{UserId, api::MatrixVersion},
        };
        use matrix_sdk_base::{BaseClient, DmRoomDefinition};
        let base = BaseClient::new(
            StoreConfig::new(CrossProcessLockConfig::multi_process("main")),
            ThreadingSupport::Disabled,
            DmRoomDefinition::MatrixSpec,
        );
        let directory = tempfile::tempdir().unwrap();
        let client = Client::builder()
            .homeserver_url("http://127.0.0.1")
            .http_client(
                reqwest::Client::builder()
                    .no_proxy()
                    .unix_socket(directory.path().join("missing"))
                    .build()
                    .unwrap(),
            )
            .request_config(RequestConfig::new().disable_retry())
            .server_versions([MatrixVersion::V1_11])
            .base_client(base.clone())
            .build()
            .await
            .unwrap();
        client
            .restore_session(MatrixSession {
                meta: SessionMeta {
                    user_id: UserId::parse(mxid).unwrap(),
                    device_id: device.into(),
                },
                tokens: SessionTokens {
                    access_token: "fixture".into(),
                    refresh_token: None,
                },
            })
            .await
            .unwrap();
        client
            .encryption()
            .wait_for_e2ee_initialization_tasks()
            .await;
        let olm = base.olm_machine().await.clone().unwrap();
        olm.set_room_key_forwarding_enabled(false);
        olm.set_room_key_requests_enabled(false);
        let account = AccountIdentity {
            mxid: olm.user_id().to_string(),
            device_id: olm.device_id().to_string(),
            display_name: device.into(),
            homeserver_url: client.homeserver().to_string(),
            is_first_device: true,
            session_generation: 1,
            backup_error: Default::default(),
            needs_validation: Default::default(),
        };
        Messaging {
            client,
            olm,
            account: Arc::new(account),
            local: Arc::new(LocalStore::open(std::path::Path::new(":memory:")).unwrap()),
            generation: 1,
            revision: Default::default(),
            wake: Default::default(),
            cursors: Default::default(),
            rotations: Default::default(),
            sending: Default::default(),
            admission_locks: Default::default(),
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn leaving_kicking_and_declining_require_current_membership_evidence() {
        use crate::matrix_transport::TEST_SERVER;
        use reqwest::StatusCode;
        use std::sync::Mutex;

        const ALICE: &str = "@alice:example.test";
        const BOB: &str = "@bob:example.test";
        const ROOM: &str = "!room:example.test";
        let account = offline_messaging(ALICE, "ALICE").await;
        let fingerprint = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
        let invite = json!({
            "invite_event_id":"$invite", "inviter":BOB,
            "inviter_fingerprint":fingerprint,"invitee_fingerprint":fingerprint,
        });
        for (method, target, event) in [
            ("room.leave", ALICE, "$alice"),
            ("room.kick", BOB, "$bob"),
            ("room.decline", ALICE, "$invite"),
            ("room.revoke_invite", BOB, "$invite"),
        ] {
            let mut before = json!({
                "kind":"temporary_group","room_id":ROOM,"generation":"first","frozen":false,
                "owner":if target == BOB { ALICE } else { BOB },"encrypted":true,"history_visibility":"joined",
                "permissions":{"can_invite":true,"can_kick":true},
                "joined":{ALICE:{"join_event_id":"$alice"},BOB:{"join_event_id":"$bob"}},"invited":{},
            });
            let mut params = json!({"room_id":ROOM,"session_generation":1});
            if target == BOB {
                params["mxid"] = json!(BOB);
            }
            if event == "$invite" {
                before["joined"].as_object_mut().unwrap().remove(target);
                before["invited"][target] = invite.clone();
                before["invited"][target]["inviter"] = before["owner"].clone();
                params["invite_event_id"] = json!(event);
            } else {
                let missing = params.clone();
                params["join_event_id"] = json!(event);
                let mut rejoined = before.clone();
                rejoined["joined"][target]["join_event_id"] = json!("$replacement");
                rejoined["generation"] = json!("rejoined");
                let handler = move |request: &reqwest::Request| {
                    assert_eq!(request.method(), Method::GET);
                    assert!(request.url().path().ends_with("/admission"));
                    Ok((StatusCode::OK, rejoined.clone()))
                };
                TEST_SERVER
                    .scope(Box::new(handler), async {
                        assert!(account.call(method, &missing).await.is_err());
                        assert_eq!(account.call(method, &params).await, Err(ADMISSION_REQUIRED));
                    })
                    .await;
            }
            for (removed, rotated) in [(false, false), (true, false), (true, true)] {
                let mut after = before.clone();
                if removed {
                    after["joined"].as_object_mut().unwrap().remove(target);
                    after["invited"].as_object_mut().unwrap().remove(target);
                }
                if rotated {
                    after["generation"] = json!("second");
                }
                let current = Mutex::new(before.clone());
                let handler = move |request: &reqwest::Request| {
                    let mut current = current.lock().unwrap();
                    match *request.method() {
                        Method::GET => {
                            assert!(request.url().path().ends_with("/admission"));
                            Ok((StatusCode::OK, current.clone()))
                        }
                        Method::POST => {
                            let action = if target == BOB { "kick" } else { "leave" };
                            assert!(request.url().path().ends_with(action));
                            assert_eq!(request.headers()["EverNet-Room-Generation"], "first");
                            let body = crate::strict_json::from_slice(
                                request.body().unwrap().as_bytes().unwrap(),
                            )
                            .unwrap();
                            assert_eq!(body["org.evernet.membership_event_id"], event);
                            *current = after.clone();
                            Ok((StatusCode::OK, json!({})))
                        }
                        _ => panic!("unexpected membership request"),
                    }
                };
                let result = TEST_SERVER
                    .scope(Box::new(handler), account.call(method, &params))
                    .await;
                let expected = removed && (event == "$invite" || rotated);
                assert_eq!(
                    result.is_ok(),
                    expected,
                    "{method}, removed={removed} rotated={rotated}"
                );
            }
        }
    }
}

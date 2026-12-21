#[cfg(all(test, unix))]
mod transactions;

use std::{
    collections::{BTreeMap, BTreeSet},
    panic::AssertUnwindSafe,
    sync::atomic::Ordering,
    time::Duration,
};

use futures_util::FutureExt;
use matrix_sdk::{
    deserialized_responses::{
        AlgorithmInfo, EncryptionInfo, ProcessedToDeviceEvent, VerificationState,
    },
    ruma::{
        DeviceId, OwnedRoomId, OwnedUserId, RoomId, TransactionId, UserId,
        api::client::to_device::send_event_to_device,
        canonical_json::to_canonical_value,
        events::{ToDeviceEventType, room::history_visibility::HistoryVisibility},
        serde::{Base64, Raw, base64::UrlSafe},
    },
};
use matrix_sdk_crypto::{CollectStrategy, EncryptionSettings};
use reqwest::Method;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

use super::{
    ADMISSION_REQUIRED, Admission, CRYPTO_ERROR, INVALID_PARAMS, MATRIX_ERROR, Member, Messaging,
    OPERATION_CONFLICT, RoomKind, RpcError, RpcResult, TRUST_REQUIRED,
    contacts::{Peer, PendingReason},
    is_event, is_token, local,
};
use crate::{
    identity::files::ATTACHMENT_TYPE,
    local::{Message, Operation, Prepared, SendState},
    storage::sha256,
};

const MEMBER_PROOF: &str = "org.evernet.member_confirmation.v1";
pub(super) const SEND_GENERATION: &str = "org.evernet.send_generation";
pub(super) const DEVICE_SIGNATURE: &str = "org.evernet.device_signature";

pub(super) fn signed_message(
    room: &RoomId,
    sender: &UserId,
    device: &DeviceId,
    session: &str,
    content: &Value,
) -> Option<String> {
    let message = to_canonical_value((
        "evernet.s3.room-message.v1",
        room,
        sender,
        device,
        session,
        content,
    ))
    .ok()?;
    Some(message.to_string())
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SendInput {
    room_id: OwnedRoomId,
    operation_id: String,
    action: Message,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct OperationParam {
    operation_id: String,
    #[serde(default)]
    include_attachments: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct OperationList {
    room_id: OwnedRoomId,
    cursor: Option<String>,
    limit: Option<usize>,
    max_bytes: Option<usize>,
    #[serde(default)]
    include_attachments: bool,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Proof {
    room_id: OwnedRoomId,
    generation: String,
    sender: OwnedUserId,
    recipient: OwnedUserId,
    sender_fingerprint: String,
    recipient_fingerprint: String,
    sender_membership: Member,
    recipient_membership: Member,
    reply_requested: bool,
}

#[derive(Serialize)]
struct TrustedRoom {
    accounts: BTreeMap<OwnedUserId, Peer>,
    pending: BTreeMap<OwnedUserId, PendingReason>,
}

impl TrustedRoom {
    fn digest(&self, state: &Admission) -> Result<String, RpcError> {
        let bytes = serde_json::to_vec(&(&state.kind, &state.joined, &self.accounts))
            .map_err(|_| CRYPTO_ERROR)?;
        Ok(Base64::<UrlSafe>::new(sha256(&bytes).ok_or(CRYPTO_ERROR)?.to_vec()).encode())
    }
}

#[derive(Deserialize, Serialize)]
struct ReceivedProof {
    proof: Proof,
    sender_key: String,
}

impl Messaging {
    pub(in crate::identity) async fn ingest_sync(&self, events: Vec<ProcessedToDeviceEvent>) {
        let mut requests = Vec::new();
        for event in events {
            match event {
                ProcessedToDeviceEvent::Decrypted {
                    raw,
                    encryption_info,
                } => {
                    if let Ok(event) = raw.deserialize_as::<Value>() {
                        if event["type"] == MEMBER_PROOF {
                            self.receive_proof(&event, &encryption_info);
                        }
                    }
                }
                ProcessedToDeviceEvent::PlainText(raw) => {
                    if let Ok(event) = raw.deserialize_as::<Value>()
                        && event["type"] == "m.room_key_request"
                        && event["sender"] == self.olm.user_id().as_str()
                    {
                        requests.push(event);
                    }
                }
                _ => {}
            }
        }
        for request in requests {
            if let Ok(forward) = self.legacy_forward(&request).await {
                let _ = self.client.send(forward).await;
            }
        }
    }

    async fn legacy_forward(
        &self,
        event: &Value,
    ) -> Result<send_event_to_device::v3::Request, RpcError> {
        use matrix_sdk_crypto::types::events::forwarded_room_key::ForwardedRoomKeyContent;
        let own = self.olm.user_id();
        let request = &event["content"];
        let body = &request["body"];
        let room = RoomId::parse(body["room_id"].as_str().ok_or(ADMISSION_REQUIRED)?)
            .map_err(|_| ADMISSION_REQUIRED)?;
        let device: &DeviceId = request["requesting_device_id"]
            .as_str()
            .ok_or(TRUST_REQUIRED)?
            .into();
        if event["sender"] != own.as_str()
            || device == self.olm.device_id()
            || request["action"] != "request"
            || body["algorithm"] != "m.megolm.v1.aes-sha2"
            || !crate::matrix_transport::legacy_room(&self.client, &room)
            || self
                .local
                .boundary(&self.scope(), room.as_str())
                .map_err(local)?
                .is_some()
        {
            return Err(ADMISSION_REQUIRED);
        }
        let id = body["session_id"].as_str().ok_or(ADMISSION_REQUIRED)?;
        let session = self
            .olm
            .store()
            .get_inbound_group_session(&room, id)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .ok_or(CRYPTO_ERROR)?;
        if session.sender_key() != self.olm.identity_keys().curve25519
            || body
                .get("sender_key")
                .is_some_and(|key| key != &session.sender_key().to_base64())
        {
            return Err(TRUST_REQUIRED);
        }
        let trusted = self.own_peer().await?;
        if !trusted.devices.contains_key(device) {
            return Err(TRUST_REQUIRED);
        }
        self.claim_sessions(std::iter::once(own)).await?;
        let key =
            ForwardedRoomKeyContent::try_from(session.export().await).map_err(|_| CRYPTO_ERROR)?;
        let encrypted = self
            .encrypt_olm(own, device, "m.forwarded_room_key", &json!(key))
            .await?;
        if !crate::matrix_transport::legacy_room(&self.client, &room)
            || self.own_peer().await? != trusted
        {
            return Err(TRUST_REQUIRED);
        }
        let messages =
            serde_json::from_value(encrypted["messages"].clone()).map_err(|_| CRYPTO_ERROR)?;
        Ok(send_event_to_device::v3::Request::new_raw(
            ToDeviceEventType::RoomEncrypted,
            TransactionId::new(),
            messages,
        ))
    }

    fn receive_proof(&self, event: &Value, info: &EncryptionInfo) {
        if self
            .account
            .needs_validation
            .load(std::sync::atomic::Ordering::Acquire)
            || info.verification_state != VerificationState::Verified
        {
            return;
        }
        let Some(device) = &info.sender_device else {
            return;
        };
        let AlgorithmInfo::OlmV1Curve25519AesSha2 {
            curve25519_public_key_base64: sender_key,
        } = &info.algorithm_info
        else {
            return;
        };
        let Ok(proof) = Proof::deserialize(&event["content"]) else {
            return;
        };
        if proof.sender != info.sender
            || proof.recipient != self.olm.user_id()
            || !is_token(&proof.generation)
            || proof.sender == proof.recipient
            || !super::contacts::valid_fingerprint(&proof.sender_fingerprint)
            || !super::contacts::valid_fingerprint(&proof.recipient_fingerprint)
        {
            return;
        }
        let result = self.local.record_proof(
            &self.scope(),
            proof.room_id.as_str(),
            &proof.generation,
            (info.sender.as_str(), device.as_str()),
            &json!({"proof": proof, "sender_key": sender_key}),
            proof.reply_requested,
        );
        if result.is_ok() {
            self.wake.notify_one();
        }
    }

    pub(super) async fn enqueue(&self, params: &Value) -> RpcResult {
        let params: SendInput = super::parse(params)?;
        if !is_token(&params.operation_id) || !params.action.valid() {
            return Err(INVALID_PARAMS);
        }
        let scope = self.scope();
        let room = &params.room_id;
        let id = &params.operation_id;
        let enqueue_known = || {
            self.local
                .try_enqueue(&scope, id, room.as_str(), &params.action, true)
                .map_err(local)
        };
        let persist = || {
            self.local
                .enqueue(&scope, id, room.as_str(), &params.action)
                .map_err(local)
        };
        let stored = if self.account.needs_validation.load(Ordering::Acquire) {
            persist()?
        } else if let Some(stored) = enqueue_known()? {
            stored
        } else {
            let first_enqueue = async {
                let _guard = self.lock_admission(room).await?;
                if let Some(stored) = enqueue_known()? {
                    return Ok(stored);
                }
                if let Ok(Some(state)) = self.fetch_room_state(room).await
                    && !state.frozen
                {
                    self.record_queue_membership(room, Some(&state))?;
                }
                persist()
            };
            tokio::time::timeout(Duration::from_secs(2), first_enqueue)
                .await
                .unwrap_or_else(|_| persist())?
        };
        self.wake.notify_one();
        Ok(operation_projection(&stored, true))
    }

    pub(super) fn list_operations(&self, query: OperationList) -> RpcResult {
        let after = query
            .cursor
            .as_deref()
            .unwrap_or("0")
            .parse::<i64>()
            .map_err(|_| INVALID_PARAMS)?;
        let limit = query.limit.unwrap_or(12);
        let cap = super::timeline::page_bytes(query.max_bytes)?;
        if after < 0 || !(1..=24).contains(&limit) {
            return Err(INVALID_PARAMS);
        }
        let operations = self
            .local
            .operations(&self.scope(), query.room_id.as_str(), after, limit + 1)
            .map_err(local)?;
        let mut items = Vec::new();
        let mut bytes = 2;
        let mut last = None;
        let mut next = None;
        for (index, (position, operation)) in operations.into_iter().enumerate() {
            if index == limit {
                next = last;
                break;
            }
            let mut item = operation_projection(&operation, query.include_attachments);
            let encoded = |item: &Value| {
                serde_json::to_vec(item)
                    .map(|data| data.len() + usize::from(!items.is_empty()))
                    .map_err(|_| MATRIX_ERROR)
            };
            let mut size = encoded(&item)?;
            if items.is_empty()
                && bytes + size > cap
                && matches!(operation.payload, Message::Attachment(_))
            {
                if item["action"]["kind"] == "attachment" {
                    item["action"] =
                        json!({"kind":"attachment","media_kind":item["action"]["media_kind"]});
                    item["attachment_placeholder"] = json!(true);
                }
                let fields = item.as_object_mut().ok_or(MATRIX_ERROR)?;
                fields.remove("pending_members");
                fields.retain(|_, value| !value.is_null());
                size = encoded(&item)?;
                if bytes + size > cap {
                    if query.include_attachments {
                        item.as_object_mut().ok_or(MATRIX_ERROR)?.retain(|key, _| {
                            matches!(
                                key.as_str(),
                                "operation_id"
                                    | "state"
                                    | "action"
                                    | "attachment_placeholder"
                                    | "cleared"
                                    | "redacted"
                            )
                        });
                        size = encoded(&item)?;
                    } else {
                        last = Some(position.to_string());
                        continue;
                    }
                }
            }
            if bytes + size > cap {
                next = Some(last.ok_or(INVALID_PARAMS)?);
                break;
            }
            bytes += size;
            last = Some(position.to_string());
            items.push(item);
        }
        Ok(json!({"items": items, "next_cursor": next}))
    }

    pub(super) async fn operation(&self, method: &str, params: OperationParam) -> RpcResult {
        let id = params.operation_id;
        if !is_token(&id) {
            return Err(INVALID_PARAMS);
        }
        let operation = self.local.get(&self.scope(), &id).map_err(local)?;
        if method == "message.cancel" {
            if operation.state != SendState::InFlight {
                return Ok(operation_projection(
                    &self.local.cancel(&self.scope(), &id).map_err(local)?,
                    params.include_attachments,
                ));
            }
            let _guard = self.mutation_lock().await?;
            let current = self.local.get(&self.scope(), &id).map_err(local)?;
            if current.state == SendState::InFlight && !self.reconcile(&current).await? {
                self.local.mark_unsent(&self.scope(), &id).map_err(local)?;
            }
            return Ok(operation_projection(
                &self.local.cancel(&self.scope(), &id).map_err(local)?,
                params.include_attachments,
            ));
        }
        if method == "message.retry" && !operation.retry_blocked() {
            self.wake.notify_one();
        }
        Ok(operation_projection(&operation, params.include_attachments))
    }

    pub(super) async fn run(self) {
        let mut operation_cursor = 0;
        let mut confirmation_cursor = 0;
        loop {
            if self.validate_session().await.is_err() {
                tokio::time::sleep(Duration::from_secs(2)).await;
                continue;
            }
            {
                let _guard = self.sending.lock().await;
                if let Ok(Some((row, proof))) = self
                    .local
                    .next_proof_reply(&self.scope(), confirmation_cursor)
                {
                    confirmation_cursor = row;
                    if let Ok(received) = serde_json::from_value::<ReceivedProof>(proof) {
                        if self.reply_to_proof(received).await.is_ok() {
                            let _ = self.local.finish_proof_reply(row);
                        }
                    }
                } else {
                    confirmation_cursor = 0;
                }
                if let Ok(pending) = self.local.pending(&self.scope(), operation_cursor) {
                    if pending.is_empty() {
                        operation_cursor = 0;
                    }
                    for (row, operation_id) in pending {
                        operation_cursor = row;
                        if let Ok(operation) = self.local.get(&self.scope(), &operation_id)
                            && let Err(error) = self.send_operation(operation).await
                        {
                            let detail = match error {
                                TRUST_REQUIRED => "verification_required",
                                ADMISSION_REQUIRED => "admission_required",
                                OPERATION_CONFLICT => "reconciliation_pending",
                                _ => "send_failed",
                            };
                            let pending = (error != TRUST_REQUIRED).then_some(&[][..]);
                            let _ = self.local.send_problem(
                                &self.scope(),
                                &operation_id,
                                detail,
                                pending,
                            );
                        }
                    }
                }
            }
            tokio::select! {
                _ = self.wake.notified() => (),
                _ = tokio::time::sleep(Duration::from_secs(2)) => (),
            }
        }
    }

    pub(super) async fn confirm_members(&self, room: &RoomId) -> RpcResult {
        let _guard = self.mutation_lock().await?;
        let state = self.current_admission(room).await?;
        let trusted = self.check_trust(&state).await?;
        Ok(json!({"room_id": room, "pending_users": trusted.pending.keys().collect::<Vec<_>>()}))
    }

    pub(super) async fn room_send_state(&self, state: &Admission) -> RpcResult {
        use crate::matrix_transport::room_list_check;

        let generation = &state.generation;
        if state.frozen {
            if let Ok(mut rotations) = self.rotations.lock() {
                rotations.remove(&state.room_id);
            }
            return Ok(
                json!({"state":"frozen","send_generation":generation,"departure_ids":state.departure_ids}),
            );
        }
        let syncing = json!({"state":"syncing_members","send_generation":generation});
        if !state.joined.contains_key(self.olm.user_id())
            || matches!(state.kind, RoomKind::Dm { .. }) && state.joined.len() != 2
        {
            return Ok(syncing);
        }
        let trust = room_list_check(async {
            self.check_joined_members(state).await?;
            self.room_trust(state, false).await
        })
        .await
        .ok_or(MATRIX_ERROR)?;
        let Ok(trusted) = trust else {
            return Ok(syncing);
        };
        match room_list_check(self.fetch_room_state(&state.room_id)).await {
            Some(Ok(current)) => {
                if !current
                    .as_ref()
                    .is_some_and(|current| state.matches_send_state(current))
                {
                    self.observe_membership(&state.room_id, current.as_ref())?;
                    return Err(ADMISSION_REQUIRED);
                }
            }
            Some(Err(_)) => return Ok(syncing),
            None if trusted.pending.is_empty() => return Err(MATRIX_ERROR),
            _ => {}
        }
        if !trusted.pending.is_empty() {
            let members = trusted
                .pending
                .iter()
                .map(|(user, reason)| json!({"mxid":user,"reason":reason}))
                .collect::<Vec<_>>();
            return Ok(
                json!({"state":"pending_verification","send_generation":generation,"pending_members":members}),
            );
        }
        let Ok(digest) = trusted.digest(state) else {
            return Ok(syncing);
        };
        let ready = self.rotations.lock().is_ok_and(|rotations| {
            rotations
                .get(&state.room_id)
                .is_some_and(|(previous, trust)| previous == generation && trust == &digest)
        });
        Ok(json!({"state":if ready {"ready"} else {"rotating_keys"},"send_generation":generation}))
    }

    async fn check_trust(&self, state: &Admission) -> Result<TrustedRoom, RpcError> {
        self.room_trust(state, true).await
    }

    async fn direct_invite_roots<'a>(
        &self,
        state: &'a Admission,
    ) -> Result<Option<(&'a str, &'a str)>, RpcError> {
        let RoomKind::Dm {
            direct_invitee_mxid,
        } = &state.kind
        else {
            return Ok(None);
        };
        let owner = state.joined.get(&state.owner).ok_or(ADMISSION_REQUIRED)?;
        let member = state
            .joined
            .get(direct_invitee_mxid)
            .ok_or(ADMISSION_REQUIRED)?;
        let invite_id = member
            .invite_event_id
            .as_deref()
            .ok_or(ADMISSION_REQUIRED)?;
        let roots = member.invite_roots.as_ref().ok_or(ADMISSION_REQUIRED)?;
        if state.joined.len() != 2
            || owner.join_event_id == member.join_event_id
            || owner.join_event_id == invite_id
            || member.join_event_id == invite_id
        {
            return Err(ADMISSION_REQUIRED);
        }
        if self.olm.user_id() == direct_invitee_mxid {
            return Ok(Some((&roots.invitee, &roots.inviter)));
        }
        if self.olm.user_id() != &state.owner {
            return Err(ADMISSION_REQUIRED);
        }
        let invite = self.recovery_event(&state.room_id, invite_id).await?;
        if invite["type"] != "m.room.member"
            || invite["state_key"] != direct_invitee_mxid.as_str()
            || invite["sender"] != state.owner.as_str()
            || invite["content"]["membership"] != "invite"
            || invite.pointer("/unsigned/redacted_because").is_some()
        {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(Some((&roots.inviter, &roots.invitee)))
    }

    async fn room_trust(&self, state: &Admission, sending: bool) -> Result<TrustedRoom, RpcError> {
        let own_id = self.olm.user_id();
        let own_member = state.joined.get(own_id).ok_or(ADMISSION_REQUIRED)?;
        let direct_roots = self.direct_invite_roots(state).await?;
        let mut listed = if sending {
            None
        } else {
            Some(self.joined_peers(state).await?)
        };
        let own = match &mut listed {
            Some(peers) => peers
                .remove(own_id)
                .and_then(Result::ok)
                .ok_or(TRUST_REQUIRED)?,
            None => self.own_peer().await?,
        };
        let mut accounts = BTreeMap::new();
        let mut pending = BTreeMap::new();
        for (user, member) in &state.joined {
            if user == own_id {
                continue;
            }
            let result = match &mut listed {
                Some(peers) => peers.remove(user).ok_or(TRUST_REQUIRED)?,
                None => self
                    .trusted_peer(user)
                    .await
                    .map_err(|_| PendingReason::Unverified),
            };
            let peer = match result {
                Ok(peer) => peer,
                Err(reason) => {
                    pending.insert(user.clone(), reason);
                    continue;
                }
            };
            let Some((own_root, peer_root)) = direct_roots else {
                accounts.insert(user.clone(), peer);
                continue;
            };
            if own.fingerprint != own_root || peer.fingerprint != peer_root {
                return Err(TRUST_REQUIRED);
            }
            let proof = Proof {
                room_id: state.room_id.clone(),
                generation: state.generation.clone(),
                sender: own_id.to_owned(),
                recipient: user.clone(),
                sender_fingerprint: own.fingerprint.clone(),
                recipient_fingerprint: peer.fingerprint.clone(),
                sender_membership: own_member.clone(),
                recipient_membership: member.clone(),
                reply_requested: true,
            };
            let valid_proof = self
                .local
                .proofs(
                    &self.scope(),
                    state.room_id.as_str(),
                    &state.generation,
                    user.as_str(),
                )
                .map_err(local)?
                .into_iter()
                .any(|(device, stored)| {
                    serde_json::from_value::<ReceivedProof>(stored).is_ok_and(|received| {
                        peer.devices.iter().any(|(candidate, keys)| {
                            candidate.as_str() == device && keys.curve == received.sender_key
                        }) && reciprocal(&proof, &received.proof)
                    })
                });
            if !valid_proof {
                pending.insert(user.clone(), PendingReason::Unverified);
                if !sending {
                    continue;
                }
                self.claim_sessions(std::iter::once(user.as_ref())).await?;
                for device in peer.devices.keys() {
                    let _ = self
                        .send_olm(
                            state,
                            user,
                            device,
                            MEMBER_PROOF,
                            &json!(proof),
                            &TransactionId::new(),
                        )
                        .await;
                }
            }
            accounts.insert(user.clone(), peer);
        }
        accounts.insert(own_id.to_owned(), own);
        Ok(TrustedRoom { accounts, pending })
    }

    async fn reply_to_proof(&self, received: ReceivedProof) -> Result<(), RpcError> {
        let proof = received.proof;
        let state = self.current_admission(&proof.room_id).await?;
        if state.generation != proof.generation
            || state.joined.get(&proof.sender) != Some(&proof.sender_membership)
            || state.joined.get(&proof.recipient) != Some(&proof.recipient_membership)
        {
            return Ok(());
        }
        let Some((own_root, peer_root)) = self.direct_invite_roots(&state).await? else {
            return Ok(());
        };
        if proof.recipient_fingerprint != own_root || proof.sender_fingerprint != peer_root {
            return Ok(());
        }
        let own = self.own_peer().await?;
        let peer = self.trusted_peer(&proof.sender).await?;
        if own.fingerprint != proof.recipient_fingerprint
            || peer.fingerprint != proof.sender_fingerprint
            || !peer
                .devices
                .values()
                .any(|keys| keys.curve == received.sender_key)
        {
            return Ok(());
        }
        let reply = Proof {
            room_id: proof.room_id,
            generation: proof.generation,
            sender: proof.recipient,
            recipient: proof.sender,
            sender_fingerprint: proof.recipient_fingerprint,
            recipient_fingerprint: proof.sender_fingerprint,
            sender_membership: proof.recipient_membership,
            recipient_membership: proof.sender_membership,
            reply_requested: false,
        };
        self.claim_sessions(std::iter::once(reply.recipient.as_ref()))
            .await?;
        for device in peer.devices.keys() {
            self.send_olm(
                &state,
                &reply.recipient,
                device,
                MEMBER_PROOF,
                &json!(reply),
                &TransactionId::new(),
            )
            .await?;
        }
        Ok(())
    }

    pub(super) async fn claim_sessions(
        &self,
        users: impl Iterator<Item = &UserId>,
    ) -> Result<(), RpcError> {
        if let Some((id, request)) = self
            .olm
            .get_missing_sessions(users)
            .await
            .map_err(|_| CRYPTO_ERROR)?
        {
            let response = crate::matrix_transport::send_sdk(&self.client, request)
                .await
                .map_err(|_| MATRIX_ERROR)?;
            if !response.failures.is_empty() {
                return Err(TRUST_REQUIRED);
            }
            self.olm
                .mark_request_as_sent(&id, &response)
                .await
                .map_err(|_| CRYPTO_ERROR)?;
        }
        Ok(())
    }

    pub(super) async fn encrypt_olm(
        &self,
        peer: &UserId,
        device: &DeviceId,
        event_type: &str,
        content: &Value,
    ) -> Result<Value, RpcError> {
        let device = self
            .olm
            .get_device(peer, device, None)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .filter(|device| device.is_cross_signing_trusted())
            .ok_or(TRUST_REQUIRED)?;
        let encrypted = device
            .encrypt_event_raw(event_type, content, CollectStrategy::OnlyTrustedDevices)
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        Ok(json!({"messages": {peer.as_str(): {device.device_id().as_str(): encrypted}}}))
    }

    async fn send_olm(
        &self,
        state: &Admission,
        peer: &UserId,
        device: &DeviceId,
        event_type: &str,
        content: &Value,
        txn: &TransactionId,
    ) -> Result<(), RpcError> {
        let before = self.trusted_peer(peer).await?;
        let expected = content["recipient_fingerprint"]
            .as_str()
            .ok_or(TRUST_REQUIRED)?;
        if before.fingerprint != expected || !before.devices.contains_key(device) {
            return Err(TRUST_REQUIRED);
        }
        let encrypted = self.encrypt_olm(peer, device, event_type, content).await?;
        if self.trusted_peer(peer).await? != before
            || content["sender_fingerprint"] != self.own_peer().await?.fingerprint
        {
            return Err(TRUST_REQUIRED);
        }
        self.same_admission(state).await?;
        self.send_to_device(state, txn.as_str(), &encrypted).await
    }

    pub(super) async fn send_to_device(
        &self,
        state: &Admission,
        txn: &str,
        encrypted: &Value,
    ) -> Result<(), RpcError> {
        let (status, _) = crate::matrix_transport::request(
            &self.client,
            Method::PUT,
            &[
                "_matrix",
                "client",
                "v3",
                "sendToDevice",
                "m.room.encrypted",
                txn,
            ],
            &[("evernet_room_id", state.room_id.as_str())],
            Some(encrypted),
            Some(&state.generation),
        )
        .await
        .map_err(|_| MATRIX_ERROR)?;
        if status.is_success() {
            Ok(())
        } else {
            Err(ADMISSION_REQUIRED)
        }
    }

    async fn send_operation(&self, mut operation: Operation) -> Result<(), RpcError> {
        if operation.sender_join_expired() {
            return Err(ADMISSION_REQUIRED);
        }
        let room = RoomId::parse(operation.room_id.as_str()).map_err(|_| INVALID_PARAMS)?;
        if operation.state == SendState::InFlight && self.reconcile(&operation).await? {
            return Ok(());
        }
        let revoked = match &operation.payload {
            Message::Attachment(attachment) => self
                .local
                .file_key_revoked(
                    &self.scope(),
                    &attachment.resource_ref(),
                    &attachment.source_id,
                    &attachment.content_id,
                )
                .map_err(local)?,
            _ => false,
        };
        if operation.redacted || revoked {
            if operation.state == SendState::InFlight {
                self.local
                    .mark_unsent(&self.scope(), &operation.operation_id)
                    .map_err(local)?;
            }
            self.local
                .cancel(&self.scope(), &operation.operation_id)
                .map_err(local)?;
            return Ok(());
        }
        let state = match operation.sender_join_for_send() {
            Some(original_join) => {
                let state = self.current_admission(&room).await?;
                state
                    .joined
                    .get(self.olm.user_id())
                    .is_some_and(|member| member.join_event_id.as_str() == original_join)
                    .then_some(state)
            }
            None => None,
        };
        let Some(state) = state else {
            self.local
                .expire_sender_join(&self.scope(), &operation.operation_id)
                .map_err(local)?;
            return Err(ADMISSION_REQUIRED);
        };
        self.check_joined_members(&state).await?;
        let trusted = self.check_trust(&state).await?;
        if !trusted.pending.is_empty() {
            let pending = trusted
                .pending
                .keys()
                .map(|user| user.as_str())
                .collect::<Vec<_>>();
            self.local
                .send_problem(
                    &self.scope(),
                    &operation.operation_id,
                    "verification_required",
                    Some(&pending),
                )
                .map_err(local)?;
            return Err(TRUST_REQUIRED);
        }
        let trust_digest = trusted.digest(&state)?;
        self.check_message_target(&state, &operation.payload)
            .await?;
        if operation.prepared.as_ref().is_some_and(|prepared| {
            prepared.generation != state.generation || prepared.trust_digest != trust_digest
        }) {
            self.local
                .mark_unsent(&self.scope(), &operation.operation_id)
                .map_err(local)?;
            operation.prepared = None;
        }
        let prepared = match operation.prepared {
            Some(prepared) => prepared,
            None => {
                let ciphertext = self
                    .encrypt_message(&state, &trusted, &operation.payload)
                    .await?;
                let prepared = Prepared {
                    generation: state.generation.clone(),
                    trust_digest,
                    ciphertext,
                };
                self.local
                    .prepare(&self.scope(), &operation.operation_id, &prepared)
                    .map_err(local)?;
                prepared
            }
        };
        self.recheck_trust(&state, &trusted).await?;
        if prepared.ciphertext["session_id"].is_string() {
            self.rotations.lock().map_err(|_| CRYPTO_ERROR)?.insert(
                state.room_id.clone(),
                (state.generation.clone(), prepared.trust_digest.clone()),
            );
        }
        let route = send_route(&operation.room_id, &operation.txn_id, &operation.payload);
        let (status, response) = if let Message::Attachment(attachment) = &operation.payload {
            self.validate_session().await?;
            if self
                .local
                .file_key_revoked(
                    &self.scope(),
                    &attachment.resource_ref(),
                    &attachment.source_id,
                    &attachment.content_id,
                )
                .map_err(local)?
            {
                return Err(ADMISSION_REQUIRED);
            }
            crate::matrix_transport::send_attachment(
                &self.client,
                &route,
                &prepared.ciphertext,
                &prepared.generation,
                &attachment.source_id,
            )
            .await
            .map_err(|_| MATRIX_ERROR)?
        } else {
            self.request(
                Method::PUT,
                &route,
                Some(&prepared.ciphertext),
                Some(&prepared.generation),
            )
            .await?
        };
        if !status.is_success() {
            return Err(MATRIX_ERROR);
        }
        let event = response["event_id"]
            .as_str()
            .filter(|id| is_event(id))
            .ok_or(MATRIX_ERROR)?;
        self.local
            .confirm(&self.scope(), &operation.operation_id, room.as_str(), event)
            .map_err(local)
    }

    async fn reconcile(&self, operation: &Operation) -> Result<bool, RpcError> {
        let prepared = operation.prepared.as_ref().ok_or(OPERATION_CONFLICT)?;
        let route = send_route(&operation.room_id, &operation.txn_id, &operation.payload);
        let (path, body_sha256) = crate::matrix_transport::request_binding(
            &self.client,
            &Method::PUT,
            &route,
            &prepared.ciphertext,
        )
        .map_err(|_| OPERATION_CONFLICT)?;
        self.validate_session().await?;
        let (status, response) = crate::matrix_transport::request(
            &self.client,
            Method::GET,
            &[
                "_evernet",
                "matrix",
                "v1",
                "rooms",
                &operation.room_id,
                "transactions",
                &operation.txn_id,
            ],
            &[
                ("method", "PUT"),
                ("path", &path),
                ("body_sha256", &body_sha256),
                ("generation", &prepared.generation),
            ],
            None,
            None,
        )
        .await
        .map_err(|_| OPERATION_CONFLICT)?;
        if !status.is_success()
            || !transaction_matches(
                &response,
                operation,
                &self.scope(),
                &path,
                &body_sha256,
                &prepared.generation,
            )
        {
            return Err(OPERATION_CONFLICT);
        }
        match response["state"].as_str() {
            Some("sent") => {
                let event = response["event_id"]
                    .as_str()
                    .filter(|id| is_event(id))
                    .ok_or(MATRIX_ERROR)?;
                self.local
                    .confirm(
                        &self.scope(),
                        &operation.operation_id,
                        &operation.room_id,
                        event,
                    )
                    .map_err(local)?;
                Ok(true)
            }
            Some("not_received") if response.get("event_id") == Some(&Value::Null) => Ok(false),
            _ => Err(OPERATION_CONFLICT),
        }
    }

    pub(super) async fn same_admission(&self, state: &Admission) -> Result<Admission, RpcError> {
        let current = self.current_admission(&state.room_id).await?;
        if !state.matches_send_state(&current) {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(current)
    }

    async fn recheck_trust(
        &self,
        state: &Admission,
        expected: &TrustedRoom,
    ) -> Result<(), RpcError> {
        let current = self.check_trust(state).await?;
        if current.accounts != expected.accounts || !current.pending.is_empty() {
            return Err(TRUST_REQUIRED);
        }
        self.same_admission(state).await.map(|_| ())
    }

    async fn check_joined_members(&self, state: &Admission) -> Result<(), RpcError> {
        let (status, response) = self
            .request(
                Method::GET,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    state.room_id.as_str(),
                    "joined_members",
                ],
                None,
                None,
            )
            .await?;
        let joined = response["joined"].as_object().ok_or(ADMISSION_REQUIRED)?;
        if !status.is_success()
            || joined.len() != state.joined.len()
            || !state
                .joined
                .keys()
                .all(|user| joined.contains_key(user.as_str()))
        {
            return Err(ADMISSION_REQUIRED);
        }
        Ok(())
    }

    async fn encrypt_message(
        &self,
        state: &Admission,
        trusted: &TrustedRoom,
        payload: &Message,
    ) -> Result<Value, RpcError> {
        let Some(content) = payload.content() else {
            return Ok(json!({}));
        };
        self.claim_sessions(state.joined.keys().map(AsRef::as_ref))
            .await?;
        self.check_joined_members(state).await?;
        self.recheck_trust(state, trusted).await?;
        self.rotations
            .lock()
            .map_err(|_| CRYPTO_ERROR)?
            .remove(&state.room_id);
        self.olm
            .discard_room_key(&state.room_id)
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        let key_requests = self
            .olm
            .share_room_key(
                &state.room_id,
                state.joined.keys().map(AsRef::as_ref),
                EncryptionSettings {
                    history_visibility: HistoryVisibility::Joined,
                    sharing_strategy: CollectStrategy::OnlyTrustedDevices,
                    ..Default::default()
                },
            )
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        let mut recipients = BTreeSet::new();
        for request in &key_requests {
            if request.event_type != ToDeviceEventType::RoomEncrypted {
                continue;
            }
            for (user, devices) in &request.messages {
                let peer = trusted.accounts.get(user).ok_or(TRUST_REQUIRED)?;
                for device in devices.keys() {
                    let matrix_sdk::ruma::to_device::DeviceIdOrAllDevices::DeviceId(device) =
                        device
                    else {
                        return Err(TRUST_REQUIRED);
                    };
                    if !peer.devices.contains_key(device) {
                        return Err(TRUST_REQUIRED);
                    }
                    recipients.insert(user.as_str());
                }
            }
        }
        if state
            .joined
            .keys()
            .any(|user| user != self.olm.user_id() && !recipients.contains(user.as_str()))
        {
            return Err(TRUST_REQUIRED);
        }
        let ciphertext =
            Self::encrypt_room_content(&self.olm, &state.room_id, &state.generation, content)
                .await?;
        for request in key_requests {
            if request.event_type == ToDeviceEventType::RoomEncrypted {
                self.recheck_trust(state, trusted).await?;
                self.send_to_device(
                    state,
                    request.txn_id.as_str(),
                    &json!({"messages": request.messages}),
                )
                .await?;
            }
            self.olm
                .mark_request_as_sent(&request.txn_id, &send_event_to_device::v3::Response::new())
                .await
                .map_err(|_| CRYPTO_ERROR)?;
        }
        Ok(ciphertext)
    }

    pub(in crate::identity) async fn encrypt_room_content(
        olm: &matrix_sdk_crypto::OlmMachine,
        room: &RoomId,
        generation: &str,
        mut content: Value,
    ) -> RpcResult {
        let session = olm
            .store()
            .get_outbound_group_session(room)
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .ok_or(CRYPTO_ERROR)?;
        let device = olm
            .store()
            .load_account()
            .await
            .map_err(|_| CRYPTO_ERROR)?
            .ok_or(CRYPTO_ERROR)?;
        if device.user_id() != olm.user_id()
            || device.device_id() != olm.device_id()
            || device.identity_keys() != olm.identity_keys()
        {
            return Err(CRYPTO_ERROR);
        }
        content[SEND_GENERATION] = json!(generation);
        let message = signed_message(
            room,
            olm.user_id(),
            olm.device_id(),
            session.session_id(),
            &content,
        )
        .ok_or(CRYPTO_ERROR)?;
        content[DEVICE_SIGNATURE] = json!(device.sign(&message).to_base64());
        let content = Raw::new(&content)
            .map_err(|_| CRYPTO_ERROR)?
            .cast_unchecked();
        let encrypted =
            AssertUnwindSafe(olm.encrypt_room_event_raw(room, "m.room.message", &content))
                .catch_unwind()
                .await
                .map_err(|_| CRYPTO_ERROR)?
                .map_err(|_| CRYPTO_ERROR)?;
        let mut ciphertext = encrypted
            .content
            .deserialize_as::<Value>()
            .map_err(|_| CRYPTO_ERROR)?;
        if ciphertext["session_id"] != session.session_id() {
            return Err(CRYPTO_ERROR);
        }
        ciphertext[SEND_GENERATION] = json!(generation);
        Ok(ciphertext)
    }
}

fn send_route<'a>(room: &'a str, txn: &'a str, action: &'a Message) -> [&'a str; 8] {
    let (route, target) = match action {
        Message::Redact { target } => ("redact", target.as_str()),
        _ => ("send", "m.room.encrypted"),
    };
    ["_matrix", "client", "v3", "rooms", room, route, target, txn]
}

fn operation_projection(operation: &Operation, include_attachments: bool) -> Value {
    let mut result = json!(operation);
    if let Message::Attachment(_) = &operation.payload
        && let Some(fields) = result["action"].as_object_mut()
    {
        for field in ["age_key", "source_secret", "thumbnail"] {
            if let Some(mut value) = fields.remove(field) {
                crate::wipe_json(&mut value);
            }
        }
        if !include_attachments {
            result["action"] = json!({"kind":"text","text":"[附件]"});
        }
    }
    if operation.retry_blocked() {
        result["last_error"] = json!(crate::local::SENDER_JOIN_EXPIRED);
        result["pending_members"] = json!([]);
    }
    if operation.cleared || operation.redacted {
        result
            .as_object_mut()
            .expect("operation object")
            .remove("action");
    }
    if operation.cleared {
        result["cleared"] = json!(true);
    }
    if operation.redacted {
        result["redacted"] = json!(true);
    }
    result
}

fn transaction_matches(
    response: &Value,
    operation: &Operation,
    scope: &crate::local::Scope<'_>,
    path: &str,
    digest: &str,
    generation: &str,
) -> bool {
    response["txn_id"] == operation.txn_id
        && response["room_id"] == operation.room_id
        && response["device_id"] == scope.device
        && response["mxid"] == scope.mxid
        && response["method"] == "PUT"
        && response["path"] == path
        && response["body_sha256"] == digest
        && response["generation"] == generation
}

fn reciprocal(outgoing: &Proof, incoming: &Proof) -> bool {
    incoming.room_id == outgoing.room_id
        && incoming.generation == outgoing.generation
        && incoming.sender == outgoing.recipient
        && incoming.recipient == outgoing.sender
        && incoming.sender_fingerprint == outgoing.recipient_fingerprint
        && incoming.recipient_fingerprint == outgoing.sender_fingerprint
        && incoming.sender_membership == outgoing.recipient_membership
        && incoming.recipient_membership == outgoing.sender_membership
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::local::{LocalError, LocalStore, Scope, Watermark};
    use std::path::Path;

    #[tokio::test]
    async fn olm_devices_require_each_senders_own_verification() {
        use matrix_sdk::ruma::{
            api::{
                IncomingResponseExt,
                client::keys::{claim_keys, get_keys},
            },
            device_id,
            exports::http,
            room_id, user_id,
        };
        use matrix_sdk_crypto::{
            DecryptionSettings, EncryptionSyncChanges, OlmMachine, TrustRequirement,
        };

        let alice = OlmMachine::new(user_id!("@alice:example.test"), device_id!("ALICE")).await;
        let bob = OlmMachine::new(user_id!("@bob:example.test"), device_id!("BOB")).await;
        let carol = OlmMachine::new(user_id!("@carol:example.test"), device_id!("CAROL")).await;
        let unsigned = OlmMachine::new(carol.user_id(), device_id!("UNSIGNED")).await;
        let room = room_id!("!group:example.test");
        let mut keys = json!({
            "device_keys": {}, "master_keys": {}, "self_signing_keys": {}, "user_signing_keys": {}, "failures": {},
        });
        let mut one_time_keys = json!({});
        for machine in [&alice, &bob, &carol] {
            let user = machine.user_id().as_str();
            one_time_keys[user] =
                crate::identity::tests::add_contact_keys(machine, &mut keys).await;
        }
        let unsigned_device = unsigned
            .get_device(unsigned.user_id(), unsigned.device_id(), None)
            .await
            .unwrap()
            .unwrap();
        keys["device_keys"][carol.user_id().as_str()]["UNSIGNED"] =
            json!(unsigned_device.as_device_keys());
        let keys_response = get_keys::v3::Response::try_from_http_response(http::Response::new(
            serde_json::to_vec(&keys).unwrap().as_slice(),
        ))
        .unwrap();
        for machine in [&alice, &bob, &carol] {
            machine
                .mark_request_as_sent(&TransactionId::new(), &keys_response)
                .await
                .unwrap();
        }
        let mut verification_views = BTreeMap::new();
        for (signer, contact) in [
            (&alice, &bob),
            (&alice, &carol),
            (&bob, &alice),
            (&carol, &alice),
        ] {
            let identity = signer
                .get_identity(contact.user_id(), None)
                .await
                .unwrap()
                .unwrap();
            let matrix_sdk_crypto::UserIdentity::Other(identity) = identity else {
                panic!("expected peer identity");
            };
            let signatures = identity.verify().await.unwrap();
            let verification_view = verification_views
                .entry(signer.user_id())
                .or_insert_with(|| keys.clone());
            let uploaded = json!(signatures.signed_keys);
            let signed = uploaded[contact.user_id().as_str()]
                .as_object()
                .unwrap()
                .values()
                .next()
                .unwrap();
            let signing = matrix_sdk_crypto::types::CrossSigningKey::deserialize(
                &keys["user_signing_keys"][signer.user_id().as_str()],
            )
            .unwrap();
            let signed_root =
                matrix_sdk_crypto::types::CrossSigningKey::deserialize(signed).unwrap();
            assert!(super::super::contacts::signed_by(&signing, &signed_root));
            let mut tampered = signed_root.clone();
            tampered.user_id = signer.user_id().to_owned();
            assert!(!super::super::contacts::signed_by(&signing, &tampered));
            let unsigned_root = matrix_sdk_crypto::types::CrossSigningKey::deserialize(
                &keys["master_keys"][contact.user_id().as_str()],
            )
            .unwrap();
            assert!(!super::super::contacts::signed_by(&signing, &unsigned_root));
            verification_view["master_keys"][contact.user_id().as_str()] = signed.clone();
            let verified = get_keys::v3::Response::try_from_http_response(http::Response::new(
                serde_json::to_vec(verification_view).unwrap().as_slice(),
            ))
            .unwrap();
            signer
                .mark_request_as_sent(&TransactionId::new(), &verified)
                .await
                .unwrap();
            assert!(
                signer
                    .get_identity(contact.user_id(), None)
                    .await
                    .unwrap()
                    .unwrap()
                    .is_verified()
            );
        }
        assert!(
            !bob.get_identity(carol.user_id(), None)
                .await
                .unwrap()
                .unwrap()
                .is_verified()
        );

        let content = json!({"room_id": room, "marker": "olm-direct"});
        let bob_to_carol = bob
            .get_device(carol.user_id(), carol.device_id(), None)
            .await
            .unwrap()
            .unwrap();
        assert!(
            bob_to_carol
                .encrypt_event_raw(
                    "org.evernet.test",
                    &content,
                    CollectStrategy::OnlyTrustedDevices
                )
                .await
                .is_err()
        );
        let ids = [bob.user_id(), carol.user_id()];
        let (claim_id, _) = alice
            .get_missing_sessions(ids.into_iter())
            .await
            .unwrap()
            .unwrap();
        let claim_json = json!({"failures": {}, "one_time_keys": one_time_keys});
        let claimed = claim_keys::v3::Response::try_from_http_response(http::Response::new(
            serde_json::to_vec(&claim_json).unwrap().as_slice(),
        ))
        .unwrap();
        alice
            .mark_request_as_sent(&claim_id, &claimed)
            .await
            .unwrap();
        let alice_to_unsigned = alice
            .get_device(carol.user_id(), unsigned.device_id(), None)
            .await
            .unwrap()
            .unwrap();
        assert!(
            alice_to_unsigned
                .encrypt_event_raw(
                    "org.evernet.test",
                    &content,
                    CollectStrategy::OnlyTrustedDevices
                )
                .await
                .is_err()
        );
        let settings = EncryptionSettings {
            history_visibility: HistoryVisibility::Joined,
            sharing_strategy: CollectStrategy::OnlyTrustedDevices,
            ..Default::default()
        };
        let requests = alice
            .share_room_key(room, ids.into_iter(), settings.clone())
            .await
            .unwrap();
        let mut recipients = BTreeSet::new();
        for request in requests {
            if request.event_type != ToDeviceEventType::RoomEncrypted {
                continue;
            }
            for recipient in [&bob, &carol] {
                if let Some(devices) = request.messages.get(recipient.user_id()) {
                    assert_eq!(devices.len(), 1);
                    assert_eq!(
                        devices.keys().next().unwrap().to_string(),
                        recipient.device_id().as_str()
                    );
                    let encrypted = devices
                        .values()
                        .next()
                        .unwrap()
                        .deserialize_as::<Value>()
                        .unwrap();
                    let event = Raw::new(&json!({"type":"m.room.encrypted", "sender":alice.user_id(), "content":encrypted})).unwrap().cast_unchecked();
                    recipient
                        .receive_sync_changes(
                            EncryptionSyncChanges {
                                to_device_events: vec![event],
                                changed_devices: &Default::default(),
                                one_time_keys_counts: &Default::default(),
                                unused_fallback_keys: None,
                                next_batch_token: None,
                            },
                            &DecryptionSettings {
                                sender_device_trust_requirement: TrustRequirement::CrossSigned,
                            },
                        )
                        .await
                        .unwrap();
                    recipients.insert(recipient.device_id().as_str());
                }
            }
            alice
                .mark_request_as_sent(&request.txn_id, &send_event_to_device::v3::Response::new())
                .await
                .unwrap();
        }
        assert_eq!(recipients, BTreeSet::from(["BOB", "CAROL"]));
        let plaintext = Raw::new(&json!({"msgtype":"m.text", "body":"trusted group"}))
            .unwrap()
            .cast_unchecked();
        let ciphertext = alice
            .encrypt_room_event_raw(room, "m.room.message", &plaintext)
            .await
            .unwrap();
        let event = Raw::new(&json!({
            "event_id":"$event", "origin_server_ts":1, "sender":alice.user_id(),
            "type":"m.room.encrypted", "content":ciphertext.content,
        }))
        .unwrap()
        .cast_unchecked();
        assert!(bob.is_room_key_available(&event, room).await.unwrap());
        assert!(carol.is_room_key_available(&event, room).await.unwrap());
        assert!(!unsigned.is_room_key_available(&event, room).await.unwrap());
        let decryption = DecryptionSettings {
            sender_device_trust_requirement: TrustRequirement::CrossSigned,
        };
        for reader in [&bob, &carol] {
            let actual = reader
                .decrypt_room_event(&event, room, &decryption)
                .await
                .unwrap();
            assert_eq!(
                actual.event.deserialize_as::<Value>().unwrap()["content"]["body"],
                "trusted group"
            );
        }

        assert!(alice.discard_room_key(room).await.unwrap());
        let after_leave = alice
            .share_room_key(room, std::iter::once(bob.user_id()), settings)
            .await
            .unwrap();
        let mut bob_received_new_key = false;
        for request in after_leave {
            assert!(!request.messages.contains_key(carol.user_id()));
            if request.event_type == ToDeviceEventType::RoomEncrypted {
                bob_received_new_key |= request.messages.contains_key(bob.user_id());
            }
            alice
                .mark_request_as_sent(&request.txn_id, &send_event_to_device::v3::Response::new())
                .await
                .unwrap();
        }
        assert!(bob_received_new_key);
        let after_leave = alice
            .encrypt_room_event_raw(room, "m.room.message", &plaintext)
            .await
            .unwrap();
        let post_leave_event = Raw::new(&json!({
            "event_id":"$after-leave", "origin_server_ts":2, "sender":alice.user_id(),
            "type":"m.room.encrypted", "content":after_leave.content,
        }))
        .unwrap()
        .cast_unchecked();
        assert!(
            !carol
                .is_room_key_available(&post_leave_event, room)
                .await
                .unwrap()
        );
        assert!(
            carol
                .decrypt_room_event(&post_leave_event, room, &decryption)
                .await
                .is_err()
        );
    }

    #[test]
    fn reconciliation_requires_exact_path_target_body_and_generation() {
        let store = LocalStore::open(Path::new(":memory:")).unwrap();
        let scope = Scope {
            mxid: "@sender:example.test",
            device: "DEVICE",
        };
        let room = "!room:example.test";
        let action = Message::Redact {
            target: "$target".into(),
        };
        let operation = store.enqueue(&scope, "operation", room, &action).unwrap();
        assert_eq!(
            send_route(room, &operation.txn_id, &action)[5..],
            ["redact", "$target", "operation"]
        );
        let path = "/_matrix/client/v3/rooms/!room:example.test/redact/$target/operation";
        let evidence = json!({
            "txn_id": "operation", "room_id": room, "device_id": scope.device, "mxid": scope.mxid,
            "method": "PUT", "path": path, "body_sha256": "digest", "generation": "generation",
            "state": "sent", "event_id": "$confirmed",
        });
        assert!(transaction_matches(
            &evidence,
            &operation,
            &scope,
            path,
            "digest",
            "generation"
        ));
        for key in [
            "txn_id",
            "room_id",
            "device_id",
            "mxid",
            "method",
            "path",
            "body_sha256",
            "generation",
        ] {
            let mut changed = evidence.clone();
            changed[key] = json!("different");
            assert!(
                !transaction_matches(&changed, &operation, &scope, path, "digest", "generation"),
                "{key}"
            );
            changed.as_object_mut().unwrap().remove(key);
            assert!(
                !transaction_matches(&changed, &operation, &scope, path, "digest", "generation"),
                "{key}"
            );
        }
    }

    #[test]
    fn cleared_operations_hide_action_even_when_retried_or_looked_up() {
        let store = LocalStore::open(Path::new(":memory:")).unwrap();
        let scope = Scope {
            mxid: "@sender:example.test",
            device: "DEVICE",
        };
        let room = "!room:example.test";
        let action = Message::Text {
            body: "old plaintext".into(),
        };
        let operation = store.enqueue(&scope, "older", room, &action).unwrap();
        assert_eq!(
            operation_projection(&operation, false)["action"]["text"],
            "old plaintext"
        );
        store
            .clear(
                &scope,
                room,
                &Watermark {
                    event_id: Some("$boundary".into()),
                    token: "cursor".into(),
                    join_event_id: "$join".into(),
                },
            )
            .unwrap();
        for operation in [
            store.get(&scope, "older").unwrap(),
            store.enqueue(&scope, "older", room, &action).unwrap(),
            store
                .operations(&scope, room, 0, 12)
                .unwrap()
                .pop()
                .unwrap()
                .1,
            store.cancel(&scope, "older").unwrap(),
        ] {
            let projected = operation_projection(&operation, false);
            assert_eq!(projected["cleared"], true);
            assert!(projected.get("action").is_none());
        }
        let fresh = store
            .enqueue(
                &scope,
                "newer",
                room,
                &Message::Text {
                    body: "new plaintext".into(),
                },
            )
            .unwrap();
        assert_eq!(
            operation_projection(&fresh, false)["action"]["text"],
            "new plaintext"
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn confirmed_redaction_hides_original_and_edits_after_local_restore() {
        use super::super::tests::stored_messaging;

        const ROOM: &str = "!room:example.test";
        const USER: &str = "@sender:example.test";
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let (sender, storage) = stored_messaging(root.path(), &secrets, USER, "SENDER").await;
        let original = Message::Text {
            body: "original plaintext".into(),
        };
        let edit = Message::Edit {
            target: "$original".into(),
            body: "edited plaintext".into(),
        };
        let redact = Message::Redact {
            target: "$original".into(),
        };
        let prepare = |id, payload| {
            sender
                .local
                .enqueue(&sender.scope(), id, ROOM, payload)
                .unwrap();
            sender
                .local
                .prepare(
                    &sender.scope(),
                    id,
                    &Prepared {
                        generation: "generation".into(),
                        trust_digest: "digest".into(),
                        ciphertext: json!({}),
                    },
                )
                .unwrap();
        };
        prepare("original", &original);
        sender
            .local
            .confirm(&sender.scope(), "original", ROOM, "$original")
            .unwrap();
        prepare("edit", &edit);
        sender
            .local
            .confirm(&sender.scope(), "edit", ROOM, "$edit")
            .unwrap();
        prepare("redaction", &redact);
        let status = json!({"session_generation":1,"operation_id":"original"});
        assert_eq!(
            sender.call("message.status", &status).await.unwrap()["action"]["text"],
            "original plaintext"
        );
        sender
            .local
            .confirm(&sender.scope(), "redaction", ROOM, "$redaction")
            .unwrap();
        assert!(
            sender
                .call("message.status", &status)
                .await
                .unwrap()
                .get("action")
                .is_none()
        );
        let queued = sender
            .local
            .enqueue(&sender.scope(), "pending-edit", ROOM, &edit)
            .unwrap();
        sender.send_operation(queued).await.unwrap();
        assert_eq!(
            sender
                .local
                .get(&sender.scope(), "pending-edit")
                .unwrap()
                .state,
            SendState::Cancelled
        );
        let fresh = Message::Text {
            body: "later plaintext".into(),
        };
        prepare("later", &fresh);
        sender
            .local
            .confirm(&sender.scope(), "later", ROOM, "$later")
            .unwrap();
        sender
            .local
            .clear(
                &sender.scope(),
                ROOM,
                &Watermark {
                    event_id: Some("$later".into()),
                    token: "watermark".into(),
                    join_event_id: "$join".into(),
                },
            )
            .unwrap();
        drop(sender);
        drop(storage.close().await.unwrap());

        let (sender, _storage) = stored_messaging(root.path(), &secrets, USER, "SENDER").await;
        sender.local.restore(&sender.scope(), ROOM).unwrap();
        for (id, event, payload) in [
            ("original", "$original", &original),
            ("edit", "$edit", &edit),
        ] {
            for method in ["message.status", "message.retry"] {
                let value = sender
                    .call(method, &json!({"session_generation":1,"operation_id":id}))
                    .await
                    .unwrap();
                assert_eq!(value["event_id"], event);
                assert_eq!(value["txn_id"], id);
                assert_eq!(value["redacted"], true);
                assert!(value.get("action").is_none());
            }
            let duplicate = sender
                .local
                .enqueue(&sender.scope(), id, ROOM, payload)
                .unwrap();
            assert!(
                operation_projection(&duplicate, false)
                    .get("action")
                    .is_none()
            );
            assert_eq!(
                sender
                    .local
                    .enqueue(&sender.scope(), id, ROOM, &fresh)
                    .unwrap_err(),
                LocalError::Conflict
            );
        }
        let list = sender
            .call(
                "message.list",
                &json!({"session_generation":1,"room_id":ROOM}),
            )
            .await
            .unwrap();
        let items = list["items"].as_array().unwrap();
        assert!(
            items[..2]
                .iter()
                .all(|item| item["redacted"] == true && item.get("action").is_none())
        );
        assert_eq!(items.last().unwrap()["action"]["text"], "later plaintext");
    }
}

impl Message {
    fn valid(&self) -> bool {
        let valid_body = |body: &str| !body.is_empty() && body.len() <= 8192;
        match self {
            Self::Attachment(attachment) => attachment.valid(),
            Self::Text { body } => valid_body(body),
            Self::Reply { target, body } | Self::Edit { target, body } => {
                is_event(target) && valid_body(body)
            }
            Self::Redact { target } => is_event(target),
        }
    }

    fn content(&self) -> Option<Value> {
        Some(match self {
            Self::Attachment(attachment) => json!({
                "msgtype": ATTACHMENT_TYPE, "body": attachment.filename, ATTACHMENT_TYPE: attachment,
            }),
            Self::Text { body } => json!({"msgtype": "m.text", "body": body}),
            Self::Reply { target, body } => json!({
                "msgtype": "m.text", "body": body, "m.relates_to": {"m.in_reply_to": {"event_id": target}},
            }),
            Self::Edit { target, body } => json!({
                "msgtype": "m.text", "body": format!("* {body}"),
                "m.new_content": {"msgtype": "m.text", "body": body},
                "m.relates_to": {"rel_type": "m.replace", "event_id": target},
            }),
            Self::Redact { .. } => return None,
        })
    }
}

use std::collections::{BTreeMap, VecDeque};

use matrix_sdk::{
    RoomState,
    deserialized_responses::{DeviceLinkProblem, VerificationLevel},
    ruma::{
        DeviceKeyAlgorithm, EventId, OwnedEventId, OwnedRoomId, OwnedUserId, RoomId, UserId,
        api::client::read_marker::set_read_marker,
        events::receipt::{ReceiptThread, ReceiptType},
        serde::{Base64, Raw, base64::UrlSafe},
    },
};
use matrix_sdk_crypto::{
    DecryptionSettings, MegolmError, TrustRequirement,
    types::events::room::encrypted::{EncryptedEvent, RoomEventEncryptionScheme},
    vodozemac::Ed25519Signature,
};
use reqwest::Method;
use serde::Deserialize;
use serde_json::{Value, json};
use tokio::time::{Duration, Instant, timeout_at};

use super::{
    ADMISSION_REQUIRED, CRYPTO_ERROR, INVALID_PARAMS, MATRIX_ERROR, Messaging, RoomKind, RpcError,
    RpcResult, STORAGE_ERROR, TIMELINE_UNPROVEN,
    contacts::Peer,
    is_event, local,
    sending::{DEVICE_SIGNATURE, SEND_GENERATION, signed_message},
};
use crate::{
    identity::files::{ATTACHMENT_TYPE, Attachment},
    local::Watermark,
    matrix_transport,
};

pub(super) const PAGE_BYTES: usize = 96 * 1024;
const CURSOR_LIMIT: usize = 64;
const UNREAD_PAGE_LIMIT: usize = 4;
const ROOM_LIST_REQUEST_LIMIT: usize = 48;
const ROOM_LIST_TIMEOUT: Duration = Duration::from_secs(2);
const ROOM_STATE_REQUESTS: usize = 5;
const UNREAD_PAGE_REQUESTS: usize = 5;
const UNREAD_EVENT_REQUESTS: usize = 4;

#[derive(Default)]
pub(super) struct Cursors(VecDeque<(String, RoomCursor)>);

struct RoomCursor {
    room: OwnedRoomId,
    from: String,
    to: Option<String>,
}

#[derive(Default)]
struct Unread {
    count: usize,
    last: Option<OwnedEventId>,
    complete: bool,
}

impl Unread {
    fn projection(&self) -> Value {
        let mut value = json!({"unread_count":self.count,"last_read_event_id":self.last});
        if !self.complete {
            value["unread_count_is_lower_bound"] = json!(true);
        }
        value
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct RoomList {
    cursor: Option<String>,
    limit: Option<usize>,
    max_bytes: Option<usize>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct MemberList {
    room_id: OwnedRoomId,
    cursor: Option<OwnedUserId>,
    limit: Option<usize>,
    max_bytes: Option<usize>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Timeline {
    room_id: OwnedRoomId,
    cursor: Option<String>,
    limit: Option<usize>,
    max_bytes: Option<usize>,
    #[serde(default)]
    include_attachments: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Restore {
    room_id: OwnedRoomId,
    event_id: Option<String>,
    cursor: Option<String>,
    limit: Option<usize>,
    max_bytes: Option<usize>,
}

#[derive(Deserialize)]
pub(super) struct MatrixPage {
    pub start: String,
    pub end: Option<String>,
    pub chunk: Vec<Value>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Markers {
    room_id: OwnedRoomId,
    #[serde(
        rename = "m.read.private",
        default,
        deserialize_with = "required_if_present"
    )]
    private_read: Option<String>,
    #[serde(
        rename = "m.fully_read",
        default,
        deserialize_with = "required_if_present"
    )]
    fully_read: Option<String>,
}

fn required_if_present<'de, D: serde::Deserializer<'de>>(
    deserializer: D,
) -> Result<Option<String>, D::Error> {
    String::deserialize(deserializer).map(Some)
}

impl Messaging {
    pub(in crate::identity) fn record_sync_redactions(
        &self,
        rooms: &matrix_sdk_base::sync::RoomUpdates,
    ) -> Result<(), RpcError> {
        let joined = rooms
            .joined
            .iter()
            .map(|(room, update)| (room, &update.timeline));
        let left = rooms
            .left
            .iter()
            .map(|(room, update)| (room, &update.timeline));
        for (room, timeline) in joined.chain(left) {
            let targets = timeline
                .events
                .iter()
                .filter(|event| event.encryption_info().is_none())
                .filter_map(|event| event.raw().deserialize_as::<Value>().ok())
                .filter_map(|event| redaction_target(room, &event))
                .collect::<Vec<_>>();
            self.local
                .record_redactions(&self.scope(), room.as_str(), &targets)
                .map_err(local)?;
        }
        Ok(())
    }

    fn record_redactions(&self, room: &RoomId, events: &[Value]) -> Result<(), RpcError> {
        let targets = events
            .iter()
            .filter_map(|event| redaction_target(room, event))
            .collect::<Vec<_>>();
        self.local
            .record_redactions(&self.scope(), room.as_str(), &targets)
            .map_err(local)
    }

    fn is_redacted(&self, room: &RoomId, event: &Value) -> Result<bool, RpcError> {
        if event.pointer("/unsigned/redacted_because").is_some() {
            return Ok(true);
        }
        let Some(id) = event["event_id"].as_str() else {
            return Ok(false);
        };
        self.local
            .is_redacted(&self.scope(), room.as_str(), id)
            .map_err(local)
    }

    pub(super) async fn rooms(&self, query: RoomList) -> RpcResult {
        let deadline = Instant::now() + ROOM_LIST_TIMEOUT;
        matrix_transport::with_room_list_budget(
            ROOM_LIST_REQUEST_LIMIT,
            deadline,
            Box::pin(self.list_rooms(query, false, deadline)),
        )
        .await
    }

    pub(super) async fn room_invites(&self, query: RoomList) -> RpcResult {
        Box::pin(self.list_rooms(query, true, Instant::now() + ROOM_LIST_TIMEOUT)).await
    }

    async fn list_rooms(&self, query: RoomList, invitations: bool, deadline: Instant) -> RpcResult {
        let limit = match query.limit {
            Some(limit @ 1..=64) => limit,
            None => 32,
            _ => return Err(INVALID_PARAMS),
        };
        let mut cursor = query.cursor.as_deref();
        let mut observing = false;
        let mut omitted = false;
        if !invitations {
            if let Some(rest) = cursor.and_then(|value| value.strip_prefix("observe:")) {
                observing = true;
                cursor = (!rest.is_empty()).then_some(rest);
            }
            if let Some(rest) = cursor.and_then(|value| value.strip_prefix("denied:")) {
                omitted = true;
                cursor = Some(rest);
            }
        }
        let cursor = cursor
            .map(RoomId::parse)
            .transpose()
            .map_err(|_| INVALID_PARAMS)?;
        let mut rooms = self.client.rooms();
        rooms.sort_unstable_by(|left, right| left.room_id().cmp(right.room_id()));
        let cap = page_bytes(query.max_bytes)?;
        let mut rooms = rooms
            .iter()
            .filter(|room| {
                (!invitations || room.state() == RoomState::Invited)
                    && cursor.as_deref().is_none_or(|after| room.room_id() > after)
            })
            .peekable();
        let mut items = Vec::new();
        let mut bytes = 0;
        let mut last = None;
        let finish = |items: &[Value], next: Option<&RoomId>, denied: bool| {
            let scope = if observing { "observe:" } else { "" };
            let evidence = if !invitations && denied {
                "denied:"
            } else {
                ""
            };
            let next = next.map(|room| format!("{scope}{evidence}{room}"));
            Ok(json!({"items":items,"next_cursor":next}))
        };
        let scan_limit = if invitations { limit * 4 } else { limit };
        for _ in 0..scan_limit {
            if items.len() == limit {
                break;
            }
            if !invitations
                && (Instant::now() >= deadline
                    || matrix_transport::requests_left()
                        < ROOM_STATE_REQUESTS + 1 + UNREAD_PAGE_REQUESTS)
            {
                break;
            }
            let Some(room) = rooms.next() else {
                break;
            };
            let room_id = room.room_id();
            let interrupted = || match last {
                _ if omitted => Err(ADMISSION_REQUIRED),
                Some(cursor) => finish(&items, Some(cursor), false),
                None => Err(MATRIX_ERROR),
            };
            let _guard;
            let (state, changed_join) = if invitations {
                (self.lookup_room_state(room_id).await?, false)
            } else {
                _guard = match timeout_at(deadline, self.lock_admission(room_id)).await {
                    Ok(guard) => guard?,
                    Err(_) => return interrupted(),
                };
                let check = matrix_transport::room_list_check(self.fetch_room_state(room_id));
                let state = match timeout_at(deadline, check).await {
                    Ok(Some(result)) => result?,
                    Ok(None) => return interrupted(),
                    Err(_) => return Err(ADMISSION_REQUIRED),
                };
                let changed = self.observe_membership(room_id, state.as_ref())?;
                (state, changed)
            };
            let Some(state) = state else {
                omitted = true;
                last = Some(room_id);
                continue;
            };
            let own = self.olm.user_id();
            let joined = state.joined.contains_key(own);
            let invite = state.invited.get(own);
            let can_manage = joined && !state.frozen && state.owner == own;
            let membership = if joined {
                "joined"
            } else if invite.is_some() {
                "invited"
            } else {
                "left"
            };
            let name = room
                .name()
                .map(|value| value.chars().take(256).collect::<String>())
                .unwrap_or_default();
            let mut item = if invitations {
                let Some(invite) = invite else {
                    last = Some(room_id);
                    continue;
                };
                json!({
                    "room_id": room_id, "inviter_mxid": invite.inviter, "invitee_mxid": own,
                    "invite_event_id": invite.invite_event_id,
                })
            } else {
                let syncing =
                    || json!({"state":"syncing_members","send_generation":state.generation});
                let mut send = match timeout_at(deadline, self.room_send_state(&state)).await {
                    Ok(Err(MATRIX_ERROR)) if !changed_join => return interrupted(),
                    Ok(Err(MATRIX_ERROR)) | Err(_) => syncing(),
                    Ok(result) => result?,
                };
                let unread = if joined {
                    let read = self.list_unread(room_id, deadline);
                    let (result, failures) = matrix_transport::room_list_outcome(read).await;
                    match result {
                        Err(error) if error != MATRIX_ERROR => return Err(error),
                        Ok(value) if !failures.outage => value,
                        _ if !failures.only_outage() => return Err(ADMISSION_REQUIRED),
                        _ if changed_join => {
                            if send["state"] == "ready" || send["state"] == "rotating_keys" {
                                send = syncing();
                            }
                            Unread::default().projection()
                        }
                        _ if send["state"] == "ready"
                            || send["state"] == "rotating_keys"
                                && matches!(state.kind, RoomKind::Dm { .. }) =>
                        {
                            return interrupted();
                        }
                        _ => Unread::default().projection(),
                    }
                } else {
                    json!({"unread_count":0,"last_read_event_id":null})
                };
                json!({
                    "room_id": room_id, "name": name, "membership": membership,
                    "unread": unread,
                    "frozen": state.frozen, "send_generation": state.generation,
                    "send": send,
                    "permissions": {
                        "can_invite": can_manage && state.permissions.can_invite && !matches!(state.kind, RoomKind::Dm { .. }),
                        "can_kick": can_manage && state.permissions.can_kick,
                        "can_leave": joined && !(state.owner == own && state.kind.binding_id().is_some()),
                    },
                    "invite_event_id": invite.map(|invite| &invite.invite_event_id)
                        .or_else(||state.joined.get(own)?.invite_event_id.as_ref()),
                    "join_event_id":state.joined.get(own).map(|member|&member.join_event_id),
                })
            };
            let verified = matches!(
                item["send"]["state"].as_str(),
                Some("ready" | "rotating_keys")
            );
            if !invitations {
                match &state.kind {
                    RoomKind::Dm {
                        direct_invitee_mxid,
                    } => {
                        item["kind"] = json!("dm");
                        item["peer_mxid"] = json!(if direct_invitee_mxid == own {
                            &state.owner
                        } else {
                            direct_invitee_mxid
                        });
                        if joined {
                            item["trust"] = if let Some(invite) =
                                state.invited.get(direct_invitee_mxid)
                            {
                                json!({"state":"pending_join","invite_event_id":invite.invite_event_id})
                            } else if let Some(member) = state.joined.get(direct_invitee_mxid)
                                && state.joined.len() == 2
                                && let Some(invite) = &member.invite_event_id
                            {
                                json!({
                                    "state":if verified {"verified"} else {"pending_join_confirmation"},
                                    "invite_event_id":invite,"join_event_id":member.join_event_id,
                                })
                            } else {
                                json!({"state":"pending_verification","local_verified":false,"peer_confirmed":false})
                            };
                        }
                    }
                    RoomKind::TemporaryGroup => item["kind"] = json!("temporary_group"),
                    RoomKind::SpaceRoom {
                        space_id,
                        binding_id,
                    } => {
                        item["kind"] = json!("space_room");
                        item["space_id"] = json!(space_id);
                        item["binding_id"] = json!(binding_id);
                    }
                }
            }
            bytes += serde_json::to_vec(&item).map_err(|_| MATRIX_ERROR)?.len() + 1;
            if bytes > cap {
                return finish(
                    &items,
                    Some(last.ok_or(INVALID_PARAMS)?),
                    omitted || changed_join || !verified,
                );
            }
            if !invitations && !observing && joined && (!changed_join || verified) {
                self.record_queue_membership(room_id, Some(&state))?;
            }
            last = Some(room_id);
            items.push(item);
            if changed_join && verified && !observing {
                break;
            }
        }
        let next = rooms.peek().and(last);
        finish(&items, next, omitted)
    }

    pub(super) async fn room_members(&self, query: MemberList) -> RpcResult {
        let limit = query.limit.unwrap_or(32);
        if !(1..=64).contains(&limit) {
            return Err(INVALID_PARAMS);
        }
        let cap = page_bytes(query.max_bytes)?;
        let state = self.room_state(&query.room_id).await?;
        let own = self.olm.user_id();
        if !state.joined.contains_key(own) {
            return Err(ADMISSION_REQUIRED);
        }
        let can_manage = state.owner == own && !state.frozen && state.permissions.can_kick;
        let mut users = state
            .joined
            .keys()
            .chain(state.invited.keys())
            .collect::<Vec<_>>();
        users.sort_unstable();
        let mut items = Vec::new();
        let mut last = None;
        let mut next = None;
        let mut bytes = 0;
        for user in users
            .into_iter()
            .filter(|user| query.cursor.as_ref().is_none_or(|cursor| *user > cursor))
        {
            let item = if let Some(member) = state.joined.get(user) {
                json!({
                    "mxid": user, "membership": "joined", "join_event_id": member.join_event_id,
                    "invite_event_id":member.invite_event_id,
                    "can_remove": can_manage && user != own,
                })
            } else {
                json!({
                    "mxid": user, "membership": "invited",
                    "invite_event_id": state.invited.get(user).ok_or(ADMISSION_REQUIRED)?.invite_event_id,
                    "can_revoke_invite": can_manage,
                })
            };
            bytes += serde_json::to_vec(&item).map_err(|_| MATRIX_ERROR)?.len() + 1;
            if bytes > cap || items.len() == limit {
                next = Some(last.ok_or(INVALID_PARAMS)?);
                break;
            }
            last = Some(user);
            items.push(item);
        }
        Ok(json!({"items": items, "next_cursor": next, "send_generation": state.generation}))
    }

    async fn list_unread(&self, room_id: &RoomId, deadline: Instant) -> RpcResult {
        let mut unread = Unread::default();
        if let Ok(result) = timeout_at(
            deadline,
            self.scan_unread(room_id, None, Some(deadline), &mut unread),
        )
        .await
        {
            result?;
        }
        Ok(unread.projection())
    }

    async fn private_unread(&self, room_id: &RoomId, sent_marker: Option<&str>) -> RpcResult {
        let mut unread = Unread::default();
        self.scan_unread(room_id, sent_marker, None, &mut unread)
            .await?;
        Ok(unread.projection())
    }

    async fn scan_unread(
        &self,
        room_id: &RoomId,
        sent_marker: Option<&str>,
        deadline: Option<Instant>,
        unread: &mut Unread,
    ) -> Result<(), RpcError> {
        let own = self.olm.user_id();
        let mut receipt = match (sent_marker, self.client.get_room(room_id)) {
            (Some(event), _) => Some(EventId::parse(event).map_err(|_| INVALID_PARAMS)?),
            (None, Some(room)) => room
                .load_user_receipt(ReceiptType::ReadPrivate, &ReceiptThread::Unthreaded, own)
                .await
                .map_err(|_| STORAGE_ERROR)?
                .map(|(event, _)| event),
            (None, None) => None,
        };
        if let Some(event) = receipt.as_deref()
            && (sent_marker.is_some()
                || (is_event(event.as_str()) && self.joined_at(room_id, event.as_str()).await?))
        {
            unread.last = receipt.take();
        }
        let boundary = self
            .local
            .boundary(&self.scope(), room_id.as_str())
            .map_err(local)?;
        let to = boundary.as_ref().map(|value| value.token.as_str());
        let cleared = boundary
            .as_ref()
            .and_then(|value| value.event_id.as_deref());
        let mut cursors = std::collections::BTreeSet::new();
        let mut from = None;
        let mut peers = BTreeMap::new();
        'scan: for _ in 0..UNREAD_PAGE_LIMIT {
            if matrix_transport::requests_left() < UNREAD_PAGE_REQUESTS {
                break;
            }
            let page = self
                .matrix_page(room_id, from.as_deref(), to, 24, None)
                .await?;
            for raw in page.chunk {
                let event = raw["event_id"]
                    .as_str()
                    .filter(|id| is_event(id))
                    .ok_or(TIMELINE_UNPROVEN)?;
                if unread
                    .last
                    .as_deref()
                    .is_some_and(|id| id.as_str() == event)
                    || Some(event) == cleared
                {
                    unread.complete = true;
                    break 'scan;
                }
                if receipt.as_deref().is_some_and(|id| id.as_str() == event) {
                    continue;
                }
                if raw["type"] != "m.room.encrypted" || raw["sender"] == own.as_str() {
                    continue;
                }
                if matrix_transport::requests_left() < UNREAD_EVENT_REQUESTS {
                    break 'scan;
                }
                let joined = self.joined_at(room_id, event).await?;
                if deadline.is_some_and(|deadline| Instant::now() >= deadline) {
                    break 'scan;
                }
                if joined
                    && self
                        .decrypt_with_peers(room_id, &raw, &mut peers)
                        .await
                        .as_ref()
                        .is_some_and(|event| {
                            visible_text(event).is_some() || visible_attachment(event).is_some()
                        })
                {
                    unread.count += 1;
                }
            }
            let Some(end) = page.end.filter(|end| Some(end.as_str()) != to) else {
                unread.complete = true;
                break;
            };
            if !cursors.insert(end.clone()) {
                return Err(TIMELINE_UNPROVEN);
            }
            from = Some(end);
        }
        Ok(())
    }

    pub(super) async fn read_markers(&self, params: Markers) -> RpcResult {
        let event_id = |event: &str| {
            if !is_event(event) {
                return Err(INVALID_PARAMS);
            }
            EventId::parse(event).map_err(|_| INVALID_PARAMS)
        };
        let mut request = set_read_marker::v3::Request::new(params.room_id.clone());
        request.private_read_receipt = params.private_read.as_deref().map(event_id).transpose()?;
        request.fully_read = params.fully_read.as_deref().map(event_id).transpose()?;
        if request.private_read_receipt.is_none() && request.fully_read.is_none() {
            return Err(INVALID_PARAMS);
        }
        let state = self.room_state(&params.room_id).await?;
        if !state.joined.contains_key(self.olm.user_id()) {
            return Err(ADMISSION_REQUIRED);
        }
        for target in [params.private_read.as_deref(), params.fully_read.as_deref()]
            .into_iter()
            .flatten()
            .collect::<std::collections::BTreeSet<_>>()
        {
            if !self.joined_at(&params.room_id, target).await? {
                return Err(TIMELINE_UNPROVEN);
            }
        }
        matrix_transport::send_sdk(&self.client, request)
            .await
            .map_err(|_| MATRIX_ERROR)?;
        self.private_unread(&params.room_id, params.private_read.as_deref())
            .await
    }

    pub(super) async fn timeline(&self, query: Timeline) -> RpcResult {
        let room = &query.room_id;
        let cap = page_bytes(query.max_bytes)?;
        let limit = match query.limit {
            Some(limit @ 1..=24) => limit,
            None => 12,
            _ => return Err(INVALID_PARAMS),
        };
        let state = self.room_state(room).await?;
        if !state.joined.contains_key(self.olm.user_id()) {
            return Err(ADMISSION_REQUIRED);
        }
        let boundary = self
            .local
            .boundary(&self.scope(), room.as_str())
            .map_err(local)?;
        let to = boundary.as_ref().map(|value| value.token.as_str());
        let from = query
            .cursor
            .as_deref()
            .map(|cursor| self.read_cursor(room, cursor, to))
            .transpose()?;
        let mut page = self
            .matrix_page(room, from.as_deref(), to, limit, None)
            .await?;
        if let Some(cleared) = boundary.as_ref().and_then(|value| value.event_id.as_ref()) {
            if let Some(index) = page
                .chunk
                .iter()
                .position(|event| event["event_id"] == cleared.as_str())
            {
                page.chunk.truncate(index);
                page.end = None;
            }
        }
        let mut items = Vec::new();
        let mut byte_count = 2;
        for raw in page.chunk {
            let Some(event_id) = raw["event_id"].as_str().filter(|value| is_event(value)) else {
                return Err(TIMELINE_UNPROVEN);
            };
            if raw["type"] != "m.room.encrypted" || !self.joined_at(room, event_id).await? {
                continue;
            }
            let mut item = match self.decrypt(room, &raw).await.map(crate::SensitiveJson) {
                Some(event) if let Some(attachment) = visible_attachment(&event.0) => {
                    let revoked = self
                        .local
                        .file_key_revoked(
                            &self.scope(),
                            &attachment.resource_ref(),
                            &attachment.source_id,
                            &attachment.content_id,
                        )
                        .map_err(local)?;
                    let mut payload = json!(attachment);
                    if revoked {
                        let fields = payload.as_object_mut().ok_or(TIMELINE_UNPROVEN)?;
                        for field in ["age_key", "source_secret", "thumbnail"] {
                            if let Some(mut value) = fields.remove(field) {
                                crate::wipe_json(&mut value);
                            }
                        }
                    }
                    json!({"event_id":event_id, "sender_mxid":raw["sender"],
                        "timestamp_ms":raw["origin_server_ts"], "kind":"attachment",
                        "attachment":payload, "revoked":revoked})
                }
                Some(event) => match visible_text(&event.0) {
                    Some(body) => {
                        let edit = self.latest_edit(room, &event.0).await?;
                        json!({
                            "event_id": event_id,
                            "sender_mxid": raw["sender"],
                            "text": edit.as_deref().unwrap_or(body),
                            "timestamp_ms": raw["origin_server_ts"],
                            "kind": "message",
                            "edited": edit.is_some(),
                        })
                    }
                    None => continue,
                },
                None if self.is_redacted(room, &raw)? => {
                    json!({"event_id":event_id, "sender_mxid":raw["sender"], "timestamp_ms":raw["origin_server_ts"], "kind":"redacted"})
                }
                None => {
                    json!({"event_id":event_id, "sender_mxid":raw["sender"], "timestamp_ms":raw["origin_server_ts"], "kind":"undecryptable"})
                }
            };
            if raw["sender"] == self.olm.user_id().as_str()
                && let Some(operation_id) = self
                    .local
                    .confirmed_operation(&self.scope(), room.as_str(), event_id)
                    .map_err(local)?
            {
                item["operation_id"] = json!(operation_id);
            }
            let legacy_attachment = !query.include_attachments && item["kind"] == "attachment";
            if let Some(size) = fit_timeline_item(
                &mut item,
                cap - byte_count,
                items.is_empty(),
                query.include_attachments,
            )? {
                byte_count += size;
            } else {
                crate::wipe_json(&mut item);
                if items.is_empty() {
                    if legacy_attachment {
                        continue;
                    }
                    return Err(INVALID_PARAMS);
                }
                page.end = Some(self.context_token(room, event_id, "end").await?);
                break;
            }
            items.push(item);
        }
        let next = match page.end.filter(|end| Some(end.as_str()) != to) {
            Some(end) => Some(self.save_cursor(room.to_owned(), end, to)?),
            None => None,
        };
        Ok(json!({"room_id": room, "items": items, "next_cursor": next}))
    }

    async fn latest_edit(
        &self,
        room: &RoomId,
        original: &Value,
    ) -> Result<Option<String>, RpcError> {
        let event_id = original["event_id"]
            .as_str()
            .filter(|value| is_event(value))
            .ok_or(TIMELINE_UNPROVEN)?;
        let mut cursors = std::collections::BTreeSet::new();
        let mut from = None;
        let mut limit = 8;
        loop {
            let amount = limit.to_string();
            let mut query = vec![("limit", amount.as_str()), ("dir", "b")];
            if let Some(token) = from.as_deref() {
                query.push(("from", token));
            }
            let response = matrix_transport::request(
                &self.client,
                Method::GET,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    room.as_str(),
                    "relations",
                    event_id,
                    "m.replace",
                    "m.room.encrypted",
                ],
                &query,
                None,
                None,
            )
            .await;
            let (status, response) = match response {
                Err(matrix_transport::TransportError::ResponseTooLarge) if limit > 1 => {
                    limit /= 2;
                    continue;
                }
                result => result.map_err(|_| MATRIX_ERROR)?,
            };
            if !status.is_success() {
                return Err(MATRIX_ERROR);
            }
            let candidates = response["chunk"]
                .as_array()
                .filter(|events| events.len() <= limit)
                .ok_or(TIMELINE_UNPROVEN)?;
            if serde_json::to_vec(candidates)
                .map_err(|_| TIMELINE_UNPROVEN)?
                .len()
                > if limit == 1 {
                    2 * PAGE_BYTES
                } else {
                    PAGE_BYTES
                }
            {
                if limit == 1 {
                    return Err(TIMELINE_UNPROVEN);
                }
                limit /= 2;
                continue;
            }
            self.record_redactions(room, candidates)?;
            from = match response.get("next_batch") {
                None | Some(Value::Null) => None,
                Some(Value::String(token))
                    if valid_cursor(token)
                        && cursors.len() < CURSOR_LIMIT
                        && cursors.insert(token.clone()) =>
                {
                    Some(token.clone())
                }
                _ => return Err(TIMELINE_UNPROVEN),
            };
            for candidate in candidates {
                if candidate["sender"] != original["sender"]
                    || candidate["type"] != "m.room.encrypted"
                {
                    continue;
                }
                if let Some(id) = candidate["event_id"].as_str().filter(|id| is_event(id))
                    && self.joined_at(room, id).await?
                    && let Some(edit) = self.decrypt(room, candidate).await
                    && let Some(body) = replacement_text(original, &edit)
                {
                    return Ok(Some(body.to_owned()));
                }
            }
            if from.is_none() {
                return Ok(None);
            }
        }
    }

    fn save_cursor(
        &self,
        room: OwnedRoomId,
        from: String,
        to: Option<&str>,
    ) -> Result<String, RpcError> {
        let mut bytes = [0; 24];
        getrandom::fill(&mut bytes).map_err(|_| CRYPTO_ERROR)?;
        let token = Base64::<UrlSafe>::new(bytes.to_vec()).encode();
        let mut cursors = self.cursors.lock().map_err(|_| STORAGE_ERROR)?;
        if cursors.0.len() == CURSOR_LIMIT {
            cursors.0.pop_front();
        }
        cursors.0.push_back((
            token.clone(),
            RoomCursor {
                room,
                from,
                to: to.map(str::to_owned),
            },
        ));
        Ok(token)
    }

    pub(super) async fn clear_local(&self, room: &RoomId) -> RpcResult {
        let _guard = self.mutation_lock().await?;
        let state = self.room_state(room).await?;
        let member = state
            .joined
            .get(self.olm.user_id())
            .ok_or(ADMISSION_REQUIRED)?;
        let page = self.matrix_page(room, None, None, 1, None).await?;
        let event_id = page
            .chunk
            .first()
            .and_then(|value| value["event_id"].as_str())
            .map(str::to_owned);
        if page.start.is_empty() || event_id.as_deref().is_some_and(|value| !is_event(value)) {
            return Err(TIMELINE_UNPROVEN);
        }
        let boundary = Watermark {
            event_id,
            token: page.start,
            join_event_id: member.join_event_id.clone(),
        };
        self.local
            .clear(&self.scope(), room.as_str(), &boundary)
            .map_err(local)?;
        self.cursors
            .lock()
            .map_err(|_| STORAGE_ERROR)?
            .0
            .retain(|(_, cursor)| cursor.room != room);
        Ok(json!({"room_id": room, "boundary_event_id": boundary.event_id}))
    }

    pub(super) async fn restore_local(&self, query: Restore) -> RpcResult {
        let limit = query.limit.unwrap_or(12);
        if query.event_id.as_deref().is_some_and(|id| !is_event(id))
            || !(1..=24).contains(&limit)
            || (query.event_id.is_some() && query.cursor.is_some())
        {
            return Err(INVALID_PARAMS);
        }
        let cap = page_bytes(query.max_bytes)?;
        let _guard = self.mutation_lock().await?;
        let state = self.room_state(&query.room_id).await?;
        if !state.joined.contains_key(self.olm.user_id()) {
            return Err(ADMISSION_REQUIRED);
        }
        let (events, next) = if let Some(event_id) = &query.event_id {
            let event = self.recovery_event(&query.room_id, event_id).await?;
            (vec![event], None)
        } else {
            let from = query
                .cursor
                .as_deref()
                .map(|cursor| self.read_cursor(&query.room_id, cursor, None))
                .transpose()?;
            let page = self
                .matrix_page(&query.room_id, from.as_deref(), None, limit, Some(cap))
                .await?;
            let events = page
                .chunk
                .into_iter()
                .filter(|event| event["type"] == "m.room.encrypted")
                .collect();
            (events, page.end)
        };
        let mut items = Vec::with_capacity(events.len());
        for event in events {
            let authorized =
                if let Some(event_id) = event["event_id"].as_str().filter(|id| is_event(id)) {
                    self.joined_at(&query.room_id, event_id).await?
                } else {
                    false
                };
            if !authorized && query.event_id.is_none() {
                continue;
            }
            let (key, ciphertext) = if authorized {
                self.restore_event(&query.room_id, &event).await?
            } else {
                (None, "absent_or_redacted")
            };
            items.push(json!({
                "event_id": query.event_id.as_deref().or(event["event_id"].as_str()),
                "key_recovery": key,
                "ciphertext_status": ciphertext,
            }));
        }
        self.same_admission(&state).await?;
        if query.event_id.is_none()
            && items
                .iter()
                .any(|item| item["ciphertext_status"] == "present_decrypted")
        {
            self.local
                .restore(&self.scope(), query.room_id.as_str())
                .map_err(local)?;
        }
        let next = next
            .map(|next| self.save_cursor(query.room_id.clone(), next, None))
            .transpose()?;
        let key = items.first().and_then(|item| item["key_recovery"].as_str());
        let ciphertext = items
            .first()
            .and_then(|item| item["ciphertext_status"].as_str())
            .unwrap_or("absent_or_redacted");
        Ok(json!({
            "room_id": query.room_id, "key_recovery": key,
            "ciphertext_status": ciphertext, "items": items, "next_cursor": next,
        }))
    }

    async fn recovery_key_status(&self) -> Result<&'static str, RpcError> {
        let keys = self
            .olm
            .backup_machine()
            .get_backup_keys()
            .await
            .map_err(|_| CRYPTO_ERROR)?;
        if keys.decryption_key.is_some() && keys.backup_version.is_some() {
            return Ok("local_present");
        }
        Ok(
            match self
                .client
                .encryption()
                .backups()
                .fetch_exists_on_server()
                .await
            {
                Ok(true) if keys.decryption_key.is_none() => "missing_recovery_key",
                _ => "backup_unavailable",
            },
        )
    }

    async fn restore_event(
        &self,
        room: &RoomId,
        event: &Value,
    ) -> Result<(Option<&'static str>, &'static str), RpcError> {
        let redacted = self.is_redacted(room, event)?;
        if event["type"] != "m.room.encrypted"
            || (redacted && event.pointer("/content/ciphertext").is_none())
        {
            return Ok((None, "absent_or_redacted"));
        }
        let raw = Raw::new(event)
            .map_err(|_| TIMELINE_UNPROVEN)?
            .cast_unchecked();
        let local_key = self
            .olm
            .is_room_key_available(&raw, room)
            .await
            .map_err(|_| TIMELINE_UNPROVEN)?;
        if redacted {
            return Ok((local_key.then_some("local_present"), "absent_or_redacted"));
        }
        let backups = self.client.encryption().backups();
        let key = if local_key {
            "local_present"
        } else if let Some(session) = event.pointer("/content/session_id").and_then(Value::as_str)
            && matches!(backups.download_room_key(room, session).await, Ok(true))
            && self
                .olm
                .is_room_key_available(&raw, room)
                .await
                .map_err(|_| TIMELINE_UNPROVEN)?
        {
            "restored_from_backup"
        } else if self.recovery_key_status().await? == "missing_recovery_key" {
            "missing_recovery_key"
        } else {
            "backup_unavailable"
        };
        let ciphertext = if self.decrypt(room, event).await.is_some() {
            "present_decrypted"
        } else {
            "present_undecryptable"
        };
        Ok((Some(key), ciphertext))
    }

    fn read_cursor(
        &self,
        room: &RoomId,
        token: &str,
        to: Option<&str>,
    ) -> Result<String, RpcError> {
        let cursors = self.cursors.lock().map_err(|_| STORAGE_ERROR)?;
        cursors
            .0
            .iter()
            .find(|(key, cursor)| key == token && cursor.room == room && cursor.to.as_deref() == to)
            .map(|(_, cursor)| cursor.from.clone())
            .ok_or(INVALID_PARAMS)
    }

    async fn joined_at(&self, room: &RoomId, event_id: &str) -> Result<bool, RpcError> {
        let context = self.matrix_context(room, event_id).await?;
        Ok(was_joined(&context, self.olm.user_id()))
    }

    pub(super) async fn check_message_target(
        &self,
        state: &super::Admission,
        message: &crate::local::Message,
    ) -> Result<(), RpcError> {
        use crate::local::Message;
        let target = match message {
            Message::Text { .. } | Message::Attachment(_) => return Ok(()),
            Message::Reply { target, .. }
            | Message::Edit { target, .. }
            | Message::Redact { target } => target,
        };
        let context = self.matrix_context(&state.room_id, target).await?;
        let original = &context["event"];
        if original["type"] != "m.room.encrypted" || !was_joined(&context, self.olm.user_id()) {
            return Err(TIMELINE_UNPROVEN);
        }
        if matches!(message, Message::Redact { .. }) {
            return Ok(());
        }
        if !state.joined.keys().all(|user| was_joined(&context, user))
            || (matches!(message, Message::Edit { .. })
                && original["sender"] != self.olm.user_id().as_str())
            || self
                .decrypt(&state.room_id, original)
                .await
                .as_ref()
                .and_then(visible_text)
                .is_none()
        {
            return Err(TIMELINE_UNPROVEN);
        }
        Ok(())
    }

    pub(super) async fn recovery_event(
        &self,
        room: &RoomId,
        event: &str,
    ) -> Result<Value, RpcError> {
        let (status, value) = self
            .request(
                Method::GET,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    room.as_str(),
                    "event",
                    event,
                ],
                None,
                None,
            )
            .await?;
        if matches!(
            status,
            reqwest::StatusCode::FORBIDDEN | reqwest::StatusCode::NOT_FOUND
        ) {
            return Ok(Value::Null);
        }
        if !status.is_success()
            || value["event_id"] != event
            || value.get("room_id").is_some_and(|id| id != room.as_str())
        {
            return Err(TIMELINE_UNPROVEN);
        }
        self.record_redactions(room, std::slice::from_ref(&value))?;
        Ok(value)
    }

    async fn matrix_page(
        &self,
        room: &RoomId,
        from: Option<&str>,
        to: Option<&str>,
        mut limit: usize,
        max_bytes: Option<usize>,
    ) -> Result<MatrixPage, RpcError> {
        loop {
            let amount = limit.to_string();
            let mut query = vec![("dir", "b"), ("limit", amount.as_str())];
            if let Some(from) = from {
                query.push(("from", from));
            }
            if let Some(to) = to {
                query.push(("to", to));
            }
            let response = matrix_transport::request(
                &self.client,
                Method::GET,
                &[
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    room.as_str(),
                    "messages",
                ],
                &query,
                None,
                None,
            )
            .await;
            let (status, page) = match response {
                Err(matrix_transport::TransportError::ResponseTooLarge) if limit > 1 => {
                    limit /= 2;
                    continue;
                }
                result => result.map_err(|_| MATRIX_ERROR)?,
            };
            if !status.is_success() {
                return Err(MATRIX_ERROR);
            }
            let page: MatrixPage = serde_json::from_value(page).map_err(|_| TIMELINE_UNPROVEN)?;
            if page.chunk.len() > limit
                || !valid_cursor(&page.start)
                || from.is_some_and(|from| from != page.start)
                || page
                    .end
                    .as_deref()
                    .is_some_and(|end| end == page.start || !valid_cursor(end))
            {
                return Err(TIMELINE_UNPROVEN);
            }
            self.record_redactions(room, &page.chunk)?;
            if let Some(cap) = max_bytes
                && serde_json::to_vec(&page.chunk)
                    .map_err(|_| TIMELINE_UNPROVEN)?
                    .len()
                    > cap
            {
                if limit == 1 {
                    return Err(INVALID_PARAMS);
                }
                limit /= 2;
                continue;
            }
            return Ok(page);
        }
    }

    pub(super) async fn context_token(
        &self,
        room: &RoomId,
        event: &str,
        field: &str,
    ) -> Result<String, RpcError> {
        let context = self.matrix_context(room, event).await?;
        context[field]
            .as_str()
            .filter(|token| !token.is_empty() && token.len() <= 4096)
            .map(str::to_owned)
            .ok_or(TIMELINE_UNPROVEN)
    }

    async fn matrix_context(&self, room: &RoomId, event: &str) -> Result<Value, RpcError> {
        let (status, context) = matrix_transport::request(
            &self.client,
            Method::GET,
            &[
                "_matrix",
                "client",
                "v3",
                "rooms",
                room.as_str(),
                "context",
                event,
            ],
            &[("limit", "0")],
            None,
            None,
        )
        .await
        .map_err(|_| MATRIX_ERROR)?;
        if matches!(
            status,
            reqwest::StatusCode::FORBIDDEN | reqwest::StatusCode::NOT_FOUND
        ) {
            return Ok(Value::Null);
        }
        if !status.is_success()
            || context.pointer("/event/event_id").and_then(Value::as_str) != Some(event)
            || context["event"]
                .get("room_id")
                .is_some_and(|id| id != room.as_str())
            || ["events_before", "events_after"].into_iter().any(|field| {
                context
                    .get(field)
                    .is_some_and(|value| !value.as_array().is_some_and(Vec::is_empty))
            })
        {
            return Err(TIMELINE_UNPROVEN);
        }
        self.record_redactions(room, std::slice::from_ref(&context["event"]))?;
        Ok(context)
    }

    pub(super) async fn decrypt(&self, room: &RoomId, raw: &Value) -> Option<Value> {
        self.decrypt_with_peers(room, raw, &mut BTreeMap::new())
            .await
    }

    async fn decrypt_with_peers(
        &self,
        room: &RoomId,
        raw: &Value,
        peers: &mut BTreeMap<OwnedUserId, Option<Peer>>,
    ) -> Option<Value> {
        if self.is_redacted(room, raw).ok()? {
            return None;
        }
        let event = Raw::new(raw).ok()?.cast_unchecked();
        let settings = DecryptionSettings {
            sender_device_trust_requirement: TrustRequirement::CrossSigned,
        };
        let event = match self.olm.decrypt_room_event(&event, room, &settings).await {
            Ok(decrypted) => decrypted.event.deserialize_as::<Value>().ok()?,
            Err(MegolmError::SenderIdentityNotTrusted(VerificationLevel::None(
                DeviceLinkProblem::InsecureSource,
            ))) => Box::pin(self.decrypt_backup(room, &event.deserialize().ok()?, peers)).await?,
            Err(_) => return None,
        };
        if raw["content"].get(SEND_GENERATION) != event["content"].get(SEND_GENERATION) {
            return None;
        }
        Some(event)
    }

    async fn decrypt_backup(
        &self,
        room: &RoomId,
        event: &EncryptedEvent,
        peers: &mut BTreeMap<OwnedUserId, Option<Peer>>,
    ) -> Option<Value> {
        let RoomEventEncryptionScheme::MegolmV1AesSha2(envelope) = &event.content.scheme else {
            return None;
        };
        let session = self
            .olm
            .store()
            .get_inbound_group_session(room, &envelope.session_id)
            .await
            .ok()??;
        if !session.has_been_imported()
            || !session.backed_up()
            || session.shared_history()
            || envelope.sender_key != Some(session.sender_key())
        {
            return None;
        }
        let device = envelope.device_id.as_deref()?;
        let signing_key = session
            .signing_keys()
            .get(&DeviceKeyAlgorithm::Ed25519)?
            .ed25519()?;
        let (decrypted, _) = session.decrypt(event).await.ok()?;
        let mut message = Value::Object(decrypted);
        if message["type"] != "m.room.message"
            || !message["content"][SEND_GENERATION]
                .as_str()
                .is_some_and(super::is_token)
        {
            return None;
        }
        let signature = message["content"]
            .as_object_mut()?
            .remove(DEVICE_SIGNATURE)?;
        let signature = Ed25519Signature::from_base64(signature.as_str()?).ok()?;
        let signed = signed_message(
            room,
            &event.sender,
            device,
            session.session_id(),
            &message["content"],
        )?;
        signing_key.verify(signed.as_bytes(), &signature).ok()?;
        let own = self.olm.user_id();
        if !peers.contains_key(own) {
            peers.insert(own.to_owned(), self.own_peer().await.ok());
        }
        peers.get(own)?.as_ref()?;
        if !peers.contains_key(&event.sender) {
            peers.insert(
                event.sender.clone(),
                self.trusted_peer(&event.sender).await.ok(),
            );
        }
        let sender = peers.get(&event.sender)?.as_ref()?;
        let trusted = sender.devices.get(device)?;
        (trusted.curve == session.sender_key().to_base64() && trusted.ed == signing_key.to_base64())
            .then_some(message)
    }
}

fn redaction_target(room: &RoomId, event: &Value) -> Option<String> {
    if event.get("room_id").is_some_and(|id| id != room.as_str()) {
        return None;
    }
    let id = event["event_id"].as_str().filter(|id| is_event(id))?;
    if event["type"] == "m.room.encrypted" && event["unsigned"]["redacted_because"].is_object() {
        return Some(id.to_owned());
    }
    if event["type"] != "m.room.redaction"
        || event.get("state_key").is_some()
        || event.pointer("/unsigned/redacted_because").is_some()
        || UserId::parse(event["sender"].as_str()?).is_err()
    {
        return None;
    }
    let legacy = event.get("redacts");
    let current = event["content"].get("redacts");
    if legacy.is_some() && current.is_some() && legacy != current {
        return None;
    }
    let target = current.or(legacy)?.as_str()?;
    (target != id && is_event(target)).then(|| target.to_owned())
}

fn was_joined(context: &Value, user: &UserId) -> bool {
    context["state"].as_array().is_some_and(|state| {
        let mut memberships = state.iter().filter(|event| {
            event["type"] == "m.room.member" && event["state_key"] == user.as_str()
        });
        memberships.next().is_some_and(|member| {
            member["event_id"].as_str().is_some_and(is_event)
                && member["content"]["membership"] == "join"
        }) && memberships.next().is_none()
    })
}

fn valid_cursor(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 4096
        && !value
            .chars()
            .any(|ch| ch.is_control() || ch.is_whitespace())
}

fn replacement_text<'a>(original: &Value, edit: &'a Value) -> Option<&'a str> {
    let relation = edit.pointer("/content/m.relates_to")?;
    if edit["type"] != "m.room.message"
        || original.pointer("/content/msgtype").and_then(Value::as_str) == Some(ATTACHMENT_TYPE)
        || edit["sender"] != original["sender"]
        || relation["rel_type"] != "m.replace"
        || relation["event_id"] != original["event_id"]
        || edit.pointer("/unsigned/redacted_because").is_some()
    {
        return None;
    }
    let replacement = edit.pointer("/content/m.new_content")?;
    if replacement["msgtype"] != "m.text" || replacement.get("m.relates_to").is_some() {
        return None;
    }
    replacement["body"]
        .as_str()
        .filter(|body| body.len() <= 8192)
}

fn visible_attachment(event: &Value) -> Option<Attachment> {
    let content = event.get("content")?;
    if event["type"] != "m.room.message"
        || content["msgtype"] != ATTACHMENT_TYPE
        || content.get("m.new_content").is_some()
        || content.get("m.relates_to").is_some()
    {
        return None;
    }
    let attachment = Attachment::deserialize(content.get(ATTACHMENT_TYPE)?).ok()?;
    attachment.valid().then_some(attachment)
}

fn fit_timeline_item(
    item: &mut Value,
    remaining: usize,
    first: bool,
    include_attachments: bool,
) -> Result<Option<usize>, RpcError> {
    let size = |item: &Value| {
        serde_json::to_vec(item)
            .map(|encoded| zeroize::Zeroizing::new(encoded).len() + usize::from(!first))
            .map_err(|_| TIMELINE_UNPROVEN)
    };
    let attachment = item["kind"] == "attachment";
    if attachment && !include_attachments {
        let fields = item.as_object_mut().ok_or(TIMELINE_UNPROVEN)?;
        if let Some(mut payload) = fields.remove("attachment") {
            crate::wipe_json(&mut payload);
        }
        fields.remove("revoked");
        item["kind"] = json!("message");
        item["text"] = json!("[附件]");
        item["edited"] = json!(false);
    }
    let full = size(item)?;
    if full <= remaining {
        return Ok(Some(full));
    }
    if !first || !attachment {
        return Ok(None);
    }
    if !include_attachments {
        item.as_object_mut()
            .ok_or(TIMELINE_UNPROVEN)?
            .remove("operation_id");
    } else {
        if let Some(mut thumbnail) = item["attachment"]
            .as_object_mut()
            .and_then(|fields| fields.remove("thumbnail"))
        {
            crate::wipe_json(&mut thumbnail);
        }
        item["attachment_placeholder"] = json!(true);
        let without_thumbnail = size(item)?;
        if without_thumbnail <= remaining {
            return Ok(Some(without_thumbnail));
        }
        let placeholder = json!({
            "event_id":item["event_id"], "kind":"attachment", "attachment_placeholder":true,
            "timestamp_ms":item["timestamp_ms"], "revoked":item["revoked"],
            "attachment":{"media_kind":item["attachment"]["media_kind"], "filename":item["attachment"]["filename"]}
        });
        crate::wipe_json(item);
        *item = placeholder;
        if size(item)? > remaining {
            item["attachment"]
                .as_object_mut()
                .ok_or(TIMELINE_UNPROVEN)?
                .remove("filename");
        }
        if size(item)? > remaining {
            item.as_object_mut()
                .ok_or(TIMELINE_UNPROVEN)?
                .remove("timestamp_ms");
        }
        if size(item)? > remaining {
            let event = item["event_id"].as_str().ok_or(TIMELINE_UNPROVEN)?;
            let digest = crate::storage::sha256(event.as_bytes()).ok_or(TIMELINE_UNPROVEN)?;
            item.as_object_mut()
                .ok_or(TIMELINE_UNPROVEN)?
                .remove("event_id");
            item["event_id_sha256"] = json!(Base64::<UrlSafe, _>::new(digest).encode());
        }
    }
    let compact = size(item)?;
    Ok((compact <= remaining).then_some(compact))
}

pub(super) fn page_bytes(requested: Option<usize>) -> Result<usize, RpcError> {
    let requested = requested.unwrap_or(PAGE_BYTES);
    if !(256..=PAGE_BYTES).contains(&requested) {
        return Err(INVALID_PARAMS);
    }
    Ok(requested)
}

pub(super) fn visible_text(event: &Value) -> Option<&str> {
    if event["type"] != "m.room.message"
        || event.pointer("/content/msgtype")?.as_str()? != "m.text"
        || event
            .pointer("/content/m.relates_to/rel_type")
            .and_then(Value::as_str)
            == Some("m.replace")
    {
        return None;
    }
    let body = event.pointer("/content/body")?.as_str()?;
    let reply = event
        .pointer("/content/m.relates_to/m.in_reply_to")
        .is_some();
    let quoted_sender = body
        .strip_prefix("> <")
        .or_else(|| body.strip_prefix("> * <"))
        .and_then(|quote| quote.lines().next()?.split_once('>'))
        .is_some_and(|(sender, _)| UserId::parse(sender).is_ok());
    let body = if reply && quoted_sender {
        let (fallback, reply) = body.split_once("\n\n")?;
        if !fallback.lines().all(|line| line.starts_with("> ")) {
            return None;
        }
        reply
    } else {
        body
    };
    (body.len() <= 8192).then_some(body)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(unix)]
    #[tokio::test]
    async fn remote_redaction_survives_restart_and_restore_of_another_message() {
        use super::super::tests::stored_messaging;
        use crate::{
            identity::tests::{MessagingFixture, add_contact_keys, fixture_ciphertext},
            local::{Message, Prepared},
        };
        use std::sync::Mutex;

        const ROOM: &str = "!messages:example.test";
        const USER: &str = "@alice:example.test";
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let open = async |device| stored_messaging(root.path(), &secrets, USER, device).await;
        let (sender, storage) = open("SENDER").await;
        let (other, _second_store) = open("OTHER").await;
        let mut keys = json!({"failures":{}});
        add_contact_keys(&sender.olm, &mut keys).await;
        let sent = |account: &Messaging, id: &str, payload: Message| {
            let scope = account.scope();
            account.local.enqueue(&scope, id, ROOM, &payload).unwrap();
            account
                .local
                .prepare(
                    &scope,
                    id,
                    &Prepared {
                        generation: "current".into(),
                        trust_digest: "digest".into(),
                        ciphertext: json!({}),
                    },
                )
                .unwrap();
            account
                .local
                .confirm(&scope, id, ROOM, &format!("${id}"))
                .unwrap();
        };
        sent(
            &sender,
            "original",
            Message::Text {
                body: "original".into(),
            },
        );
        sent(
            &sender,
            "edit",
            Message::Edit {
                target: "$original".into(),
                body: "edited".into(),
            },
        );
        sent(
            &other,
            "remove",
            Message::Redact {
                target: "$original".into(),
            },
        );
        sent(
            &sender,
            "later",
            Message::Text {
                body: "later".into(),
            },
        );
        let params = json!({"session_generation":1,"room_id":ROOM});
        let list = async |account: &Messaging| {
            account.call("message.list", &params).await.unwrap()["items"].clone()
        };
        assert_eq!(list(&sender).await[1]["action"]["text"], "edited");
        let mut fixture = MessagingFixture::default();
        fixture.events = vec![
            json!({"type":"m.room.encrypted","event_id":"$original","sender":USER,
            "content":{},"origin_server_ts":1,"unsigned":{"redacted_because":{
                "type":"m.room.redaction","sender":USER,"event_id":"$remove",
                "content":{"redacts":"$original"},
            }}}),
            fixture_ciphertext(
                &sender.olm,
                "$later",
                json!({"msgtype":"m.text","body":"later"}),
            )
            .await,
        ];
        let fixture = Mutex::new(fixture);
        matrix_transport::TEST_SERVER
            .scope(
                Box::new(move |request| {
                    let url = request.url();
                    if url.path().ends_with("/keys/query") {
                        return Ok((reqwest::StatusCode::OK, keys.clone()));
                    }
                    let (_, result) = fixture
                        .lock()
                        .unwrap()
                        .respond(
                            request.method().as_str(),
                            url.path(),
                            url.query().unwrap_or_default(),
                            &Value::Null,
                        )
                        .unwrap();
                    Ok((reqwest::StatusCode::OK, result))
                }),
                async {
                    sender.own_peer().await.unwrap();
                    let timeline = sender.call("room.timeline", &params).await.unwrap();
                    assert_eq!(timeline["items"][1]["kind"], "redacted");
                    sender.call("room.clear_local", &params).await.unwrap();
                    assert_eq!(list(&sender).await[0]["cleared"], true);
                    drop(sender);
                    drop(storage.close().await.unwrap());
                    let (sender, _storage) = open("SENDER").await;
                    let restored = sender
                        .call(
                            "room.restore_local",
                            &json!({
                                "room_id":ROOM,"session_generation":1,"limit":1,
                            }),
                        )
                        .await
                        .unwrap();
                    assert_eq!(restored["items"].as_array().unwrap().len(), 1);
                    assert_eq!(restored["items"][0]["event_id"], "$later");
                    assert_eq!(restored["ciphertext_status"], "present_decrypted");
                    let items = list(&sender).await;
                    assert_eq!(items[2]["action"]["text"], "later");
                    for (index, id) in ["original", "edit"].into_iter().enumerate() {
                        assert_eq!(items[index]["redacted"], true, "{items}");
                        assert!(items[index].get("action").is_none());
                        for method in ["message.status", "message.retry"] {
                            let result = sender
                                .call(method, &json!({"session_generation":1,"operation_id":id}))
                                .await
                                .unwrap();
                            assert_eq!(result["redacted"], true);
                            assert!(result.get("action").is_none());
                        }
                    }
                },
            )
            .await;
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn sync_redactions_are_durable_and_scoped_to_account_and_room() {
        use super::super::tests::stored_messaging;
        use crate::local::{Message, Scope};
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };

        const USER: &str = "@alice:example.test";
        const ROOM: &str = "!messages:example.test";
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let open = async || stored_messaging(root.path(), &secrets, USER, "SENDER").await;
        let (account, storage) = open().await;
        let edit = Message::Edit {
            target: "$current".into(),
            body: "edited".into(),
        };
        let queued = account
            .local
            .enqueue(&account.scope(), "edit", ROOM, &edit)
            .unwrap();
        assert!(!queued.redacted);
        let sync = json!({"next_batch":"removed","rooms":{"join":{ROOM:{
            "state":{"events":[{"type":"m.room.member","event_id":"$join","sender":USER,
                "state_key":USER,"content":{"membership":"join"},"origin_server_ts":1}]},
            "timeline":{"events":[
                {"type":"m.room.redaction","event_id":"$one","sender":USER,
                    "content":{"redacts":"$current"},"origin_server_ts":2},
                {"type":"m.room.redaction","event_id":"$two","sender":USER,
                    "content":{},"redacts":"$legacy","origin_server_ts":3},
                {"type":"m.room.encrypted","event_id":"$placeholder","sender":USER,"content":{},
                    "unsigned":{"redacted_because":{"event_id":"$three"}},"origin_server_ts":4},
                {"type":"m.room.redaction","event_id":"$four","sender":USER,
                    "content":{"redacts":"$a"},"redacts":"$b","origin_server_ts":5},
                {"type":"m.room.message","event_id":"$five","sender":USER,
                    "content":{"redacts":"$fake","body":"fake","msgtype":"m.text"},"origin_server_ts":6},
            ]},
        }}}});
        let response = sync_events::v3::Response::try_from_http_response(http::Response::new(
            serde_json::to_vec(&sync).unwrap().as_slice(),
        ))
        .unwrap();
        let updates = Box::pin(storage.test_base_client().receive_sync_response(response))
            .await
            .unwrap();
        account.record_sync_redactions(&updates.rooms).unwrap();
        account.record_sync_redactions(&updates.rooms).unwrap();
        drop(account);
        drop(storage.close().await.unwrap());
        let (account, _storage) = open().await;
        let retry = account
            .call(
                "message.retry",
                &json!({"session_generation":1,"operation_id":"edit"}),
            )
            .await
            .unwrap();
        assert_eq!(retry["redacted"], true);
        assert!(retry.get("action").is_none());
        let other = Scope {
            mxid: "@other:example.test",
            device: "SENDER",
        };
        for target in ["$current", "$legacy", "$placeholder"] {
            assert!(
                account
                    .local
                    .is_redacted(&account.scope(), ROOM, target)
                    .unwrap()
            );
            assert!(
                !account
                    .local
                    .is_redacted(&account.scope(), "!another:example.test", target)
                    .unwrap()
            );
            assert!(!account.local.is_redacted(&other, ROOM, target).unwrap());
        }
        for target in ["$a", "$b", "$fake"] {
            assert!(
                !account
                    .local
                    .is_redacted(&account.scope(), ROOM, target)
                    .unwrap()
            );
        }
    }

    #[cfg(unix)]
    async fn room_list_fixture() -> (Messaging, crate::storage::MatrixStorage, tempfile::TempDir) {
        room_list_at("http://127.0.0.1:1").await
    }

    #[cfg(unix)]
    async fn room_list_at(
        origin: &str,
    ) -> (Messaging, crate::storage::MatrixStorage, tempfile::TempDir) {
        use super::super::tests::stored_messaging_at;
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };

        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let (account, store) =
            stored_messaging_at(root.path(), &secrets, "@viewer:test", "VIEWER", origin).await;
        let joined = json!({"type":"m.room.member","state_key":"@viewer:test","event_id":"$join",
            "sender":"@viewer:test","origin_server_ts":1,"content":{"membership":"join"}});
        let sync = json!({"next_batch":"rooms","rooms":{"join":{
            "!a:test":{"state":{"events":[joined]}},
            "!b:test":{"state":{"events":[joined]}},
        }}});
        store
            .test_base_client()
            .receive_sync_response(
                sync_events::v3::Response::try_from_http_response(http::Response::new(
                    serde_json::to_vec(&sync).unwrap().as_slice(),
                ))
                .unwrap(),
            )
            .await
            .unwrap();
        (account, store, root)
    }

    #[cfg(unix)]
    fn list_admission(join: &str) -> Value {
        json!({
            "room_id":"!a:test","kind":"temporary_group","owner":"@viewer:test",
            "generation":"2","encrypted":true,"history_visibility":"joined",
            "frozen":false,"joined":{"@viewer:test":{"join_event_id":join}},
            "invited":{},"permissions":{"can_invite":false,"can_kick":false},
        })
    }

    #[cfg(unix)]
    async fn list_with_join(
        account: &Messaging,
        join: &'static str,
        cursor: Option<&str>,
        limit: usize,
        failure: Option<&'static str>,
    ) -> RpcResult {
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        let mut keys = json!({"failures":{}});
        crate::identity::tests::add_contact_keys(&account.olm, &mut keys).await;
        TEST_SERVER
            .scope(
                Box::new(move |request| {
                    let path = request.url().path();
                    let mut state = list_admission(join);
                    let response = match path.rsplit('/').next().unwrap() {
                        "admission"
                            if failure == Some("deny-first") && path.contains("/!a:test/") =>
                        {
                            return Ok((StatusCode::FORBIDDEN, json!({})));
                        }
                        "admission"
                            if failure == Some("reject-second") && path.contains("/!b:test/") =>
                        {
                            return Ok((StatusCode::UNAUTHORIZED, json!({})));
                        }
                        "admission" if path.contains("/!c:test/") => {
                            return Err(TransportError::Unavailable);
                        }
                        "admission" => {
                            state["room_id"] = json!(path.split('/').nth_back(1).unwrap());
                            state
                        }
                        "joined_members" if failure == Some("members") => {
                            return Err(TransportError::Unavailable);
                        }
                        "joined_members" => json!({"joined":state["joined"]}),
                        "messages" => json!({"start":"empty","chunk":[]}),
                        "query" => keys.clone(),
                        _ => panic!("unexpected list request"),
                    };
                    Ok((StatusCode::OK, response))
                }),
                account.call(
                    "rooms.list",
                    &json!({"session_generation":1,"limit":limit,"cursor":cursor}),
                ),
            )
            .await
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_interleaved_scans_keep_independent_denials() {
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };

        let (account, store, _root) = room_list_fixture().await;
        let sync = json!({"next_batch":"third","rooms":{"join":{"!c:test":{"state":{"events":[
            {"type":"m.room.member","state_key":"@viewer:test","event_id":"$third",
             "sender":"@viewer:test","origin_server_ts":3,"content":{"membership":"join"}}
        ]}}}}});
        store
            .test_base_client()
            .receive_sync_response(
                sync_events::v3::Response::try_from_http_response(http::Response::new(
                    serde_json::to_vec(&sync).unwrap().as_slice(),
                ))
                .unwrap(),
            )
            .await
            .unwrap();
        let first = list_with_join(&account, "$join", None, 1, None)
            .await
            .unwrap();
        let scan = async |denied: bool| {
            let (start, limit, failure) = if denied {
                (None, 2, Some("deny-first"))
            } else {
                (first["next_cursor"].as_str(), 1, None)
            };
            let page = list_with_join(&account, "$join", start, limit, failure)
                .await
                .unwrap();
            assert_eq!(page["items"][0]["room_id"], "!b:test");
            assert_eq!(page["items"][0]["send"]["state"], "rotating_keys");
            page["next_cursor"].as_str().unwrap().to_owned()
        };
        for first_denied in [true, false] {
            for reverse in [false, true] {
                let mut scans = [
                    (first_denied, scan(first_denied).await),
                    (!first_denied, scan(!first_denied).await),
                ];
                if reverse {
                    scans.reverse();
                }
                for (denied, cursor) in scans.iter().cycle().take(4) {
                    let result = list_with_join(&account, "$join", Some(cursor), 1, None).await;
                    let expected = if *denied {
                        ADMISSION_REQUIRED
                    } else {
                        MATRIX_ERROR
                    };
                    assert_eq!(result.err(), Some(expected));
                }
            }
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_passive_rejoin_cannot_rebind_stale_enqueues_or_retries() {
        use matrix_transport::TEST_SERVER;
        use reqwest::StatusCode;

        for method in [
            "room.timeline",
            "room.members",
            "room.confirm_members",
            "background",
        ] {
            let (account, _store, _root) = room_list_fixture().await;
            let room = json!({"session_generation":1,"room_id":"!a:test"});
            let enqueue = async |id: &str| {
                let input = json!({"session_generation":1,"room_id":"!a:test","operation_id":id,
                    "action":{"kind":"text","text":id}});
                let result = account.call("message.enqueue", &input).await.unwrap();
                assert_eq!(result["txn_id"], id);
                assert!(result.get("sender_join_event_id").is_none());
                account.local.get(&account.scope(), id).unwrap()
            };
            let first = list_with_join(&account, "$first", None, 1, None)
                .await
                .unwrap();
            assert_eq!(first["items"][0]["send"]["state"], "rotating_keys");
            let offline = list_with_join(&account, "$first", None, 1, Some("members")).await;
            assert_eq!(offline, Err(MATRIX_ERROR));
            assert_eq!(enqueue("old").await.sender_join_for_send(), Some("$first"));
            if method == "background" {
                let page = list_with_join(&account, "$second", Some("observe:"), 1, None)
                    .await
                    .unwrap();
                assert_eq!(page["next_cursor"], "observe:!a:test");
                assert_eq!(page["items"][0]["send"]["state"], "rotating_keys");
            } else {
                let result = TEST_SERVER
                    .scope(
                        Box::new(|request| {
                            let response = match request.url().path().rsplit('/').next().unwrap() {
                                "admission" => list_admission("$second"),
                                "messages" => json!({"start":"empty","chunk":[]}),
                                "query" => {
                                    return Err(matrix_transport::TransportError::Unavailable);
                                }
                                _ => panic!("unexpected passive request"),
                            };
                            Ok((StatusCode::OK, response))
                        }),
                        account.call(method, &room),
                    )
                    .await;
                if method != "room.confirm_members" {
                    result.unwrap();
                }
            }
            let stale = enqueue("stale").await;
            assert!(stale.retry_blocked(), "{method} rebound a stale submit");
            let page = list_with_join(&account, "$second", None, 1, Some("members"))
                .await
                .unwrap();
            assert_eq!(page["items"][0]["join_event_id"], "$second");
            assert_eq!(page["items"][0]["send"]["state"], "syncing_members");
            assert!(enqueue("after").await.sender_join_for_send().is_none());
            let fresh = list_with_join(&account, "$second", None, 1, None)
                .await
                .unwrap();
            assert_eq!(fresh["items"][0]["send"]["state"], "rotating_keys");
            let current = enqueue("fresh").await;
            assert_eq!(current.sender_join_for_send(), Some("$second"));
            for id in ["old", "stale", "after"] {
                assert!(enqueue(id).await.sender_join_for_send().is_none());
                let params = json!({"session_generation":1,"operation_id":id});
                let retry = account.call("message.retry", &params).await.unwrap();
                assert_eq!(retry["last_error"], "sender_join_expired");
                assert_eq!(retry["txn_id"], id);
            }
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_never_commits_a_rejoin_hidden_by_a_later_error() {
        let (account, _store, _root) = room_list_fixture().await;
        list_with_join(&account, "$first", None, 1, None)
            .await
            .unwrap();
        let page = list_with_join(&account, "$second", None, 2, Some("reject-second")).await;
        let input = json!({"session_generation":1,"room_id":"!a:test","operation_id":"check",
            "action":{"kind":"text","text":"check"}});
        account.call("message.enqueue", &input).await.unwrap();
        let queued = account.local.get(&account.scope(), "check").unwrap();
        if let Ok(page) = page {
            assert_eq!(page["items"][0]["join_event_id"], "$second");
            assert_eq!(page["next_cursor"], "!a:test");
        } else {
            assert!(queued.retry_blocked());
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_denial_survives_page_boundary_and_retry() {
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        for status in [StatusCode::FORBIDDEN, StatusCode::NOT_FOUND] {
            let (account, store, _root) = room_list_fixture().await;
            TEST_SERVER
                .scope(
                    Box::new(move |request| match request.url().path() {
                        "/_evernet/matrix/v1/rooms/!a:test/admission" => Ok((status, json!({}))),
                        "/_evernet/matrix/v1/rooms/!b:test/admission" => {
                            Err(TransportError::Unavailable)
                        }
                        _ => panic!("unexpected page request"),
                    }),
                    async {
                        let page = account
                            .call("rooms.list", &json!({"session_generation":1,"limit":1}))
                            .await
                            .unwrap();
                        assert_eq!(page["items"], json!([]));
                        assert_eq!(page["next_cursor"], "denied:!a:test");
                        let next = json!({"session_generation":1,"cursor":page["next_cursor"]});
                        for _ in 0..2 {
                            let result = account.call("rooms.list", &next).await;
                            assert_eq!(result.err(), Some(ADMISSION_REQUIRED));
                        }
                    },
                )
                .await;
            let sync = json!({"next_batch":"next","rooms":{"join":{"!c:test":{"state":{"events":[
                {"type":"m.room.member","state_key":"@viewer:test","event_id":"$join",
                 "sender":"@viewer:test","origin_server_ts":2,"content":{"membership":"join"}}
            ]}}}}});
            store
                .test_base_client()
                .receive_sync_response(
                    sync_events::v3::Response::try_from_http_response(http::Response::new(
                        serde_json::to_vec(&sync).unwrap().as_slice(),
                    ))
                    .unwrap(),
                )
                .await
                .unwrap();
            TEST_SERVER
                .scope(
                    Box::new(|request| match request.url().path() {
                        "/_evernet/matrix/v1/rooms/!b:test/admission" => {
                            let mut left = list_admission("$join");
                            left["room_id"] = json!("!b:test");
                            left["joined"] = json!({});
                            Ok((StatusCode::OK, left))
                        }
                        "/_evernet/matrix/v1/rooms/!c:test/admission" => {
                            Err(TransportError::Unavailable)
                        }
                        _ => panic!("unexpected continuation"),
                    }),
                    async {
                        let middle =
                            json!({"session_generation":1,"cursor":"denied:!a:test","limit":1});
                        let page = account.call("rooms.list", &middle).await.unwrap();
                        assert_eq!(page["items"][0]["membership"], "left");
                        assert_eq!(page["next_cursor"], "denied:!b:test");
                        let last = json!({"session_generation":1,"cursor":page["next_cursor"]});
                        let result = account.call("rooms.list", &last).await;
                        assert_eq!(result.err(), Some(ADMISSION_REQUIRED));
                    },
                )
                .await;
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_rejoin_survives_interrupted_member_and_key_checks() {
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        for failure in ["joined_members", "query"] {
            let (account, _store, _root) = room_list_fixture().await;
            let room = matrix_sdk::ruma::room_id!("!a:test");
            TEST_SERVER
                .scope(
                    Box::new(|_| Ok((StatusCode::OK, list_admission("$first")))),
                    account.admission(room),
                )
                .await
                .unwrap();
            let enqueue = async |id: &str| {
                let input = json!({
                    "session_generation":1,"room_id":room,"operation_id":id,
                    "action":{"kind":"text","text":id}
                });
                let queued = account.call("message.enqueue", &input).await.unwrap();
                assert_eq!(queued["txn_id"], id);
                account.local.get(&account.scope(), id).unwrap()
            };
            assert_eq!(enqueue("old").await.sender_join_for_send(), Some("$first"));
            for _ in 0..2 {
                let page = TEST_SERVER
                    .scope(
                        Box::new(move |request| {
                            let state = list_admission("$second");
                            match request.url().path().rsplit('/').next().unwrap() {
                                "admission" => Ok((StatusCode::OK, state)),
                                step if step == failure => Err(TransportError::Unavailable),
                                "joined_members" => {
                                    Ok((StatusCode::OK, json!({"joined":state["joined"]})))
                                }
                                "messages" => Err(TransportError::Unavailable),
                                _ => panic!("unexpected rejoin request"),
                            }
                        }),
                        account.call("rooms.list", &json!({"session_generation":1,"limit":1})),
                    )
                    .await
                    .expect("lost the changed JOIN");
                assert_eq!(page["items"][0]["join_event_id"], "$second");
                assert_eq!(page["items"][0]["send"]["state"], "syncing_members");
                assert_eq!(page["next_cursor"], "!a:test");
                assert!(enqueue("old").await.sender_join_for_send().is_none());
                assert_ne!(
                    enqueue("stale").await.sender_join_for_send(),
                    Some("$second")
                );
            }
            TEST_SERVER
                .scope(
                    Box::new(|_| Ok((StatusCode::OK, list_admission("$second")))),
                    account.admission(room),
                )
                .await
                .unwrap();
            assert!(enqueue("stale").await.sender_join_for_send().is_none());
            assert_eq!(
                enqueue("fresh").await.sender_join_for_send(),
                Some("$second")
            );
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_waiting_for_offline_sender_preserves_prior_evidence() {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let origin = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            loop {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut reader = BufReader::new(&mut stream);
                let mut line = String::new();
                reader.read_line(&mut line).await.unwrap();
                let sending = line.contains("/rooms/!b:test/admission ");
                loop {
                    line.clear();
                    if reader.read_line(&mut line).await.unwrap() == 0 || line == "\r\n" {
                        break;
                    }
                }
                if sending {
                    return stream;
                }
                stream
                    .write_all(
                        b"HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}",
                    )
                    .await
                    .unwrap();
            }
        });
        let (account, _store, _root) = room_list_at(&origin).await;
        let first = list_with_join(&account, "$first", None, 2, None)
            .await
            .unwrap();
        assert_eq!(first["items"].as_array().unwrap().len(), 2);
        let enqueue = async |room: &str, id: &str| {
            let input = json!({"session_generation":1,"room_id":room,"operation_id":id,
                "action":{"kind":"text","text":id}});
            let queued = account.call("message.enqueue", &input).await.unwrap();
            assert_eq!(queued["txn_id"], id);
            account.local.get(&account.scope(), id).unwrap()
        };
        let old = enqueue("!b:test", "sending").await;
        assert_eq!(old.sender_join_for_send(), Some("$first"));
        let worker = tokio::spawn(account.clone().run());
        let connection = tokio::time::timeout(Duration::from_secs(5), server)
            .await
            .unwrap()
            .unwrap();
        let scan = async |cursor: &str| {
            let query = json!({"session_generation":1,"cursor":cursor});
            account.call("rooms.list", &query).await
        };
        let (offline, denied, changed) = tokio::join!(
            scan("!a:test"),
            scan("denied:!a:test"),
            list_with_join(&account, "$second", None, 2, Some("members")),
        );
        drop(connection);
        worker.abort();
        assert_eq!(offline.err(), Some(MATRIX_ERROR));
        assert_eq!(denied.err(), Some(ADMISSION_REQUIRED));
        let page = changed.unwrap();
        assert_eq!(page["items"][0]["join_event_id"], "$second");
        assert_eq!(page["items"][0]["send"]["state"], "syncing_members");
        assert_eq!(page["next_cursor"], "!a:test");
        assert!(enqueue("!a:test", "stale").await.retry_blocked());
        let queued = enqueue("!b:test", "offline").await;
        assert_eq!(queued.sender_join_for_send(), Some("$first"));
        let retry = json!({"session_generation":1,"operation_id":"sending"});
        assert_eq!(
            account.call("message.retry", &retry).await.unwrap()["txn_id"],
            "sending"
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_gateway_late_denial_body_never_counts_as_offline() {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let origin = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            let mut statuses = ["403 Forbidden", "503 Unavailable"].into_iter();
            loop {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut reader = BufReader::new(&mut stream);
                let mut line = String::new();
                reader.read_line(&mut line).await.unwrap();
                let admission = line.contains("/admission ");
                loop {
                    line.clear();
                    if reader.read_line(&mut line).await.unwrap() == 0 || line == "\r\n" {
                        break;
                    }
                    assert!(!line.to_ascii_lowercase().starts_with("evernet-local"));
                }
                if !admission {
                    stream
                        .write_all(
                            b"HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}",
                        )
                        .await
                        .unwrap();
                    continue;
                }
                let status = statuses.next().unwrap();
                let body = br#"{"errcode":"M_FORBIDDEN"}"#;
                let header = format!(
                    "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Length: {}\r\n\r\n",
                    body.len()
                );
                stream.write_all(header.as_bytes()).await.unwrap();
                tokio::time::sleep(ROOM_LIST_TIMEOUT + Duration::from_millis(150)).await;
                let _ = stream.write_all(body).await;
                if statuses.len() == 0 {
                    break;
                }
            }
        });
        let (account, _store, _root) = room_list_at(&origin).await;
        let mut results = Vec::new();
        for _ in 0..2 {
            let page = account
                .call("rooms.list", &json!({"session_generation":1,"limit":1}))
                .await;
            results.push(page.err());
        }
        tokio::time::timeout(Duration::from_secs(4), server)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(results, [Some(ADMISSION_REQUIRED); 2]);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_gateway_distinguishes_bad_responses_and_member_timeout() {
        use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
        use tokio::net::TcpListener;

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let origin = format!("http://{}", listener.local_addr().unwrap());
        let server = tokio::spawn(async move {
            let mut responses = [
                ("302 Found", "{}"),
                ("200 OK", "oversize"),
                ("200 OK", "truncated"),
                (
                    "503 Unavailable",
                    r#"{"errcode":"M_UNKNOWN","error":false}"#,
                ),
                ("503 Unavailable", r#"{"error":null}"#),
                (
                    "503 Unavailable",
                    r#"{"errcode":"M_UNKNOWN","error":"offline"}"#,
                ),
                ("200 OK", "admit"),
            ]
            .into_iter();
            loop {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut reader = BufReader::new(&mut stream);
                let mut line = String::new();
                reader.read_line(&mut line).await.unwrap();
                let path = line.split_whitespace().nth(1).unwrap().to_owned();
                loop {
                    line.clear();
                    if reader.read_line(&mut line).await.unwrap() == 0 || line == "\r\n" {
                        break;
                    }
                }
                let (status, body) = if path.ends_with("/admission") {
                    responses.next().unwrap()
                } else if path.ends_with("/joined_members") {
                    tokio::time::sleep(Duration::from_secs(4)).await;
                    break;
                } else {
                    ("200 OK", "{}")
                };
                let body = match body {
                    "admit" => list_admission("$join").to_string(),
                    "oversize" => "x".repeat(32 * 1024 * 1024 + 1),
                    _ => body.to_owned(),
                };
                let size = body.len() + usize::from(body == "truncated");
                let header = format!(
                    "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Length: {}\r\n\r\n",
                    size
                );
                stream.write_all(header.as_bytes()).await.unwrap();
                let _ = stream.write_all(body.as_bytes()).await;
            }
        });
        let (account, _store, _root) = room_list_at(&origin).await;
        let mut results = Vec::new();
        for _ in 0..7 {
            let page = account
                .call("rooms.list", &json!({"session_generation":1,"limit":1}))
                .await;
            results.push(page.err());
        }
        server.abort();
        assert_eq!(
            results,
            [
                Some(ADMISSION_REQUIRED),
                Some(ADMISSION_REQUIRED),
                Some(ADMISSION_REQUIRED),
                Some(ADMISSION_REQUIRED),
                Some(ADMISSION_REQUIRED),
                Some(MATRIX_ERROR),
                Some(MATRIX_ERROR),
            ]
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_classifies_only_the_original_admission_failure() {
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        let (account, _store, _root) = room_list_fixture().await;
        let query = json!({"session_generation":1,"limit":1});
        for (status, body, expected) in [
            (StatusCode::UNAUTHORIZED, json!({}), ADMISSION_REQUIRED),
            (
                StatusCode::OK,
                json!({"encrypted":false}),
                ADMISSION_REQUIRED,
            ),
            (
                StatusCode::SERVICE_UNAVAILABLE,
                json!({"errcode":"M_FORBIDDEN"}),
                ADMISSION_REQUIRED,
            ),
            (
                StatusCode::SERVICE_UNAVAILABLE,
                json!({"errcode":"M_UNKNOWN"}),
                MATRIX_ERROR,
            ),
            (StatusCode::BAD_GATEWAY, json!({}), MATRIX_ERROR),
            (StatusCode::GATEWAY_TIMEOUT, json!({}), MATRIX_ERROR),
        ] {
            let result = TEST_SERVER
                .scope(
                    Box::new(move |request| {
                        assert_eq!(
                            request.url().path(),
                            "/_evernet/matrix/v1/rooms/!a:test/admission"
                        );
                        Ok((status, body.clone()))
                    }),
                    account.call("rooms.list", &query),
                )
                .await;
            assert_eq!(result.unwrap_err(), expected, "{status}");
        }
        for status in [StatusCode::FORBIDDEN, StatusCode::NOT_FOUND] {
            let page = TEST_SERVER
                .scope(
                    Box::new(move |_| Ok((status, json!({})))),
                    account.call("rooms.list", &query),
                )
                .await
                .unwrap();
            assert_eq!(page["items"], json!([]));
            assert_eq!(page["next_cursor"], "denied:!a:test");
        }
        let oversized = TEST_SERVER
            .scope(
                Box::new(|_| Ok((StatusCode::OK, json!({"pad":"x".repeat(513 * 1024)})))),
                account.call("rooms.list", &query),
            )
            .await;
        assert_eq!(oversized.unwrap_err(), ADMISSION_REQUIRED);
        let invalid = TEST_SERVER
            .scope(
                Box::new(|_| Err(TransportError::InvalidRequest)),
                account.call("rooms.list", &query),
            )
            .await;
        assert_eq!(invalid.unwrap_err(), ADMISSION_REQUIRED);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_disconnect_does_not_reclassify_other_admission_checks() {
        use matrix_transport::{TEST_SERVER, TransportError};

        let (account, _store, _root) = room_list_fixture().await;
        let disconnected = account
            .call("rooms.list", &json!({"session_generation":1}))
            .await;
        assert_eq!(disconnected.err(), Some(MATRIX_ERROR));
        TEST_SERVER
            .scope(Box::new(|_| Err(TransportError::Unavailable)), async {
                let members = account
                    .call(
                        "room.members",
                        &json!({"session_generation":1,"room_id":"!a:test"}),
                    )
                    .await;
                assert_eq!(members.unwrap_err(), ADMISSION_REQUIRED);
                let page = account
                    .call("rooms.list", &json!({"session_generation":1}))
                    .await;
                assert_eq!(page.unwrap_err(), MATRIX_ERROR);
            })
            .await;
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_member_outage_and_denial_have_different_results() {
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        let (account, _store, _root) = room_list_fixture().await;
        for failure in ["denied", "members", "keys", "departed"] {
            let result = TEST_SERVER
                .scope(
                    Box::new(move |request| {
                        let joined = json!({"@viewer:test":{"join_event_id":"$join"}});
                        match request.url().path().rsplit('/').next().unwrap() {
                            "admission" => {
                                let mut state = json!({
                                    "room_id":"!a:test","kind":"temporary_group","owner":"@viewer:test",
                                    "generation":"1","encrypted":true,"history_visibility":"joined",
                                    "frozen":false,"joined":joined,"invited":{},
                                    "permissions":{"can_invite":false,"can_kick":false},
                                });
                                if failure == "departed" {
                                    state["kind"] = json!("dm");
                                    state["direct_invitee_mxid"] = json!("@peer:test");
                                }
                                Ok((StatusCode::OK, state))
                            }
                            "joined_members" if failure == "denied" => Ok((StatusCode::FORBIDDEN, json!({}))),
                            "joined_members" if failure == "keys" => Ok((StatusCode::OK, json!({"joined":joined}))),
                            "joined_members" | "query" => Ok((StatusCode::SERVICE_UNAVAILABLE, json!({"errcode":"M_UNKNOWN"}))),
                            "messages" => Err(TransportError::Unavailable),
                            _ => panic!("unexpected member check"),
                        }
                    }),
                    account.call("rooms.list", &json!({"session_generation":1,"limit":1})),
                )
                .await;
            if matches!(failure, "denied" | "departed") {
                assert_eq!(
                    result.unwrap()["items"][0]["send"]["state"],
                    "syncing_members"
                );
            } else {
                assert_eq!(result.err(), Some(MATRIX_ERROR), "{failure}");
            }
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn room_list_retains_restrictions_before_a_later_outage() {
        use matrix_transport::{TEST_SERVER, TransportError};
        use reqwest::StatusCode;

        let (account, _store, _root) = room_list_fixture().await;
        let denied = TEST_SERVER
            .scope(
                Box::new(|request| match request.url().path() {
                    "/_evernet/matrix/v1/rooms/!a:test/admission" => {
                        Ok((StatusCode::FORBIDDEN, json!({})))
                    }
                    "/_evernet/matrix/v1/rooms/!b:test/admission" => {
                        Err(TransportError::Unavailable)
                    }
                    _ => panic!("unexpected admission check"),
                }),
                account.call("rooms.list", &json!({"session_generation":1})),
            )
            .await;
        assert_eq!(denied.unwrap_err(), ADMISSION_REQUIRED);
        for joined in [false, true] {
            TEST_SERVER
                .scope(
                    Box::new(move |request| match request.url().path() {
                        "/_evernet/matrix/v1/rooms/!a:test/admission" => Ok((StatusCode::OK, json!({
                            "room_id":"!a:test","kind":"temporary_group","owner":"@viewer:test",
                            "generation":"2","encrypted":true,"history_visibility":"joined",
                            "frozen":joined,"joined":if joined { json!({"@viewer:test":{"join_event_id":"$join"}}) } else { json!({}) },
                            "invited":{},"permissions":{"can_invite":false,"can_kick":false},
                        }))),
                        "/_matrix/client/v3/rooms/!a:test/messages" |
                        "/_evernet/matrix/v1/rooms/!b:test/admission" => Err(TransportError::Unavailable),
                        _ => panic!("unexpected request during room scan"),
                    }),
                    async {
                        let page = account.call("rooms.list", &json!({"session_generation":1})).await.unwrap();
                        assert_eq!(page["items"].as_array().unwrap().len(), 1);
                        let first = &page["items"][0];
                        assert_eq!(first["room_id"], "!a:test");
                        if joined {
                            assert_eq!(first["send"]["state"], "frozen");
                            assert_eq!(first["unread"]["unread_count_is_lower_bound"], true);
                        } else {
                            assert_eq!(first["membership"], "left");
                        }
                        assert_eq!(page["next_cursor"], "!a:test");
                        let next = account.call("rooms.list", &json!({
                            "session_generation":1,"cursor":page["next_cursor"]
                        })).await;
                        assert_eq!(next.unwrap_err(), MATRIX_ERROR);
                    },
                )
                .await;
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn busy_room_list_bounds_total_requests_and_resumes_at_next_room() {
        use super::super::tests::stored_messaging;
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };
        use std::{
            sync::{Arc, Mutex},
            time::{Duration, Instant},
        };

        const USER: &str = "@viewer:test";
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let (account, store) = stored_messaging(root.path(), &secrets, USER, "VIEWER").await;
        let joined = json!({"type":"m.room.member","state_key":USER,"event_id":"$join",
            "sender":USER,"origin_server_ts":1,"content":{"membership":"join"}});
        let rooms = (1..=32)
            .map(|index| {
                (
                    format!("!{index:02}:test"),
                    json!({"state":{"events":[joined]}}),
                )
            })
            .collect::<serde_json::Map<_, _>>();
        let sync = json!({"next_batch":"rooms","rooms":{"join":rooms}});
        store
            .test_base_client()
            .receive_sync_response(
                sync_events::v3::Response::try_from_http_response(http::Response::new(
                    serde_json::to_vec(&sync).unwrap().as_slice(),
                ))
                .unwrap(),
            )
            .await
            .unwrap();
        let requests = Arc::new(Mutex::new(Vec::new()));
        let observed = requests.clone();
        matrix_transport::TEST_SERVER.scope(Box::new(move |request| {
            let path = request.url().path();
            observed.lock().unwrap().push(path.to_owned());
            std::thread::sleep(Duration::from_millis(1));
            let response = match path.rsplit('/').next().unwrap() {
                "admission" => json!({
                    "room_id":path.split('/').nth_back(1).unwrap(),"kind":"temporary_group",
                    "owner":USER,"generation":"1","encrypted":true,"history_visibility":"joined",
                    "frozen":true,"joined":{USER:{"join_event_id":"$join"}},"invited":{},
                    "permissions":{"can_invite":false,"can_kick":false},
                }),
                "messages" => {
                    let query = request.url().query_pairs().collect::<std::collections::BTreeMap<_,_>>();
                    let start = query.get("from").map_or(96, |value| value.parse::<usize>().unwrap());
                    let end = start.saturating_sub(query["limit"].parse::<usize>().unwrap());
                    let chunk = (end..start).rev().map(|index| json!({
                        "event_id":format!("${index}"),"sender":"@other:test",
                        "type":"m.room.encrypted","content":{},
                    })).collect::<Vec<_>>();
                    json!({"start":start.to_string(),"end":(end > 0).then(||end.to_string()),"chunk":chunk})
                }
                event if path.contains("/context/") => json!({"event":{"event_id":event},"state":[joined]}),
                _ => panic!("unexpected request {path}"),
            };
            Ok((reqwest::StatusCode::OK, response))
        }), async {
            let page = async |cursor| account.call("rooms.list",&json!({"session_generation":1,"cursor":cursor})).await.unwrap();
            let started = Instant::now();
            let first = page(Value::Null).await;
            let elapsed = started.elapsed();
            let count = requests.lock().unwrap().len();
            assert!(count <= ROOM_LIST_REQUEST_LIMIT && count <= 64, "{count} requests in {elapsed:?}");
            assert!(elapsed < Duration::from_secs(2), "{elapsed:?}");
            let items = first["items"].as_array().unwrap();
            assert_eq!(items[0]["room_id"], "!01:test");
            assert_eq!(items[0]["unread"]["unread_count_is_lower_bound"], true);
            assert_eq!(first["next_cursor"], items.last().unwrap()["room_id"]);
            requests.lock().unwrap().clear();
            let second = page(first["next_cursor"].clone()).await;
            assert_eq!(second["items"][0]["room_id"], format!("!{:02}:test",items.len()+1));
            assert!(requests.lock().unwrap().len() <= ROOM_LIST_REQUEST_LIMIT);
        }).await;
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn verified_sender_is_readable_after_backup_import() {
        use super::super::tests::{offline_messaging, sign_peer, stored_messaging};
        use crate::identity::tests::{MessagingFixture, add_contact_keys, fixture_ciphertext};
        use matrix_sdk::ruma::room_id;
        use matrix_sdk_crypto::{olm::ExportedRoomKey, store::types::BackupDecryptionKey};
        use std::sync::{
            Arc, Mutex,
            atomic::{AtomicUsize, Ordering},
            mpsc,
        };

        let room = room_id!("!messages:example.test");
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let open_reader =
            async || stored_messaging(root.path(), &secrets, "@alice:example.test", "reader").await;
        let sender = offline_messaging("@bob:example.test", "writer").await;
        let (reader, storage) = open_reader().await;
        let mut keys = json!({"failures":{}});
        add_contact_keys(&reader.olm, &mut keys).await;
        add_contact_keys(&sender.olm, &mut keys).await;
        sign_peer(&reader, &sender, &mut keys).await;
        let event = fixture_ciphertext(
            &sender.olm,
            "$visible",
            json!({"msgtype":"m.text","body":"visible"}),
        )
        .await;
        assert!(event["content"].get(DEVICE_SIGNATURE).is_none());
        let unsigned = sender
            .olm
            .encrypt_room_event_raw(
                room,
                "m.room.message",
                &Raw::new(&json!({"body":"unsigned","msgtype":"m.text",SEND_GENERATION:"current"}))
                    .unwrap()
                    .cast_unchecked(),
            )
            .await
            .unwrap();
        let mut unsigned_event = event.clone();
        unsigned_event["event_id"] = json!("$unsigned");
        unsigned_event["content"] = json!(unsigned.content);
        unsigned_event["content"][SEND_GENERATION] = json!("current");
        let session = event["content"]["session_id"].as_str().unwrap();
        assert_eq!(unsigned_event["content"]["session_id"], session);
        let key = BackupDecryptionKey::new();
        let public = key.megolm_v1_public_key();
        public.set_version("1".into());
        let backups = sender.olm.backup_machine();
        backups.enable_backup_v1(public).await.unwrap();
        let (_, backup) = backups.backup().await.unwrap().unwrap();
        let data = backup.rooms[room].sessions[session].deserialize().unwrap();
        let restored = key.decrypt_session_data(data.session_data).unwrap();
        reader
            .olm
            .backup_machine()
            .save_decryption_key(Some(key), Some("1".into()))
            .await
            .unwrap();
        let imported =
            ExportedRoomKey::from_backed_up_room_key(room.to_owned(), session.to_owned(), restored);
        let result = reader
            .olm
            .store()
            .import_room_keys(vec![imported], Some("1"), |_, _| {})
            .await
            .unwrap();
        assert_eq!(result.imported_count, 1);
        let keys = Arc::new(Mutex::new(keys));
        let server = keys.clone();
        let mut gap = event.clone();
        gap["event_id"] = json!("$gap");
        let mut fixture = MessagingFixture::default();
        fixture.events = vec![gap, event.clone()];
        let fixture = Arc::new(Mutex::new(fixture));
        let remote = fixture.clone();
        let queries = Arc::new(AtomicUsize::new(0));
        let observed = queries.clone();
        const CLOCK_SYNC_TIMEOUT: Duration = Duration::from_secs(30);
        let context_trigger = Arc::new(Mutex::new(None::<mpsc::Sender<()>>));
        let server_trigger = context_trigger.clone();
        let (clock_advanced_tx, clock_advanced_rx) = mpsc::channel();
        let clock_advanced_rx = Mutex::new(clock_advanced_rx);
        matrix_transport::TEST_SERVER
            .scope(
                Box::new(move |request| {
                    let url = request.url();
                    if url.path().ends_with("/keys/query") {
                        observed.fetch_add(1, Ordering::Relaxed);
                        return Ok((reqwest::StatusCode::OK, server.lock().unwrap().clone()));
                    }
                    if url.path().ends_with("/context/$visible")
                        && let Some(context_reached_tx) = server_trigger.lock().unwrap().take()
                    {
                        context_reached_tx.send(()).unwrap();
                        clock_advanced_rx.lock().unwrap()
                            .recv_timeout(CLOCK_SYNC_TIMEOUT)
                            .expect("clock did not advance at $visible");
                    }
                    let (status, response) = remote.lock().unwrap().respond(
                        request.method().as_str(),
                        url.path(),
                        url.query().unwrap_or_default(),
                        &Value::Null,
                    ).unwrap();
                    assert_eq!(status, "200 OK");
                    Ok((reqwest::StatusCode::OK, response))
                }),
                async {
                    reader.trusted_peer(sender.olm.user_id()).await.unwrap();
                    let raw = Raw::new(&event).unwrap().cast_unchecked();
                    let settings = DecryptionSettings {
                        sender_device_trust_requirement: TrustRequirement::CrossSigned,
                    };
                    let err = reader
                        .olm
                        .decrypt_room_event(&raw, room, &settings)
                        .await
                        .unwrap_err();
                    assert!(
                        matches!(
                            err,
                            MegolmError::SenderIdentityNotTrusted(VerificationLevel::None(
                                DeviceLinkProblem::InsecureSource
                            ))
                        ),
                        "{err:?}"
                    );
                    assert_eq!(
                        reader.restore_event(room, &event).await.unwrap(),
                        (Some("local_present"), "present_decrypted")
                    );
                    drop(reader);
                    drop(storage.close().await.unwrap());
                    let (reader, _storage) = open_reader().await;
                    let query = json!({"room_id":room,"session_generation":1});
                    reader.call("room.clear_local", &query).await.unwrap();
                    let hidden = reader.call("room.restore_local", &json!({
                        "room_id":room,"session_generation":1,"event_id":"$gap",
                    })).await.unwrap();
                    assert_eq!(hidden["ciphertext_status"], "absent_or_redacted");
                    assert!(hidden["key_recovery"].is_null());
                    assert_eq!(reader.call("room.timeline", &query).await.unwrap()["items"], json!([]));
                    let restored = reader.call("room.restore_local", &query).await.unwrap();
                    assert_eq!(restored["items"], json!([{
                        "event_id":"$visible","key_recovery":"local_present","ciphertext_status":"present_decrypted",
                    }]));
                    let page = reader.call("room.timeline", &query).await.unwrap();
                    assert_eq!(page["items"].as_array().unwrap().len(), 1);
                    assert_eq!(page["items"][0]["text"], "visible");
                    assert_eq!(reader.private_unread(room, None).await.unwrap()["unread_count"], 1);
                    let mut second = event.clone();
                    second["event_id"] = json!("$second");
                    second["content"] = Messaging::encrypt_room_content(
                        &sender.olm, room, "current", json!({"msgtype":"m.text","body":"second"}),
                    ).await.unwrap();
                    fixture.lock().unwrap().events.push(second);
                    queries.store(0, Ordering::Relaxed);
                    assert_eq!(reader.private_unread(room, None).await.unwrap()["unread_count"], 2);
                    assert_eq!(queries.load(Ordering::Relaxed), 2);
                    // The blocking task prevents Tokio auto-advance during SQLite I/O.
                    // Expire only when the scan reaches $visible after counting $second.
                    let budget = Duration::from_millis(250);
                    let (context_reached_tx, context_reached_rx) = mpsc::channel();
                    *context_trigger.lock().unwrap() = Some(context_reached_tx);
                    tokio::time::pause();
                    let clock = tokio::task::spawn_blocking(move || {
                        context_reached_rx.recv_timeout(CLOCK_SYNC_TIMEOUT)
                            .expect("unread scan did not reach $visible");
                        tokio::runtime::Handle::current().block_on(tokio::time::advance(budget));
                        clock_advanced_tx.send(()).unwrap();
                    });
                    let partial = reader.list_unread(room, Instant::now() + budget).await.unwrap();
                    tokio::time::resume();
                    assert!(context_trigger.lock().unwrap().is_none());
                    clock.await.unwrap();
                    assert_eq!(partial["unread_count"], 1);
                    assert_eq!(partial["unread_count_is_lower_bound"], true);
                    assert!(reader.decrypt(room, &unsigned_event).await.is_none());
                    for (field, value) in [
                        (SEND_GENERATION, json!("other")),
                        ("device_id", json!("other")),
                        (
                            "m.relates_to",
                            json!({"m.in_reply_to":{"event_id":"$other"}}),
                        ),
                    ] {
                        let mut modified = event.clone();
                        modified["content"][field] = value;
                        assert!(reader.decrypt(room, &modified).await.is_none(), "{field}");
                    }
                    keys.lock().unwrap()["device_keys"]["@bob:example.test"] = json!({});
                    assert_eq!(reader.private_unread(room, None).await.unwrap()["unread_count"], 0);
                    assert_eq!(
                        reader.restore_event(room, &event).await.unwrap(),
                        (Some("local_present"), "present_undecryptable")
                    );
                },
            )
            .await;
    }

    #[test]
    fn legacy_attachment_drops_only_the_optional_operation_id_to_fit() {
        let event_id = format!("${}", "a".repeat(43));
        let operation_id = "o".repeat(128);
        let mut item = json!({
            "kind":"attachment","event_id":event_id,"sender_mxid":"@alice:example.tests",
            "timestamp_ms":1765512345678_u64,"operation_id":operation_id,
            "revoked":false,"attachment":{"media_kind":"image"}
        });
        let mut expected = json!({
            "kind":"message","event_id":event_id,"sender_mxid":"@alice:example.tests",
            "timestamp_ms":1765512345678_u64,"text":"[附件]","edited":false
        });
        let size = serde_json::to_vec(&expected).unwrap().len();
        let mut full = item.clone();
        assert_eq!(
            fit_timeline_item(&mut item, 254, true, false).unwrap(),
            Some(size)
        );
        assert_eq!(item, expected);
        expected["operation_id"] = json!(operation_id);
        let size = serde_json::to_vec(&expected).unwrap().len();
        assert_eq!(
            fit_timeline_item(&mut full, size, true, false).unwrap(),
            Some(size)
        );
        assert_eq!(full, expected);
    }

    #[test]
    fn attachment_placeholder_keeps_a_stable_identity_and_media_kind() {
        for length in [96, 254] {
            let event_id = format!("${}", "a".repeat(length));
            let mut item = json!({"kind":"attachment","event_id":event_id,"timestamp_ms":1,
                "revoked":true,"attachment":{"media_kind":"image","filename":"文".repeat(85)}});
            let size = fit_timeline_item(&mut item, 254, true, true)
                .unwrap()
                .unwrap();
            assert!(size <= 254);
            assert_eq!(size, serde_json::to_vec(&item).unwrap().len());
            assert_eq!(item["attachment"]["media_kind"], "image");
            assert_eq!(item["revoked"], true);
            assert_eq!(item["attachment_placeholder"], true);
            if length == 96 {
                assert_eq!(item["event_id"], event_id);
            } else {
                assert_eq!(
                    item["event_id_sha256"],
                    Base64::<UrlSafe, _>::new(crate::storage::sha256(event_id.as_bytes()).unwrap())
                        .encode()
                );
            }
        }
    }

    #[test]
    fn timeline_applies_only_a_same_sender_edit_to_the_authorized_original() {
        let original = json!({"event_id":"$shown", "sender":"@alice:example.test"});
        let mut edit = json!({
            "type":"m.room.message", "event_id":"$edit", "sender":"@alice:example.test",
            "content":{
                "m.relates_to":{"rel_type":"m.replace","event_id":"$shown"},
                "m.new_content":{"msgtype":"m.text","body":"replacement"},
            },
        });
        assert_eq!(replacement_text(&original, &edit), Some("replacement"));
        edit["content"]["m.relates_to"]["event_id"] = json!("$outside");
        assert_eq!(replacement_text(&original, &edit), None);
        edit["content"]["m.relates_to"]["event_id"] = json!("$shown");
        edit["sender"] = json!("@other:example.test");
        assert_eq!(replacement_text(&original, &edit), None);
    }

    #[test]
    fn room_reply_discards_fallback_quotes_and_formatted_content() {
        let event = json!({
            "type": "m.room.message",
            "content": {
                "msgtype": "m.text", "body": "> <@old:test> outside the boundary\n> another line\n\nnew reply",
                "formatted_body": "<mx-reply>outside the boundary</mx-reply>new reply",
                "m.relates_to": {"m.in_reply_to": {"event_id": "$old"}},
            },
        });
        assert_eq!(visible_text(&event), Some("new reply"));
        let mut incomplete = event;
        incomplete["content"]["body"] = json!("> <@old:test> outside the boundary");
        assert_eq!(visible_text(&incomplete), None);
        incomplete["content"]["body"] = json!("> 5");
        assert_eq!(visible_text(&incomplete), Some("> 5"));
        incomplete["content"]["body"] = json!("> <div> 是块级元素吗？");
        assert_eq!(visible_text(&incomplete), Some("> <div> 是块级元素吗？"));
        incomplete["content"]["body"] = json!("> * <@old:test> 残缺引用");
        assert_eq!(visible_text(&incomplete), None);
        incomplete["content"]["body"] = json!("> 5\n\nand another paragraph");
        assert_eq!(
            visible_text(&incomplete),
            Some("> 5\n\nand another paragraph")
        );
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn stripped_invites_page_by_the_last_room_scanned() {
        use super::super::tests::stored_messaging;
        use crate::matrix_transport::TEST_SERVER;
        use matrix_sdk::ruma::{
            api::{IncomingResponseExt, client::sync::sync_events},
            exports::http,
        };
        use reqwest::StatusCode;
        use std::sync::{Arc, Mutex};

        const OWNER: &str = "@owner:test";
        const VIEWER: &str = "@viewer:test";
        const ROOT: &str = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
        let root = crate::storage::rpc_profile_root();
        let secrets = crate::secrets::MemorySecretStore::default();
        let (account, store) = stored_messaging(root.path(), &secrets, VIEWER, "VIEWER").await;
        let rooms = (1..=9).map(|index| (
            format!("!{index}:test"),
            json!({"invite_state":{"events":[
                {"type":"m.room.create","state_key":"","sender":OWNER,"content":{"creator":OWNER}},
                {"type":"m.room.member","state_key":VIEWER,"sender":OWNER,"content":{"membership":"invite"}},
            ]}}),
        )).collect::<serde_json::Map<_,_>>();
        let sync = json!({"next_batch":"state","rooms":{"invite":rooms}});
        store
            .test_base_client()
            .receive_sync_response(
                sync_events::v3::Response::try_from_http_response(http::Response::new(
                    serde_json::to_vec(&sync).unwrap().as_slice(),
                ))
                .unwrap(),
            )
            .await
            .unwrap();
        let requests = Arc::new(Mutex::new(Vec::new()));
        let observed = requests.clone();
        TEST_SERVER.scope(Box::new(move |request| {
            let room = request.url().path().split('/').nth_back(1).unwrap();
            assert!(request.url().path().ends_with("/admission"));
            observed.lock().unwrap().push(room.to_owned());
            match room {
                "!1:test" | "!2:test" | "!4:test" | "!5:test" | "!6:test" | "!7:test" | "!8:test" =>
                    Ok((StatusCode::NOT_FOUND,json!({}))),
                "!3:test" | "!9:test" => Ok((StatusCode::OK,json!({
                    "room_id":room,"kind":"temporary_group","owner":OWNER,"generation":"current",
                    "encrypted":true,"history_visibility":"joined","frozen":false,"joined":{},
                    "permissions":{"can_invite":false,"can_kick":false},
                    "invited":{VIEWER:{"inviter":OWNER,"invite_event_id":"$full-invite",
                        "inviter_fingerprint":ROOT,"invitee_fingerprint":ROOT}},
                }))),
                _ => panic!("unexpected room {room}"),
            }
        }),async {
            let page = async |cursor| account.call("room.invites",&json!({"session_generation":1,"limit":1,"cursor":cursor})).await.unwrap();
            let first = page(Value::Null).await;
            assert_eq!(first["items"][0]["room_id"],"!3:test");
            assert_eq!(first["items"][0]["invite_event_id"],"$full-invite");
            assert_eq!(first["next_cursor"],"!3:test");
            assert_eq!(*requests.lock().unwrap(),["!1:test","!2:test","!3:test"]);
            let second = page(first["next_cursor"].clone()).await;
            assert_eq!(second["items"], json!([]));
            assert_eq!(second["next_cursor"],"!7:test");
            let third = page(second["next_cursor"].clone()).await;
            assert_eq!(third["items"][0]["room_id"],"!9:test");
            assert!(third["next_cursor"].is_null());
        }).await;
    }

    #[test]
    fn room_markers_reject_public_fields_even_with_permitted_markers() {
        for invalid in [
            json!({"room_id":"!room:test","m.fully_read":"$event","m.read":"$other"}),
            json!({"room_id":"!room:test","m.fully_read":"$event","m.read.private":null}),
        ] {
            assert!(Markers::deserialize(&invalid).is_err());
        }
        assert!(
            Markers::deserialize(
                &json!({"room_id":"!room:test","m.fully_read":"$event","m.read.private":"$other"})
            )
            .is_ok()
        );
    }
}

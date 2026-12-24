mod joined;

use std::sync::{Arc, Mutex};

use super::*;
use crate::{
    identity::{
        messaging::tests::{offline_messaging, stored_messaging},
        tests::add_contact_keys,
    },
    matrix_transport::{TEST_SERVER, TransportError},
};
use reqwest::{Method, Request, StatusCode};

const ROOM: &str = "!room:example.test";
const ALICE: &str = "@alice:example.test";
const BOB: &str = "@bob:example.test";
const CAROL: &str = "@carol:example.test";
const NEW_ROOM: &str = "!fresh:example.test";

struct DirectServer {
    keys: Value,
    claims: Value,
    state: Value,
    deliveries: Vec<Value>,
    events: Vec<Value>,
}

impl DirectServer {
    fn respond(&mut self, request: &Request) -> Result<(StatusCode, Value), TransportError> {
        let path = request.url().path();
        let body =
            || crate::strict_json::from_slice(request.body().unwrap().as_bytes().unwrap()).unwrap();
        if let Some((_, id)) = path.rsplit_once("/context/") {
            let event = self
                .events
                .iter()
                .find(|event| event["event_id"] == id)
                .unwrap();
            return Ok((
                StatusCode::OK,
                json!({"event":event,"state":member_events(&self.state["joined"])}),
            ));
        }
        let result = match path.rsplit('/').next().unwrap() {
            "query" => self.keys.clone(),
            "claim" => {
                let mut response = json!({"one_time_keys":{},"failures":{}});
                for (user, devices) in body()["one_time_keys"].as_object().unwrap() {
                    for device in devices.as_object().unwrap().keys() {
                        let keys = self.claims[user][device].as_object_mut().unwrap();
                        let id = keys.keys().next().unwrap().clone();
                        response["one_time_keys"][user][device] =
                            json!({id.clone():keys.remove(&id).unwrap()});
                    }
                }
                response
            }
            "capabilities" => json!({"room_admission":true}),
            "createRoom" => {
                let create = body();
                assert_eq!(create["is_direct"], true);
                assert_eq!(create["org.evernet.direct_invitee_mxid"], BOB);
                assert_eq!(
                    create["initial_state"][1]["content"]["algorithm"],
                    "m.megolm.v1.aes-sha2"
                );
                assert_eq!(
                    create["initial_state"][2]["content"]["history_visibility"],
                    "joined"
                );
                assert!(create.get("invite").is_none());
                let room = if self.state.is_null() { ROOM } else { NEW_ROOM };
                self.state = json!({
                    "kind":"dm","room_id":room,"direct_invitee_mxid":BOB,"generation":"1",
                    "owner":ALICE,"frozen":false,"encrypted":true,"history_visibility":"joined",
                    "joined":{ALICE:{"join_event_id":"$owner"}},"invited":{},
                    "permissions":{"can_invite":true,"can_kick":true}
                });
                json!({"room_id":room})
            }
            "admission" => self.state.clone(),
            "joined_members" => json!({"joined":self.state["joined"]}),
            "invite" => {
                assert_eq!(request.headers()["EverNet-Room-Generation"], "1");
                let invite = body();
                assert_eq!(invite["user_id"], BOB);
                assert!(invite.get("org.evernet.history_mode").is_none());
                let roots = &invite["org.evernet.invite_roots"];
                let event = if self.state["room_id"] == ROOM {
                    "$invite"
                } else {
                    "$fresh-invite"
                };
                self.state["invited"][BOB] = json!({
                    "invite_event_id":event,"inviter":ALICE,
                    "inviter_fingerprint":roots["inviter"],"invitee_fingerprint":roots["invitee"]
                });
                json!({"invite_event_id":event})
            }
            room @ (ROOM | NEW_ROOM) if path.ends_with(&format!("/join/{room}")) => {
                assert_eq!(request.headers()["EverNet-Room-Generation"], "1");
                assert_eq!(self.state["room_id"], room);
                let invite = self.state["invited"][BOB].take();
                assert_eq!(
                    body()["org.evernet.membership_event_id"],
                    invite["invite_event_id"]
                );
                self.state["invited"] = json!({});
                self.state["generation"] = json!("2");
                self.state["joined"][BOB] = json!({
                    "join_event_id":if room == ROOM {"$join"} else {"$fresh-join"},
                    "invite_event_id":invite["invite_event_id"],
                    "invite_roots":{"inviter":invite["inviter_fingerprint"],"invitee":invite["invitee_fingerprint"]}
                });
                json!({"room_id":room})
            }
            event @ ("$invite" | "$fresh-invite") => {
                json!({"event_id":event,"type":"m.room.member","state_key":BOB,
                "sender":ALICE,"content":{"membership":"invite"}})
            }
            "$owner" | "$join" => {
                json!({"event":{"event_id":path.rsplit('/').next()},"end":"joined"})
            }
            "messages" => {
                json!({"start":"latest","chunk":self.events.iter().rev().collect::<Vec<_>>()})
            }
            "m.room.encrypted" if path.contains("/relations/") => json!({"chunk":[]}),
            txn => {
                assert_eq!(request.method(), Method::PUT);
                assert_eq!(request.headers()["EverNet-Room-Generation"], "2");
                let encrypted = body();
                if path.contains("/sendToDevice/") {
                    assert_eq!(encrypted["messages"].as_object().unwrap().len(), 1);
                    self.deliveries.push(encrypted["messages"].clone());
                    json!({})
                } else {
                    assert!(path.contains("/send/m.room.encrypted/"));
                    assert_eq!(encrypted[SEND_GENERATION], "2");
                    let event_id = format!("${txn}");
                    self.events
                        .push(json!({"event_id":event_id,"type":"m.room.encrypted",
                        "sender":if txn == "return" {BOB} else {ALICE},
                        "origin_server_ts":self.events.len()+3,"content":encrypted}));
                    json!({"event_id":event_id})
                }
            }
        };
        Ok((StatusCode::OK, result))
    }
}

fn member_events(joined: &Value) -> Vec<Value> {
    joined
        .as_object()
        .unwrap()
        .iter()
        .map(|(user, member)| {
            json!({"type":"m.room.member","state_key":user,"event_id":member["join_event_id"],
            "content":{"membership":"join"}})
        })
        .collect()
}

async fn verify_direct_contact(server: &Mutex<DirectServer>, signer: &Messaging, peer: &Messaging) {
    let card = peer
        .call("contact.card", &json!({"session_generation":1}))
        .await
        .unwrap();
    let inspected = signer
        .call(
            "contact.inspect",
            &json!({
                "session_generation":1,"uri":card["card"]
            }),
        )
        .await
        .unwrap();
    assert_eq!(inspected["mxid"], peer.olm.user_id().as_str());
    assert_eq!(inspected["master_key_fingerprint"], card["fingerprint"]);
    let mut published = server.lock().unwrap().keys.clone();
    super::super::tests::sign_peer(signer, peer, &mut published).await;
    server.lock().unwrap().keys = published;
    let verified = signer
        .confirm_contact_signature(
            peer.olm.user_id(),
            inspected["master_key_fingerprint"].as_str().unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(verified["verified"], true);
}

async fn receive_direct(
    server: &Mutex<DirectServer>,
    recipient: &Messaging,
    sender: &str,
    proof: bool,
) {
    let messages = server.lock().unwrap().deliveries.remove(0);
    let scope = recipient.scope();
    let content = &messages[scope.mxid][scope.device];
    assert_eq!(content["algorithm"], "m.olm.v1.curve25519-aes-sha2");
    let (events, keys) = recipient
        .olm
        .receive_sync_changes(
            matrix_sdk_crypto::EncryptionSyncChanges {
                to_device_events: vec![
                    Raw::new(&json!({"sender":sender,"type":"m.room.encrypted","content":content}))
                        .unwrap()
                        .cast_unchecked(),
                ],
                changed_devices: &Default::default(),
                one_time_keys_counts: &Default::default(),
                unused_fallback_keys: None,
                next_batch_token: None,
            },
            &matrix_sdk_crypto::DecryptionSettings {
                sender_device_trust_requirement: matrix_sdk_crypto::TrustRequirement::CrossSigned,
            },
        )
        .await
        .unwrap();
    assert_eq!(keys.len(), usize::from(!proof));
    let state = server.lock().unwrap().state.clone();
    let room = state["room_id"].as_str().unwrap();
    if proof {
        let [
            ProcessedToDeviceEvent::Decrypted {
                raw,
                encryption_info,
            },
        ] = events.as_slice()
        else {
            panic!("missing Olm confirmation")
        };
        assert_eq!(
            encryption_info.verification_state,
            VerificationState::Verified
        );
        let event = raw.deserialize_as::<Value>().unwrap();
        assert_eq!(event["type"], MEMBER_PROOF);
        assert_eq!(event["content"]["sender"], sender);
        assert_eq!(event["content"]["recipient"], scope.mxid);
        let guest = if sender == ALICE {
            "recipient_membership"
        } else {
            "sender_membership"
        };
        assert_eq!(event["content"]["room_id"], room);
        assert_eq!(
            event["content"][guest]["invite_event_id"],
            state["joined"][BOB]["invite_event_id"]
        );
        assert_eq!(
            event["content"][guest]["join_event_id"],
            state["joined"][BOB]["join_event_id"]
        );
    }
    recipient.ingest_sync(events).await;
    if proof {
        assert_eq!(
            recipient
                .local
                .proofs(&scope, room, "2", sender)
                .unwrap()
                .len(),
            1
        );
    }
}

async fn direct_server(alice: &Messaging, bob: &Messaging) -> Arc<Mutex<DirectServer>> {
    let mut keys = json!({"failures":{}});
    let alice_claim = add_contact_keys(&alice.olm, &mut keys).await;
    let bob_claim = add_contact_keys(&bob.olm, &mut keys).await;
    Arc::new(Mutex::new(DirectServer {
        keys,
        claims: json!({ALICE:alice_claim,BOB:bob_claim}),
        state: Value::Null,
        deliveries: Vec::new(),
        events: Vec::new(),
    }))
}

async fn without_invite<T>(server: &Arc<Mutex<DirectServer>>, task: impl Future<Output = T>) -> T {
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| {
                if request.url().path().ends_with("/event/$invite") {
                    return Ok((StatusCode::NOT_FOUND, json!({"errcode":"M_NOT_FOUND"})));
                }
                handler.lock().unwrap().respond(request)
            }),
            task,
        )
        .await
}

#[tokio::test]
async fn direct_invite_owner_rechecks_original_before_replying_to_olm() {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let server = direct_server(&alice, &bob).await;
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                verify_direct_contact(&server, &alice, &bob).await;
                verify_direct_contact(&server, &bob, &alice).await;
                let create = json!({"session_generation":1,"direct_user":BOB});
                let invitation = alice.call("room.create", &create).await.unwrap();
                let accept = json!({"session_generation":1,"room_id":ROOM,
                    "invite_event_id":invitation["invite_event_id"]});
                bob.call("room.accept", &accept).await.unwrap();
                let room = json!({"session_generation":1,"room_id":ROOM});
                let room_id = RoomId::parse(ROOM).unwrap();
                let send_state = async || {
                    let state = bob.admission(&room_id).await.unwrap();
                    without_invite(&server, bob.room_send_state(&state))
                        .await
                        .unwrap()["state"]
                        .clone()
                };
                assert_eq!(send_state().await, "pending_verification");
                let confirmation = without_invite(&server, bob.call("room.confirm_members", &room))
                    .await
                    .unwrap();
                assert_eq!(confirmation["pending_users"], json!([ALICE]));
                receive_direct(&server, &alice, BOB, true).await;
                let (_, proof) = alice
                    .local
                    .next_proof_reply(&alice.scope(), 0)
                    .unwrap()
                    .unwrap();
                let reply = async || {
                    alice
                        .reply_to_proof(serde_json::from_value(proof.clone()).unwrap())
                        .await
                };
                assert_eq!(
                    without_invite(&server, reply()).await,
                    Err(ADMISSION_REQUIRED)
                );
                assert!(server.lock().unwrap().deliveries.is_empty());
                reply().await.unwrap();
                receive_direct(&server, &bob, ALICE, true).await;
                let confirmed = without_invite(&server, bob.call("room.confirm_members", &room))
                    .await
                    .unwrap();
                assert_eq!(confirmed["pending_users"], json!([]));
                assert_eq!(send_state().await, "rotating_keys");
                let original = server.lock().unwrap().state["joined"][BOB].clone();
                for (field, value, expected) in [
                    ("invite_event_id", Value::Null, "syncing_members"),
                    ("invite_roots", Value::Null, "syncing_members"),
                    ("invite_event_id", json!("$join"), "syncing_members"),
                    ("invite_event_id", json!("$new"), "pending_verification"),
                    ("join_event_id", json!("$rejoined"), "pending_verification"),
                ] {
                    server.lock().unwrap().state["joined"][BOB][field] = value;
                    assert_eq!(send_state().await, expected, "{field}");
                    server.lock().unwrap().state["joined"][BOB] = original.clone();
                }
                assert!(server.lock().unwrap().deliveries.is_empty());
            },
        )
        .await;
}

#[tokio::test]
async fn direct_invite_requires_reciprocal_olm_proofs_and_survives_offline_reception() {
    use matrix_sdk::ruma::{
        api::{IncomingResponseExt, client::sync::sync_events},
        exports::http,
    };

    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let alice = offline_messaging(ALICE, "ALICE").await;
    let (bob, storage) = stored_messaging(root.path(), &secrets, BOB, "BOB").await;
    let server = direct_server(&alice, &bob).await;
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                let create = json!({"session_generation":1,"direct_user":BOB});
                let accept =
                    json!({"session_generation":1,"room_id":ROOM,"invite_event_id":"$invite"});
                let room = json!({"session_generation":1,"room_id":ROOM});
                let queue = async |sender: &Messaging, id: &str| {
                    let room_id = server.lock().unwrap().state["room_id"].clone();
                    let input = json!({"session_generation":1,"room_id":room_id,"operation_id":id,
                "action":{"kind":"text","text":format!("message-{id}")}});
                    let queued = sender.call("message.enqueue", &input).await.unwrap();
                    assert_eq!(queued["txn_id"], id);
                    let operation = sender.local.get(&sender.scope(), id).unwrap();
                    sender.send_operation(operation).await
                };
                assert_eq!(
                    alice.call("room.create", &create).await,
                    Err(TRUST_REQUIRED)
                );
                assert!(server.lock().unwrap().state.is_null());
                verify_direct_contact(&server, &alice, &bob).await;
                let invitation = alice.call("room.create", &create).await.unwrap();
                assert_eq!(invitation["invite_event_id"], "$invite");
                assert_eq!(bob.call("room.accept", &accept).await, Err(TRUST_REQUIRED));
                assert_eq!(queue(&alice, "outbound").await, Err(ADMISSION_REQUIRED));
                assert!(server.lock().unwrap().deliveries.is_empty());
                verify_direct_contact(&server, &bob, &alice).await;
                let joined = bob.call("room.accept", &accept).await.unwrap();
                assert_eq!(joined["join_event_id"], "$join");
                assert_eq!(queue(&alice, "outbound").await, Err(TRUST_REQUIRED));
                assert!(server.lock().unwrap().events.is_empty());
                assert_eq!(server.lock().unwrap().deliveries.len(), 1);
                receive_direct(&server, &bob, ALICE, true).await;
                let (row, received) = bob
                    .local
                    .next_proof_reply(&bob.scope(), 0)
                    .unwrap()
                    .unwrap();
                bob.reply_to_proof(serde_json::from_value(received).unwrap())
                    .await
                    .unwrap();
                bob.local.finish_proof_reply(row).unwrap();
                receive_direct(&server, &alice, BOB, true).await;
                for account in [&alice, &bob] {
                    let confirmation = account.call("room.confirm_members", &room).await.unwrap();
                    assert_eq!(confirmation["pending_users"], json!([]));
                }
                assert_eq!(
                    without_invite(&server, alice.call("room.confirm_members", &room)).await,
                    Err(ADMISSION_REQUIRED)
                );
                let confirmation = without_invite(&server, bob.call("room.confirm_members", &room))
                    .await
                    .unwrap();
                assert_eq!(confirmation["pending_users"], json!([]));
                let sync = json!({"next_batch":"dm","rooms":{"join":{ROOM:{"state":{"events":[
                    {"type":"m.room.member","state_key":BOB,"sender":BOB,"event_id":"$join",
                     "origin_server_ts":1,"content":{"membership":"join"}}
                ]}}}}});
                storage
                    .test_base_client()
                    .receive_sync_response(
                        sync_events::v3::Response::try_from_http_response(http::Response::new(
                            serde_json::to_vec(&sync).unwrap().as_slice(),
                        ))
                        .unwrap(),
                    )
                    .await
                    .unwrap();
                let page = bob
                    .call("rooms.list", &json!({"session_generation":1}))
                    .await
                    .unwrap();
                assert_eq!(
                    page["items"][0]["trust"],
                    json!({"state":"verified","invite_event_id":"$invite","join_event_id":"$join"})
                );
                TEST_SERVER
                    .scope(Box::new(|_| Err(TransportError::Unavailable)), async {
                        let page = bob
                            .call("rooms.list", &json!({"session_generation":1}))
                            .await;
                        assert_eq!(page, Err(MATRIX_ERROR));
                        let mut input = queue_input("return");
                        input["action"]["text"] = json!("message-return");
                        let item = bob.call("message.enqueue", &input).await.unwrap();
                        assert_eq!(item["txn_id"], "return");
                        let queued = bob.local.get(&bob.scope(), "return").unwrap();
                        assert_eq!(queued.sender_join_for_send(), Some("$join"));
                    })
                    .await;
                drop(bob);
                drop(storage.close().await.unwrap());
                queue(&alice, "outbound").await.unwrap();
                let (bob, _storage) = stored_messaging(root.path(), &secrets, BOB, "BOB").await;
                let retried = bob
                    .call(
                        "message.retry",
                        &json!({"session_generation":1,"operation_id":"return"}),
                    )
                    .await
                    .unwrap();
                assert_eq!(retried["txn_id"], "return");
                assert!(retried["last_error"].is_null());
                receive_direct(&server, &bob, ALICE, false).await;
                let inbound = bob.call("room.timeline", &room).await.unwrap();
                assert_eq!(inbound["items"][0]["text"], "message-outbound");
                without_invite(&server, queue(&bob, "return"))
                    .await
                    .unwrap();
                receive_direct(&server, &alice, BOB, false).await;
                let reply = alice.call("room.timeline", &room).await.unwrap();
                assert_eq!(reply["items"][0]["text"], "message-return");
                let replacement = offline_messaging(BOB, "NEW").await;
                let mut published = server.lock().unwrap().keys.clone();
                let fresh_claim = add_contact_keys(&replacement.olm, &mut published).await;
                server.lock().unwrap().claims[BOB] = fresh_claim;
                server.lock().unwrap().keys = published;
                assert_eq!(queue(&alice, "changed").await, Err(TRUST_REQUIRED));
                let fresh = replacement.own_peer().await.unwrap().fingerprint;
                assert_ne!(
                    alice.local.contact(&alice.scope(), BOB).unwrap(),
                    Some(fresh.clone())
                );
                verify_direct_contact(&server, &alice, &replacement).await;
                verify_direct_contact(&server, &replacement, &alice).await;
                assert_eq!(
                    alice
                        .trusted_peer(replacement.olm.user_id())
                        .await
                        .unwrap()
                        .fingerprint,
                    fresh
                );
                assert_eq!(queue(&alice, "changed").await, Err(TRUST_REQUIRED));
                replacement
                    .admission(&RoomId::parse(ROOM).unwrap())
                    .await
                    .unwrap();
                assert_eq!(
                    queue(&replacement, "changed-peer").await,
                    Err(TRUST_REQUIRED)
                );
                {
                    let remote = server.lock().unwrap();
                    assert_eq!(remote.events.len(), 2);
                    assert!(remote.deliveries.is_empty());
                }
                let fresh_invite = alice.call("room.create", &create).await.unwrap();
                assert_eq!(fresh_invite["room_id"], NEW_ROOM);
                assert_eq!(fresh_invite["invite_event_id"], "$fresh-invite");
                let joined = replacement.call("room.accept",&json!({
            "session_generation":1,"room_id":NEW_ROOM,"invite_event_id":"$fresh-invite"
        })).await.unwrap();
                assert_eq!(joined["join_event_id"], "$fresh-join");
                assert_eq!(queue(&alice, "fresh").await, Err(TRUST_REQUIRED));
                receive_direct(&server, &replacement, ALICE, true).await;
                let (row, received) = replacement
                    .local
                    .next_proof_reply(&replacement.scope(), 0)
                    .unwrap()
                    .unwrap();
                replacement
                    .reply_to_proof(serde_json::from_value(received).unwrap())
                    .await
                    .unwrap();
                replacement.local.finish_proof_reply(row).unwrap();
                receive_direct(&server, &alice, BOB, true).await;
                queue(&alice, "fresh").await.unwrap();
                receive_direct(&server, &replacement, ALICE, false).await;
                let event = server.lock().unwrap().events.last().unwrap().clone();
                let plain = replacement
                    .decrypt(matrix_sdk::ruma::room_id!("!fresh:example.test"), &event)
                    .await
                    .unwrap();
                assert_eq!(plain["content"]["body"], "message-fresh");
            },
        )
        .await;
}

#[tokio::test]
async fn rooms_list_requires_current_members_trust_and_rotation_for_ready() {
    use super::super::tests::sign_peer;
    use matrix_sdk::ruma::{
        api::{IncomingResponseExt, client::sync::sync_events},
        exports::http,
    };
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, storage) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let mut keys = json!({"failures":{}});
    add_contact_keys(&alice.olm, &mut keys).await;
    let claim = add_contact_keys(&bob.olm, &mut keys).await;
    let sync = json!({"next_batch":"rooms","rooms":{"join":{ROOM:{"state":{"events":[
        {"event_id":"$create","type":"m.room.create","sender":ALICE,"state_key":"",
         "origin_server_ts":1,"content":{"creator":ALICE,"m.federate":false}},
        {"event_id":"$admin","type":"m.room.member","state_key":ALICE,
         "origin_server_ts":2,"sender":ALICE,"content":{"membership":"join"}},
    ]}}}}});
    storage
        .test_base_client()
        .receive_sync_response(
            sync_events::v3::Response::try_from_http_response(http::Response::new(
                serde_json::to_vec(&sync).unwrap().as_slice(),
            ))
            .unwrap(),
        )
        .await
        .unwrap();
    let admission = Arc::new(Mutex::new(json!({
        "kind":"space_room","space_id":"space","binding_id":"binding","room_id":ROOM,
        "owner":ALICE,"generation":"1","frozen":false,"encrypted":true,"history_visibility":"joined",
        "joined":{ALICE:{"join_event_id":"$admin"},BOB:{"join_event_id":"$bob"}},"invited":{},
        "permissions":{"can_invite":true,"can_kick":true},
    })));
    let remote = admission.clone();
    let keys = Arc::new(Mutex::new(keys));
    let live = keys.clone();
    let writes = Arc::new(Mutex::new(Vec::new()));
    let sent = writes.clone();
    let interrupt = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let outage = interrupt.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| {
                let state = remote.lock().unwrap();
                let result = match request.url().path().rsplit('/').next().unwrap() {
                    "query" => live.lock().unwrap().clone(),
                    "claim" => json!({"one_time_keys":{BOB:claim},"failures":{}}),
                    "admission" if outage.swap(false, Ordering::SeqCst) => {
                        return Err(TransportError::Unavailable);
                    }
                    "admission" => state.clone(),
                    "joined_members" => json!({"joined":state["joined"]}),
                    "messages" => json!({"start":"empty","chunk":[]}),
                    txn => {
                        assert_eq!(request.method(), Method::PUT);
                        assert_eq!(
                            request.headers()["EverNet-Room-Generation"],
                            state["generation"].as_str().unwrap()
                        );
                        sent.lock().unwrap().push(txn.to_owned());
                        json!({"event_id":format!("${txn}")})
                    }
                };
                Ok((StatusCode::OK, result))
            }),
            async {
                let listed = async || {
                    let page = alice
                        .call("rooms.list", &json!({"session_generation":1}))
                        .await
                        .unwrap();
                    assert_eq!(page["items"][0]["room_id"], ROOM);
                    page["items"][0]["send"].clone()
                };
                let interrupted_recheck = async || {
                    let state = alice
                        .admission(&RoomId::parse(ROOM).unwrap())
                        .await
                        .unwrap();
                    interrupt.store(true, Ordering::SeqCst);
                    let result = alice.room_send_state(&state).await;
                    assert!(!interrupt.load(Ordering::SeqCst));
                    result
                };
                let send = async |id: &str| {
                    let operation = alice
                        .local
                        .enqueue(&alice.scope(), id, ROOM, &Message::Text { body: id.into() })
                        .unwrap();
                    alice.send_operation(operation).await
                };
                alice
                    .admission(&RoomId::parse(ROOM).unwrap())
                    .await
                    .unwrap();
                assert_eq!(send("first").await, Err(TRUST_REQUIRED));
                assert_eq!(
                    listed().await,
                    json!({"state":"pending_verification","send_generation":"1",
            "pending_members":[{"mxid":BOB,"reason":"unverified"}]})
                );
                let mut updated = keys.lock().unwrap().clone();
                sign_peer(&alice, &bob, &mut updated).await;
                *keys.lock().unwrap() = updated.clone();
                assert_eq!(
                    listed().await,
                    json!({"state":"rotating_keys","send_generation":"1"})
                );
                assert!(writes.lock().unwrap().is_empty());
                send("first").await.unwrap();
                assert_eq!(
                    listed().await,
                    json!({"state":"ready","send_generation":"1"})
                );
                {
                    let mut state = admission.lock().unwrap();
                    state["frozen"] = json!(true);
                    state["departure_ids"] = json!(["depart"]);
                }
                assert_eq!(
                    listed().await,
                    json!({"state":"frozen","send_generation":"1","departure_ids":["depart"]})
                );
                {
                    let mut state = admission.lock().unwrap();
                    state["frozen"] = json!(false);
                    state["generation"] = json!("2");
                    state["departure_ids"] = json!([]);
                }
                assert_eq!(
                    listed().await,
                    json!({"state":"rotating_keys","send_generation":"2"})
                );
                send("second").await.unwrap();
                assert_eq!(
                    listed().await,
                    json!({"state":"ready","send_generation":"2"})
                );
                assert_eq!(interrupted_recheck().await, Err(MATRIX_ERROR));
                keys.lock().unwrap()["device_keys"][BOB] = json!({});
                assert_eq!(
                    listed().await["pending_members"],
                    json!([{"mxid":BOB,"reason":"no_trusted_device"}])
                );
                let replacement = offline_messaging(BOB, "NEW").await;
                add_contact_keys(&replacement.olm, &mut updated).await;
                *keys.lock().unwrap() = updated;
                assert_eq!(
                    listed().await["pending_members"],
                    json!([{"mxid":BOB,"reason":"key_changed"}])
                );
                assert_eq!(
                    interrupted_recheck().await.unwrap()["pending_members"],
                    json!([{"mxid":BOB,"reason":"key_changed"}])
                );
                assert_eq!(writes.lock().unwrap().len(), 4);
            },
        )
        .await;
}

#[tokio::test]
async fn room_list_unread_denial_wins_over_backup_key_outage() {
    use super::super::TIMELINE_UNPROVEN;
    use crate::identity::tests::fixture_ciphertext;
    use matrix_sdk::ruma::{
        api::{IncomingResponseExt, client::sync::sync_events},
        exports::http,
        room_id,
    };
    use std::sync::atomic::AtomicUsize;

    let room = room_id!("!messages:example.test");
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, storage) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let mut keys = json!({"failures":{}});
    add_contact_keys(&alice.olm, &mut keys).await;
    let event = fixture_ciphertext(
        &bob.olm,
        "$backup",
        json!({"msgtype":"m.text","body":"old"}),
    )
    .await;
    let session = bob
        .olm
        .store()
        .get_inbound_group_session(room, event["content"]["session_id"].as_str().unwrap())
        .await
        .unwrap()
        .unwrap();
    alice
        .olm
        .store()
        .import_room_keys(vec![session.export().await], Some("1"), |_, _| {})
        .await
        .unwrap();
    let member = json!({"type":"m.room.member","state_key":ALICE,"event_id":"$join",
        "sender":ALICE,"origin_server_ts":1,"content":{"membership":"join"}});
    let sync = json!({"next_batch":"rooms","rooms":{"join":{room.as_str():{
        "state":{"events":[member]}
    }}}});
    storage
        .test_base_client()
        .receive_sync_response(
            sync_events::v3::Response::try_from_http_response(http::Response::new(
                serde_json::to_vec(&sync).unwrap().as_slice(),
            ))
            .unwrap(),
        )
        .await
        .unwrap();
    let admission = json!({
        "room_id":room,"kind":"temporary_group","owner":ALICE,"generation":"1",
        "encrypted":true,"history_visibility":"joined","frozen":false,
        "joined":{ALICE:{"join_event_id":"$join"}},"invited":{},
        "permissions":{"can_invite":false,"can_kick":false},
    });
    let state: Admission = serde_json::from_value(admission.clone()).unwrap();
    let live = keys.clone();
    let trusted = TEST_SERVER
        .scope(
            Box::new(move |_| Ok((StatusCode::OK, live.clone()))),
            alice.room_trust(&state, false),
        )
        .await
        .unwrap();
    alice.rotations.lock().unwrap().insert(
        room.to_owned(),
        (state.generation.clone(), trusted.digest(&state).unwrap()),
    );
    let outage = StatusCode::SERVICE_UNAVAILABLE;
    let denied = StatusCode::FORBIDDEN;
    let hidden = json!({"type":"m.room.encrypted","event_id":"$hidden","sender":BOB});
    let hidden_page = json!({"start":"next","chunk":[hidden]});
    let empty_page = json!({"start":"next","chunk":[]});
    let forbidden = json!({"errcode":"M_FORBIDDEN"});
    for (key_status, page_status, page, expected) in [
        (outage, outage, json!({}), MATRIX_ERROR),
        (outage, denied, json!({}), ADMISSION_REQUIRED),
        (denied, outage, json!({}), ADMISSION_REQUIRED),
        (outage, outage, forbidden, ADMISSION_REQUIRED),
        (outage, StatusCode::OK, json!({}), TIMELINE_UNPROVEN),
        (outage, StatusCode::OK, hidden_page, ADMISSION_REQUIRED),
        (outage, StatusCode::OK, empty_page, MATRIX_ERROR),
    ] {
        let admission = admission.clone();
        let keys = keys.clone();
        let event = event.clone();
        let member = member.clone();
        let queries = Arc::new(AtomicUsize::new(0));
        let observed = queries.clone();
        let result = TEST_SERVER
            .scope(
                Box::new(move |request| {
                    let response = match request.url().path().rsplit('/').next().unwrap() {
                        "admission" => admission.clone(),
                        "joined_members" => json!({"joined":admission["joined"]}),
                        "query" if observed.fetch_add(1, Ordering::SeqCst) == 0 => keys.clone(),
                        "query" => return Ok((key_status, json!({}))),
                        "messages" if request.url().query().unwrap().contains("from=next") => {
                            assert_eq!(observed.load(Ordering::SeqCst), 2);
                            return Ok((page_status, page.clone()));
                        }
                        "messages" => json!({"start":"start","end":"next","chunk":[event]}),
                        "$backup" => json!({"event":event,"state":[member]}),
                        "$hidden" => return Ok((StatusCode::FORBIDDEN, json!({}))),
                        _ => panic!("unexpected unread request"),
                    };
                    Ok((StatusCode::OK, response))
                }),
                alice.call("rooms.list", &json!({"session_generation":1})),
            )
            .await;
        assert_eq!(queries.load(Ordering::SeqCst), 2);
        assert_eq!(
            result.err(),
            Some(expected),
            "{key_status} then {page_status}"
        );
    }
}

#[tokio::test]
async fn restored_device_recovers_signed_contacts_and_only_legacy_self_keys() {
    use matrix_sdk::ruma::{
        api::{
            IncomingResponseExt,
            client::{keys::get_keys, sync::sync_events},
        },
        exports::http,
        room_id,
    };
    use matrix_sdk_crypto::types::requests::AnyOutgoingRequest;
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (first, storage) = stored_messaging(root.path(), &secrets, ALICE, "FIRST").await;
    let (second, _second_store) = stored_messaging(root.path(), &secrets, ALICE, "SECOND").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let room = room_id!("!legacy:example.test");
    let mut keys = json!({"failures":{}});
    add_contact_keys(&first.olm, &mut keys).await;
    add_contact_keys(&bob.olm, &mut keys).await;
    super::super::tests::sign_peer(&first, &bob, &mut keys).await;
    let rooms = |room: &str, federate| {
        json!({"state":{"events":[
            {"event_id":format!("$create-{room}"),"type":"m.room.create","sender":ALICE,
             "state_key":"","origin_server_ts":1,"content":{"creator":ALICE,"m.federate":federate}},
            {"event_id":format!("$join-{room}"),"type":"m.room.member","state_key":ALICE,
             "origin_server_ts":2,"sender":ALICE,"content":{"membership":"join"}},
        ]}})
    };
    let sync = json!({"next_batch":"state","rooms":{"join":{
        "!legacy:example.test":rooms("old",true),ROOM:rooms("new",false)
    }}});
    storage
        .test_base_client()
        .receive_sync_response(
            sync_events::v3::Response::try_from_http_response(http::Response::new(
                serde_json::to_vec(&sync).unwrap().as_slice(),
            ))
            .unwrap(),
        )
        .await
        .unwrap();
    first
        .olm
        .share_room_key(
            room,
            std::iter::once(first.olm.user_id()),
            EncryptionSettings {
                sharing_strategy: CollectStrategy::OnlyTrustedDevices,
                ..Default::default()
            },
        )
        .await
        .unwrap();
    let ciphertext = first
        .olm
        .encrypt_room_event_raw(
            room,
            "m.room.message",
            &Raw::new(&json!({"msgtype":"m.text","body":"legacy message"}))
                .unwrap()
                .cast_unchecked(),
        )
        .await
        .unwrap();
    let event = Raw::new(
        &json!({"event_id":"$legacy","sender":ALICE,"origin_server_ts":3,
        "type":"m.room.encrypted","content":ciphertext.content}),
    )
    .unwrap()
    .cast_unchecked();
    let (_, upload) = second.olm.upload_device_keys().await.unwrap().unwrap();
    keys["device_keys"][ALICE]["SECOND"] = json!(upload.device_keys.unwrap());
    let apply = async |account: &Messaging, keys: &Value| {
        let response = get_keys::v3::Response::try_from_http_response(http::Response::new(
            serde_json::to_vec(keys).unwrap().as_slice(),
        ))
        .unwrap();
        account
            .olm
            .mark_request_as_sent(&TransactionId::new(), &response)
            .await
            .unwrap();
    };
    apply(&first, &keys).await;
    let new_device = first
        .olm
        .get_device(first.olm.user_id(), second.olm.device_id(), None)
        .await
        .unwrap()
        .unwrap();
    let signature = json!(new_device.verify().await.unwrap().signed_keys);
    keys["device_keys"][ALICE]["SECOND"]["signatures"][ALICE]
        .as_object_mut()
        .unwrap()
        .extend(
            signature[ALICE]["SECOND"]["signatures"][ALICE]
                .as_object()
                .unwrap()
                .clone(),
        );
    apply(&second, &keys).await;
    second
        .olm
        .import_cross_signing_keys(
            first
                .olm
                .export_cross_signing_keys()
                .await
                .unwrap()
                .unwrap(),
        )
        .await
        .unwrap();
    drop(first);
    drop(storage.close().await.unwrap());
    let (first, _storage) = stored_messaging(root.path(), &secrets, ALICE, "FIRST").await;
    let claim = json!({"one_time_keys":{ALICE:{"SECOND":upload.one_time_keys}},"failures":{}});
    let published = Arc::new(Mutex::new(keys));
    let live = published.clone();
    TEST_SERVER.scope(Box::new(move|request|{
        let result=if request.url().path().ends_with("/keys/query") {live.lock().unwrap().clone()} else {
            assert!(request.url().path().ends_with("/keys/claim"));
            claim.clone()
        };
        Ok((StatusCode::OK,result))
    }),async{
        assert!(!first.olm.is_room_key_forwarding_enabled());
        assert!(second.olm.are_room_key_requests_enabled());
        assert!(second.local.contact(&second.scope(),BOB).unwrap().is_none());
        let peer=second.trusted_peer(bob.olm.user_id()).await.unwrap();
        assert_eq!(second.local.contact(&second.scope(),BOB).unwrap(),Some(peer.fingerprint));
        assert!(!second.olm.is_room_key_available(&event,room).await.unwrap());
        let (_,request)=second.olm.request_room_key(&event,room).await.unwrap();
        let AnyOutgoingRequest::ToDeviceRequest(request)=request.request() else {panic!("expected a key request")};
        let content=request.messages[first.olm.user_id()].values().next().unwrap();
        let request=json!({"type":"m.room_key_request","sender":ALICE,"content":content});
        let mut forbidden=request.clone();
        forbidden["content"]["body"]["room_id"]=json!(ROOM);
        assert!(matches!(first.legacy_forward(&forbidden).await,Err(ADMISSION_REQUIRED)));
        forbidden=request.clone();
        forbidden["sender"]=json!(BOB);
        assert!(first.legacy_forward(&forbidden).await.is_err());
        let delivery=first.legacy_forward(&request).await.unwrap();
        let received=json!(delivery.messages);
        let content=&received[ALICE]["SECOND"];
        assert_eq!(content["algorithm"],"m.olm.v1.curve25519-aes-sha2");
        second.olm.receive_sync_changes(matrix_sdk_crypto::EncryptionSyncChanges {
            to_device_events:vec![Raw::new(&json!({"sender":ALICE,"type":"m.room.encrypted","content":content})).unwrap().cast_unchecked()],
            changed_devices:&Default::default(),one_time_keys_counts:&Default::default(),
            unused_fallback_keys:None,next_batch_token:None,
        },&matrix_sdk_crypto::DecryptionSettings{sender_device_trust_requirement:matrix_sdk_crypto::TrustRequirement::CrossSigned}).await.unwrap();
        assert!(second.olm.is_room_key_available(&event,room).await.unwrap());
        let replacement=offline_messaging(BOB,"OTHER").await;
        let mut changed=published.lock().unwrap().clone();
        add_contact_keys(&replacement.olm,&mut changed).await;
        *published.lock().unwrap()=changed;
        assert!(second.trusted_peer(bob.olm.user_id()).await.is_err());
    }).await;
}

#[tokio::test]
async fn group_worker_uses_each_senders_live_signatures_without_online_replies() {
    use super::super::tests::sign_peer;
    let alice = offline_messaging(ALICE, "ALICE").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let carol = offline_messaging(CAROL, "CAROL").await;
    let mut keys = json!({"failures":{}});
    let alice_keys = add_contact_keys(&alice.olm, &mut keys).await;
    let bob_keys = add_contact_keys(&bob.olm, &mut keys).await;
    let carol_keys = add_contact_keys(&carol.olm, &mut keys).await;
    sign_peer(&alice, &bob, &mut keys).await;
    sign_peer(&alice, &carol, &mut keys).await;
    sign_peer(&bob, &alice, &mut keys).await;
    let claim = Mutex::new(json!({ALICE:alice_keys,BOB:bob_keys,CAROL:carol_keys}));
    let keys = Arc::new(Mutex::new(keys));
    let live = keys.clone();
    let writes = Arc::new(Mutex::new(Vec::new()));
    let recorded = writes.clone();
    TEST_SERVER.scope(Box::new(move |request| {
        let joined = json!({ALICE:{"join_event_id":"$a"},BOB:{"join_event_id":"$b"},CAROL:{"join_event_id":"$c"}});
        let result = match request.url().path().rsplit('/').next().unwrap() {
            "query" => live.lock().unwrap().clone(),
            "claim" => {
                let mut stock = claim.lock().unwrap();
                let mut response = json!({"one_time_keys":{},"failures":{}});
                let query = crate::strict_json::from_slice(request.body().unwrap().as_bytes().unwrap()).unwrap();
                for (user, devices) in query["one_time_keys"].as_object().unwrap() {
                    for device in devices.as_object().unwrap().keys() {
                        let keys = stock[user][device].as_object_mut().unwrap();
                        let id = keys.keys().next().unwrap().clone();
                        let key = keys.remove(&id).unwrap();
                        response["one_time_keys"][user][device] = json!({id:key});
                    }
                }
                response
            }
            "admission" => json!({
                "kind":"temporary_group","room_id":ROOM,"generation":"after-join","owner":ALICE,
                "encrypted":true,"history_visibility":"joined","frozen":false,"joined":joined,"invited":{},
                "permissions":{"can_invite":false,"can_kick":false}
            }),
            "joined_members" => json!({"joined":joined}),
            txn => {
                assert_eq!(request.method(), Method::PUT);
                assert_eq!(request.headers()["EverNet-Room-Generation"], "after-join");
                let body = crate::strict_json::from_slice(request.body().unwrap().as_bytes().unwrap()).unwrap();
                recorded.lock().unwrap().push(body);
                json!({"event_id":format!("${txn}")})
            }
        };
        Ok((StatusCode::OK,result))
    }), async {
        carol.own_peer().await.unwrap();
        for sender in [&alice, &bob] {
            sender.admission(&RoomId::parse(ROOM).unwrap()).await.unwrap();
        }
        let queue = |account: &Messaging, id: &str| account.local.enqueue(
            &account.scope(),id,ROOM,&Message::Text{body:id.into()}).unwrap();
        let blocked = queue(&bob, "142");
        assert_eq!(bob.send_operation(blocked).await,Err(TRUST_REQUIRED));
        assert_eq!(bob.local.get(&bob.scope(),"142").unwrap().pending_members,[CAROL]);
        assert!(writes.lock().unwrap().is_empty());
        alice.send_operation(queue(&alice,"141")).await.unwrap();
        assert!(alice.local.contact(&alice.scope(),BOB).unwrap().is_some());
        let mut updated = keys.lock().unwrap().clone();
        sign_peer(&bob, &carol, &mut updated).await;
        *keys.lock().unwrap() = updated;
        bob.send_operation(queue(&bob,"142")).await.unwrap();
        let committed = writes.lock().unwrap().clone();
        assert_eq!(committed.len(),4);
        for (pair, sender, recipients) in [
            (&committed[..2], ALICE, [&bob, &carol]),
            (&committed[2..], BOB, [&alice, &carol]),
        ] {
            assert_eq!(pair[0]["messages"].as_object().unwrap().len(),2);
            for recipient in recipients {
                let key = &pair[0]["messages"][recipient.olm.user_id().as_str()][recipient.olm.device_id().as_str()];
                let events = vec![Raw::new(&json!({"sender":sender,"type":"m.room.encrypted","content":key})).unwrap().cast_unchecked()];
                recipient.olm.receive_sync_changes(matrix_sdk_crypto::EncryptionSyncChanges {
                    to_device_events: events, changed_devices:&Default::default(),
                    one_time_keys_counts:&Default::default(), unused_fallback_keys:None,next_batch_token:None,
                },&matrix_sdk_crypto::DecryptionSettings{sender_device_trust_requirement:matrix_sdk_crypto::TrustRequirement::CrossSigned}).await.unwrap();
                let text = if sender == ALICE {"141"} else {"142"};
                let event = json!({"type":"m.room.encrypted","sender":sender,"event_id":format!("${text}"),"origin_server_ts":141,"content":pair[1]});
                let plain = recipient.decrypt(matrix_sdk::ruma::room_id!("!room:example.test"),&event).await.unwrap();
                assert_eq!(plain["content"]["body"],text);
            }
        }
    }).await;
}

struct Server {
    keys: Value,
    admission: Value,
    attempts: Vec<Value>,
    committed: BTreeMap<String, Value>,
    events: BTreeMap<String, Value>,
    accept: bool,
    unresolved: bool,
    freeze_at_recheck: bool,
}

impl Server {
    fn respond(&mut self, request: &Request) -> Result<(StatusCode, Value), TransportError> {
        let path = request.url().path();
        let segments = path.split('/').collect::<Vec<_>>();
        let answer = match (request.method(), segments.as_slice()) {
            (&Method::GET, ["", "_evernet", "matrix", "v1", "rooms", ROOM, "admission"]) => {
                let snapshot = self.admission.clone();
                if self.freeze_at_recheck {
                    self.admission["frozen"] = json!(true);
                }
                snapshot
            }
            (&Method::GET, ["", "_matrix", "client", "v3", "rooms", ROOM, "context", id]) => {
                self.events.get(*id).unwrap().clone()
            }
            (
                &Method::GET,
                [
                    "",
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    ROOM,
                    "joined_members",
                ],
            ) => {
                json!({"joined":self.admission["joined"]})
            }
            (&Method::POST, ["", "_matrix", "client", "v3", "keys", "query"]) => self.keys.clone(),
            (&Method::POST, ["", "_matrix", "client", "v3", "rooms", ROOM, "kick"]) => {
                assert_eq!(self.admission["frozen"], true);
                let body =
                    crate::strict_json::from_slice(request.body().unwrap().as_bytes().unwrap())
                        .unwrap();
                assert_eq!(body["org.evernet.membership_event_id"], "$bob");
                assert_eq!(body["org.evernet.binding_id"], "binding");
                assert_eq!(body["org.evernet.membership_id"], "member");
                assert_eq!(body["org.evernet.departure_id"], "exit");
                self.admission["joined"]
                    .as_object_mut()
                    .unwrap()
                    .remove(BOB);
                json!({"org.evernet.departure_receipt":{
                    "room_id":ROOM,"binding_id":"binding","departure_id":"exit","membership_id":"member",
                    "target_mxid":BOB,"state":"left","receipt":"remote-proof",
                }})
            }
            (
                &Method::PUT,
                [
                    "",
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    ROOM,
                    route,
                    target,
                    txn,
                ],
            ) => {
                assert_eq!(self.admission["frozen"], false);
                let generation = request.headers()["EverNet-Room-Generation"]
                    .to_str()
                    .unwrap();
                assert_eq!(generation, self.admission["generation"]);
                let bytes = request.body().unwrap().as_bytes().unwrap();
                let content = crate::strict_json::from_slice(bytes).unwrap();
                if *txn == "redact" {
                    assert_eq!((*route, *target), ("redact", "$text"));
                    assert_eq!(content, json!({}));
                } else {
                    assert_eq!((*route, *target), ("send", "m.room.encrypted"));
                    assert_eq!(content[SEND_GENERATION], generation);
                    assert!(content["ciphertext"].is_string());
                    assert!(!content.to_string().contains("fixture message"));
                }
                let digest = Base64::<UrlSafe>::new(sha256(bytes).unwrap().to_vec()).encode();
                let evidence = json!({
                    "txn_id":txn, "room_id":ROOM, "mxid":ALICE, "device_id":"ALICE",
                    "method":"PUT", "path":path, "generation":generation, "body_sha256":digest,
                    "state":"sent","event_id":format!("${txn}"),
                });
                self.attempts.push(evidence.clone());
                if self.accept {
                    if *route == "send" {
                        let event_id = format!("${txn}");
                        self.events.insert(event_id.clone(), json!({
                            "event":{"event_id":event_id,"sender":ALICE,"type":"m.room.encrypted",
                                "origin_server_ts":self.attempts.len(),"content":content},
                            "state":member_events(&self.admission["joined"]),
                        }));
                    }
                    assert!(self.committed.insert(txn.to_string(), evidence).is_none());
                }
                return Err(TransportError::Unavailable);
            }
            (
                &Method::GET,
                [
                    "",
                    "_evernet",
                    "matrix",
                    "v1",
                    "rooms",
                    ROOM,
                    "transactions",
                    txn,
                ],
            ) => {
                let query = request.url().query_pairs().collect::<BTreeMap<_, _>>();
                let previous = self
                    .attempts
                    .iter()
                    .rev()
                    .find(|item| item["txn_id"] == *txn)
                    .unwrap();
                assert_eq!(query.len(), 4);
                for field in ["method", "path", "body_sha256", "generation"] {
                    assert_eq!(query[field].as_ref(), previous[field].as_str().unwrap());
                }
                let mut evidence = previous.clone();
                if self.unresolved || !self.committed.contains_key(*txn) {
                    evidence["state"] = json!(if self.unresolved {
                        "pending"
                    } else {
                        "not_received"
                    });
                    evidence["event_id"] = Value::Null;
                }
                evidence
            }
            _ => panic!("unexpected outbound request to {path}"),
        };
        Ok((StatusCode::OK, answer))
    }
}

fn attachment_input(id: &str) -> Value {
    let mut input = queue_input(id);
    input["action"] = json!({
        "kind":"attachment","media_kind":"file","filename":"文".repeat(85),"mime_type":"text/plain",
        "plaintext_size":1,"ciphertext_size":100,"plaintext_sha256":"01".repeat(32),
        "content_id":"ab".repeat(32),"source_id":"source","age_key":Base64::<UrlSafe, _>::new([42;32]).encode(),
        "source_secret":Base64::<UrlSafe, _>::new([43;32]).encode()
    });
    input
}

#[tokio::test]
async fn attachment_operation_pages_preserve_legacy_actions_and_tiny_page_continuation() {
    let sender = offline_messaging(ALICE, "ALICE").await;
    let scope = sender.scope();
    sender
        .local
        .record_queue_membership(&scope, ROOM, Some("$first"))
        .unwrap();
    let input = attachment_input("file");
    sender.call("message.enqueue", &input).await.unwrap();
    enqueue_text(&sender, "later").await;
    let query = json!({"session_generation":1,"room_id":ROOM});
    let old = sender.call("message.list", &query).await.unwrap();
    assert_eq!(old["items"][0]["action"]["kind"], "text");
    assert!(old["items"][0]["action"]["text"].is_string());
    assert_eq!(old["items"][1]["action"]["text"], "fixture message");
    for method in ["message.status", "message.retry"] {
        let status = json!({"session_generation":1,"operation_id":"file"});
        assert_eq!(
            sender.call(method, &status).await.unwrap()["action"],
            old["items"][0]["action"]
        );
    }
    for include in [true, false] {
        let mut page = query.clone();
        if include {
            page["include_attachments"] = json!(true);
            let full = sender.call("message.list", &page).await.unwrap();
            assert_eq!(
                full["items"][0]["action"]["filename"],
                input["action"]["filename"]
            );
            assert_eq!(full["items"][1]["operation_id"], "later");
        }
        page["max_bytes"] = json!(256);
        let first = sender.call("message.list", &page).await.unwrap();
        assert!(serde_json::to_vec(&first["items"]).unwrap().len() <= 256);
        assert_eq!(first["items"][0]["operation_id"], "file");
        assert_eq!(first["items"][0]["txn_id"], "file");
        assert_eq!(
            first["items"][0]["action"]["kind"],
            if include { "attachment" } else { "text" }
        );
        if include {
            assert_eq!(first["items"][0]["action"]["media_kind"], "file");
            assert_eq!(first["items"][0]["attachment_placeholder"], true);
        }
        page["cursor"] = first["next_cursor"].clone();
        assert!(page["cursor"].is_string());
        let second = sender.call("message.list", &page).await.unwrap();
        assert_eq!(second["items"][0]["operation_id"], "later");
        assert!(second["next_cursor"].is_null());
    }
}

#[tokio::test]
async fn attachment_operation_with_long_ids_keeps_the_next_legacy_page_reachable() {
    let sender = offline_messaging(ALICE, "ALICE").await;
    let scope = sender.scope();
    sender
        .local
        .record_queue_membership(&scope, ROOM, Some("$first"))
        .unwrap();
    for id in ["a".repeat(128), "b".repeat(128)] {
        sender
            .call("message.enqueue", &attachment_input(&id))
            .await
            .unwrap();
    }
    enqueue_text(&sender, "last").await;
    let mut query = json!({"session_generation":1,"room_id":ROOM,"limit":1,"max_bytes":256});
    for _ in 0..2 {
        let page = sender.call("message.list", &query).await.unwrap();
        assert_eq!(page["items"], json!([]));
        assert!(page["next_cursor"].is_string());
        assert_ne!(page["next_cursor"], query["cursor"]);
        query["cursor"] = page["next_cursor"].clone();
    }
    let tail = sender.call("message.list", &query).await.unwrap();
    assert_eq!(tail["items"][0]["operation_id"], "last");
    assert!(tail["next_cursor"].is_null());
    let first = sender
        .call(
            "message.list",
            &json!({"session_generation":1,"room_id":ROOM,
        "include_attachments":true,"limit":1,"max_bytes":256}),
        )
        .await
        .unwrap();
    assert_eq!(first["items"][0]["operation_id"], "a".repeat(128));
    assert_eq!(first["items"][0]["action"]["media_kind"], "file");
    assert!(serde_json::to_vec(&first["items"]).unwrap().len() <= 256);
    assert!(first["next_cursor"].is_string());
}

#[tokio::test]
async fn attachment_worker_retries_the_same_ciphertext_then_reconciles_without_resending() {
    let sender = offline_messaging(ALICE, "ALICE").await;
    let server = queue_server(&sender).await;
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| {
                if request.method() == Method::PUT {
                    assert_eq!(request.headers()["EverNet-Attachment-Source-Id"], "source");
                } else {
                    assert!(
                        !request
                            .headers()
                            .contains_key("EverNet-Attachment-Source-Id")
                    );
                }
                handler.lock().unwrap().respond(request)
            }),
            async {
                let input = attachment_input("photo");
                sender.call("message.enqueue", &input).await.unwrap();
                let load = || sender.local.get(&sender.scope(), "photo").unwrap();
                let retry = json!({"session_generation":1,"operation_id":"photo"});
                assert_eq!(sender.send_operation(load()).await, Err(MATRIX_ERROR));
                assert_eq!(
                    sender.call("message.retry", &retry).await.unwrap()["state"],
                    "reconciling"
                );
                server.lock().unwrap().accept = true;
                assert_eq!(sender.send_operation(load()).await, Err(MATRIX_ERROR));
                sender.send_operation(load()).await.unwrap();
                assert_eq!(load().state, SendState::Sent);
                assert_eq!(
                    sender.call("message.enqueue", &input).await.unwrap()["event_id"],
                    "$photo"
                );
                let event = {
                    let state = server.lock().unwrap();
                    assert_eq!(state.attempts.len(), 2);
                    assert_eq!(state.attempts[0], state.attempts[1]);
                    state.events["$photo"]["event"].clone()
                };
                let room = RoomId::parse(ROOM).unwrap();
                let plain = sender.decrypt(&room, &event).await.unwrap();
                let mut expected = input["action"].clone();
                expected.as_object_mut().unwrap().remove("kind");
                assert_eq!(plain["content"][ATTACHMENT_TYPE], expected);
            },
        )
        .await;
}

async fn queue_server(alice: &Messaging) -> Arc<Mutex<Server>> {
    let mut keys = json!({"failures":{}});
    add_contact_keys(&alice.olm, &mut keys).await;
    Arc::new(Mutex::new(Server {
        keys,
        admission: json!({
            "room_id":ROOM,"kind":"temporary_group","generation":"first","encrypted":true,
            "history_visibility":"joined","owner":ALICE,"frozen":false,"invited":{},
            "joined":{ALICE:{"join_event_id":"$first"}},
            "permissions":{"can_invite":true,"can_kick":true},
        }),
        attempts: Vec::new(),
        committed: BTreeMap::new(),
        events: BTreeMap::new(),
        accept: false,
        unresolved: false,
        freeze_at_recheck: false,
    }))
}

fn queue_input(id: &str) -> Value {
    json!({
        "session_generation":1,"room_id":ROOM,"operation_id":id,
        "action":{"kind":"text","text":"fixture message"},
    })
}

async fn enqueue_text(sender: &Messaging, id: &str) -> Operation {
    let item = sender
        .call("message.enqueue", &queue_input(id))
        .await
        .unwrap();
    assert!(item.get("sender_join_event_id").is_none());
    sender.local.get(&sender.scope(), id).unwrap()
}

#[tokio::test]
async fn gateway_member_and_device_transport_errors_are_not_denials() {
    use super::super::tests::stored_messaging_at;
    use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let origin = format!("http://{}", listener.local_addr().unwrap());
    let server = tokio::spawn(async move {
        let mut seen = Vec::new();
        while seen.len() < 2 {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut reader = BufReader::new(&mut stream);
            let mut line = String::new();
            reader.read_line(&mut line).await.unwrap();
            let path = line.split_whitespace().nth(1).unwrap().to_owned();
            let mut size = 0;
            loop {
                line.clear();
                if reader.read_line(&mut line).await.unwrap() == 0 || line == "\r\n" {
                    break;
                }
                let field = line.to_ascii_lowercase();
                assert!(!field.starts_with("evernet-local"));
                if let Some(length) = field.strip_prefix("content-length:") {
                    size = length.trim().parse::<usize>().unwrap();
                }
            }
            reader.read_exact(&mut vec![0; size]).await.unwrap();
            if path.ends_with("/joined_members") || path.contains("/sendToDevice/") {
                seen.push(path);
            }
            stream
                .write_all(
                    b"HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}",
                )
                .await
                .unwrap();
        }
        seen
    });
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, _store) = stored_messaging_at(root.path(), &secrets, ALICE, "ALICE", &origin).await;
    let state: Admission =
        serde_json::from_value(queue_server(&alice).await.lock().unwrap().admission.clone())
            .unwrap();
    let requests = async || {
        let members = alice.check_joined_members(&state).await;
        let keys = alice
            .send_to_device(&state, "share", &json!({"messages":{}}))
            .await;
        (members, keys)
    };
    assert_eq!(
        requests().await,
        (Err(ADMISSION_REQUIRED), Err(ADMISSION_REQUIRED))
    );
    let paths = tokio::time::timeout(Duration::from_secs(3), server)
        .await
        .unwrap()
        .unwrap();
    assert!(paths[0].ends_with("/joined_members"));
    assert!(paths[1].contains("/sendToDevice/m.room.encrypted/share"));
    assert_eq!(requests().await, (Err(MATRIX_ERROR), Err(MATRIX_ERROR)));
}

#[tokio::test]
async fn first_enqueue_after_space_binding_reconciles_interrupted_send_and_redaction() {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let created = TEST_SERVER
        .scope(
            Box::new(|request| match request.url().path() {
                "/_evernet/matrix/v1/capabilities" => {
                    Ok((StatusCode::OK, json!({"room_admission":true})))
                }
                "/_matrix/client/v3/createRoom" => Ok((
                    StatusCode::OK,
                    json!({"room_id":ROOM,"org.evernet.creation_receipt":"receipt"}),
                )),
                path => panic!("unexpected request before space binding: {path}"),
            }),
            alice.call(
                "room.create",
                &json!({"session_generation":1,"space_id":"space","owner_credential":"credential"}),
            ),
        )
        .await
        .unwrap();
    assert_eq!(created["room_id"], ROOM);
    assert_eq!(created["creation_receipt"], "receipt");
    let server = queue_server(&alice).await;
    {
        let mut bound = server.lock().unwrap();
        bound.admission["kind"] = json!("space_room");
        bound.admission["space_id"] = json!("space");
        bound.admission["binding_id"] = json!("binding");
        bound.accept = true;
    }
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                for id in ["text", "redact"] {
                    let mut input = queue_input(id);
                    if id == "redact" {
                        input["action"] = json!({"kind":"redact","target_event_id":"$text"});
                    }
                    let item = alice.call("message.enqueue", &input).await.unwrap();
                    assert_eq!(item["txn_id"], id);
                    let load = || alice.local.get(&alice.scope(), id).unwrap();
                    assert_eq!(load().sender_join_event_id.as_deref(), Some("$first"));
                    assert_eq!(alice.send_operation(load()).await, Err(MATRIX_ERROR));
                    assert_eq!(load().state, SendState::InFlight);
                    alice.send_operation(load()).await.unwrap();
                    assert_eq!(load().state, SendState::Sent);
                    assert_eq!(load().event_id, Some(format!("${id}")));
                }
                assert_eq!(server.lock().unwrap().attempts.len(), 2);
            },
        )
        .await;
}

#[tokio::test]
async fn first_enqueue_requires_valid_sender_admission_and_never_refills_an_unknown_id() {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let valid = server.lock().unwrap().admission.clone();
    for id in [
        "offline",
        "forbidden",
        "wrong-room",
        "frozen",
        "absent",
        "invalid",
    ] {
        let mut state = valid.clone();
        match id {
            "wrong-room" => state["room_id"] = json!(NEW_ROOM),
            "frozen" => state["frozen"] = json!(true),
            "absent" => state["joined"] = json!({BOB:{"join_event_id":"$bob"}}),
            "invalid" => state["joined"][ALICE]["join_event_id"] = json!("invalid"),
            _ => {}
        }
        let queued = TEST_SERVER
            .scope(
                Box::new(move |request| {
                    assert_eq!(request.method(), Method::GET);
                    assert_eq!(
                        request.url().path(),
                        format!("/_evernet/matrix/v1/rooms/{ROOM}/admission")
                    );
                    assert_eq!(request.headers()["authorization"], "Bearer fixture");
                    match id {
                        "offline" => Err(TransportError::Unavailable),
                        "forbidden" => Ok((StatusCode::FORBIDDEN, state.clone())),
                        _ => Ok((StatusCode::OK, state.clone())),
                    }
                }),
                enqueue_text(&alice, id),
            )
            .await;
        assert_eq!(queued.state, SendState::Queued);
        assert!(queued.sender_join_event_id.is_none());
        TEST_SERVER
            .scope(
                Box::new(|_| panic!("existing ID requested another JOIN")),
                async {
                    let duplicate = enqueue_text(&alice, id).await;
                    assert!(duplicate.sender_join_event_id.is_none());
                    let mut conflicting = queue_input(id);
                    conflicting["room_id"] = json!(NEW_ROOM);
                    assert_eq!(
                        alice.call("message.enqueue", &conflicting).await,
                        Err(OPERATION_CONFLICT)
                    );
                },
            )
            .await;
    }
    let fresh = TEST_SERVER
        .scope(
            Box::new(move |request| server.lock().unwrap().respond(request)),
            enqueue_text(&alice, "fresh"),
        )
        .await;
    assert_eq!(fresh.sender_join_event_id.as_deref(), Some("$first"));
    TEST_SERVER
        .scope(
            Box::new(|_| panic!("unexpected request after a JOIN was cached")),
            async {
                let old = enqueue_text(&alice, "offline").await;
                assert!(old.sender_join_event_id.is_none());
                assert_eq!(alice.send_operation(old).await, Err(ADMISSION_REQUIRED));
                let expired = alice.local.get(&alice.scope(), "offline").unwrap();
                assert!(expired.sender_join_expired());
                let next = enqueue_text(&alice, "next").await;
                assert_eq!(next.sender_join_event_id.as_deref(), Some("$first"));
            },
        )
        .await;
}

#[tokio::test(start_paused = true)]
async fn first_enqueue_bounds_room_lock_wait_and_never_rebinds_after_timeout() {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let room = RoomId::parse(ROOM).unwrap();
    let guard = alice.lock_admission(&room).await.unwrap();
    let queued = TEST_SERVER
        .scope(
            Box::new(|_| panic!("first enqueue bypassed the room lock")),
            tokio::time::timeout(Duration::from_secs(5), enqueue_text(&alice, "waiting")),
        )
        .await
        .unwrap();
    assert!(queued.sender_join_event_id.is_none());
    drop(guard);
    let server = queue_server(&alice).await;
    TEST_SERVER
        .scope(
            Box::new(move |request| server.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                let same = enqueue_text(&alice, "waiting").await;
                assert!(same.sender_join_event_id.is_none());
                assert_eq!(alice.send_operation(same).await, Err(ADMISSION_REQUIRED));
                assert!(alice.local.pending(&alice.scope(), 0).unwrap().is_empty());
            },
        )
        .await;
}

async fn late_admission_preserves_new_join(stale_status: StatusCode) {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let old = queue_server(&alice).await.lock().unwrap().admission.clone();
    let mut new = old.clone();
    new["generation"] = json!("second");
    new["joined"][ALICE]["join_event_id"] = json!("$second");
    let (started, waiting) = tokio::sync::oneshot::channel();
    let started = Mutex::new(Some(started));
    let (release, held) = std::sync::mpsc::channel();
    let held = Mutex::new(held);
    let background = alice.clone();
    let runtime = tokio::runtime::Handle::current();
    let prior = tokio::task::spawn_blocking(move || {
        runtime.block_on(async move {
            let room = RoomId::parse(ROOM).unwrap();
            TEST_SERVER
                .scope(
                    Box::new(move |request| {
                        assert!(request.url().path().ends_with("/admission"));
                        started.lock().unwrap().take().unwrap().send(()).unwrap();
                        held.lock()
                            .unwrap()
                            .recv_timeout(Duration::from_secs(5))
                            .unwrap();
                        Ok((stale_status, old.clone()))
                    }),
                    background.lookup_room_state(&room),
                )
                .await
        })
    });
    waiting.await.unwrap();
    let room = RoomId::parse(ROOM).unwrap();
    let mut current = Box::pin(TEST_SERVER.scope(
        Box::new(move |request| {
            assert!(request.url().path().ends_with("/admission"));
            Ok((StatusCode::OK, new.clone()))
        }),
        alice.admission(&room),
    ));
    let observed = futures_util::poll!(&mut current);
    release.send(()).unwrap();
    assert_eq!(
        prior.await.unwrap().unwrap().is_some(),
        stale_status.is_success()
    );
    let state = match observed {
        std::task::Poll::Ready(result) => result,
        std::task::Poll::Pending => current.await,
    };
    assert_eq!(state.unwrap().generation, "second");
    let operation = enqueue_text(&alice, "fresh").await;
    assert_eq!(operation.sender_join_event_id.as_deref(), Some("$second"));
}

#[tokio::test]
async fn late_old_join_cannot_replace_the_confirmed_join() {
    late_admission_preserves_new_join(StatusCode::OK).await;
}

#[tokio::test]
async fn late_admission_403_cannot_clear_the_confirmed_join() {
    late_admission_preserves_new_join(StatusCode::FORBIDDEN).await;
}

#[tokio::test]
async fn offline_queue_keeps_the_observed_join_across_restart_and_never_adopts_one() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                let offline = async |account: &Messaging, id: &str| {
                    TEST_SERVER
                        .scope(
                            Box::new(|_| panic!("offline enqueue contacted the server")),
                            enqueue_text(account, id),
                        )
                        .await
                };
                let needs_validation = &alice.account.needs_validation;
                needs_validation.store(true, Ordering::Release);
                let unknown = offline(&alice, "unknown").await;
                assert!(unknown.sender_join_event_id.is_none());
                needs_validation.store(false, Ordering::Release);
                alice.admission(&room).await.unwrap();
                offline(&alice, "offline").await;
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, _store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                offline(&alice, "restarted").await;
                server.lock().unwrap().accept = true;
                let unknown = enqueue_text(&alice, "unknown").await;
                assert_eq!(
                    TEST_SERVER
                        .scope(
                            Box::new(|_| {
                                panic!("an operation without an original JOIN made a request")
                            }),
                            alice.send_operation(unknown),
                        )
                        .await,
                    Err(ADMISSION_REQUIRED)
                );
                assert!(
                    alice
                        .local
                        .pending(&alice.scope(), 0)
                        .unwrap()
                        .iter()
                        .all(|(_, id)| id != "unknown")
                );
                for id in ["offline", "restarted"] {
                    let load = || alice.local.get(&alice.scope(), id).unwrap();
                    assert_eq!(load().sender_join_event_id.as_deref(), Some("$first"));
                    assert_eq!(alice.send_operation(load()).await, Err(MATRIX_ERROR));
                    alice.send_operation(load()).await.unwrap();
                    assert_eq!(load().state, SendState::Sent);
                }
                assert_eq!(server.lock().unwrap().attempts.len(), 2);
            },
        )
        .await;
}

#[tokio::test]
async fn legacy_queue_mixed_joins_block_new_submits_only_in_the_affected_scope() {
    use crate::local::{LocalStore, Scope};

    let root = crate::storage::rpc_profile_root();
    let path = root.path().join("queue");
    let scope = |mxid, device| Scope { mxid, device };
    let alice = scope(ALICE, "ONE");
    let other = scope(ALICE, "TWO");
    let bob = scope(BOB, "ONE");
    let action = Message::Text {
        body: "fixture".into(),
    };
    let store = LocalStore::open(&path).unwrap();
    for scope in [&alice, &other, &bob] {
        store
            .record_queue_membership(scope, ROOM, Some("$first"))
            .unwrap();
        store.enqueue(scope, "old", ROOM, &action).unwrap();
    }
    store
        .record_queue_membership(&alice, ROOM, Some("$second"))
        .unwrap();
    drop(store);
    rusqlite::Connection::open(&path)
        .unwrap()
        .execute("ALTER TABLE queue_memberships DROP COLUMN blocked", [])
        .unwrap();
    for id in ["new", "restarted"] {
        let store = LocalStore::open(&path).unwrap();
        let stale = store.enqueue(&alice, id, ROOM, &action).unwrap();
        assert!(stale.retry_blocked());
        assert!(store.get(&alice, "old").unwrap().retry_blocked());
        for scope in [&other, &bob] {
            let queued = store.enqueue(scope, id, ROOM, &action).unwrap();
            assert_eq!(queued.sender_join_for_send(), Some("$first"));
            assert_eq!(queued.txn_id, id);
        }
    }
}

#[tokio::test]
async fn legacy_queue_migrates_without_rebinding_and_preserves_reconciliation_and_cancel() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                for id in ["accepted", "missing", "queued"] {
                    let operation = enqueue_text(&alice, id).await;
                    if id != "queued" {
                        server.lock().unwrap().accept = id == "accepted";
                        assert_eq!(alice.send_operation(operation).await, Err(MATRIX_ERROR));
                    }
                }
                let path = store
                    .profile()
                    .store_directory()
                    .join("evernet-local.sqlite3");
                rusqlite::Connection::open(path)
                    .unwrap()
                    .execute_batch(
                        "ALTER TABLE outgoing DROP COLUMN sender_join_event_id;
                         DROP TABLE queue_memberships;",
                    )
                    .unwrap();
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, _store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                alice.admission(&room).await.unwrap();
                let accepted = enqueue_text(&alice, "accepted").await;
                assert!(accepted.sender_join_event_id.is_none());
                alice.send_operation(accepted).await.unwrap();
                assert_eq!(
                    enqueue_text(&alice, "accepted").await.state,
                    SendState::Sent
                );
                for id in ["missing", "queued"] {
                    let old = enqueue_text(&alice, id).await;
                    assert!(old.sender_join_event_id.is_none());
                    assert_eq!(alice.send_operation(old).await, Err(ADMISSION_REQUIRED));
                    assert!(
                        alice
                            .local
                            .get(&alice.scope(), id)
                            .unwrap()
                            .sender_join_expired()
                    );
                    let params = json!({"session_generation":1,"operation_id":id});
                    let cancelled = alice.call("message.cancel", &params).await.unwrap();
                    assert_eq!(cancelled["state"], "cancelled");
                }
                assert_eq!(server.lock().unwrap().attempts.len(), 2);
            },
        )
        .await;
}

#[tokio::test]
async fn queue_projection_sees_rejoin_before_the_worker_rechecks_a_failed_send() {
    let alice = offline_messaging(ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    let query = json!({"session_generation":1,"room_id":ROOM});
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                enqueue_text(&alice, "queued").await;
                alice
                    .local
                    .send_problem(&alice.scope(), "queued", "admission_required", None)
                    .unwrap();
                server.lock().unwrap().admission["generation"] = json!("rotated");
                alice.admission(&room).await.unwrap();
                let page = alice.call("message.list", &query).await.unwrap();
                assert_eq!(page["items"][0]["last_error"], "admission_required");
                alice
                    .local
                    .send_problem(
                        &alice.scope(),
                        "queued",
                        "verification_required",
                        Some(&[BOB]),
                    )
                    .unwrap();
                let page = alice.call("message.list", &query).await.unwrap();
                assert_eq!(page["items"][0]["last_error"], "verification_required");
                assert_eq!(page["items"][0]["pending_members"], json!([BOB]));
                {
                    let mut state = server.lock().unwrap();
                    state.admission["generation"] = json!("second");
                    state.admission["joined"][ALICE]["join_event_id"] = json!("$second");
                }
                alice.admission(&room).await.unwrap();
                let page = alice.call("message.list", &query).await.unwrap();
                assert_eq!(page["items"][0]["last_error"], "sender_join_expired");
                assert_eq!(page["items"][0]["pending_members"], json!([]));
                assert!(server.lock().unwrap().attempts.is_empty());
            },
        )
        .await;
}

#[tokio::test]
async fn queue_projection_keeps_confirmed_join_expiry_after_admission_is_cleared() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    let query = json!({"session_generation":1,"room_id":ROOM});
    let params = json!({"session_generation":1,"operation_id":"queued"});
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                enqueue_text(&alice, "queued").await;
                alice
                    .local
                    .send_problem(
                        &alice.scope(),
                        "queued",
                        "verification_required",
                        Some(&[BOB]),
                    )
                    .unwrap();
                let prepared = enqueue_text(&alice, "prepared").await;
                assert_eq!(alice.send_operation(prepared).await, Err(MATRIX_ERROR));
                {
                    let mut state = server.lock().unwrap();
                    state.admission["generation"] = json!("second");
                    state.admission["joined"][ALICE]["join_event_id"] = json!("$second");
                    state.unresolved = true;
                }
                for status in [StatusCode::FORBIDDEN, StatusCode::NOT_FOUND] {
                    alice.admission(&room).await.unwrap();
                    let page = alice.call("message.list", &query).await.unwrap();
                    assert_eq!(page["items"][0]["last_error"], "sender_join_expired");
                    TEST_SERVER
                        .scope(
                            Box::new(move |request| {
                                assert!(request.url().path().ends_with("/admission"));
                                Ok((status, json!({})))
                            }),
                            async {
                                assert!(alice.lookup_room_state(&room).await.unwrap().is_none());
                                for method in ["message.status", "message.retry"] {
                                    let item = alice.call(method, &params).await.unwrap();
                                    assert_eq!(item["last_error"], "sender_join_expired");
                                    assert_eq!(item["pending_members"], json!([]));
                                }
                            },
                        )
                        .await;
                }
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, _store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                let page = alice.call("message.list", &query).await.unwrap();
                assert_eq!(page["items"][0]["last_error"], "sender_join_expired");
                assert_eq!(page["items"][1]["state"], "reconciling");
                assert_ne!(page["items"][1]["last_error"], "sender_join_expired");
                let load = |id| alice.local.get(&alice.scope(), id).unwrap();
                let queued = load("queued");
                TEST_SERVER
                    .scope(
                        Box::new(|_| panic!("an expired queued operation made a request")),
                        async {
                            assert_eq!(alice.send_operation(queued).await, Err(ADMISSION_REQUIRED));
                            let item = alice.call("message.cancel", &params).await.unwrap();
                            assert_eq!(item["state"], "cancelled");
                        },
                    )
                    .await;
                assert_eq!(
                    alice.send_operation(load("prepared")).await,
                    Err(OPERATION_CONFLICT)
                );
                assert!(load("prepared").prepared.is_some());
                server.lock().unwrap().unresolved = false;
                TEST_SERVER
                    .scope(
                        Box::new(move |request| {
                            assert!(request.url().path().contains("/transactions/"));
                            server.lock().unwrap().respond(request)
                        }),
                        async {
                            assert_eq!(
                                alice.send_operation(load("prepared")).await,
                                Err(ADMISSION_REQUIRED)
                            );
                            assert!(load("prepared").sender_join_expired());
                        },
                    )
                    .await;
            },
        )
        .await;
}

#[tokio::test]
async fn queue_projection_blocks_legacy_failures_beyond_the_first_worker_batch() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                for id in ["first", "second", "third", "fourth", "fifth"] {
                    enqueue_text(&alice, id).await;
                    alice
                        .local
                        .send_problem(&alice.scope(), id, "verification_required", Some(&[BOB]))
                        .unwrap();
                }
                let path = store
                    .profile()
                    .store_directory()
                    .join("evernet-local.sqlite3");
                rusqlite::Connection::open(path)
                    .unwrap()
                    .execute_batch(
                        "ALTER TABLE outgoing DROP COLUMN sender_join_event_id;
                         DROP TABLE queue_memberships;",
                    )
                    .unwrap();
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, _store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                let query = json!({"session_generation":1,"room_id":ROOM});
                let params = json!({"session_generation":1,"operation_id":"fifth"});
                let page = alice.call("message.list", &query).await.unwrap();
                let last = &page["items"][4];
                assert_eq!(last["operation_id"], "fifth");
                assert_eq!(last["state"], "sending");
                assert_eq!(last["last_error"], "sender_join_expired");
                assert_eq!(last["pending_members"], json!([]));
                assert_eq!(alice.local.pending(&alice.scope(), 0).unwrap().len(), 4);
                alice.admission(&room).await.unwrap();
                for method in ["message.status", "message.retry"] {
                    let item = alice.call(method, &params).await.unwrap();
                    assert_eq!(item["last_error"], "sender_join_expired");
                    assert_eq!(item["pending_members"], json!([]));
                }
                let cancelled = alice.call("message.cancel", &params).await.unwrap();
                assert_eq!(cancelled["state"], "cancelled");
                assert!(server.lock().unwrap().attempts.is_empty());
            },
        )
        .await;
}

#[tokio::test]
async fn old_join_cannot_replay_prepared_or_queued_operations_after_restart() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let server = queue_server(&alice).await;
    let handler = server.clone();
    let room = RoomId::parse(ROOM).unwrap();
    let param = |id: &str| json!({"session_generation":1,"operation_id":id});
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                alice.admission(&room).await.unwrap();
                for id in ["accepted", "prepared", "queued"] {
                    let operation = enqueue_text(&alice, id).await;
                    if id != "queued" {
                        server.lock().unwrap().accept = id == "accepted";
                        assert_eq!(alice.send_operation(operation).await, Err(MATRIX_ERROR));
                    }
                    let saved = alice.local.get(&alice.scope(), id).unwrap();
                    assert_eq!(saved.prepared.is_some(), id != "queued");
                }
                let mut edit = queue_input("edit");
                edit["action"]["kind"] = json!("edit");
                edit["action"]["target_event_id"] = json!("$accepted");
                alice.call("message.enqueue", &edit).await.unwrap();
                let queued = alice.local.get(&alice.scope(), "queued").unwrap();
                assert_eq!(
                    TEST_SERVER
                        .scope(
                            Box::new(|request| {
                                assert!(request.url().path().ends_with("/admission"));
                                Ok((StatusCode::FORBIDDEN, json!({})))
                            }),
                            alice.send_operation(queued),
                        )
                        .await,
                    Err(ADMISSION_REQUIRED)
                );
                assert!(
                    alice
                        .local
                        .pending(&alice.scope(), 0)
                        .unwrap()
                        .iter()
                        .any(|(_, id)| id == "queued")
                );
                {
                    let mut state = server.lock().unwrap();
                    state.admission["generation"] = json!("left");
                    state.admission["joined"] = json!({});
                }
                assert!(alice.room_state(&room).await.unwrap().joined.is_empty());
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                {
                    let mut state = server.lock().unwrap();
                    state.admission["generation"] = json!("second");
                    state.admission["joined"][ALICE] = json!({"join_event_id":"$second"});
                    state.accept = true;
                }
                alice.admission(&room).await.unwrap();
                let load = |id: &str| alice.local.get(&alice.scope(), id).unwrap();
                alice.send_operation(load("accepted")).await.unwrap();
                assert_eq!(load("accepted").state, SendState::Sent);
                server.lock().unwrap().unresolved = true;
                assert_eq!(
                    alice.send_operation(load("prepared")).await,
                    Err(OPERATION_CONFLICT)
                );
                assert_eq!(load("prepared").state, SendState::InFlight);
                assert!(load("prepared").prepared.is_some());
                let query = json!({"session_generation":1,"room_id":ROOM});
                let page = alice.call("message.list", &query).await.unwrap();
                assert_eq!(page["items"][0]["state"], "sent");
                assert_eq!(page["items"][1]["state"], "reconciling");
                assert_ne!(page["items"][1]["last_error"], "sender_join_expired");
                assert!(
                    alice
                        .local
                        .pending(&alice.scope(), 0)
                        .unwrap()
                        .iter()
                        .any(|(_, id)| id == "prepared")
                );
                assert!(
                    alice
                        .call("message.cancel", &param("prepared"))
                        .await
                        .is_err()
                );
                server.lock().unwrap().unresolved = false;
                for id in ["prepared", "queued"] {
                    enqueue_text(&alice, id).await;
                    alice.call("message.retry", &param(id)).await.unwrap();
                    assert_eq!(
                        alice.send_operation(load(id)).await,
                        Err(ADMISSION_REQUIRED)
                    );
                    alice
                        .local
                        .send_problem(&alice.scope(), id, "admission_required", Some(&[]))
                        .unwrap();
                }
                let attempts = server.lock().unwrap().attempts.len();
                assert_eq!(attempts, 2, "unexpected sends under the second JOIN");
                assert_eq!(load("prepared").state, SendState::Queued);
                assert!(load("prepared").prepared.is_none());
                assert_eq!(
                    alice
                        .local
                        .pending(&alice.scope(), 0)
                        .unwrap()
                        .into_iter()
                        .map(|(_, id)| id)
                        .collect::<Vec<_>>(),
                    ["edit"]
                );
                assert_eq!(
                    alice.send_operation(load("edit")).await,
                    Err(ADMISSION_REQUIRED)
                );
                drop(alice);
                drop(store.close().await.unwrap());
                let (alice, _store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
                let load = |id: &str| alice.local.get(&alice.scope(), id).unwrap();
                assert!(alice.local.pending(&alice.scope(), 0).unwrap().is_empty());
                let page = alice.call("message.list", &query).await.unwrap();
                let items = page["items"].as_array().unwrap();
                assert_eq!(items.len(), 4);
                assert_eq!(items[0]["state"], "sent");
                for (item, id) in items[1..].iter().zip(["prepared", "queued", "edit"]) {
                    assert_eq!(item["operation_id"], id);
                    assert_eq!(item["state"], "sending");
                    assert_eq!(item["last_error"], "sender_join_expired");
                    assert!(item.get("sender_join_event_id").is_none());
                    assert_eq!(load(id).sender_join_event_id.as_deref(), Some("$first"));
                    TEST_SERVER
                        .scope(
                            Box::new(|_| panic!("an expired operation made a request")),
                            async {
                                for method in ["message.status", "message.retry"] {
                                    let result = alice.call(method, &param(id)).await.unwrap();
                                    assert_eq!(result["last_error"], "sender_join_expired");
                                    assert_eq!(result["operation_id"], id);
                                    assert!(result["event_id"].is_null());
                                }
                                assert_eq!(
                                    alice.send_operation(load(id)).await,
                                    Err(ADMISSION_REQUIRED)
                                );
                                let result =
                                    alice.call("message.cancel", &param(id)).await.unwrap();
                                assert_eq!(result["state"], "cancelled");
                                assert!(result["event_id"].is_null());
                            },
                        )
                        .await;
                }
                enqueue_text(&alice, "fresh").await;
                assert_eq!(alice.send_operation(load("fresh")).await, Err(MATRIX_ERROR));
                alice.send_operation(load("fresh")).await.unwrap();
                assert_eq!(load("fresh").state, SendState::Sent);
                assert_eq!(server.lock().unwrap().attempts.len(), 3);
            },
        )
        .await;
}

#[tokio::test]
async fn space_worker_reconciles_after_restart_and_rotates_only_after_compensation() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let (alice, store) = stored_messaging(root.path(), &secrets, ALICE, "ALICE").await;
    let mut keys = json!({"failures":{}});
    add_contact_keys(&alice.olm, &mut keys).await;
    let server = Arc::new(Mutex::new(Server {
        keys,
        admission: json!({
            "kind":"space_room","space_id":"space","binding_id":"binding","room_id":ROOM,
            "owner":ALICE,"generation":"before","frozen":false,"encrypted":true,"history_visibility":"joined",
            "joined":{ALICE:{"join_event_id":"$admin"}},"invited":{},
            "permissions":{"can_invite":true,"can_kick":true},
        }),
        attempts: Vec::new(),
        committed: BTreeMap::new(),
        events: BTreeMap::new(),
        accept: true,
        unresolved: false,
        freeze_at_recheck: false,
    }));
    let handler = server.clone();
    TEST_SERVER.scope(Box::new(move|request|handler.lock().unwrap().respond(request)),async {
        alice.admission(&RoomId::parse(ROOM).unwrap()).await.unwrap();
        for id in ["accepted","missing"] {
            server.lock().unwrap().accept=id=="accepted";
            let operation=alice.local.enqueue(&alice.scope(),id,ROOM,&Message::Text{body:id.into()}).unwrap();
            assert_eq!(alice.send_operation(operation).await,Err(MATRIX_ERROR));
        }
        let previous=alice.local.get(&alice.scope(),"missing").unwrap().prepared.unwrap().ciphertext;
        drop(alice);
        drop(store.close().await.unwrap());
        let (alice,_store)=stored_messaging(root.path(),&secrets,ALICE,"ALICE").await;
        let load=|id:&str|alice.local.get(&alice.scope(),id).unwrap();
        {
            let mut state=server.lock().unwrap();
            state.admission["frozen"]=json!(true);
            state.admission["generation"]=json!("frozen");
            state.admission["departure_ids"]=json!(["exit"]);
            state.admission["joined"][BOB]=json!({"join_event_id":"$bob"});
            state.accept=true;
        }
        alice.send_operation(load("accepted")).await.unwrap();
        assert_eq!(load("accepted").state,SendState::Sent);
        assert_eq!(alice.send_operation(load("missing")).await,Err(ADMISSION_REQUIRED));
        let receipt=alice.call("room.kick",&json!({
            "session_generation":1,"room_id":ROOM,"mxid":BOB,"join_event_id":"$bob",
            "departure_id":"exit","membership_id":"member","binding_id":"binding",
        })).await.unwrap();
        assert_eq!(receipt["org.evernet.departure_receipt"]["receipt"],"remote-proof");
        assert_eq!(alice.send_operation(load("missing")).await,Err(ADMISSION_REQUIRED));
        {
            let mut state=server.lock().unwrap();
            assert_eq!(state.attempts.len(),2);
            state.admission["generation"]=json!("thawed");
            state.admission["frozen"]=json!(false);
            state.admission["departure_ids"]=json!([]);
        }
        assert_eq!(alice.send_operation(load("missing")).await,Err(MATRIX_ERROR));
        let after=load("missing").prepared.unwrap();
        assert_eq!(after.generation,"thawed");
        assert_ne!(previous["session_id"],after.ciphertext["session_id"]);
        tokio::select! {
            _=alice.clone().run()=>panic!("worker stopped"),
            _=tokio::time::timeout(Duration::from_secs(3),async {
                while load("missing").state!=SendState::Sent {tokio::task::yield_now().await;}
            })=>{}
        }
        assert_eq!(load("missing").state,SendState::Sent);
        assert_eq!(server.lock().unwrap().attempts.len(),3);
        assert_eq!(server.lock().unwrap().committed.len(),2);
    }).await;
}

#[tokio::test]
async fn send_worker_reconciles_lost_responses_before_retries_cancellation_or_rotation() {
    let account = offline_messaging(ALICE, "ALICE").await;
    let mut keys = json!({"failures":{}});
    add_contact_keys(&account.olm, &mut keys).await;
    let server = Arc::new(Mutex::new(Server {
        keys,
        admission: json!({
            "room_id":ROOM,"kind":"temporary_group","generation":"first","encrypted":true,"history_visibility":"joined",
            "owner":ALICE,"frozen":false,"joined":{ALICE:{"join_event_id":"$joined"}},"invited":{},
            "permissions":{"can_invite":true,"can_kick":true},
        }),
        attempts: Vec::new(),
        committed: BTreeMap::new(),
        events: BTreeMap::new(),
        accept: true,
        unresolved: false,
        freeze_at_recheck: false,
    }));
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                account
                    .admission(&RoomId::parse(ROOM).unwrap())
                    .await
                    .unwrap();
                let scope = account.scope();
                let load = |id: &str| account.local.get(&scope, id).unwrap();
                let text = json!({"kind":"text","text":"fixture message"});
                for (id, action) in [
                    ("text", text.clone()),
                    (
                        "reply",
                        json!({"kind":"reply","text":"fixture message","target_event_id":"$text"}),
                    ),
                    (
                        "edit",
                        json!({"kind":"edit","text":"fixture message","target_event_id":"$text"}),
                    ),
                    ("redact", json!({"kind":"redact","target_event_id":"$text"})),
                ] {
                    let input = json!({"room_id":ROOM,"operation_id":id,"action":action});
                    let first = account.enqueue(&input).await.unwrap();
                    assert_eq!(first["txn_id"], id);
                    assert_eq!(account.enqueue(&input).await.unwrap(), first);
                    assert_eq!(account.send_operation(load(id)).await, Err(MATRIX_ERROR));
                    assert_eq!(load(id).state, SendState::InFlight);
                    server.lock().unwrap().unresolved = true;
                    assert_eq!(
                        account.send_operation(load(id)).await,
                        Err(OPERATION_CONFLICT)
                    );
                    assert!(
                        account
                            .operation(
                                "message.cancel",
                                OperationParam {
                                    include_attachments: false,
                                    operation_id: id.into()
                                }
                            )
                            .await
                            .is_err()
                    );
                    assert_eq!(load(id).state, SendState::InFlight);
                    server.lock().unwrap().unresolved = false;
                    account.send_operation(load(id)).await.unwrap();
                    assert_eq!(load(id).event_id, Some(format!("${id}")));
                    assert_eq!(load(id).state, SendState::Sent);
                    assert_eq!(account.enqueue(&input).await.unwrap()["state"], "sent");
                }
                assert_eq!(server.lock().unwrap().committed.len(), 4);
                assert_eq!(server.lock().unwrap().attempts.len(), 4);
                for id in ["cancel", "rotate"] {
                    server.lock().unwrap().accept = false;
                    account
                        .enqueue(&json!({"room_id":ROOM,"operation_id":id,"action":text}))
                        .await
                        .unwrap();
                    assert_eq!(account.send_operation(load(id)).await, Err(MATRIX_ERROR));
                }
                let cancelled = account
                    .operation(
                        "message.cancel",
                        OperationParam {
                            include_attachments: false,
                            operation_id: "cancel".into(),
                        },
                    )
                    .await
                    .unwrap();
                assert_eq!(cancelled["state"], "cancelled");
                let old = load("rotate").prepared.unwrap();
                {
                    let mut state = server.lock().unwrap();
                    state.accept = true;
                    state.admission["generation"] = json!("next");
                    state.freeze_at_recheck = true;
                }
                assert_eq!(
                    account.send_operation(load("rotate")).await,
                    Err(ADMISSION_REQUIRED)
                );
                assert_eq!(server.lock().unwrap().attempts.len(), 6);
                {
                    let mut state = server.lock().unwrap();
                    state.freeze_at_recheck = false;
                    state.admission["frozen"] = json!(false);
                    state.admission["kind"] = json!("dm");
                    state.admission["direct_invitee_mxid"] = json!(BOB);
                }
                assert_eq!(
                    account.send_operation(load("rotate")).await,
                    Err(ADMISSION_REQUIRED)
                );
                {
                    let mut state = server.lock().unwrap();
                    state.admission["kind"] = json!("temporary_group");
                    state.admission["joined"][BOB] = json!({"join_event_id":"$bob"});
                }
                assert_eq!(
                    account.send_operation(load("rotate")).await,
                    Err(TRUST_REQUIRED)
                );
                assert_eq!(load("rotate").pending_members, [BOB]);
                {
                    let mut state = server.lock().unwrap();
                    assert_eq!(state.attempts.len(), 6);
                    state.admission["joined"]
                        .as_object_mut()
                        .unwrap()
                        .remove(BOB);
                    state.admission["generation"] = json!("after-leave");
                }
                assert_eq!(
                    account.send_operation(load("rotate")).await,
                    Err(MATRIX_ERROR)
                );
                let next = load("rotate").prepared.unwrap();
                assert_eq!(next.generation, "after-leave");
                assert_ne!(next.ciphertext["session_id"], old.ciphertext["session_id"]);
                account.send_operation(load("rotate")).await.unwrap();
                assert_eq!(load("rotate").state, SendState::Sent);
                assert_eq!(server.lock().unwrap().committed.len(), 5);
                assert_eq!(server.lock().unwrap().attempts.len(), 7);
            },
        )
        .await;
}

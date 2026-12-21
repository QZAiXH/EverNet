use super::*;
use matrix_sdk::ruma::{
    api::{IncomingResponseExt, client::sync::sync_events},
    exports::http,
    room_id,
};
use matrix_sdk_crypto::{DecryptionSettings, EncryptionSyncChanges, TrustRequirement};

use crate::identity::messaging::{TIMELINE_UNPROVEN, tests::sign_peer};

struct GroupServer {
    crypto: DirectServer,
    associated: bool,
    actor: &'static str,
    generation: usize,
    membership_writes: usize,
    event_states: Vec<Vec<Value>>,
    keys_sent: Vec<(&'static str, Value)>,
    relations: BTreeMap<String, Vec<Value>>,
    relation_limits: Vec<usize>,
    repeat_relation_cursor: bool,
}

impl GroupServer {
    fn advance_generation(&mut self) {
        self.generation += 1;
        self.crypto.state["generation"] = json!(self.generation.to_string());
    }

    fn respond(&mut self, request: &Request) -> Result<(StatusCode, Value), TransportError> {
        let path = request.url().path();
        let tail = path.rsplit('/').next().unwrap();
        let body =
            || crate::strict_json::from_slice(request.body().unwrap().as_bytes().unwrap()).unwrap();
        if matches!(tail, "query" | "claim") {
            return self.crypto.respond(request);
        }
        if path.contains("/context/") || path.contains("/event/") {
            let Some((index, event)) = self
                .crypto
                .events
                .iter()
                .enumerate()
                .find(|(_, event)| event["event_id"] == tail)
            else {
                return Ok((StatusCode::NOT_FOUND, json!({})));
            };
            if path.contains("/context/") {
                assert_eq!(request.url().query(), Some("limit=0"));
                return Ok((
                    StatusCode::OK,
                    json!({
                        "event":event,"state":self.event_states[index],"end":format!("e{}", index + 1),
                        "events_before":[],"events_after":[],
                    }),
                ));
            }
            return Ok((StatusCode::OK, event.clone()));
        }
        let result = match tail {
            "capabilities" => json!({"room_admission":true}),
            "createRoom" => {
                let create = body();
                assert_eq!(self.actor, ALICE);
                assert_eq!(create["creation_content"]["m.federate"], false);
                assert_eq!(create["visibility"], "private");
                assert_eq!(create["initial_state"][0]["content"]["join_rule"], "invite");
                assert_eq!(
                    create["initial_state"][1]["content"]["algorithm"],
                    "m.megolm.v1.aes-sha2"
                );
                assert_eq!(
                    create["initial_state"][2]["content"]["history_visibility"],
                    "joined"
                );
                assert!(create.get("invite").is_none());
                self.crypto.state = json!({
                    "room_id":ROOM,"kind":"temporary_group","owner":ALICE,
                    "encrypted":true,"history_visibility":"joined","frozen":false,
                    "joined":{ALICE:{"join_event_id":"$owner"}},"invited":{},
                    "permissions":{"can_invite":true,"can_kick":true},
                });
                self.advance_generation();
                if self.associated {
                    assert_eq!(create["org.evernet.owner_credential"], "single-use");
                    assert_eq!(create["org.evernet.space_id"], "space");
                    self.crypto.state["kind"] = json!("space_room");
                    self.crypto.state["space_id"] = json!("space");
                    self.crypto.state["binding_id"] = json!("binding");
                    json!({"room_id":ROOM,"org.evernet.creation_receipt":"controlled-origin"})
                } else {
                    assert!(create.get("org.evernet.owner_credential").is_none());
                    json!({"room_id":ROOM})
                }
            }
            "admission" => {
                let mut state = self.crypto.state.clone();
                if state["joined"].get(self.actor).is_none() {
                    let invite = state["invited"][self.actor].take();
                    state["joined"] = json!({});
                    state["invited"] = if invite.is_null() {
                        json!({})
                    } else {
                        json!({self.actor:invite})
                    };
                }
                state
            }
            "joined_members" => json!({"joined":self.crypto.state["joined"]}),
            "read_markers" => {
                assert_eq!(
                    body(),
                    json!({"m.read.private":"$141","m.fully_read":"$143"})
                );
                json!({})
            }
            "invite" => {
                self.check_generation(request);
                self.membership_writes += 1;
                let event = format!("$invite-{}", self.membership_writes);
                let invite = body();
                let target = invite["user_id"].as_str().unwrap();
                assert_eq!(self.actor, ALICE);
                assert!(invite.get("org.evernet.history_mode").is_none());
                assert!(invite.get("org.evernet.history_predecessor").is_none());
                let roots = &invite["org.evernet.invite_roots"];
                self.crypto.state["invited"][target] = json!({
                    "invite_event_id":event,"inviter":ALICE,
                    "inviter_fingerprint":roots["inviter"],"invitee_fingerprint":roots["invitee"],
                });
                json!({"invite_event_id":event})
            }
            ROOM if path.ends_with(&format!("/join/{ROOM}")) => {
                self.check_generation(request);
                self.membership_writes += 1;
                let invite = self.crypto.state["invited"]
                    .as_object_mut()
                    .unwrap()
                    .remove(self.actor)
                    .unwrap();
                assert_eq!(
                    body()["org.evernet.membership_event_id"],
                    invite["invite_event_id"]
                );
                let event = format!("$join-{}", self.membership_writes);
                self.crypto.state["joined"][self.actor] = json!({
                    "join_event_id":event,"invite_event_id":invite["invite_event_id"],
                    "invite_roots":{"inviter":invite["inviter_fingerprint"],"invitee":invite["invitee_fingerprint"]},
                });
                self.advance_generation();
                json!({"room_id":ROOM})
            }
            "leave" | "kick" => {
                self.check_generation(request);
                self.membership_writes += 1;
                let content = body();
                let target = if tail == "leave" {
                    self.actor
                } else {
                    content["user_id"].as_str().unwrap()
                };
                if let Some(joined) = self.crypto.state["joined"]
                    .as_object_mut()
                    .unwrap()
                    .remove(target)
                {
                    assert_eq!(
                        content["org.evernet.membership_event_id"],
                        joined["join_event_id"]
                    );
                    self.advance_generation();
                } else {
                    let invite = self.crypto.state["invited"]
                        .as_object_mut()
                        .unwrap()
                        .remove(target)
                        .unwrap();
                    assert_eq!(
                        content["org.evernet.membership_event_id"],
                        invite["invite_event_id"]
                    );
                }
                json!({})
            }
            "messages" => {
                let query = request.url().query_pairs().collect::<BTreeMap<_, _>>();
                let position = |field: &str| {
                    query
                        .get(field)
                        .map(|token| token.strip_prefix('e').unwrap().parse::<usize>().unwrap())
                };
                let from = position("from").unwrap_or(self.crypto.events.len());
                let to = position("to").unwrap_or(0);
                let end = from
                    .saturating_sub(query["limit"].parse::<usize>().unwrap())
                    .max(to)
                    .min(from);
                json!({
                    "start":format!("e{from}"),"end":(end > to).then(||format!("e{end}")),
                    "chunk":self.crypto.events[end..from].iter().rev().collect::<Vec<_>>(),
                })
            }
            "m.room.encrypted" if path.contains("/relations/") => {
                let original = path.split('/').nth_back(2).unwrap();
                let query = request.url().query_pairs().collect::<BTreeMap<_, _>>();
                let from = query
                    .get("from")
                    .map_or(0, |from| from.parse::<usize>().unwrap());
                let limit = query["limit"].parse::<usize>().unwrap();
                self.relation_limits.push(limit);
                if self.repeat_relation_cursor && original == "$141" {
                    json!({"chunk":[],"next_batch":"1"})
                } else if let Some(events) = self.relations.get(original) {
                    let end = (from + limit).min(events.len());
                    json!({"chunk":&events[from..end],"next_batch":(end < events.len()).then(||end.to_string())})
                } else {
                    json!({"chunk":[]})
                }
            }
            _ if path.contains("/sendToDevice/") => {
                self.check_generation(request);
                assert_eq!(
                    request.url().query_pairs().collect::<BTreeMap<_, _>>()["evernet_room_id"],
                    ROOM
                );
                self.keys_sent
                    .push((self.actor, body()["messages"].clone()));
                json!({})
            }
            _ => {
                self.check_generation(request);
                assert!(path.contains("/send/m.room.encrypted/"));
                let ciphertext = body();
                assert_eq!(ciphertext[SEND_GENERATION], self.crypto.state["generation"]);
                let event = format!("${tail}");
                self.crypto.events.push(json!({
                    "event_id":event,"sender":self.actor,"type":"m.room.encrypted",
                    "content":ciphertext,"origin_server_ts":self.crypto.events.len() + 1,
                }));
                self.event_states
                    .push(member_events(&self.crypto.state["joined"]));
                json!({"event_id":event})
            }
        };
        Ok((StatusCode::OK, result))
    }

    fn check_generation(&self, request: &Request) {
        assert_eq!(
            request.headers()["EverNet-Room-Generation"],
            self.crypto.state["generation"].as_str().unwrap()
        );
    }
}

async fn deliver(recipient: &Messaging, deliveries: &[(&str, Value)]) -> usize {
    let scope = recipient.scope();
    let events = deliveries
        .iter()
        .filter_map(|(sender, messages)| {
            let content = messages.get(scope.mxid)?.get(scope.device)?;
            Some(
                Raw::new(&json!({"sender":sender,"type":"m.room.encrypted","content":content}))
                    .unwrap()
                    .cast_unchecked(),
            )
        })
        .collect();
    let (events, keys) = recipient
        .olm
        .receive_sync_changes(
            EncryptionSyncChanges {
                to_device_events: events,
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
    recipient.ingest_sync(events).await;
    keys.len()
}

async fn sync_group(
    store: &crate::storage::MatrixStorage,
    token: &str,
    mut members: Vec<Value>,
    timeline: Vec<Value>,
    receipts: Vec<Value>,
) {
    for member in &mut members {
        member["sender"] = member["state_key"].clone();
        member["origin_server_ts"] = json!(1);
    }
    let sync = json!({"next_batch":token,"rooms":{"join":{ROOM:{
        "state":{"events":members},"timeline":{"events":timeline},"ephemeral":{"events":receipts},
    }}}});
    let response = sync_events::v3::Response::try_from_http_response(http::Response::new(
        serde_json::to_vec(&sync).unwrap().as_slice(),
    ))
    .unwrap();
    let base = store.test_base_client().clone();
    tokio::spawn(async move {
        Box::pin(base.receive_sync_response(response))
            .await
            .unwrap();
    })
    .await
    .unwrap();
}

async fn joined_boundaries(associated: bool) {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let alice = offline_messaging(ALICE, "ALICE").await;
    let bob = offline_messaging(BOB, "BOB").await;
    let (carol, storage) = stored_messaging(root.path(), &secrets, CAROL, "CAROL").await;
    let unverified = offline_messaging(CAROL, "UNVERIFIED").await;
    let mut keys = json!({"failures":{}});
    let alice_claims = add_contact_keys(&alice.olm, &mut keys).await;
    let bob_claims = add_contact_keys(&bob.olm, &mut keys).await;
    let mut carol_claims = add_contact_keys(&carol.olm, &mut keys).await;
    let (_, upload) = unverified.olm.upload_device_keys().await.unwrap().unwrap();
    keys["device_keys"][CAROL]["UNVERIFIED"] = json!(upload.device_keys.unwrap());
    carol_claims["UNVERIFIED"] = json!(upload.one_time_keys);
    for (signer, peer) in [
        (&alice, &bob),
        (&bob, &alice),
        (&alice, &carol),
        (&carol, &alice),
        (&carol, &bob),
    ] {
        sign_peer(signer, peer, &mut keys).await;
    }
    let server = Arc::new(Mutex::new(GroupServer {
        crypto: DirectServer {
            keys,
            claims: json!({ALICE:alice_claims,BOB:bob_claims,CAROL:carol_claims}),
            state: Value::Null,
            deliveries: Vec::new(),
            events: Vec::new(),
        },
        associated,
        actor: ALICE,
        generation: 0,
        membership_writes: 0,
        event_states: Vec::new(),
        keys_sent: Vec::new(),
        relations: BTreeMap::new(),
        relation_limits: Vec::new(),
        repeat_relation_cursor: false,
    }));
    let handler = server.clone();
    let room = room_id!("!room:example.test");
    let rpc = async |sender: &Messaging, actor, method, mut parameters: Value| {
        server.lock().unwrap().actor = actor;
        parameters["session_generation"] = json!(1);
        Box::pin(sender.call(method, &parameters)).await
    };
    let invite = async |user| {
        rpc(
            &alice,
            ALICE,
            "room.invite",
            json!({"room_id":ROOM,"mxid":user}),
        )
        .await
        .unwrap()["invite_event_id"]
            .as_str()
            .unwrap()
            .to_owned()
    };
    let send = async |sender: &Messaging, id: &str, payload: Message| {
        server.lock().unwrap().actor = if sender.olm.user_id().as_str() == ALICE {
            ALICE
        } else {
            BOB
        };
        let operation = sender
            .local
            .enqueue(&sender.scope(), id, ROOM, &payload)
            .unwrap();
        sender.send_operation(operation).await
    };
    let send_text = async |number: usize| {
        let (sender, recipient) = if number < 141 && number % 2 == 0 {
            (&bob, &alice)
        } else {
            (&alice, &bob)
        };
        let before = server.lock().unwrap().keys_sent.len();
        send(
            sender,
            &number.to_string(),
            Message::Text {
                body: format!("message-{number}"),
            },
        )
        .await
        .unwrap();
        let batches = server.lock().unwrap().keys_sent[before..].to_vec();
        assert_eq!(deliver(recipient, &batches).await, 1);
        batches
    };
    TEST_SERVER.scope(Box::new(move |request| handler.lock().unwrap().respond(request)), async {
        let params = if associated { json!({"space_id":"space","owner_credential":"single-use"}) } else { json!({}) };
        let creation = rpc(&alice, ALICE, "room.create", params).await.unwrap();
        assert_eq!(creation["room_id"], ROOM);
        if associated {
            assert_eq!(creation["creation_receipt"], "controlled-origin");
        }
        assert_eq!(
            rpc(&alice, ALICE, "room.invite", json!({"room_id":ROOM,"mxid":CAROL,"mode":"none"})).await,
            Err(INVALID_PARAMS),
        );
        let bob_invite = invite(BOB).await;
        rpc(&bob, BOB, "room.accept", json!({"room_id":ROOM,"invite_event_id":bob_invite})).await.unwrap();
        for number in 1..=100 {
            send_text(number).await;
        }
        let declined = invite(CAROL).await;
        rpc(&carol, CAROL, "room.decline", json!({"room_id":ROOM,"invite_event_id":declined})).await.unwrap();
        let revoked = invite(CAROL).await;
        rpc(&alice, ALICE, "room.revoke_invite", json!({"room_id":ROOM,"mxid":CAROL,"invite_event_id":revoked})).await.unwrap();
        let first = invite(CAROL).await;
        let writes = server.lock().unwrap().membership_writes;
        assert_eq!(rpc(&carol,CAROL,"room.accept",json!({"room_id":ROOM})).await,Err(ADMISSION_REQUIRED));
        for method in ["room.accept", "room.decline"] {
            assert_eq!(rpc(&carol,CAROL,method,json!({"room_id":ROOM,"invite_event_id":revoked})).await,Err(ADMISSION_REQUIRED));
        }
        assert_eq!(rpc(&alice,ALICE,"room.revoke_invite",json!({"room_id":ROOM,"mxid":CAROL,"invite_event_id":revoked})).await,Err(ADMISSION_REQUIRED));
        assert_eq!(server.lock().unwrap().membership_writes, writes);
        for number in 101..=140 {
            send_text(number).await;
        }
        assert_eq!(rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM})).await,Err(ADMISSION_REQUIRED));
        let early_keys = server.lock().unwrap().keys_sent.clone();
        assert!(early_keys.iter().all(|(_, message)| message.get(CAROL).is_none()));
        assert_eq!(deliver(&carol, &early_keys).await, 0);
        let previously_sent = server.lock().unwrap().crypto.events.clone();
        assert_eq!(previously_sent.len(), 140);
        let joined = rpc(&carol,CAROL,"room.accept",json!({"room_id":ROOM,"invite_event_id":first})).await.unwrap();
        assert!(joined["join_event_id"].as_str().unwrap().starts_with("$join-"));
        let empty = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"limit":3})).await.unwrap();
        assert_eq!(empty["items"],json!([]));
        assert_eq!(empty["ciphertext_status"],"absent_or_redacted");
        let before = server.lock().unwrap().keys_sent.len();
        for (id, payload) in [
            ("edit-old", Message::Edit { target:"$139".into(),body:"old edit".into() }),
            ("reply-old", Message::Reply { target:"$140".into(),body:"old quote".into() }),
        ] {
            assert_eq!(send(&alice,id,payload).await,Err(TIMELINE_UNPROVEN));
        }
        assert_eq!(server.lock().unwrap().keys_sent.len(), before);
        assert_eq!(server.lock().unwrap().crypto.events.len(), 140);
        let joined_batches = send_text(141).await;
        assert_eq!(deliver(&carol, &joined_batches).await, 1);
        assert_eq!(deliver(&unverified, &joined_batches).await, 0);
        let original = server.lock().unwrap().crypto.events[140].clone();
        assert!(unverified.decrypt(room,&original).await.is_none());
        for event in &previously_sent {
            assert!(carol.decrypt(room,event).await.is_none(), "{}",event["event_id"]);
        }
        assert_eq!(carol.decrypt(room,&original).await.unwrap()["content"]["body"],"message-141");
        let first_clear = rpc(&carol,CAROL,"room.clear_local",json!({"room_id":ROOM})).await.unwrap();
        assert_eq!(first_clear["boundary_event_id"],"$141");
        rpc(&carol, CAROL, "message.enqueue", queue_input("old-join")).await.unwrap();
        let queued = carol.local.get(&carol.scope(), "old-join").unwrap();
        let paused = server.clone();
        let before = server.lock().unwrap().keys_sent.len();
        let failed = TEST_SERVER.scope(Box::new(move |request| {
            if request.url().path().contains("/sendToDevice/") {
                return Err(TransportError::Unavailable);
            }
            paused.lock().unwrap().respond(request)
        }), Box::pin(carol.send_operation(queued))).await;
        assert_eq!(failed, Err(MATRIX_ERROR));
        assert_eq!(server.lock().unwrap().keys_sent.len(), before);
        assert!(carol.local.get(&carol.scope(), "old-join").unwrap().prepared.is_none());

        if associated {
            rpc(&alice,ALICE,"room.kick",json!({"room_id":ROOM,"mxid":CAROL,"join_event_id":joined["join_event_id"]})).await.unwrap();
        } else {
            rpc(&carol,CAROL,"room.leave",json!({"room_id":ROOM,"join_event_id":joined["join_event_id"]})).await.unwrap();
        }
        let gap_batches = send_text(142).await;
        let gap = server.lock().unwrap().crypto.events[141].clone();
        assert_eq!(deliver(&alice, &gap_batches).await, 0);
        assert_eq!(deliver(&carol, &gap_batches).await, 0);
        assert_eq!(deliver(&unverified, &gap_batches).await, 0);
        assert!(!gap_batches.is_empty());
        for (sender, messages) in &gap_batches {
            assert_eq!(*sender, ALICE);
            assert_eq!(messages.as_object().unwrap().keys().collect::<Vec<_>>(), [BOB]);
            assert_eq!(messages[BOB].as_object().unwrap().keys().collect::<Vec<_>>(), ["BOB"]);
        }
        assert_eq!(bob.decrypt(room,&gap).await.unwrap()["content"]["body"],"message-142");
        assert!(carol.decrypt(room,&gap).await.is_none());
        let rejoin = invite(CAROL).await;
        let next = rpc(&carol,CAROL,"room.accept",json!({"room_id":ROOM,"invite_event_id":rejoin})).await.unwrap();
        assert_ne!(joined["join_event_id"],next["join_event_id"]);
        let before = server.lock().unwrap().keys_sent.len();
        let old = carol.local.get(&carol.scope(), "old-join").unwrap();
        assert_eq!(Box::pin(carol.send_operation(old)).await, Err(ADMISSION_REQUIRED));
        assert_eq!(server.lock().unwrap().keys_sent.len(), before);
        assert_eq!(server.lock().unwrap().crypto.events.len(), 142);
        let rejoined_batches = send_text(143).await;
        assert_eq!(deliver(&carol, &rejoined_batches).await, 1);
        assert_eq!(deliver(&unverified, &rejoined_batches).await, 0);
        let latest = server.lock().unwrap().crypto.events[142].clone();
        assert_eq!(original["sender"],gap["sender"]);
        assert_eq!(gap["sender"],latest["sender"]);
        assert_ne!(previously_sent[138]["content"]["session_id"],original["content"]["session_id"]);
        assert_ne!(original["content"]["session_id"],gap["content"]["session_id"]);
        assert_ne!(gap["content"]["session_id"],latest["content"]["session_id"]);
        let obsolete = alice.encrypt_olm(
            carol.olm.user_id(), carol.olm.device_id(), "org.evernet.join_background.v1",
            &json!({"room_id":ROOM,"invite_event_id":first,"items":[{"event_id":"$140","text":"old copy"}]}),
        ).await.unwrap();
        assert_eq!(deliver(&carol,&[(ALICE,obsolete["messages"].clone())]).await,0);
        assert!(carol.decrypt(room,&previously_sent[139]).await.is_none());

        let timeline = async |viewer: &Messaging, actor| {
            let page = rpc(viewer,actor,"room.timeline",json!({"room_id":ROOM,"limit":4})).await.unwrap();
            page["items"].as_array().unwrap().iter().map(|item| item["text"].as_str().unwrap().to_owned()).collect::<Vec<_>>()
        };
        assert_eq!(timeline(&alice,ALICE).await,["message-143","message-142","message-141","message-140"]);
        let params = json!({"room_id":ROOM,"limit":4,"max_bytes":256});
        let first_page = rpc(&alice,ALICE,"room.timeline",params.clone()).await.unwrap();
        assert_eq!(first_page["items"].as_array().unwrap().len(),1);
        assert_eq!(first_page["items"][0]["operation_id"],"143");
        assert!(first_page["next_cursor"].is_string());
        let mut next_params = params;
        next_params["cursor"] = first_page["next_cursor"].clone();
        let second_page = rpc(&alice,ALICE,"room.timeline",next_params).await.unwrap();
        assert_eq!(second_page["items"][0]["event_id"],"$142");
        assert!(second_page["revision"].as_u64().unwrap() > first_page["revision"].as_u64().unwrap());
        assert_eq!(second_page["session_generation"],first_page["session_generation"]);
        assert_eq!(timeline(&carol,CAROL).await,["message-143"]);
        let restored = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"limit":4})).await.unwrap();
        assert_eq!(restored["items"].as_array().unwrap().len(),2);
        assert_eq!(timeline(&carol,CAROL).await,["message-143","message-141"]);
        let before_clear = rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM,"limit":1})).await.unwrap();
        assert!(before_clear["next_cursor"].is_string());
        let cleared = rpc(&carol,CAROL,"room.clear_local",json!({"room_id":ROOM})).await.unwrap();
        assert_eq!(cleared["boundary_event_id"],"$143");
        assert_eq!(rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM,"cursor":before_clear["next_cursor"]})).await,Err(INVALID_PARAMS));
        assert!(timeline(&carol,CAROL).await.is_empty());
        drop(carol);
        drop(storage.close().await.unwrap());

        let (carol, storage) = stored_messaging(root.path(),&secrets,CAROL,"CAROL").await;
        assert!(timeline(&carol,CAROL).await.is_empty());
        assert!(carol.decrypt(room,&gap).await.is_none());
        assert_eq!(carol.decrypt(room,&latest).await.unwrap()["content"]["body"],"message-143");
        let gap_restore = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"event_id":"$142"})).await.unwrap();
        assert_eq!(gap_restore["ciphertext_status"],"absent_or_redacted");
        assert!(gap_restore["key_recovery"].is_null());
        assert!(timeline(&carol,CAROL).await.is_empty());
        let restore = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"limit":4})).await.unwrap();
        assert_eq!(restore["items"],json!([
            {"event_id":"$143","key_recovery":"local_present","ciphertext_status":"present_decrypted"},
            {"event_id":"$141","key_recovery":"local_present","ciphertext_status":"present_decrypted"},
        ]));
        assert_eq!(timeline(&carol,CAROL).await,["message-143","message-141"]);
        assert!(carol.decrypt(room,&gap).await.is_none());

        let members = member_events(&server.lock().unwrap().crypto.state["joined"]);
        sync_group(&storage, "rejoined", members, vec![original.clone(), latest.clone()], vec![json!({
            "type":"m.receipt","content":{"$142":{"m.read.private":{CAROL:{"ts":144}}}},
        })]).await;
        let rooms = rpc(&carol,CAROL,"rooms.list",json!({})).await.unwrap();
        let unread = &rooms["items"][0]["unread"];
        assert_eq!(unread["unread_count"], 2, "{unread}");
        assert!(unread["last_read_event_id"].is_null());
        for invalid in [
            json!({"room_id":ROOM,"m.read.private":"$142"}),
            json!({"room_id":ROOM,"m.fully_read":"$142"}),
            json!({"room_id":ROOM,"m.read.private":"$141","m.fully_read":"$142"}),
            json!({"room_id":ROOM,"m.read.private":"$missing"}),
        ] {
            assert_eq!(rpc(&carol,CAROL,"room.read_markers",invalid).await,Err(TIMELINE_UNPROVEN));
        }
        let marked = rpc(&carol,CAROL,"room.read_markers",json!({
            "room_id":ROOM,"m.read.private":"$141","m.fully_read":"$143",
        })).await.unwrap();
        assert_eq!(marked["unread_count"], 1);
        assert_eq!(marked["last_read_event_id"], "$141");

        send(&alice,"reply-valid",Message::Reply{target:"$141".into(),body:"> 5".into()}).await.unwrap();
        let batch = server.lock().unwrap().keys_sent.last().cloned().unwrap();
        assert_eq!(deliver(&carol,&[batch]).await,1);
        assert_eq!(timeline(&carol,CAROL).await,["> 5","message-143","message-141"]);

        let mut edits = Vec::new();
        for index in 0..25 {
            let text = char::from(b'a' + index).to_string().repeat(8192);
            send(&alice,&format!("edit-{index}"),Message::Edit{target:"$141".into(),body:text}).await.unwrap();
            let (batch, mut event) = {
                let state = server.lock().unwrap();
                (state.keys_sent.last().cloned().unwrap(),state.crypto.events.last().cloned().unwrap())
            };
            assert_eq!(deliver(&carol,&[batch]).await,1);
            if index > 0 {
                event["unsigned"]["redacted_because"] = json!({"event_id":"$redaction"});
            }
            edits.push(event);
        }
        edits.reverse();
        server.lock().unwrap().relations.insert("$141".into(),edits);
        let mut cursor = Value::Null;
        loop {
            let page = rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM,"limit":24,"cursor":cursor})).await.unwrap();
            if let Some(item) = page["items"].as_array().unwrap().iter().find(|item| item["event_id"] == "$141") {
                assert_eq!(item["text"],"a".repeat(8192));
                assert_eq!(item["edited"],true);
                break;
            }
            cursor = page["next_cursor"].clone();
            assert!(cursor.is_string());
        }
        {
            let mut state = server.lock().unwrap();
            assert!(state.relation_limits.windows(2).any(|pair| pair == [8,4]));
            state.repeat_relation_cursor = true;
        }
        let restore_page = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"limit":24})).await.unwrap();
        assert_eq!(restore_page["items"][0]["event_id"], "$edit-24");
        assert!(restore_page["next_cursor"].is_string());
        assert_eq!(rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM,"limit":24,"cursor":cursor})).await,Err(TIMELINE_UNPROVEN));
        {
            let mut state = server.lock().unwrap();
            state.crypto.events[140]["unsigned"]["redacted_because"] = json!({"event_id":"$redaction"});
        }
        let hidden = rpc(&carol,CAROL,"room.timeline",json!({"room_id":ROOM,"limit":24,"cursor":cursor})).await.unwrap();
        let withdrawn = hidden["items"].as_array().unwrap().iter().find(|item|item["event_id"] == "$141").unwrap();
        assert_eq!(withdrawn["kind"],"redacted");
        assert!(withdrawn.get("text").is_none());
        let restored = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"event_id":"$141"})).await.unwrap();
        assert_eq!(restored["key_recovery"],"local_present");
        assert_eq!(restored["ciphertext_status"],"absent_or_redacted");
        server.lock().unwrap().crypto.events[142]["content"]["session_id"] = json!("missing-session");
        let missing = rpc(&carol,CAROL,"room.restore_local",json!({"room_id":ROOM,"event_id":"$143"})).await.unwrap();
        assert_eq!(missing["key_recovery"],"backup_unavailable");
        assert_eq!(missing["ciphertext_status"],"present_undecryptable");
    }).await;
}

#[tokio::test]
async fn temporary_group_preserves_only_actual_join_intervals() {
    joined_boundaries(false).await;
}

#[tokio::test]
async fn space_group_preserves_only_actual_join_intervals() {
    joined_boundaries(true).await;
}

#[tokio::test]
async fn stored_rooms_count_private_receipts_and_keep_the_clear_boundary() {
    let root = crate::storage::rpc_profile_root();
    let secrets = crate::secrets::MemorySecretStore::default();
    let alice = offline_messaging(ALICE, "ALICE").await;
    let (carol, storage) = stored_messaging(root.path(), &secrets, CAROL, "CAROL").await;
    let mut keys = json!({"failures":{}});
    let alice_claims = add_contact_keys(&alice.olm, &mut keys).await;
    let carol_claims = add_contact_keys(&carol.olm, &mut keys).await;
    sign_peer(&alice, &carol, &mut keys).await;
    sign_peer(&carol, &alice, &mut keys).await;
    let state = json!({
        "room_id":ROOM,"kind":"temporary_group","owner":ALICE,"encrypted":true,
        "history_visibility":"joined","frozen":false,"generation":"1",
        "joined":{ALICE:{"join_event_id":"$alice"},CAROL:{"join_event_id":"$carol"}},
        "permissions":{"can_invite":true,"can_kick":true},"invited":{},
    });
    let members = member_events(&state["joined"]);
    let server = Arc::new(Mutex::new(GroupServer {
        crypto: DirectServer {
            keys,
            claims: json!({ALICE:alice_claims,CAROL:carol_claims}),
            state,
            deliveries: Vec::new(),
            events: Vec::new(),
        },
        associated: false,
        actor: CAROL,
        generation: 1,
        membership_writes: 0,
        event_states: Vec::new(),
        keys_sent: Vec::new(),
        relations: BTreeMap::new(),
        relation_limits: Vec::new(),
        repeat_relation_cursor: false,
    }));
    let handler = server.clone();
    TEST_SERVER
        .scope(
            Box::new(move |request| handler.lock().unwrap().respond(request)),
            async {
                let unread = async |account: &Messaging| {
                    let result = account
                        .call("rooms.list", &json!({"session_generation":1}))
                        .await
                        .unwrap();
                    assert_eq!(result["items"][0]["room_id"], ROOM);
                    result["items"][0]["unread"].clone()
                };
                sync_group(&storage, "joined", members, vec![], vec![]).await;
                assert_eq!(unread(&carol).await["unread_count"], 0);
                server.lock().unwrap().actor = ALICE;
                alice
                    .admission(&RoomId::parse(ROOM).unwrap())
                    .await
                    .unwrap();
                let queued = alice
                    .local
                    .enqueue(
                        &alice.scope(),
                        "message",
                        ROOM,
                        &Message::Text {
                            body: "private unread".into(),
                        },
                    )
                    .unwrap();
                alice.send_operation(queued).await.unwrap();
                let (batch, event) = {
                    let mut state = server.lock().unwrap();
                    state.actor = CAROL;
                    (state.keys_sent.clone(), state.crypto.events[0].clone())
                };
                assert_eq!(deliver(&carol, &batch).await, 1);
                sync_group(&storage, "received", vec![], vec![event.clone()], vec![]).await;
                assert_eq!(unread(&carol).await["unread_count"], 1);
                sync_group(&storage,"read-on-another-device",vec![],vec![],vec![json!({
            "type":"m.receipt","content":{"$message":{"m.read.private":{CAROL:{"ts":141}}}},
        })]).await;
                assert_eq!(
                    unread(&carol).await,
                    json!({"unread_count":0,"last_read_event_id":"$message"})
                );
                server.lock().unwrap().actor = ALICE;
                let queued = alice
                    .local
                    .enqueue(
                        &alice.scope(),
                        "after-read",
                        ROOM,
                        &Message::Text {
                            body: "unread before clearing".into(),
                        },
                    )
                    .unwrap();
                alice.send_operation(queued).await.unwrap();
                let (batch, after) = {
                    let mut state = server.lock().unwrap();
                    state.actor = CAROL;
                    (
                        state.keys_sent.last().cloned().unwrap(),
                        state.crypto.events[1].clone(),
                    )
                };
                assert_eq!(deliver(&carol, &[batch]).await, 1);
                sync_group(&storage, "after-read", vec![], vec![after.clone()], vec![]).await;
                assert_eq!(unread(&carol).await["unread_count"], 1);
                let room = json!({"room_id":ROOM,"session_generation":1});
                assert_eq!(
                    carol.call("room.clear_local", &room).await.unwrap()["boundary_event_id"],
                    "$after-read"
                );
                drop(carol);
                drop(storage.close().await.unwrap());
                let (reopened, storage) =
                    stored_messaging(root.path(), &secrets, CAROL, "CAROL").await;
                sync_group(&storage, "resynced", vec![], vec![event, after], vec![]).await;
                assert_eq!(unread(&reopened).await["unread_count"], 0);
                assert_eq!(
                    reopened.call("room.timeline", &room).await.unwrap()["items"],
                    json!([])
                );
            },
        )
        .await;
}

async fn s3_inspect(fixture: &FixtureKeychain, input: &Input) -> Check<Value> {
    use matrix_sdk::ruma::serde::Raw;
    use matrix_sdk_crypto::{DecryptionSettings, MegolmError, TrustRequirement};

    require(input.profiles.len() == 1, "S3 probe requires one isolated profile")?;
    let storage = open(fixture, &input.profiles[0]).await?;
    let machine = storage.s3_fixture_machine().await.ok_or("missing SDK machine")?;
    machine.set_room_key_requests_enabled(false);
    let settings = DecryptionSettings {
        sender_device_trust_requirement: TrustRequirement::Untrusted,
    };
    let mut results = Vec::new();
    for check in &input.s3_events {
        let room = OwnedRoomId::try_from(check["room"].as_str().ok_or("missing room")?)
            .at("invalid S3 probe room")?;
        let event = &check["event"];
        require(event["type"] == "m.room.encrypted", "expected a real encrypted Matrix event")?;
        let raw = Raw::new(event).at("encode S3 ciphertext")?.cast_unchecked();
        let session = event["content"]["session_id"].as_str().ok_or("missing Megolm session")?;
        let key = machine
            .store()
            .get_inbound_group_session(&room, session)
            .await
            .at("lookup actual inbound Megolm session")?
            .is_some();
        let outcome = match machine.decrypt_room_event(&raw, &room, &settings).await {
            Ok(decrypted) => {
                let wire = decrypted.event.json().get();
                let clear: Value =
                    serde_json::from_str(wire).at("decode SDK plaintext")?;
                require(
                    clear["event_id"] == event["event_id"]
                        && (check["body"].is_null()
                            || clear["content"]["body"] == check["body"]
                            || (check["kind"] == "edit"
                                && clear.pointer("/content/m.new_content/body") == check.get("body"))),
                    "decrypted event ID or test marker differs",
                )?;
                require(
                    !input.s3_forbidden.iter().any(|marker| wire.contains(marker)),
                    "received ciphertext decrypted to restricted text",
                )?;
                match check["kind"].as_str() {
                    Some("reply") => require(
                        clear.pointer("/content/m.relates_to/m.in_reply_to/event_id") == check.get("target"),
                        "decrypted reply has a different target",
                    )?,
                    Some("edit") => require(
                        clear.pointer("/content/m.relates_to/rel_type").and_then(Value::as_str) == Some("m.replace")
                            && clear.pointer("/content/m.relates_to/event_id") == check.get("target"),
                        "decrypted replacement has a different relationship",
                    )?,
                    _ => {}
                }
                "decrypted"
            }
            Err(MegolmError::MissingRoomKey(_)) => "missing_key",
            Err(_) => return Err("SDK ciphertext check failed for a reason other than a missing key"),
        };
        results.push(json!({"state": outcome, "has_key": key}));
    }
    let mut trust = Vec::new();
    for peer in &input.s3_peers {
        let peer = UserId::parse(peer).at("parse SDK peer")?;
        let identity = machine.get_identity(&peer, None).await.at("read back SDK trust")?;
        trust.push(identity.is_some_and(|identity| identity.is_verified()));
    }
    drop(machine);
    drop(storage.close().await.at("close S3 SQLCipher profile")?);
    Ok(json!({"results": results, "trust": trust}))
}

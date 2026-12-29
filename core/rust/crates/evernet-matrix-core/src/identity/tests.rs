use std::{
    collections::BTreeMap,
    io::{BufRead, BufReader, Read, Write},
    net::{SocketAddr, TcpListener, TcpStream},
    sync::Mutex,
    thread,
};

use super::*;
use crate::{
    dispatch,
    secrets::{MemorySecretStore, SecretError},
    storage::rpc_profile_root,
};

const USER: &str = "@alice:example.test";
const PASSWORD: &str = "fixture-matrix-password";
const TOKEN: &str = "fixture-registration-token";
const MESSAGING_ROOM: &str = "!messages:example.test";
const MESSAGING_PEER: &str = "@bob:example.test";
const MESSAGE_FIXTURE_TEXT: &str = "fixture secret only inside Matrix event ciphertext";

async fn contact_account(
    root: &std::path::Path,
    device: &str,
    mxid: &str,
    server: &MatrixFixture,
) -> MatrixService {
    contact_account_at(
        root,
        device,
        mxid,
        format!("http://{}", server.address),
        Some(server),
    )
    .await
}

async fn contact_account_at(
    root: &std::path::Path,
    device: &str,
    mxid: &str,
    homeserver: String,
    server: Option<&MatrixFixture>,
) -> MatrixService {
    use matrix_sdk::{SessionMeta, SessionTokens, authentication::matrix::MatrixSession};

    let (mut service, _events) = session(root.to_owned(), device);
    let storage = MatrixStorage::open(
        service.profile().unwrap(),
        &homeserver,
        service.secrets().unwrap(),
    )
    .await
    .unwrap();
    storage
        .client()
        .restore_session(MatrixSession {
            meta: SessionMeta {
                user_id: matrix_sdk::ruma::UserId::parse(mxid).unwrap(),
                device_id: device.into(),
            },
            tokens: SessionTokens {
                access_token: format!("access-fixture-{device}"),
                refresh_token: None,
            },
        })
        .await
        .unwrap();
    storage
        .client()
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    if let Some(server) = server {
        let olm = storage.olm_machine().await.unwrap();
        let mut keys = std::mem::take(&mut server.state.lock().unwrap().contact_keys);
        add_contact_keys(&olm, &mut keys).await;
        server.state.lock().unwrap().contact_keys = keys;
    }
    let generation = service.runtime.start().await.unwrap();
    service.storage = Some(storage);
    let account = Arc::new(AccountIdentity {
        mxid: mxid.into(),
        device_id: device.into(),
        display_name: device.into(),
        homeserver_url: homeserver,
        is_first_device: true,
        session_generation: generation,
        backup_error: AtomicBool::new(false),
        needs_validation: AtomicBool::new(false),
    });
    let messaging = service.prepare_messaging(account).await.unwrap();
    service.start_messaging(messaging);
    service
}

pub(super) async fn add_contact_keys(
    olm: &matrix_sdk_crypto::OlmMachine,
    result: &mut Value,
) -> Value {
    use matrix_sdk_crypto::types::requests::AnyOutgoingRequest;

    let mxid = olm.user_id().as_str();
    let device = olm.device_id().as_str();
    let bootstrap = olm.bootstrap_cross_signing(false).await.unwrap();
    let signing = bootstrap.upload_signing_keys_req;
    let upload = bootstrap.upload_keys_req.unwrap();
    let AnyOutgoingRequest::KeysUpload(upload) = upload.request() else {
        panic!("expected device keys");
    };
    let mut keys = json!(upload.device_keys.as_ref().unwrap());
    let signatures = json!(bootstrap.upload_signatures_req.signed_keys);
    keys["signatures"][mxid].as_object_mut().unwrap().extend(
        signatures[mxid][device]["signatures"][mxid]
            .as_object()
            .unwrap()
            .clone(),
    );
    result["master_keys"][mxid] = json!(signing.master_key.unwrap());
    result["self_signing_keys"][mxid] = json!(signing.self_signing_key.unwrap());
    result["user_signing_keys"][mxid] = json!(signing.user_signing_key.unwrap());
    result["device_keys"][mxid] = json!({device: keys});
    json!({device: upload.one_time_keys})
}

#[tokio::test]
async fn contacts_require_independent_sdk_signature_upload_and_fresh_readback() {
    let server = MatrixFixture::start();
    server.state.lock().unwrap().room_admission = true;
    let root = rpc_profile_root();
    let bob_id = "@bob:example.test";
    let mut alice = contact_account(root.path(), "alice", USER, &server).await;
    let mut bob = contact_account(root.path(), "bob", bob_id, &server).await;
    let alice_generation = alice.account.as_ref().unwrap().session_generation;
    let bob_generation = bob.account.as_ref().unwrap().session_generation;
    let alice_card = rpc(
        &mut alice,
        "contact.card",
        json!({"session_generation":alice_generation}),
    )
    .await;
    let bob_card = rpc(
        &mut bob,
        "contact.card",
        json!({"session_generation":bob_generation}),
    )
    .await;
    let to_bob = json!({
        "session_generation": alice_generation,
        "contact":{"mxid":bob_id, "master_key_fingerprint":bob_card["result"]["fingerprint"]},
    });
    let to_alice = json!({
        "session_generation": bob_generation,
        "contact":{"mxid":USER, "master_key_fingerprint":alice_card["result"]["fingerprint"]},
    });
    async fn verified(service: &MatrixService, peer: &str) -> bool {
        service
            .client()
            .unwrap()
            .encryption()
            .get_user_identity(matrix_sdk::ruma::UserId::parse(peer).unwrap().as_ref())
            .await
            .unwrap()
            .is_some_and(|identity| identity.is_verified())
    }
    assert!(!verified(&alice, bob_id).await);
    assert!(!verified(&bob, USER).await);
    server.state.lock().unwrap().room_admission = false;
    assert_eq!(
        rpc(
            &mut alice,
            "contact.card",
            json!({"session_generation":alice_generation})
        )
        .await["error"]["code"],
        -32016
    );
    assert_eq!(
        rpc(&mut alice, "contact.verify", to_bob.clone()).await["error"]["code"],
        -32016
    );
    assert!(!verified(&alice, bob_id).await);
    assert!(server.state.lock().unwrap().contact_uploads.is_empty());
    server.state.lock().unwrap().room_admission = true;
    let mut wrong = to_bob.clone();
    wrong["contact"]["master_key_fingerprint"] = alice_card["result"]["fingerprint"].clone();
    assert_eq!(
        rpc(&mut alice, "contact.verify", wrong).await["error"]["code"],
        -32017
    );
    assert!(server.state.lock().unwrap().contact_uploads.is_empty());
    server.state.lock().unwrap().drop_contact_signature = true;
    assert_eq!(
        rpc(&mut alice, "contact.verify", to_bob.clone()).await["error"]["code"],
        -32017
    );
    assert!(!verified(&alice, bob_id).await);
    server.state.lock().unwrap().drop_contact_signature = false;
    assert_eq!(
        rpc(&mut alice, "contact.verify", to_bob).await["result"]["verified"],
        true
    );
    assert!(verified(&alice, bob_id).await);
    assert!(!verified(&bob, USER).await);
    assert_eq!(
        rpc(&mut bob, "contact.verify", to_alice).await["result"]["verified"],
        true
    );
    assert!(verified(&bob, USER).await);
    assert_eq!(
        server.state.lock().unwrap().contact_uploads,
        ["alice", "alice", "bob"]
    );
    alice.close().await.unwrap();
    bob.close().await.unwrap();
}

#[tokio::test]
async fn file_binding_requires_the_live_cross_signed_matrix_device_and_both_signatures() {
    use crate::matrix_transport::TEST_SERVER;
    use matrix_sdk_crypto::UserIdentity;

    let root = rpc_profile_root();
    let origin = "http://127.0.0.1:1";
    let mut alice = contact_account_at(root.path(), "alice", USER, origin.into(), None).await;
    let mut bob = contact_account_at(root.path(), "bob", MESSAGING_PEER, origin.into(), None).await;
    let spoofed_root = rpc_profile_root();
    let mut spoof = contact_account_at(
        spoofed_root.path(),
        "bob",
        MESSAGING_PEER,
        origin.into(),
        None,
    )
    .await;
    let olm = alice.storage().unwrap().olm_machine().await.unwrap();
    let mut keys = json!({"failures":{}});
    add_contact_keys(&olm, &mut keys).await;
    add_contact_keys(
        &bob.storage().unwrap().olm_machine().await.unwrap(),
        &mut keys,
    )
    .await;
    let mut forged_keys = json!({});
    add_contact_keys(
        &spoof.storage().unwrap().olm_machine().await.unwrap(),
        &mut forged_keys,
    )
    .await;
    let keys = Arc::new(Mutex::new(keys));
    let fixture = keys.clone();
    TEST_SERVER.scope(Box::new(move |request| {
        assert!(request.url().path().ends_with("/keys/query"));
        Ok((reqwest::StatusCode::OK, fixture.lock().unwrap().clone()))
    }), async {
    let sign = json!({"aud":"https://control.example.test","device_ref":"bob-ref","bound_at":1760000000});
    let mut binding = rpc(&mut bob, "file.sign_encryption_key_binding", sign.clone()).await["result"].clone();
    assert!(binding["device_age_pub"].is_string());
    binding["aud"] = sign["aud"].clone();
    assert_eq!(rpc(&mut alice, "file.verify_peer_device_binding", binding.clone()).await["error"]["code"], -32017);
    let peer = matrix_sdk::ruma::UserId::parse(MESSAGING_PEER).unwrap();
    let Some(UserIdentity::Other(peer)) = olm.get_identity(&peer, None).await.unwrap() else {
        panic!("peer Matrix root missing after key query");
    };
    let uploaded = json!(peer.verify().await.unwrap().signed_keys);
    keys.lock().unwrap()["master_keys"][MESSAGING_PEER] = uploaded[MESSAGING_PEER]
        .as_object().unwrap().values().next().unwrap().clone();
    let verified = rpc(&mut alice, "file.verify_peer_device_binding", binding.clone()).await;
    assert_eq!(verified["result"]["verified"], true, "{verified}");
    assert!(verified["result"]["master_key_fingerprint"].is_string());
    for field in ["business_signature","matrix_signature"] {
        let mut tampered = binding.clone();
        let signature = tampered[field].as_str().unwrap();
        let first = if signature.starts_with('A') { "B" } else { "A" };
        tampered[field] = json!(format!("{first}{}", &signature[1..]));
        assert_eq!(rpc(&mut alice, "file.verify_peer_device_binding", tampered).await["error"]["code"], -32017);
    }
    let mut forged_binding = rpc(&mut spoof, "file.sign_encryption_key_binding", sign).await["result"].clone();
    forged_binding["aud"] = binding["aud"].clone();
    keys.lock().unwrap()["device_keys"][MESSAGING_PEER]["bob"] =
        forged_keys["device_keys"][MESSAGING_PEER]["bob"].clone();
    assert_eq!(rpc(&mut alice, "file.verify_peer_device_binding", forged_binding).await["error"]["code"], -32017);
    }).await;
    drop(olm);
    spoof.close().await.unwrap();
    bob.close().await.unwrap();
    alice.close().await.unwrap();
}

pub(super) async fn fixture_ciphertext(
    sender: &matrix_sdk_crypto::OlmMachine,
    event_id: &str,
    content: Value,
) -> Value {
    use matrix_sdk::ruma::{UserId, events::room::history_visibility::HistoryVisibility, room_id};

    let room = room_id!("!messages:example.test");
    sender.discard_room_key(room).await.unwrap();
    let requests = sender
        .share_room_key(
            room,
            std::iter::empty::<&UserId>(),
            matrix_sdk_crypto::EncryptionSettings {
                history_visibility: HistoryVisibility::Joined,
                sharing_strategy: matrix_sdk_crypto::CollectStrategy::OnlyTrustedDevices,
                ..Default::default()
            },
        )
        .await
        .unwrap();
    assert!(requests.is_empty());
    let ciphertext = messaging::Messaging::encrypt_room_content(sender, room, "current", content)
        .await
        .unwrap();
    json!({"event_id":event_id,"sender":sender.user_id(),"type":"m.room.encrypted",
        "origin_server_ts":1, "content":ciphertext})
}

#[tokio::test]
async fn recovery_event_distinguishes_an_absent_room_key_from_invalid_ciphertext() {
    use matrix_sdk::ruma::{device_id, room_id, serde::Raw, user_id};
    use matrix_sdk_crypto::OlmMachine;

    let room = room_id!("!messages:example.test");
    let sender = OlmMachine::new(user_id!("@bob:example.test"), device_id!("writer")).await;
    let reader = OlmMachine::new(user_id!("@alice:example.test"), device_id!("reader")).await;
    let event = fixture_ciphertext(
        &sender,
        "$visible",
        json!({"msgtype":"m.text","body":MESSAGE_FIXTURE_TEXT}),
    )
    .await;
    let raw = Raw::new(&event).unwrap().cast_unchecked();
    assert!(!reader.is_room_key_available(&raw, room).await.unwrap());
    assert!(sender.is_room_key_available(&raw, room).await.unwrap());
    let mut malformed = event;
    malformed["content"]
        .as_object_mut()
        .unwrap()
        .remove("algorithm");
    let raw = Raw::new(&malformed).unwrap().cast_unchecked();
    assert!(reader.is_room_key_available(&raw, room).await.is_err());
}

#[test]
fn backup_session_id_is_a_single_path_segment() {
    let mut fixture = MessagingFixture::default();
    fixture.backup_sessions.insert("a/b+c".into(), json!({}));
    let response = fixture.respond(
        "GET",
        "/_matrix/client/v3/room_keys/keys/!messages:example.test/a%2Fb+c",
        "version=1",
        &Value::Null,
    );
    assert_eq!(response, Some(("200 OK", json!({}))));
    assert_eq!(fixture.downloaded_keys, ["a/b+c"]);
}

#[tokio::test]
async fn production_sync_counts_private_unread_and_restores_only_authorized_backups() {
    use matrix_sdk::ruma::room_id;
    use matrix_sdk_crypto::store::types::BackupDecryptionKey;

    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    {
        let mut state = server.state.lock().unwrap();
        state.room_admission = true;
        state.messaging = Some(MessagingFixture::default());
    }
    let mut second = contact_account(root.path(), "second", USER, &server).await;
    let mut viewer = contact_account(root.path(), "reader", USER, &server).await;
    let mut sender = contact_account(root.path(), "writer", MESSAGING_PEER, &server).await;
    let viewer_generation = viewer.account.as_ref().unwrap().session_generation;
    let second_generation = second.account.as_ref().unwrap().session_generation;
    let sender_generation = sender.account.as_ref().unwrap().session_generation;
    let card = rpc(
        &mut sender,
        "contact.card",
        json!({"session_generation":sender_generation}),
    )
    .await;
    assert_eq!(
        rpc(&mut viewer, "contact.verify", json!({
            "session_generation":viewer_generation,
            "contact":{"mxid":MESSAGING_PEER,"master_key_fingerprint":card["result"]["fingerprint"]},
        })).await["result"]["verified"],
        true
    );
    let room_params = json!({"session_generation":viewer_generation,"room_id":MESSAGING_ROOM});
    let list_params = json!({"session_generation":viewer_generation});
    let unread = async |viewer: &mut MatrixService| {
        let rooms = rpc(viewer, "rooms.list", list_params.clone()).await;
        assert_eq!(
            rooms["result"]["items"][0]["room_id"], MESSAGING_ROOM,
            "{rooms}"
        );
        rooms["result"]["items"][0]["unread"].clone()
    };
    let sync = async |viewer: &MatrixService| {
        let client = viewer.client().unwrap();
        let settings = crate::matrix_transport::sdk_sync_settings(client)
            .await
            .unwrap();
        Box::pin(client.sync_once(settings.timeout(Duration::ZERO)))
            .await
            .unwrap();
    };
    sync(&viewer).await;
    assert_eq!(unread(&mut viewer).await["unread_count"], 0);

    let olm = sender.storage().unwrap().olm_machine().await.unwrap();
    let body = json!({"msgtype":"m.text","body":MESSAGE_FIXTURE_TEXT});
    let absent = fixture_ciphertext(&olm, "$gap", body.clone()).await;
    let visible = fixture_ciphertext(&olm, "$visible", body).await;
    let recovery_key = BackupDecryptionKey::new();
    let public_key = recovery_key.megolm_v1_public_key();
    public_key.set_version("1".into());
    let encoded_public_key = public_key.to_base64();
    olm.backup_machine()
        .enable_backup_v1(public_key)
        .await
        .unwrap();
    let (_, backup) = olm.backup_machine().backup().await.unwrap().unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.backup = Some(json!({
            "algorithm":"m.megolm_backup.v1.curve25519-aes-sha2",
            "auth_data":{"public_key":encoded_public_key},
            "version":"1","count":2,"etag":"two",
        }));
        let messaging = state.messaging.as_mut().unwrap();
        messaging.events = vec![absent.clone(), visible.clone()];
        messaging.backup_sessions = backup.rooms[room_id!("!messages:example.test")]
            .sessions
            .iter()
            .map(|(session, key)| (session.clone(), json!(key)))
            .collect();
        assert_eq!(messaging.backup_sessions.len(), 2);
    }
    sync(&viewer).await;
    let mut restore = room_params.clone();
    restore["event_id"] = json!("$visible");
    let without_recovery_key = rpc(&mut viewer, "room.restore_local", restore.clone()).await;
    assert_eq!(
        without_recovery_key["result"]["key_recovery"], "missing_recovery_key",
        "{without_recovery_key}"
    );
    assert_eq!(
        without_recovery_key["result"]["ciphertext_status"],
        "present_undecryptable"
    );
    let viewer_olm = viewer.storage().unwrap().olm_machine().await.unwrap();
    viewer_olm
        .backup_machine()
        .save_decryption_key(Some(recovery_key), Some("1".into()))
        .await
        .unwrap();
    restore["event_id"] = json!("$gap");
    let gap = rpc(&mut viewer, "room.restore_local", restore.clone()).await;
    assert_eq!(gap["result"]["ciphertext_status"], "absent_or_redacted");
    assert!(gap["result"]["key_recovery"].is_null());
    assert!(
        server
            .state
            .lock()
            .unwrap()
            .messaging
            .as_ref()
            .unwrap()
            .downloaded_keys
            .is_empty()
    );
    restore["event_id"] = json!("$visible");
    let restored = rpc(&mut viewer, "room.restore_local", restore).await;
    assert_eq!(
        restored["result"]["key_recovery"], "restored_from_backup",
        "{restored}"
    );
    assert_eq!(restored["result"]["ciphertext_status"], "present_decrypted");
    assert_eq!(
        server
            .state
            .lock()
            .unwrap()
            .messaging
            .as_ref()
            .unwrap()
            .downloaded_keys,
        [visible["content"]["session_id"].as_str().unwrap()]
    );
    let timeline = rpc(&mut viewer, "room.timeline", room_params.clone()).await;
    assert_eq!(timeline["result"]["items"].as_array().unwrap().len(), 1);
    assert_eq!(timeline["result"]["items"][0]["text"], MESSAGE_FIXTURE_TEXT);
    assert_eq!(unread(&mut viewer).await["unread_count"], 1);

    let cleared = rpc(&mut viewer, "room.clear_local", room_params.clone()).await;
    assert_eq!(cleared["result"]["boundary_event_id"], "$visible");
    sync(&viewer).await;
    assert_eq!(unread(&mut viewer).await["unread_count"], 0);
    assert_eq!(
        rpc(&mut viewer, "room.timeline", room_params.clone()).await["result"]["items"],
        json!([])
    );
    let restored = rpc(&mut viewer, "room.restore_local", room_params.clone()).await;
    assert_eq!(restored["result"]["items"].as_array().unwrap().len(), 1);
    assert_eq!(unread(&mut viewer).await["unread_count"], 1);
    let marked = rpc(&mut second, "room.read_markers", json!({
        "session_generation":second_generation,"room_id":MESSAGING_ROOM,"m.read.private":"$visible",
    })).await;
    assert_eq!(marked["result"]["unread_count"], 0);
    assert_eq!(unread(&mut viewer).await["unread_count"], 1);
    sync(&viewer).await;
    assert_eq!(
        unread(&mut viewer).await,
        json!({"unread_count":0,"last_read_event_id":"$visible"})
    );
    assert_eq!(server.state.lock().unwrap().other_presence_syncs, 0);

    let path = viewer.storage().unwrap().profile().store_directory();
    drop(viewer_olm);
    drop(olm);
    let scan = || {
        for entry in std::fs::read_dir(&path).unwrap() {
            let entry = entry.unwrap();
            if entry.file_type().unwrap().is_file() {
                let bytes = std::fs::read(entry.path()).unwrap();
                assert!(
                    !bytes
                        .windows(MESSAGE_FIXTURE_TEXT.len())
                        .any(|window| window == MESSAGE_FIXTURE_TEXT.as_bytes())
                );
            }
        }
    };
    scan();
    viewer.close().await.unwrap();
    scan();
    second.close().await.unwrap();
    sender.close().await.unwrap();
}

#[tokio::test]
async fn file_stdio_session_roundtrips_max_snapshot_and_bounds_expanded_replies() {
    use std::process::{Command, Stdio};

    const CHILD: &str = "EVERNET_TEST_FILE_STDIO";
    if std::env::var_os(CHILD).is_some() {
        let directory = rpc_profile_root();
        let mut service = contact_account_at(
            directory.path(),
            "reader",
            USER,
            "http://127.0.0.1:1".into(),
            None,
        )
        .await;
        let mut output = std::io::stdout().lock();
        for line in std::io::stdin().lock().split(b'\n') {
            let input = line.unwrap();
            assert!(input.len() < crate::MAX_FRAME_BYTES as usize);
            let reply = dispatch(&mut service, &input).await;
            let frame = crate::encode_response(reply.response.unwrap());
            output.write_all(&frame).unwrap();
            output.flush().unwrap();
            if reply.shutdown {
                break;
            }
        }
        service.close().await.unwrap();
        return;
    }

    let mut child = Command::new(std::env::current_exe().unwrap())
        .args(["--exact","identity::tests::file_stdio_session_roundtrips_max_snapshot_and_bounds_expanded_replies",
            "--format","terse","--nocapture"])
        .env(CHILD,"1").stdin(Stdio::piped()).stdout(Stdio::piped()).spawn().unwrap();
    let stdout = child.stdout.take().unwrap();
    let (sender, replies) = std::sync::mpsc::channel();
    thread::spawn(move || {
        for line in BufReader::new(stdout).lines() {
            let line = line.unwrap();
            if line.starts_with('{') {
                sender.send(line).unwrap();
            }
        }
    });
    let mut exchange = |request: Value| {
        let frame = format!("{request}\n");
        assert!(frame.len() <= crate::MAX_FRAME_BYTES as usize);
        child
            .stdin
            .as_mut()
            .unwrap()
            .write_all(frame.as_bytes())
            .unwrap();
        let line = replies.recv_timeout(Duration::from_secs(5)).unwrap();
        assert!(line.len() < crate::MAX_FRAME_BYTES as usize);
        serde_json::from_str::<Value>(&line).unwrap()
    };
    let state = json!({"stream":"visitor","cursor":"18446744073709551615","snapshot_cursor":"8",
        "head_cursor":"18446744073709551615","snapshot":{"marker":"x".repeat(192*1024-13)}});
    assert_eq!(state["snapshot"].to_string().len(), 192 * 1024);
    let mut put =
        json!({"jsonrpc":"2.0","id":2,"method":"file.put_revocation_state","params":state});
    assert_eq!(exchange(put.clone())["result"]["ok"], true);
    put["params"]["snapshot"]["marker"] = json!("x".repeat(192 * 1024 - 12));
    assert_eq!(exchange(put)["error"]["code"], -32602);
    let get = json!({"jsonrpc":"2.0","id":3,"method":"file.get_revocation_state","params":{"stream":"visitor"}});
    let reply = exchange(get.clone());
    assert_eq!(reply["result"]["cursor"], state["cursor"]);
    assert!(reply["result"]["snapshot"] == state["snapshot"]);
    assert_eq!(exchange(json!([get, get]))["error"]["code"], -32010);
    assert_eq!(exchange(get)["result"]["snapshot_cursor"], "8");
    assert_eq!(
        exchange(json!({"jsonrpc":"2.0","id":4,"method":"system.shutdown"}))["result"]["shutdown"],
        true
    );
    assert!(child.wait().unwrap().success());
}

#[tokio::test]
async fn production_timeline_small_attachment_page_continues_and_hides_revoked_key() {
    use super::files::ATTACHMENT_TYPE;
    use matrix_sdk::ruma::serde::{Base64, base64::UrlSafe};

    let root = rpc_profile_root();
    let mut viewer = contact_account_at(
        root.path(),
        "reader",
        USER,
        "http://127.0.0.1:1".into(),
        None,
    )
    .await;
    let generation = viewer.account.as_ref().unwrap().session_generation;
    let olm = viewer.storage().unwrap().olm_machine().await.unwrap();
    let content_id = "ab".repeat(32);
    let encoded = |bytes| Base64::<UrlSafe, Vec<u8>>::new(bytes).encode();
    let payload = json!({
        "media_kind":"image","filename":"photo.jpg","mime_type":"image/jpeg","plaintext_size":30,
        "plaintext_sha256":"01".repeat(32),"ciphertext_size":150,"content_id":content_id,
        "source_id":"photo-source","source_secret":encoded(vec![47;32]),"age_key":encoded(vec![23;32]),
        "thumbnail":encoded(vec![42;24*1024]),
    });
    let old = fixture_ciphertext(
        &olm,
        "$old",
        json!({"msgtype":"m.text","body":"older ".repeat(50)}),
    )
    .await;
    let image = fixture_ciphertext(
        &olm,
        "$image",
        json!({
            "msgtype":ATTACHMENT_TYPE,"body":"photo.jpg",ATTACHMENT_TYPE:payload,
        }),
    )
    .await;
    let mut keys = json!({"failures":{}});
    add_contact_keys(&olm, &mut keys).await;
    let mut events = (0..15).map(|position| json!({
        "type":"m.room.member","event_id":format!("$filtered-{position}"),"content":{"body":"z".repeat(46_000)},
    })).collect::<Vec<_>>();
    events.extend([old, image]);
    let fixture = Arc::new(Mutex::new(MessagingFixture {
        events,
        ..Default::default()
    }));
    let server_fixture = fixture.clone();
    crate::matrix_transport::TEST_SERVER.scope(Box::new(move |request| {
        let url = request.url();
        if url.path().ends_with("/keys/query") {
            return Ok((reqwest::StatusCode::OK,keys.clone()));
        }
        let (_, response) = server_fixture.lock().unwrap().respond(
            request.method().as_str(),url.path(),url.query().unwrap_or_default(),&Value::Null,
        ).unwrap();
        Ok((reqwest::StatusCode::OK,response))
    }), async {
    viewer.messaging.as_ref().unwrap().file_peer_device(olm.user_id(), olm.device_id()).await.unwrap();
    let mut action = payload.clone();
    action["kind"] = json!("attachment");
    let enqueue = json!({
        "session_generation": generation, "operation_id":"attachment-op",
        "room_id": MESSAGING_ROOM, "action": action,
    });
    for _ in 0..2 {
        let result = rpc(&mut viewer, "message.enqueue", enqueue.clone()).await;
        assert_eq!(result["result"]["txn_id"], "attachment-op", "{result}");
        assert!(result["result"]["action"].get("age_key").is_none());
    }
    let local = viewer.storage().unwrap().shared_local();
    let scope = crate::local::Scope { mxid:USER, device:"reader" };
    local.prepare(&scope, "attachment-op", &crate::local::Prepared {
        generation:"current".into(),trust_digest:"fixture".into(),ciphertext:json!({}),
    }).unwrap();
    local.confirm(&scope, "attachment-op", MESSAGING_ROOM, "$image").unwrap();
    let edit = rpc(&mut viewer, "message.enqueue", json!({
        "session_generation":generation, "operation_id":"edit-attachment", "room_id":MESSAGING_ROOM,
        "action":{"kind":"edit", "target_event_id":"$image","text":"replacement"},
    })).await;
    assert_eq!(edit["error"]["code"], -32018);
    let query = json!({"session_generation":generation,"room_id":MESSAGING_ROOM,"max_bytes":720,"limit":24,"include_attachments":true});
    let page = rpc(&mut viewer,"room.timeline",query.clone()).await;
    let items = page["result"]["items"].as_array().expect("attachment page");
    assert_eq!(items.len(),1,"item kinds and sizes: {:?}", items.iter().map(|item| (
        &item["kind"],serde_json::to_vec(item).unwrap().len(),
    )).collect::<Vec<_>>());
    assert_eq!(items[0]["attachment"]["filename"],"photo.jpg");
    assert!(items[0]["attachment"].get("thumbnail").is_none());
    assert_eq!(items[0]["attachment_placeholder"],true);
    assert_eq!(items[0]["operation_id"],"attachment-op");
    assert!(serde_json::to_vec(items).unwrap().len() <= 720);
    let mut next = query.clone();
    next["cursor"] = page["result"]["next_cursor"].clone();
    let tail = rpc(&mut viewer,"room.timeline",next).await;
    assert_eq!(tail["result"]["items"][0]["event_id"],"$old");
    assert!(tail["result"]["next_cursor"].is_string());
    assert_eq!(
        &fixture.lock().unwrap().page_requests[..4],
        &[(None,24),(None,12),(Some(16),24),(Some(16),12)]
    );
    let mut last = query.clone();
    last["cursor"] = tail["result"]["next_cursor"].clone();
    let last = rpc(&mut viewer,"room.timeline",last).await;
    assert_eq!(last["result"]["items"],json!([]));
    assert!(last["result"]["next_cursor"].is_null());
    let data = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,"max_bytes":256,"include_attachments":true,
    })).await;
    assert_eq!(data["result"]["items"][0]["kind"],"attachment");
    assert!(data["result"]["next_cursor"].is_string());
    let mut legacy = json!({"session_generation":generation,"room_id":MESSAGING_ROOM,"limit":1});
    let first = rpc(&mut viewer,"room.timeline",legacy.clone()).await;
    let item = &first["result"]["items"][0];
    assert_eq!(item["kind"],"message");
    assert_eq!(item["edited"],false);
    assert!(item["text"].is_string());
    assert!(item.get("attachment").is_none());
    legacy["cursor"] = first["result"]["next_cursor"].clone();
    let second = rpc(&mut viewer,"room.timeline",legacy).await;
    assert_eq!(second["result"]["items"][0]["event_id"],"$old");
    let mixed = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,"include_attachments":true,
    })).await;
    assert_eq!(mixed["result"]["items"][0]["attachment"]["thumbnail"],payload["thumbnail"]);
    assert_eq!(mixed["result"]["items"][1]["event_id"],"$old");
    let legacy_mixed = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,
    })).await;
    assert_eq!(legacy_mixed["result"]["items"][0]["kind"],"message");
    assert_eq!(legacy_mixed["result"]["items"][1]["event_id"],"$old");
    let mut long = payload.clone();
    long["filename"] = json!("文".repeat(85));
    let event_id = format!("${}", "z".repeat(254));
    let large = fixture_ciphertext(&olm, &event_id, json!({
        "msgtype":ATTACHMENT_TYPE, "body":long["filename"], ATTACHMENT_TYPE:long,
    })).await;
    fixture.lock().unwrap().events.push(large);
    let mut tiny = json!({"session_generation":generation,"room_id":MESSAGING_ROOM,
        "include_attachments":true,"max_bytes":256});
    let first = rpc(&mut viewer,"room.timeline",tiny.clone()).await;
    assert!(serde_json::to_vec(&first["result"]["items"]).unwrap().len() <= 256);
    assert_eq!(first["result"]["items"][0]["attachment"]["media_kind"],"image");
    assert_eq!(first["result"]["items"][0]["event_id_sha256"],
        encoded(crate::storage::sha256(event_id.as_bytes()).unwrap().to_vec()));
    tiny["cursor"] = first["result"]["next_cursor"].clone();
    assert!(tiny["cursor"].is_string());
    let second = rpc(&mut viewer,"room.timeline",tiny).await;
    assert_eq!(second["result"]["items"][0]["event_id"],"$image");
    let other_id = format!("${}", "y".repeat(254));
    let other = fixture_ciphertext(&olm, &other_id, json!({
        "msgtype":ATTACHMENT_TYPE, "body":payload["filename"], ATTACHMENT_TYPE:payload,
    })).await;
    fixture.lock().unwrap().events.push(other);
    let mut legacy = json!({"session_generation":generation,"room_id":MESSAGING_ROOM,
        "max_bytes":256,"limit":1});
    let start = fixture.lock().unwrap().page_requests.len();
    for _ in 0..2 {
        let page = rpc(&mut viewer,"room.timeline",legacy.clone()).await;
        assert_eq!(page["result"]["items"],json!([]));
        let cursor = &page["result"]["next_cursor"];
        assert!(cursor.is_string());
        assert_ne!(cursor,&legacy["cursor"]);
        legacy["cursor"] = cursor.clone();
    }
    let next = rpc(&mut viewer,"room.timeline",legacy).await;
    assert_eq!(next["result"]["items"],json!([{
        "event_id":"$image","sender_mxid":USER,"timestamp_ms":1,"operation_id":"attachment-op",
        "kind":"message","text":"[附件]","edited":false
    }]));
    assert!(serde_json::to_vec(&next["result"]["items"]).unwrap().len() <= 256);
    assert_eq!(&fixture.lock().unwrap().page_requests[start..],
        &[(None,1),(Some(18),1),(Some(17),1)]);
    let combined = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,"max_bytes":256,"limit":3,
    })).await;
    assert_eq!(combined["result"]["items"],next["result"]["items"]);
    assert!(combined["result"]["next_cursor"].is_string());
    let wide = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,"max_bytes":512,"limit":2,
    })).await;
    assert_eq!(wide["result"]["items"][0]["event_id"],other_id);
    assert_eq!(wide["result"]["items"].as_array().unwrap().len(),1);
    assert!(wide["result"]["next_cursor"].is_string());
    let resumed = rpc(&mut viewer,"room.timeline",json!({
        "session_generation":generation,"room_id":MESSAGING_ROOM,"max_bytes":512,"limit":1,
        "cursor":wide["result"]["next_cursor"],
    })).await;
    assert_eq!(resumed["result"]["items"][0]["event_id"],event_id);
    fixture.lock().unwrap().events.pop();
    fixture.lock().unwrap().events.pop();
    assert_eq!(rpc(&mut viewer, "file.revoke_key", json!({
        "resource_ref":"chat:photo-source","source_id":"photo-source","content_id":content_id,
    })).await["result"]["revoked"],true);
    let after = rpc(&mut viewer,"room.timeline",query).await;
    assert_eq!(after["result"]["items"][0]["revoked"],true);
    assert!(after["result"]["items"][0]["attachment"].get("age_key").is_none());
    assert!(after["result"]["items"][0]["attachment"].get("source_secret").is_none());
    }).await;
    drop(olm);
    viewer.close().await.unwrap();
}

#[tokio::test]
async fn production_http_shrinks_oversized_timeline_and_restore_from_original_cursor() {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let mut viewer = contact_account(root.path(), "reader", USER, &server).await;
    let generation = viewer.account.as_ref().unwrap().session_generation;
    let olm = viewer.storage().unwrap().olm_machine().await.unwrap();
    let body = "x".repeat(8192);
    let event = fixture_ciphertext(
        &olm,
        "$edit",
        json!({
            "msgtype":"m.text","body":format!("* {body}"),
            "m.new_content":{"msgtype":"m.text","body":body},
            "m.relates_to":{"rel_type":"m.replace","event_id":"$original"},
        }),
    )
    .await;
    let mut events = (0..24)
        .map(|index| {
            let mut event = event.clone();
            event["event_id"] = json!(format!("$edit-{index}"));
            event["unsigned"]["redacted_because"] = json!({"event_id":"$redaction"});
            event
        })
        .collect::<Vec<_>>();
    assert!(serde_json::to_vec(&events).unwrap().len() > 512 * 1024);
    events.push(json!({"event_id":"$head","type":"m.room.member"}));
    server.state.lock().unwrap().messaging = Some(MessagingFixture {
        events,
        ..Default::default()
    });
    let head = rpc(
        &mut viewer,
        "room.timeline",
        json!({
            "session_generation":generation,"room_id":MESSAGING_ROOM,"limit":1,
        }),
    )
    .await;
    let cursor = head["result"]["next_cursor"].clone();
    assert!(cursor.is_string(), "{head}");
    let query = json!({"session_generation":generation,"room_id":MESSAGING_ROOM,"limit":24,"cursor":cursor});
    let page = rpc(&mut viewer, "room.timeline", query.clone()).await;
    assert_eq!(
        page["result"]["items"].as_array().unwrap().len(),
        12,
        "{page}"
    );
    assert_eq!(page["result"]["items"][0]["event_id"], "$edit-23");
    assert!(page["result"]["next_cursor"].is_string());
    let restored = rpc(&mut viewer, "room.restore_local", query).await;
    assert_eq!(restored["result"]["items"][0]["event_id"], "$edit-23");
    assert!(restored["result"]["next_cursor"].is_string());
    {
        let state = server.state.lock().unwrap();
        let requests = &state.messaging.as_ref().unwrap().page_requests;
        assert_eq!(
            &requests[..5],
            &[
                (None, 1),
                (Some(24), 24),
                (Some(24), 12),
                (Some(24), 24),
                (Some(24), 12)
            ]
        );
        assert!(
            requests[5..]
                .iter()
                .all(|(from, limit)| *from == Some(24) && *limit < 12)
        );
    }
    drop(olm);
    viewer.close().await.unwrap();
}

#[tokio::test]
async fn restore_reports_unavailable_secure_storage_before_a_profile_error() {
    let root = tempfile::tempdir().unwrap();
    let unusable_data_dir = root.path().join("unusable");
    std::fs::write(&unusable_data_dir, b"fixture").unwrap();
    let (output, _events) = mpsc::channel(1);
    let mut service = MatrixService::new(
        output,
        "default".to_owned(),
        Some(unusable_data_dir),
        Err(UNSUPPORTED_STORAGE),
    );
    let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["error"]["code"], -32011);
}

struct ReadOnlyKeychainFixture {
    error: Option<i32>,
    queried: Arc<AtomicBool>,
}

impl SecretStore for ReadOnlyKeychainFixture {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        assert!(!account.starts_with("profile:"), "queried a Profile secret");
        assert!(
            !self.queried.swap(true, Ordering::Relaxed),
            "queried the Keychain more than once"
        );
        match self.error {
            Some(code) => Err(SecretError::Keychain(code)),
            None => Ok(None),
        }
    }

    fn set_secret(&self, _account: &str, _value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        panic!("unexpected Keychain write")
    }

    fn delete_secret(&self, _account: &str) -> Result<(), SecretError> {
        panic!("unexpected Keychain deletion")
    }
}

#[tokio::test]
async fn restore_checks_keychain_on_directory_failure_but_preserves_lock_errors() {
    let root = tempfile::tempdir().unwrap();
    let unavailable = root.path().join("unusable");
    std::fs::write(&unavailable, b"fixture").unwrap();
    let _locked = Profile::open(root.path(), "locked").unwrap();
    let bad_lock = root.path().join("profiles/bad-lock/.profile.lock");
    std::fs::create_dir_all(&bad_lock).unwrap();

    let (output, _events) = mpsc::channel(1);
    for (data_dir, profile_id, status, expected, should_query) in [
        (unavailable.as_path(), "default", Some(-25291), -32011, true),
        (unavailable.as_path(), "default", None, -32003, true),
        (unavailable.as_path(), "default", Some(-25308), -32022, true),
        (root.path(), "locked", None, -32003, false),
        (root.path(), "locked", Some(-25291), -32003, false),
        (root.path(), "bad-lock", Some(-25291), -32003, false),
    ] {
        let queried = Arc::new(AtomicBool::new(false));
        let secrets = ReadOnlyKeychainFixture {
            error: status,
            queried: queried.clone(),
        };
        let mut service = MatrixService::new(
            output.clone(),
            profile_id.into(),
            Some(data_dir.to_owned()),
            Ok(Box::new(secrets)),
        );
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(
            restored["error"]["code"], expected,
            "Profile {profile_id}, Keychain status {status:?}"
        );
        assert_eq!(
            queried.load(Ordering::Relaxed),
            should_query,
            "Profile {profile_id}, Keychain status {status:?}"
        );
    }
}

#[tokio::test]
async fn restore_distinguishes_unavailable_keychain_from_profile_and_session_errors() {
    const SESSION: &str = "profile:default:matrix-session";
    const DB_KEY: &str = "profile:default:db-key";
    let root = tempfile::tempdir().unwrap();
    let profile = Profile::open(root.path(), "default").unwrap();
    profile
        .save_metadata(&crate::profile::ProfileMetadata {
            profile_id: "default".into(),
            homeserver_url: "http://127.0.0.1:1".into(),
            mxid: USER.into(),
            device_id: "A".into(),
        })
        .unwrap();
    let saved = FailingSecretStore::default();
    profile
        .save_session(
            &saved,
            &crate::secrets::MatrixSession {
                access_token: Zeroizing::new("access-fixture-A".into()),
                refresh_token: None,
                user_id: USER.into(),
                device_id: "A".into(),
            },
        )
        .unwrap();
    drop(profile);

    let unusable_data_dir = root.path().join("unusable");
    std::fs::write(&unusable_data_dir, b"fixture").unwrap();
    let invalid_session = MemorySecretStore::default();
    invalid_session
        .set_secret(SESSION, &Zeroizing::new(b"not a session".to_vec()))
        .unwrap();
    let (output, _events) = mpsc::channel(1);
    for (name, data_dir, secrets, expected) in [
        (
            "session read",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((SESSION, -25291)),
                ..saved.clone()
            }) as Box<dyn SecretStore>,
            -32011,
        ),
        (
            "database key read",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((DB_KEY, -25291)),
                ..saved.clone()
            }),
            -32011,
        ),
        (
            "errSecInteractionNotAllowed",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((SESSION, -25308)),
                ..saved.clone()
            }),
            -32022,
        ),
        (
            "errSecAuthFailed",
            root.path(),
            Box::new(FailingSecretStore {
                read_error: Some((DB_KEY, -25293)),
                ..saved
            }),
            -32022,
        ),
        (
            "invalid saved session",
            root.path(),
            Box::new(invalid_session),
            -32003,
        ),
        (
            "unusable Profile directory",
            &unusable_data_dir,
            Box::new(MemorySecretStore::default()),
            -32003,
        ),
    ] {
        let mut service = MatrixService::new(
            output.clone(),
            "default".into(),
            Some(data_dir.to_owned()),
            Ok(secrets),
        );
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(restored["error"]["code"], expected, "{name}");
    }
}

#[tokio::test]
async fn register_drives_token_then_dummy_login_keeps_the_existing_identity_and_restore_keeps_the_device()
 {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (mut first, mut events) = session(root.path().to_owned(), "first");
    let (mut second, _events) = session(root.path().to_owned(), "second");
    let homeserver = format!("http://{}", server.address);

    let probe = rpc(
        &mut first,
        "auth.probe_homeserver",
        json!({"homeserverUrl": homeserver}),
    )
    .await;
    assert_eq!(
        probe["result"],
        json!({
            "registrationMode": "token",
            "uiaaStages": [["m.login.registration_token", "m.login.dummy"]],
        })
    );
    server.state.lock().unwrap().accept_incomplete_probe = true;
    let probe = rpc(
        &mut first,
        "auth.probe_homeserver",
        json!({"homeserverUrl": homeserver}),
    )
    .await;
    assert_eq!(probe["error"]["code"], UNSUPPORTED_AUTH.0);
    let mut credentials = json!({
        "username": "alice", "password": PASSWORD, "homeserverUrl": homeserver,
    });
    let missing = rpc(&mut first, "auth.register", credentials.clone()).await;
    assert_eq!(missing["error"]["code"], REGISTRATION_TOKEN_REQUIRED.0);
    credentials["registrationToken"] = json!(TOKEN);
    let first_login = rpc(&mut first, "auth.register", credentials.clone()).await;
    let account = &first_login["result"];
    assert_eq!(account["deviceId"], "A", "{first_login}");
    assert_eq!(account["isFirstDevice"], true);
    assert_eq!(account["crossSigningReady"], true);
    let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
    assert_eq!(event["method"], "event.session_changed");
    assert!(event.get("id").is_none());
    assert_eq!(event["params"]["deviceId"], "A");
    assert!(!event.to_string().contains(PASSWORD));
    assert!(!event.to_string().contains(TOKEN));
    assert!(!event.to_string().contains("access-fixture-A"));
    let first_keys = server.state.lock().unwrap().signing_keys.clone();

    let login = rpc(&mut second, "auth.login", credentials).await;
    let new_account = &login["result"];
    assert_eq!(new_account["deviceId"], "B", "{login}");
    let logged_in = second.storage().unwrap().olm_machine().await.unwrap();
    assert!(logged_in.are_room_key_requests_enabled());
    assert!(!logged_in.is_room_key_forwarding_enabled());
    drop(logged_in);
    assert_eq!(new_account["isFirstDevice"], false);
    assert_eq!(new_account["verificationState"], "unverified");
    assert_eq!(new_account["backupState"], "disabled");
    {
        let mut state = server.state.lock().unwrap();
        assert_eq!(
            state.registrations,
            [
                "probe",
                "probe",
                "",
                "",
                "m.login.registration_token",
                "m.login.dummy",
            ]
        );
        assert_eq!(state.signing_uploads, 1);
        assert_eq!(state.signing_keys, first_keys);
        state.backup = Some(json!({
            "algorithm": "m.megolm_backup.v1.curve25519-aes-sha2",
            "auth_data": {"public_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
            "version": "1", "etag": "empty", "count": 0,
        }));
    }
    assert_eq!(
        rpc(&mut second, "session.status", Value::Null).await["result"]["backupState"],
        "incomplete"
    );

    first.close().await.unwrap();
    server.state.lock().unwrap().whoami_unavailable = true;
    let unavailable = rpc(&mut first, "auth.restore_session", Value::Null).await;
    assert_eq!(unavailable["result"]["deviceId"], "A", "{unavailable}");
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    server.state.lock().unwrap().whoami_unavailable = false;
    let restored = rpc(&mut first, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["result"]["deviceId"], "A", "{restored}");
    let resumed = first.storage().unwrap().olm_machine().await.unwrap();
    assert!(resumed.are_room_key_requests_enabled());
    assert!(!resumed.is_room_key_forwarding_enabled());
    drop(resumed);
    assert_eq!(restored["result"]["isFirstDevice"], true);
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    assert!(rpc(&mut first, "devices.list", Value::Null).await["result"].is_array());
    first.close().await.unwrap();
    server.state.lock().unwrap().whoami_disconnected = true;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "A"
    );
    server.state.lock().unwrap().whoami_disconnected = false;
    server.state.lock().unwrap().soft_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    assert!(
        first
            .profile()
            .unwrap()
            .load_session(first.secrets().unwrap())
            .unwrap()
            .is_some()
    );
    server.state.lock().unwrap().soft_logout = false;
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "A"
    );

    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "A", "password": PASSWORD})
        )
        .await["error"]["code"],
        -32602
    );
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": "wrong"})
        )
        .await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(server.state.lock().unwrap().deleted_devices.is_empty());
    for (password, expected) in [("wrong", json!(AUTH_ERROR.0)), (PASSWORD, Value::Null)] {
        let reply = rpc(
            &mut first,
            "devices.confirm_password",
            json!({"deviceId": "B", "password": password}),
        )
        .await;
        assert_eq!(reply["error"]["code"], expected);
        assert!(server.state.lock().unwrap().deleted_devices.is_empty());
    }
    server.state.lock().unwrap().skip_delete_uiaa = true;
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": PASSWORD})
        )
        .await["error"]["code"],
        UNSUPPORTED_AUTH.0
    );
    assert!(server.state.lock().unwrap().deleted_devices.is_empty());
    {
        let mut state = server.state.lock().unwrap();
        state.skip_delete_uiaa = false;
        state.cache_delete_uiaa = true;
    }
    assert_eq!(
        rpc(
            &mut first,
            "devices.delete",
            json!({"deviceId": "B", "password": PASSWORD})
        )
        .await["error"]["code"],
        UNSUPPORTED_AUTH.0
    );
    {
        let mut state = server.state.lock().unwrap();
        assert!(state.target_deletion_auth.is_empty());
        state.skip_delete_uiaa = false;
        state.cache_delete_uiaa = false;
    }
    let devices = rpc(
        &mut first,
        "devices.delete",
        json!({"deviceId": "B", "password": PASSWORD}),
    )
    .await;
    assert_eq!(devices["result"].as_array().unwrap().len(), 1, "{devices}");
    assert_eq!(devices["result"][0]["deviceId"], "A");
    {
        let state = server.state.lock().unwrap();
        assert_eq!(state.deleted_devices, ["B"]);
        assert_eq!(state.target_deletion_auth, ["m.login.password"]);
        assert_eq!(state.login_attempts, 1);
        assert_eq!(state.logout_attempts, 0);
    }

    let status = rpc(&mut first, "session.status", Value::Null).await;
    let retry = json!({"deviceId":"C", "sessionGeneration":status["result"]["sessionGeneration"]});
    assert_eq!(
        rpc(&mut first, "devices.retry_delete", retry.clone()).await["error"]["code"],
        AUTH_ERROR.0
    );
    {
        let mut state = server.state.lock().unwrap();
        assert_eq!(state.deleted_devices, ["B"]);
        state.skip_delete_uiaa = true;
    }
    let mut stale = retry.clone();
    stale["sessionGeneration"] = json!(0);
    assert_eq!(
        rpc(&mut first, "devices.retry_delete", stale).await["error"]["code"],
        NO_SESSION.0
    );
    assert!(rpc(&mut first, "devices.retry_delete", retry).await["result"].is_array());
    {
        let state = server.state.lock().unwrap();
        assert_eq!(state.deleted_devices, ["B", "C"]);
        assert_eq!(state.target_deletion_auth, ["m.login.password", "", ""]);
    }

    server.state.lock().unwrap().reject_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["error"]["code"],
        MATRIX_ERROR.0
    );
    assert_eq!(
        rpc(&mut first, "session.status", Value::Null).await["result"]["deviceId"],
        "A"
    );
    server.state.lock().unwrap().soft_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["error"]["code"],
        AUTH_ERROR.0
    );
    assert!(root.path().join("profiles/first/matrix-store").is_dir());
    server.state.lock().unwrap().soft_logout = false;
    server.state.lock().unwrap().reject_logout = false;
    server.state.lock().unwrap().revoked_logout = true;
    assert_eq!(
        rpc(&mut first, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert!(!root.path().join("profiles/first/matrix-store").exists());
    for suffix in ["db-key", "matrix-session"] {
        assert!(
            first
                .secrets()
                .unwrap()
                .get_secret(&format!("profile:first:{suffix}"))
                .unwrap()
                .is_none()
        );
    }
    assert_eq!(
        rpc(&mut first, "auth.restore_session", Value::Null).await["result"],
        Value::Null
    );
    assert!(root.path().join("profiles/second/matrix-store").is_dir());
    second.close().await.unwrap();
}

#[tokio::test]
async fn offline_and_soft_logout_sync_keep_the_profile() {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (mut service, _events) = session(root.path().to_owned(), "first");
    register_fixture_device(&mut service, server.address).await;
    service.close().await.unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.whoami_disconnected = true;
        state.sync_disconnected = true;
    }
    let initial = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(initial["result"]["deviceId"], "A");
    for mode in ["disconnected", "wrong_status", "soft_logout"] {
        {
            let mut state = server.state.lock().unwrap();
            state.sync_disconnected = mode == "disconnected";
            state.sync_rejection = match mode {
                "wrong_status" => Some((
                    "403 Forbidden",
                    json!({"errcode":"M_UNKNOWN_TOKEN","error":"fixture non-401"}),
                )),
                "soft_logout" => Some((
                    "401 Unauthorized",
                    json!({"errcode":"M_UNKNOWN_TOKEN","error":"expired","soft_logout":true}),
                )),
                _ => None,
            };
            state.rejected_syncs = 0;
        }
        tokio::time::timeout(Duration::from_secs(10), async {
            while server.state.lock().unwrap().rejected_syncs == 0 {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap_or_else(|_| panic!("no sync request in {mode} mode"));
        assert!(
            tokio::time::timeout(
                Duration::from_millis(200),
                service.wait_for_session_cleanup()
            )
            .await
            .is_err(),
            "{mode} scheduled persistent cleanup"
        );
        assert_eq!(
            rpc(&mut service, "session.status", Value::Null).await["result"]["deviceId"],
            "A"
        );
        assert!(root.path().join("profiles/first/matrix-store").is_dir());
    }
    service.close().await.unwrap();
    let offline_syncs = server.state.lock().unwrap();
    assert!(offline_syncs.offline_syncs > 0);
    assert_eq!(offline_syncs.other_presence_syncs, 0);
    drop(offline_syncs);
    let profile = service.profile().unwrap();
    assert!(!profile.logout_pending().unwrap());
    assert!(
        profile
            .load_session(service.secrets().unwrap())
            .unwrap()
            .is_some()
    );
}

#[derive(Clone, Default)]
struct FailingSecretStore {
    inner: Arc<MemorySecretStore>,
    locked: Arc<AtomicBool>,
    read_error: Option<(&'static str, i32)>,
    failing: Arc<AtomicBool>,
    delete_error: Option<i32>,
}

impl SecretStore for FailingSecretStore {
    fn get_secret(&self, account: &str) -> Result<Option<Zeroizing<Vec<u8>>>, SecretError> {
        if account.ends_with(":matrix-session")
            && self.locked.load(Ordering::Relaxed)
            && self.inner.get_secret(account)?.is_some()
        {
            return Err(SecretError::KeyringLocked);
        }
        if let Some((failed_account, code)) = self.read_error
            && account == failed_account
        {
            return Err(SecretError::Keychain(code));
        }
        self.inner.get_secret(account)
    }

    fn set_secret(&self, account: &str, value: &Zeroizing<Vec<u8>>) -> Result<(), SecretError> {
        if account.ends_with(":matrix-session") && self.locked.load(Ordering::Relaxed) {
            return Err(SecretError::KeyringLocked);
        }
        self.inner.set_secret(account, value)
    }

    fn delete_secret(&self, account: &str) -> Result<(), SecretError> {
        if self.locked.load(Ordering::Relaxed) {
            return Err(SecretError::KeyringLocked);
        }
        if self.failing.load(Ordering::Relaxed) {
            return Err(SecretError::Keychain(self.delete_error.unwrap_or(-25291)));
        }
        self.inner.delete_secret(account)
    }
}

#[tokio::test]
async fn locked_session_save_retries_registration_without_logout() {
    locked_registration(false).await;
}

#[tokio::test]
async fn locked_session_save_allows_explicit_logout() {
    locked_registration(true).await;
}

async fn locked_registration(sign_out: bool) {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let secrets = FailingSecretStore::default();
    let (sender, _events) = mpsc::channel(128);
    let mut service = MatrixService::new(
        sender,
        "first".into(),
        Some(root.path().to_owned()),
        Ok(Box::new(secrets.clone())),
    );
    secrets.locked.store(true, Ordering::Relaxed);
    let credentials = json!({"homeserverUrl":format!("http://{}",server.address),"username":"alice","password":PASSWORD,"registrationToken":TOKEN});
    let reply = rpc(&mut service, "auth.register", credentials.clone()).await;
    assert_eq!(reply["error"]["code"], -32022);
    assert_eq!(server.state.lock().unwrap().logout_attempts, 0);
    assert!(
        root.path()
            .join("profiles/first/profile-meta.json")
            .is_file()
    );
    fn check_files(dir: &std::path::Path) {
        for entry in std::fs::read_dir(dir).unwrap() {
            let path = entry.unwrap().path();
            if path.is_dir() {
                check_files(&path);
            } else if path.is_file() {
                // Windows rejects even an EOF read on the active, empty lock file.
                #[cfg(windows)]
                if path.ends_with(".profile.lock") {
                    assert_eq!(path.metadata().unwrap().len(), 0);
                    continue;
                }
                let bytes = std::fs::read(&path)
                    .unwrap_or_else(|error| panic!("audit {:?}: {error}", path.file_name()));
                for marker in [PASSWORD, TOKEN, "access-fixture-A"] {
                    assert!(!bytes.windows(marker.len()).any(|w| w == marker.as_bytes()));
                }
            }
        }
    }
    check_files(root.path());
    assert!(
        secrets
            .get_secret("profile:first:db-key")
            .unwrap()
            .is_some()
    );
    assert!(
        secrets
            .get_secret("profile:first:matrix-session")
            .unwrap()
            .is_none()
    );
    assert_eq!(
        rpc(&mut service, "session.status", Value::Null).await["result"],
        Value::Null
    );
    assert_eq!(
        rpc(&mut service, "auth.login", credentials).await["error"]["code"],
        -32009
    );
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null).await["error"]["code"],
        -32022
    );
    secrets.locked.store(false, Ordering::Relaxed);
    if sign_out {
        let reply = rpc(&mut service, "auth.logout", Value::Null).await;
        assert_eq!(reply["result"]["loggedOut"], true);
        assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
        assert_eq!(
            rpc(&mut service, "auth.restore_session", Value::Null)
                .await
                .get("result"),
            Some(&Value::Null)
        );
        assert!(
            secrets
                .get_secret("profile:first:db-key")
                .unwrap()
                .is_none()
        );
        return;
    }
    let retry = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(retry["result"]["deviceId"], "A");
    assert_eq!(retry["result"]["isFirstDevice"], true);
    service.close().await.unwrap();
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "A"
    );
    assert_eq!(server.state.lock().unwrap().logout_attempts, 0);
    service.close().await.unwrap();
}

#[tokio::test]
async fn unlock_retries_failed_messaging_start() {
    use matrix_sdk::{
        ThreadingSupport, config::StoreConfig, cross_process_lock::CrossProcessLockConfig,
    };
    use matrix_sdk_base::{BaseClient, DmRoomDefinition};

    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let secrets = FailingSecretStore::default();
    let (sender, _events) = mpsc::channel(128);
    let mut service = MatrixService::new(
        sender,
        "first".into(),
        Some(root.path().to_owned()),
        Ok(Box::new(secrets.clone())),
    );
    secrets.locked.store(true, Ordering::Relaxed);
    let credentials = json!({
        "homeserverUrl": format!("http://{}", server.address),
        "username": "alice", "password": PASSWORD, "registrationToken": TOKEN,
    });
    assert_eq!(
        rpc(&mut service, "auth.register", credentials).await["error"]["code"],
        -32022
    );
    secrets.locked.store(false, Ordering::Relaxed);

    // Keep the authenticated client intact but make its messaging Olm machine
    // unavailable for exactly one activation attempt.
    let mut base = BaseClient::new(
        StoreConfig::new(CrossProcessLockConfig::multi_process("main")),
        ThreadingSupport::Disabled,
        DmRoomDefinition::MatrixSpec,
    );
    service
        .storage
        .as_mut()
        .unwrap()
        .test_swap_base_client(&mut base);
    let failed = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(failed["error"]["code"], -32006);
    let status = rpc(&mut service, "session.status", Value::Null).await;
    service
        .storage
        .as_mut()
        .unwrap()
        .test_swap_base_client(&mut base);
    let syncs = server.state.lock().unwrap().offline_syncs;
    let retry = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(retry["result"]["deviceId"], "A");
    let generation = retry["result"]["sessionGeneration"].as_u64().unwrap();
    let messages = rpc(
        &mut service,
        "message.list",
        json!({
            "session_generation": generation, "room_id": MESSAGING_ROOM,
        }),
    )
    .await;
    assert_eq!(
        messages["result"]["session_generation"], generation,
        "{messages}"
    );
    assert_eq!(status.get("result"), Some(&Value::Null));
    tokio::time::timeout(Duration::from_secs(5), async {
        while server.state.lock().unwrap().offline_syncs == syncs {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("session sync did not restart");
    assert_eq!(server.state.lock().unwrap().logout_attempts, 0);
    service.close().await.unwrap();
}

#[tokio::test]
async fn cold_restore_ignores_abandoned_profile_and_secret_writes() {
    let root = rpc_profile_root();
    let secrets = FailingSecretStore::default();
    let (sender, _events) = mpsc::channel(128);
    let start = || {
        MatrixService::new(
            sender.clone(),
            "first".into(),
            Some(root.path().to_owned()),
            Ok(Box::new(secrets.clone())),
        )
    };
    let server = MatrixFixture::start();
    let mut service = start();
    register_fixture_device(&mut service, server.address).await;
    service.close().await.unwrap();
    drop(service);

    let profile = root.path().join("profiles/first");
    let vault = root.path().join("secrets");
    std::fs::create_dir_all(&vault).unwrap();
    std::fs::write(profile.join(".profile.lock"), []).unwrap();
    std::fs::write(profile.join(".tmpABC123"), b"{").unwrap();
    std::fs::write(vault.join(".tmpDEF456"), [0xff]).unwrap();

    let lock = crate::profile::Profile::open(root.path(), "first").unwrap();
    let mut restarted = start();
    let ping = rpc(&mut restarted, "system.ping", Value::Null).await;
    assert_eq!(ping["result"]["pong"], true);
    let caps = rpc(&mut restarted, "system.capabilities", Value::Null).await;
    assert_eq!(caps["result"]["ipcProtocolVersion"], "0.2.0");
    let busy = rpc(&mut restarted, "auth.restore_session", Value::Null).await;
    assert_eq!(busy["error"]["code"], -32003);
    drop(lock);

    let restored = rpc(&mut restarted, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["result"]["deviceId"], "A", "{restored}");
    restarted.close().await.unwrap();
}

#[tokio::test]
async fn locked_cold_restore_allows_durable_explicit_logout() {
    cold_restore_logout(true).await;
}

#[tokio::test]
async fn cold_restore_logs_out_remotely_if_unlocked_before_confirmation() {
    cold_restore_logout(false).await;
}

async fn cold_restore_logout(still_locked: bool) {
    let root = rpc_profile_root();
    let secrets = FailingSecretStore::default();
    let (sender, _events) = mpsc::channel(128);
    let start = || {
        MatrixService::new(
            sender.clone(),
            "first".into(),
            Some(root.path().to_owned()),
            Ok(Box::new(secrets.clone())),
        )
    };
    let mut service = start();
    let server = MatrixFixture::start();
    let credentials = json!({"homeserverUrl":format!("http://{}",server.address),"username":"alice","password":PASSWORD,"registrationToken":TOKEN});
    assert_eq!(
        rpc(&mut service, "auth.register", credentials).await["result"]["deviceId"],
        "A"
    );
    service.close().await.unwrap();
    drop(service);

    secrets.locked.store(true, Ordering::Relaxed);
    let mut service = start();
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null).await["error"]["code"],
        -32022
    );
    let marker = root.path().join("profiles/first/.logout-pending");
    assert!(!marker.exists());
    secrets.locked.store(still_locked, Ordering::Relaxed);
    let reply = rpc(&mut service, "auth.logout", Value::Null).await;
    if still_locked {
        assert_eq!(reply["error"]["code"], -32014);
        assert!(marker.exists());
    } else {
        assert_eq!(reply["result"]["loggedOut"], true);
        assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
    }
    drop(service);

    secrets.locked.store(false, Ordering::Relaxed);
    let mut service = start();
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null)
            .await
            .get("result"),
        Some(&Value::Null)
    );
    assert!(!marker.exists());
    for key in ["profile:first:matrix-session", "profile:first:db-key"] {
        assert!(secrets.get_secret(key).unwrap().is_none());
    }
}

#[tokio::test]
async fn locked_logout_cleanup_reports_keyring_state_until_retry() {
    let root = rpc_profile_root();
    let secrets = FailingSecretStore::default();
    let (sender, _events) = mpsc::channel(128);
    let mut service = MatrixService::new(
        sender,
        "first".into(),
        Some(root.path().to_owned()),
        Ok(Box::new(secrets.clone())),
    );
    service.profile().unwrap().mark_logout_pending().unwrap();
    secrets.locked.store(true, Ordering::Relaxed);
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null).await["error"]["code"],
        -32022
    );
    secrets.locked.store(false, Ordering::Relaxed);
    secrets.failing.store(true, Ordering::Relaxed);
    assert_eq!(
        rpc(&mut service, "auth.logout", Value::Null).await["error"]["code"],
        -32011
    );
    secrets.failing.store(false, Ordering::Relaxed);
    assert_eq!(
        rpc(&mut service, "auth.restore_session", Value::Null)
            .await
            .get("result"),
        Some(&Value::Null)
    );
    assert!(!service.profile().unwrap().logout_pending().unwrap());
}

#[tokio::test]
async fn active_logout_cleanup_excludes_other_owners() {
    pending_cleanup_excludes_other_owners(false).await;
}

#[tokio::test]
async fn recovered_logout_cleanup_excludes_other_owners() {
    pending_cleanup_excludes_other_owners(true).await;
}

async fn pending_cleanup_excludes_other_owners(recover_marker: bool) {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let secrets = FailingSecretStore {
        delete_error: Some(-1),
        ..Default::default()
    };
    let (sender, mut events) = mpsc::channel(128);
    let open = || {
        MatrixService::new(
            sender.clone(),
            "first".to_owned(),
            Some(root.path().to_owned()),
            Ok(Box::new(secrets.clone())),
        )
    };
    let mut old = open();
    register_fixture_device(&mut old, server.address).await;
    secrets.failing.store(true, Ordering::Relaxed);
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["error"]["code"],
        -32014
    );
    let ended = std::iter::from_fn(|| events.try_recv().ok())
        .map(|frame| serde_json::from_slice::<Value>(&frame).unwrap())
        .find(|event| event["params"]["loggedOut"] == true)
        .unwrap();
    assert_eq!(ended["params"]["cleanupPending"], true);
    if recover_marker {
        drop(old);
        old = open();
        assert_eq!(
            rpc(&mut old, "auth.restore_session", Value::Null).await["error"]["code"],
            -32014
        );
    }
    for _ in 0..2 {
        assert_eq!(
            rpc(&mut old, "auth.logout", Value::Null).await["error"]["code"],
            -32014
        );
    }

    secrets.failing.store(false, Ordering::Relaxed);
    let mut next = open();
    let credentials = json!({
        "homeserverUrl": format!("http://{}", server.address),
        "username": "alice",
        "password": PASSWORD,
    });
    let attempted = rpc(&mut next, "auth.login", credentials.clone()).await;
    if attempted["result"]["deviceId"] == "B" {
        next.close().await.unwrap();
        let _ = rpc(&mut old, "auth.logout", Value::Null).await;
        let reopened = rpc(&mut next, "auth.restore_session", Value::Null).await;
        assert_eq!(
            reopened["result"]["deviceId"], "B",
            "old owner erased the new session (recover_marker={recover_marker})"
        );
    }
    assert_eq!(attempted["error"]["code"], STORAGE_ERROR.0);
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
    assert_eq!(
        rpc(&mut next, "auth.login", credentials).await["result"]["deviceId"],
        "B"
    );
    next.close().await.unwrap();
    assert_eq!(
        rpc(&mut old, "auth.logout", Value::Null).await["result"]["loggedOut"],
        true
    );
    assert_eq!(
        rpc(&mut next, "auth.restore_session", Value::Null).await["result"]["deviceId"],
        "B"
    );
    next.close().await.unwrap();
}

#[tokio::test]
async fn permanent_revocation_cannot_wait_forever_for_a_full_output_queue() {
    revocation_under_output_pressure(false).await;
}

#[tokio::test]
async fn permanent_revocation_delivers_when_the_output_queue_drains() {
    revocation_under_output_pressure(true).await;
}

#[tokio::test]
async fn active_logout_stops_a_batch_when_the_output_queue_stays_full() {
    active_logout_under_output_pressure(false).await;
}

#[tokio::test]
async fn active_logout_delivers_the_notification_and_batch_when_reading_resumes() {
    active_logout_under_output_pressure(true).await;
}

async fn active_logout_under_output_pressure(resume_reading: bool) {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (sender, mut events) = mpsc::channel(16);
    let mut service = MatrixService::new(
        sender.clone(),
        "first".to_owned(),
        Some(root.path().to_owned()),
        Ok(Box::new(MemorySecretStore::default())),
    );
    register_fixture_device(&mut service, server.address).await;
    let status = rpc(&mut service, "session.status", Value::Null).await;
    let generation = &status["result"]["sessionGeneration"];
    while events.try_recv().is_ok() {}
    while sender.try_send(Zeroizing::new(Vec::new())).is_ok() {}
    assert_eq!(sender.capacity(), 0);
    let next = if resume_reading {
        json!({"jsonrpc":"2.0","id":2,"method":"session.status"})
    } else {
        json!({"jsonrpc":"2.0","id":2,"method":"auth.login","params":{
            "homeserverUrl": format!("http://{}", server.address),
            "username": "alice", "password": PASSWORD,
        }})
    };
    let batch = Zeroizing::new(
        serde_json::to_vec(&json!([{"jsonrpc":"2.0","id":1,"method":"auth.logout"}, next]))
            .unwrap(),
    );
    let store = root.path().join("profiles/first/matrix-store");
    let release_output = async {
        if resume_reading {
            while store.exists() {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
            assert!(events.recv().await.unwrap().is_empty());
        }
    };
    let dispatched = tokio::time::timeout(Duration::from_secs(2), async {
        tokio::join!(dispatch(&mut service, &batch), release_output).0
    })
    .await;
    assert_eq!(server.state.lock().unwrap().logout_attempts, 1);
    assert!(!store.exists());
    let dispatched = dispatched.expect("auth.logout remained blocked on event enqueue");
    if resume_reading {
        let frame = std::iter::from_fn(|| events.try_recv().ok())
            .find(|frame| !frame.is_empty())
            .expect("auth.logout lost the termination notification");
        let event: Value = serde_json::from_slice(&frame).unwrap();
        assert_eq!(event["method"], "event.session_changed");
        assert_eq!(&event["params"]["sessionGeneration"], generation);
        assert_eq!(event["params"]["loggedOut"], true);
        assert_eq!(event["params"]["cleanupPending"], false);
        assert_eq!(
            dispatched.response.unwrap(),
            json!([
                {"jsonrpc":"2.0","id":1,"result":{"loggedOut":true}},
                {"jsonrpc":"2.0","id":2,"result":null},
            ])
        );
    } else {
        assert!(dispatched.response.is_none());
        assert_eq!(server.state.lock().unwrap().login_attempts, 0);
    }
    service.close().await.unwrap();
}

async fn revocation_under_output_pressure(resume_reading: bool) {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (sender, mut events) = mpsc::channel(16);
    let mut service = MatrixService::new(
        sender.clone(),
        "first".to_owned(),
        Some(root.path().to_owned()),
        Ok(Box::new(MemorySecretStore::default())),
    );
    register_fixture_device(&mut service, server.address).await;
    service.close().await.unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.whoami_disconnected = true;
        state.sync_rejection = Some((
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
        ));
    }
    let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
    let generation = restored["result"]["sessionGeneration"].as_u64().unwrap();
    let rejected =
        tokio::time::timeout(Duration::from_secs(10), service.wait_for_session_cleanup())
            .await
            .unwrap();
    assert_eq!(rejected, Some(generation));
    while events.try_recv().is_ok() {}
    while sender.try_send(Zeroizing::new(Vec::new())).is_ok() {}
    assert_eq!(sender.capacity(), 0);

    let store = root.path().join("profiles/first/matrix-store");
    let release_output = async {
        if resume_reading {
            while store.exists() {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
            assert!(events.recv().await.unwrap().is_empty());
        }
    };
    let cleanup = tokio::time::timeout(Duration::from_secs(2), async {
        let (cleanup, ()) = tokio::join!(service.handle_session_cleanup(rejected), release_output);
        cleanup
    })
    .await;
    assert!(
        !store.exists(),
        "revocation did not reach the event enqueue after cleaning the Profile"
    );
    let cleanup = cleanup.expect("revocation remained blocked on event enqueue");
    if resume_reading {
        cleanup.unwrap();
        let frame = std::iter::from_fn(|| events.try_recv().ok())
            .find(|frame| !frame.is_empty())
            .expect("revocation notification was lost under backpressure");
        let event: Value = serde_json::from_slice(&frame).unwrap();
        assert_eq!(event["method"], "event.session_changed");
        assert_eq!(event["params"]["sessionGeneration"], generation);
        assert_eq!(event["params"]["loggedOut"], true);
    } else {
        assert_eq!(cleanup, Err(SessionCleanupError::OutputStalled));
    }
    service.close().await.unwrap();
}

#[tokio::test]
async fn permanent_sync_revocation_retries_cleanup_and_survives_close() {
    for restart in [false, true] {
        let server = MatrixFixture::start();
        let root = rpc_profile_root();
        let secrets = FailingSecretStore::default();
        let (sender, mut events) = mpsc::channel(128);
        let open = || {
            MatrixService::new(
                sender.clone(),
                "first".to_owned(),
                Some(root.path().to_owned()),
                Ok(Box::new(secrets.clone())),
            )
        };
        let mut service = open();
        register_fixture_device(&mut service, server.address).await;
        service.close().await.unwrap();
        {
            let mut state = server.state.lock().unwrap();
            state.whoami_disconnected = true;
            state.sync_rejection = Some((
                "401 Unauthorized",
                json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
            ));
        }
        let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
        assert_eq!(restored["result"]["deviceId"], "A");
        let generation = restored["result"]["sessionGeneration"].as_u64().unwrap();
        secrets.failing.store(true, Ordering::Relaxed);
        let rejected =
            tokio::time::timeout(Duration::from_secs(10), service.wait_for_session_cleanup())
                .await
                .unwrap();
        assert_eq!(rejected, Some(generation));
        assert_eq!(
            service.handle_session_cleanup(rejected).await,
            Err(SessionCleanupError::Profile(UNSUPPORTED_STORAGE))
        );
        let ended = tokio::time::timeout(Duration::from_secs(5), async {
            loop {
                let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
                if event["params"]["loggedOut"] == true {
                    return event;
                }
            }
        })
        .await
        .unwrap();
        assert_eq!(ended["method"], "event.session_changed");
        assert_eq!(ended["params"]["sessionGeneration"], generation);
        assert_eq!(ended["params"]["cleanupPending"], true);
        assert_eq!(
            rpc(&mut service, "session.status", Value::Null).await["result"],
            Value::Null
        );
        assert!(root.path().join("profiles/first/.logout-pending").is_file());
        assert!(
            secrets
                .get_secret("profile:first:matrix-session")
                .unwrap()
                .is_some()
        );

        if restart {
            assert_eq!(service.close().await, Err(UNSUPPORTED_STORAGE));
            drop(service);
            service = open();
            let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
            assert_eq!(restored["error"]["code"], -32011);
            assert_eq!(
                rpc(&mut service, "session.status", Value::Null).await["result"],
                Value::Null
            );
        }
        secrets.failing.store(false, Ordering::Relaxed);
        let retry =
            tokio::time::timeout(Duration::from_secs(3), service.wait_for_session_cleanup())
                .await
                .unwrap();
        assert_eq!(retry, None);
        service.handle_session_cleanup(retry).await.unwrap();
        let profile = service.profile().unwrap();
        assert!(!profile.logout_pending().unwrap());
        assert!(!profile.store_directory().exists());
        assert!(profile.load_metadata().unwrap().is_none());
        assert!(profile.load_session(&secrets).unwrap().is_none());
        assert!(
            secrets
                .get_secret("profile:first:db-key")
                .unwrap()
                .is_none()
        );
        drop(profile);

        if !restart {
            assert_eq!(
                rpc(&mut service, "auth.logout", Value::Null).await["result"]["loggedOut"],
                true
            );
            assert_eq!(server.state.lock().unwrap().logout_attempts, 0);
            server.state.lock().unwrap().sync_rejection = None;
            let logged_in = rpc(
                &mut service,
                "auth.login",
                json!({"homeserverUrl":format!("http://{}", server.address),"username":"alice","password":PASSWORD}),
            )
            .await;
            assert_eq!(logged_in["result"]["deviceId"], "B");
            service
                .handle_session_cleanup(Some(generation))
                .await
                .unwrap();
            assert_eq!(
                rpc(&mut service, "session.status", Value::Null).await["result"]["deviceId"],
                "B"
            );
        }
        service.close().await.unwrap();
    }
}

async fn register_fixture_device(service: &mut MatrixService, address: SocketAddr) {
    let result = rpc(
        service,
        "auth.register",
        json!({"homeserverUrl":format!("http://{address}"),"username":"alice","password":PASSWORD,"registrationToken":TOKEN}),
    )
    .await;
    assert_eq!(result["result"]["deviceId"], "A", "{result}");
}

#[test]
fn fixture_replays_unacknowledged_device_requests_after_a_cancelled_sync() {
    let mut state = FixtureState::default();
    let request = json!({
        "type":"m.room_key_request","sender":USER,"content":{"request_id":"legacy-request"}
    });
    state.to_device.insert("B".into(), vec![request.clone()]);
    let cancelled = response("GET", "/sync", "since=prior", "B", Value::Null, &mut state).1;
    assert_eq!(cancelled["to_device"]["events"], json!([request]));
    let restored = response("GET", "/sync", "since=prior", "B", Value::Null, &mut state).1;
    assert_eq!(restored["to_device"]["events"], json!([request]));
    let since = format!(
        "set_presence=offline&since={}",
        restored["next_batch"].as_str().unwrap()
    );
    let other = response("GET", "/sync", &since, "OTHER", Value::Null, &mut state).1;
    assert_eq!(other["to_device"]["events"], json!([]));
    assert_eq!(state.to_device["B"], [request]);
    let late = json!({"type":"m.room_key_request","sender":USER,"content":{"request_id":"later"}});
    state.to_device.get_mut("B").unwrap().push(late.clone());
    let next = response("GET", "/sync", &since, "B", Value::Null, &mut state).1;
    assert_eq!(next["to_device"]["events"], json!([late]));
    let since = format!("since={}", next["next_batch"].as_str().unwrap());
    let done = response("GET", "/sync", &since, "B", Value::Null, &mut state).1;
    assert_eq!(done["to_device"]["events"], json!([]));
}

#[cfg(unix)]
#[tokio::test]
async fn login_and_restore_answer_legacy_requests_through_the_production_sync_loop() {
    use matrix_sdk::ruma::{
        TransactionId,
        api::{
            IncomingResponseExt,
            client::{keys::get_keys, sync::sync_events},
        },
        device_id,
        exports::http,
        room_id,
        serde::Raw,
        user_id,
    };
    use matrix_sdk_crypto::{CollectStrategy, EncryptionSettings, OlmMachine};
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (mut service, _events) = session(root.path().to_owned(), "legacy");
    let login=rpc(&mut service,"auth.login",json!({
        "username":"alice","password":PASSWORD,"homeserverUrl":format!("http://{}",server.address),
    })).await;
    assert_eq!(login["result"]["deviceId"], "B", "{login}");
    await_verified(&mut service).await;
    let room = room_id!("!legacy:example.test");
    let store = service.storage().unwrap();
    let sync = json!({"next_batch":"legacy-state","rooms":{"join":{room.as_str():{
        "state":{"events":[
            {"type":"m.room.create","state_key":"","event_id":"$create","sender":USER,
             "origin_server_ts":1,"content":{"creator":USER,"m.federate":true}},
            {"type":"m.room.member","state_key":USER,"event_id":"$join","sender":USER,
             "origin_server_ts":2,"content":{"membership":"join"}}
        ]}
    }}}});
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
    let origin = store.olm_machine().await.unwrap();
    origin
        .share_room_key(
            room,
            std::iter::once(origin.user_id()),
            EncryptionSettings {
                sharing_strategy: CollectStrategy::OnlyTrustedDevices,
                ..Default::default()
            },
        )
        .await
        .unwrap();
    let encrypted = origin
        .encrypt_room_event_raw(
            room,
            "m.room.message",
            &Raw::new(&json!({"msgtype":"m.text","body":"own old event"}))
                .unwrap()
                .cast_unchecked(),
        )
        .await
        .unwrap();
    let session_id = encrypted.content.deserialize_as::<Value>().unwrap()["session_id"].clone();
    let target = OlmMachine::new(user_id!("@alice:example.test"), device_id!("OTHER")).await;
    let (_, upload) = target.upload_device_keys().await.unwrap().unwrap();
    let keys = {
        let mut state = server.state.lock().unwrap();
        state
            .device_keys
            .insert("OTHER".into(), json!(upload.device_keys.unwrap()));
        state.claim =
            Some(json!({"failures":{},"one_time_keys":{USER:{"OTHER":upload.one_time_keys}}}));
        response("POST", "/keys/query", "", "B", json!({}), &mut state).1
    };
    let keys = get_keys::v3::Response::try_from_http_response(http::Response::new(
        serde_json::to_vec(&keys).unwrap().as_slice(),
    ))
    .unwrap();
    origin
        .mark_request_as_sent(&TransactionId::new(), &keys)
        .await
        .unwrap();
    let device = origin
        .get_device(origin.user_id(), target.device_id(), None)
        .await
        .unwrap()
        .unwrap();
    let signed = json!(device.verify().await.unwrap().signed_keys);
    drop(device);
    drop(origin);
    service.close().await.unwrap();
    {
        let mut state = server.state.lock().unwrap();
        state.device_keys.get_mut("OTHER").unwrap()["signatures"][USER]
            .as_object_mut()
            .unwrap()
            .extend(
                signed[USER]["OTHER"]["signatures"][USER]
                    .as_object()
                    .unwrap()
                    .clone(),
            );
        state.to_device.entry("B".into()).or_default().push(json!({
            "type":"m.room_key_request","sender":USER,"content":{
                "request_id":"legacy-request","action":"request","requesting_device_id":"OTHER",
                "body":{"room_id":room,"algorithm":"m.megolm.v1.aes-sha2","session_id":session_id}
            }
        }));
    }
    let restored = rpc(&mut service, "auth.restore_session", Value::Null).await;
    assert_eq!(restored["result"]["deviceId"], "B", "{restored}");
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            if server
                .state
                .lock()
                .unwrap()
                .to_device
                .get("OTHER")
                .is_some_and(|events| {
                    events.iter().any(|event| {
                        event["type"] == "m.room.encrypted"
                            && event["content"]["algorithm"] == "m.olm.v1.curve25519-aes-sha2"
                    })
                })
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
    })
    .await
    .expect("legacy Olm response was not delivered");
    service.close().await.unwrap();
}

#[tokio::test]
async fn sdk_transports_sas_and_encrypts_single_key_recovery_through_matrix_endpoints() {
    let server = MatrixFixture::start();
    let root = rpc_profile_root();
    let (mut first, mut first_events) = session(root.path().to_owned(), "first");
    let (mut second, mut second_events) = session(root.path().to_owned(), "second");
    let credentials = json!({
        "username": "alice", "password": PASSWORD, "registrationToken": TOKEN,
        "homeserverUrl": format!("http://{}", server.address),
    });
    let first_login = rpc(&mut first, "auth.register", credentials.clone()).await;
    assert_eq!(first_login["result"]["deviceId"], "A", "{first_login}");
    await_verified(&mut first).await;
    let setup = rpc(&mut first, "recovery.setup", Value::Null).await;
    assert_eq!(
        setup["result"].as_object().map(|fields| fields.len()),
        Some(1),
        "{setup}"
    );
    let claim = json!({"revealToken": setup["result"]["revealToken"]});
    let key_response = rpc(&mut first, "recovery.claim_one_time_key", claim.clone()).await;
    let original_key = Zeroizing::new(
        key_response["result"]["recoveryKey"]
            .as_str()
            .unwrap()
            .to_owned(),
    );
    assert_eq!(
        rpc(&mut first, "recovery.claim_one_time_key", claim).await["error"]["code"],
        REVEAL_ERROR.0
    );
    assert_eq!(
        rpc(&mut first, "session.status", Value::Null).await["result"]["backupState"],
        "enabled"
    );
    {
        let state = server.state.lock().unwrap();
        assert!(state.backup.is_some());
        assert!(state.account_data["m.cross_signing.master"]["encrypted"].is_object());
        assert!(
            !state
                .account_data
                .values()
                .any(|value| value.to_string().contains(original_key.as_str()))
        );
    }
    let master = server.state.lock().unwrap().signing_keys["master_key"].clone();
    assert!(master.is_object());
    let rotated = rpc(&mut first, "recovery.reset_key", Value::Null).await;
    assert_eq!(
        server.state.lock().unwrap().signing_keys["master_key"],
        master
    );
    let claimed = rpc(
        &mut first,
        "recovery.claim_one_time_key",
        json!({
            "revealToken": rotated["result"]["revealToken"],
        }),
    )
    .await;
    let key = Zeroizing::new(
        claimed["result"]["recoveryKey"]
            .as_str()
            .unwrap()
            .to_owned(),
    );
    assert_ne!(key.as_str(), original_key.as_str());

    assert_eq!(
        rpc(&mut second, "auth.login", credentials).await["result"]["verificationState"],
        "unverified"
    );
    assert_eq!(
        rpc(&mut second, "recovery.reset_key", Value::Null).await["error"]["code"],
        VERIFICATION_ERROR.0
    );
    tokio::time::timeout(Duration::from_secs(5), async {
        let client = first.client().unwrap();
        loop {
            if client
                .encryption()
                .get_device(client.user_id().unwrap(), "B".into())
                .await
                .unwrap()
                .is_some()
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
    })
    .await
    .expect("device A did not sync the new device B");
    let request = rpc(&mut second, "verification.request_self", Value::Null).await;
    let flow = request["result"]["flowId"]
        .as_str()
        .unwrap_or_else(|| panic!("{request}"));
    await_verification(&mut first_events, flow, "requested").await;
    let flow_params = json!({"flowId": flow});
    assert_eq!(
        rpc(&mut first, "verification.accept", flow_params.clone()).await["result"]["stage"],
        "ready"
    );
    await_verification(&mut second_events, flow, "ready").await;
    assert_eq!(
        rpc(&mut second, "verification.start_sas", flow_params.clone()).await["result"]["stage"],
        "started"
    );
    let (first_sas, second_sas) = tokio::join!(
        await_verification(&mut first_events, flow, "keys_exchanged"),
        await_verification(&mut second_events, flow, "keys_exchanged"),
    );
    assert_eq!(first_sas["emojis"].as_array().unwrap().len(), 7);
    assert_eq!(first_sas["decimals"].as_array().unwrap().len(), 3);
    assert_eq!(first_sas["emojis"], second_sas["emojis"]);
    assert_eq!(first_sas["decimals"], second_sas["decimals"]);
    assert!(
        rpc(&mut first, "verification.confirm_sas", flow_params.clone())
            .await
            .get("result")
            .is_some()
    );
    assert!(
        rpc(&mut second, "verification.confirm_sas", flow_params)
            .await
            .get("result")
            .is_some()
    );
    await_verification(&mut first_events, flow, "done").await;
    await_verification(&mut second_events, flow, "done").await;
    await_verified(&mut second).await;

    assert_eq!(
        rpc(
            &mut second,
            "recovery.recover_with_key",
            json!({"recoveryKey": original_key.as_str()})
        )
        .await["error"]["code"],
        CRYPTO_ERROR.0,
    );
    let recovered = rpc(
        &mut second,
        "recovery.recover_with_key",
        json!({"recoveryKey": key.as_str()}),
    )
    .await;
    assert_eq!(
        recovered["result"]["recoveryState"], "enabled",
        "{recovered}"
    );
    let original_identity = server.state.lock().unwrap().signing_keys.clone();
    for challenge in [
        json!({"flows":[{"stages":["m.login.sso"]}], "params":{}, "session":"sso"}),
        json!({"flows":[{"stages":["m.login.password"]}], "params":{}}),
        json!({"flows":[{"stages":["m.login.password"]}], "params":{}, "session":"done",
               "completed":["m.login.password"]}),
    ] {
        server.state.lock().unwrap().password_challenge_override = Some(challenge);
        for (method, params) in [
            (
                "devices.delete",
                json!({"deviceId": "B", "password": PASSWORD}),
            ),
            ("recovery.reset_identity", json!({"password": PASSWORD})),
        ] {
            assert_eq!(
                rpc(&mut first, method, params).await["error"]["code"],
                UNSUPPORTED_AUTH.0
            );
        }
    }
    {
        let mut state = server.state.lock().unwrap();
        state.password_challenge_override = None;
        assert!(state.target_deletion_auth.is_empty());
        assert_eq!(state.signing_keys, original_identity);
    }
    server.state.lock().unwrap().skip_signing_uiaa = true;
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": PASSWORD}),
    )
    .await;
    assert_eq!(reset["error"]["code"], UNSUPPORTED_AUTH.0);
    server.state.lock().unwrap().skip_signing_uiaa = false;
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": "wrong"}),
    )
    .await;
    assert_eq!(reset["error"]["code"], AUTH_ERROR.0);
    {
        let state = server.state.lock().unwrap();
        assert_eq!(state.signing_keys, original_identity);
        assert_eq!(state.signing_uploads, 1);
        assert!(state.backup.is_some());
        assert!(state.account_data["m.secret_storage.default_key"]["key"].is_string());
    }
    let reset = rpc(
        &mut first,
        "recovery.reset_identity",
        json!({"password": PASSWORD}),
    )
    .await;
    assert!(reset.get("result").is_some(), "{reset}");
    {
        let state = server.state.lock().unwrap();
        assert_ne!(
            state.signing_keys["master_key"],
            original_identity["master_key"]
        );
        assert_eq!(state.signing_uploads, 2);
        assert_eq!(state.login_attempts, 1);
        assert_eq!(state.logout_attempts, 0);
        assert!(state.backup.is_none());
        assert_eq!(
            state.account_data["m.secret_storage.default_key"],
            json!({})
        );
    }
    assert_eq!(
        rpc(
            &mut second,
            "recovery.recover_with_key",
            json!({"recoveryKey": key.as_str()})
        )
        .await["error"]["code"],
        CRYPTO_ERROR.0
    );
    first.close().await.unwrap();
    second.close().await.unwrap();
}

async fn await_verified(service: &mut MatrixService) {
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            if rpc(service, "session.status", Value::Null).await["result"]["verificationState"]
                == "verified"
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(30)).await;
        }
    })
    .await
    .expect("device did not become cross-signed");
}

async fn await_verification(events: &mut mpsc::Receiver<Frame>, flow: &str, stage: &str) -> Value {
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            let event: Value = serde_json::from_slice(&events.recv().await.unwrap()).unwrap();
            if event["method"] == "event.verification_updated" && event["params"]["flowId"] == flow
            {
                assert_ne!(event["params"]["stage"], "cancelled", "{event}");
                if event["params"]["stage"] == stage {
                    return event["params"].clone();
                }
            }
        }
    })
    .await
    .unwrap_or_else(|_| panic!("verification did not reach {stage}"))
}

fn session(path: PathBuf, profile: &str) -> (MatrixService, mpsc::Receiver<Frame>) {
    let (sender, receiver) = mpsc::channel(128);
    (
        MatrixService::new(
            sender,
            profile.to_owned(),
            Some(path),
            Ok(Box::<MemorySecretStore>::default()),
        ),
        receiver,
    )
}

pub(super) async fn rpc(service: &mut MatrixService, method: &str, params: Value) -> Value {
    let mut request = json!({"jsonrpc": "2.0", "id": 1, "method": method});
    if !params.is_null() {
        request["params"] = params;
    }
    let frame = Zeroizing::new(serde_json::to_vec(&request).unwrap());
    tokio::time::timeout(Duration::from_secs(20), dispatch(service, &frame))
        .await
        .unwrap_or_else(|_| panic!("RPC {method} timed out"))
        .response
        .unwrap()
}

#[derive(Default)]
struct FixtureState {
    claim: Option<Value>,
    contact_keys: Value,
    contact_uploads: Vec<String>,
    drop_contact_signature: bool,
    room_admission: bool,
    messaging: Option<MessagingFixture>,
    registrations: Vec<String>,
    signing_uploads: usize,
    signing_keys: Value,
    device_keys: BTreeMap<String, Value>,
    to_device: BTreeMap<String, Vec<Value>>,
    to_device_batches: BTreeMap<String, (String, usize)>,
    account_data: BTreeMap<String, Value>,
    backup: Option<Value>,
    sync_generation: u64,
    deleted_devices: Vec<String>,
    reject_logout: bool,
    revoked_logout: bool,
    skip_signing_uiaa: bool,
    skip_delete_uiaa: bool,
    cache_delete_uiaa: bool,
    target_deletion_auth: Vec<String>,
    login_attempts: usize,
    logout_attempts: usize,
    accept_incomplete_probe: bool,
    whoami_unavailable: bool,
    whoami_disconnected: bool,
    soft_logout: bool,
    sync_disconnected: bool,
    offline_syncs: usize,
    other_presence_syncs: usize,
    sync_rejection: Option<(&'static str, Value)>,
    rejected_syncs: usize,
    password_challenge_override: Option<Value>,
}

#[derive(Default)]
pub(super) struct MessagingFixture {
    pub(super) events: Vec<Value>,
    page_requests: Vec<(Option<usize>, usize)>,
    private_read: Option<String>,
    backup_sessions: BTreeMap<String, Value>,
    downloaded_keys: Vec<String>,
}

impl MessagingFixture {
    fn admission() -> Value {
        json!({
            "room_id":MESSAGING_ROOM,"kind":"temporary_group","owner":MESSAGING_PEER,
            "encrypted":true,"history_visibility":"joined","frozen":false,"generation":"current",
            "joined":{USER:{"join_event_id":"$reader"},MESSAGING_PEER:{"join_event_id":"$writer"}},
            "invited":{},"permissions":{"can_invite":true,"can_kick":true},
        })
    }

    fn member_state(viewer_present: bool) -> Vec<Value> {
        let membership = |user: &str, event: &str, state: &str| {
            json!({
                "event_id":event,"type":"m.room.member","state_key":user,
                "sender":user,"origin_server_ts":1,"content":{"membership":state},
            })
        };
        vec![
            membership(MESSAGING_PEER, "$writer", "join"),
            membership(
                USER,
                "$reader",
                if viewer_present { "join" } else { "leave" },
            ),
        ]
    }

    fn sync_room(&self) -> Value {
        let receipt = self.private_read.as_ref().map(|event| {
            json!({
                "type":"m.receipt","content":{event:{"m.read.private":{USER:{"ts":1}}}},
            })
        });
        json!({
            "state":{"events":Self::member_state(true)},
            "timeline":{"events":self.events.iter().filter(|event| event["event_id"] != "$gap").collect::<Vec<_>>()},
            "ephemeral":{"events":receipt.into_iter().collect::<Vec<_>>()},
        })
    }

    pub(super) fn respond(
        &mut self,
        method: &str,
        path: &str,
        query: &str,
        body: &Value,
    ) -> Option<(&'static str, Value)> {
        let decoded = path
            .split('/')
            .skip(1)
            .map(|part| {
                percent_encoding::percent_decode_str(part)
                    .decode_utf8()
                    .unwrap()
            })
            .collect::<Vec<_>>();
        let parts = decoded
            .iter()
            .map(|part| part.as_ref())
            .collect::<Vec<&str>>();
        let query = reqwest::Url::parse(&format!("http://fixture.invalid/?{query}")).unwrap();
        let query = query.query_pairs().collect::<BTreeMap<_, _>>();
        let result = match (method, parts.as_slice()) {
            (
                "GET",
                [
                    "_evernet",
                    "matrix",
                    "v1",
                    "rooms",
                    MESSAGING_ROOM,
                    "admission",
                ],
            ) => Self::admission(),
            (
                "GET",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    MESSAGING_ROOM,
                    "joined_members",
                ],
            ) => {
                json!({"joined":Self::admission()["joined"]})
            }
            (
                "GET",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    MESSAGING_ROOM,
                    "messages",
                ],
            ) => {
                assert_eq!(query["dir"], "b");
                let position = |key| {
                    query
                        .get(key)
                        .map(|token| token.strip_prefix('m').unwrap().parse::<usize>().unwrap())
                };
                let requested = position("from");
                let start = requested.unwrap_or(self.events.len());
                let to = position("to").unwrap_or(0);
                let limit = query["limit"].parse::<usize>().unwrap();
                self.page_requests.push((requested, limit));
                let end = start.saturating_sub(limit).max(to);
                json!({
                    "start":format!("m{start}"),"end":(end > to).then(||format!("m{end}")),
                    "chunk":self.events[end..start].iter().rev().collect::<Vec<_>>(),
                })
            }
            (
                "GET",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    MESSAGING_ROOM,
                    "context" | "event",
                    id,
                ],
            ) => {
                let (index, event) = self
                    .events
                    .iter()
                    .enumerate()
                    .find(|(_, event)| event["event_id"] == *id)?;
                if parts[5] == "context" {
                    json!({
                        "event":event,"state":Self::member_state(*id != "$gap"),
                        "end":format!("m{}", index + 1),"events_before":[],"events_after":[],
                    })
                } else {
                    event.clone()
                }
            }
            (
                "GET",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    MESSAGING_ROOM,
                    "relations",
                    _,
                    "m.replace",
                    "m.room.encrypted",
                ],
            ) => json!({"chunk":[]}),
            (
                "GET",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "room_keys",
                    "keys",
                    MESSAGING_ROOM,
                    session,
                ],
            ) => {
                assert_eq!(query["version"], "1");
                self.downloaded_keys.push((*session).into());
                self.backup_sessions.get(*session)?.clone()
            }
            (
                "POST",
                [
                    "_matrix",
                    "client",
                    "v3",
                    "rooms",
                    MESSAGING_ROOM,
                    "read_markers",
                ],
            ) => {
                assert_eq!(body, &json!({"m.read.private":"$visible"}));
                self.private_read = Some("$visible".into());
                json!({})
            }
            _ => return None,
        };
        Some(("200 OK", result))
    }
}

struct MatrixFixture {
    address: SocketAddr,
    state: Arc<Mutex<FixtureState>>,
    stopped: Arc<AtomicBool>,
    thread: Option<thread::JoinHandle<()>>,
}

impl MatrixFixture {
    fn start() -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let address = listener.local_addr().unwrap();
        let state = Arc::new(Mutex::new(FixtureState::default()));
        let stopped = Arc::new(AtomicBool::new(false));
        let state_for_thread = state.clone();
        let stop_for_thread = stopped.clone();
        let thread = thread::spawn(move || {
            for connection in listener.incoming() {
                if stop_for_thread.load(Ordering::Relaxed) {
                    break;
                }
                respond(connection.unwrap(), &state_for_thread);
            }
        });
        Self {
            address,
            state,
            stopped,
            thread: Some(thread),
        }
    }
}

impl Drop for MatrixFixture {
    fn drop(&mut self) {
        self.stopped.store(true, Ordering::Relaxed);
        drop(TcpStream::connect(self.address));
        self.thread.take().unwrap().join().unwrap();
    }
}

fn respond(mut stream: TcpStream, state: &Mutex<FixtureState>) {
    stream
        .set_read_timeout(Some(Duration::from_secs(2)))
        .unwrap();
    let mut reader = BufReader::new(&mut stream);
    let mut start = String::new();
    if !reader.read_line(&mut start).is_ok_and(|count| count > 0) {
        return;
    }
    let mut length = 0;
    let mut device = "";
    let mut auth = String::new();
    for line in reader.by_ref().lines() {
        let Ok(line) = line else { return };
        if line.is_empty() {
            break;
        }
        let Some((name, value)) = line.split_once(':') else {
            continue;
        };
        if name.eq_ignore_ascii_case("content-length") {
            length = value.trim().parse().unwrap();
        } else if name.eq_ignore_ascii_case("authorization") {
            auth = value.trim().to_owned();
        }
    }
    if let Some(value) = auth.strip_prefix("Bearer access-fixture-") {
        device = value;
    }
    let mut body = vec![0; length];
    if reader.read_exact(&mut body).is_err() {
        return;
    }
    let body = serde_json::from_slice(&body).unwrap_or(Value::Null);
    let mut request = start.split_ascii_whitespace();
    let method = request.next().unwrap();
    let target = request.next().unwrap();
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    if path.ends_with("/sync") {
        thread::sleep(Duration::from_millis(25));
    }
    let mut state = state.lock().unwrap();
    if path.ends_with("/sync") {
        let mut presence = query
            .split('&')
            .filter_map(|pair| pair.strip_prefix("set_presence="));
        if presence.next() == Some("offline") && presence.next().is_none() {
            state.offline_syncs += 1;
        } else {
            state.other_presence_syncs += 1;
        }
    }
    if path.ends_with("/account/whoami") && state.whoami_disconnected {
        return;
    }
    if path.ends_with("/sync") && state.sync_disconnected {
        state.rejected_syncs += 1;
        return;
    }
    let (status, data) = if let Some(result) = state
        .messaging
        .as_mut()
        .and_then(|messaging| messaging.respond(method, path, query, &body))
    {
        result
    } else {
        response(method, path, query, device, body, &mut state)
    };
    let data = data.to_string();
    let _ = write!(
        stream,
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{data}",
        data.len()
    );
}

fn response(
    method: &str,
    path: &str,
    query: &str,
    device: &str,
    body: Value,
    state: &mut FixtureState,
) -> (&'static str, Value) {
    let session = |device| json!({"user_id": USER, "device_id": device, "access_token": format!("access-fixture-{device}")});
    let registration = |completed: &[&str]| {
        json!({
            "session": "register-session",
            "flows": [{"stages": ["m.login.registration_token", "m.login.dummy"]}],
            "completed": completed,
            "params": {},
        })
    };
    let challenge_override = state.password_challenge_override.clone();
    let password_challenge = || {
        challenge_override.clone().unwrap_or_else(|| json!({"session": "passwd-session", "flows":[{"stages":["m.login.password"]}], "params":{}}))
    };
    let not_found = || {
        (
            "404 Not Found",
            json!({"errcode":"M_NOT_FOUND","error":"not found"}),
        )
    };
    let denied = || {
        (
            "403 Forbidden",
            json!({"errcode":"M_FORBIDDEN","error":"fixture failure"}),
        )
    };
    let path = path.strip_prefix("/_matrix/client/v3").unwrap_or(path);
    if path == "/login" && method == "POST" {
        state.login_attempts += 1;
    }
    if path == "/logout" {
        state.logout_attempts += 1;
    }
    let password_ok = body["auth"]["type"] == "m.login.password"
        && body["auth"]["identifier"] == json!({"type": "m.id.user", "user": USER})
        && body["auth"]["password"] == PASSWORD;
    match (method, path) {
        ("GET", "/_evernet/matrix/v1/capabilities") if state.room_admission => {
            ("200 OK", json!({"room_admission":true}))
        }
        ("GET", "/_matrix/client/versions") => ("200 OK", json!({"versions": ["v1.16"]})),
        ("POST", "/register") => {
            if body["auth"] == json!({"session": ""}) {
                assert!(body.get("username").is_none() && body.get("password").is_none());
                state.registrations.push("probe".to_owned());
                if state.accept_incomplete_probe {
                    return ("200 OK", json!({"user_id": USER}));
                }
                return ("401 Unauthorized", registration(&[]));
            }
            let stage = body["auth"]["type"].as_str().unwrap_or_default();
            state.registrations.push(stage.to_owned());
            match stage {
                "" => ("401 Unauthorized", registration(&[])),
                "m.login.registration_token"
                    if body["auth"]["token"] == TOKEN
                        && body["auth"]["session"] == "register-session" =>
                {
                    (
                        "401 Unauthorized",
                        registration(&["m.login.registration_token"]),
                    )
                }
                "m.login.dummy" if body["auth"]["session"] == "register-session" => {
                    ("200 OK", session("A"))
                }
                _ => denied(),
            }
        }
        ("POST", "/login") if body["password"] == PASSWORD => {
            if body.get("device_id").is_some() {
                let mut altered = session("unexpected");
                altered["well_known"] = json!({"m.homeserver":{"base_url":"http://127.0.0.1:1"}});
                ("200 OK", altered)
            } else {
                ("200 OK", session("B"))
            }
        }
        ("GET", "/account/whoami") | ("POST", "/logout") if state.soft_logout => (
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"expired","soft_logout":true}),
        ),
        ("GET", "/account/whoami") if state.whoami_unavailable => (
            "503 Service Unavailable",
            json!({"errcode":"M_UNKNOWN","error":"fixture unavailable"}),
        ),
        ("GET", "/account/whoami") => ("200 OK", json!({"user_id": USER, "device_id":device})),
        ("POST", "/logout") if state.revoked_logout => (
            "401 Unauthorized",
            json!({"errcode":"M_UNKNOWN_TOKEN","error":"revoked"}),
        ),
        ("POST", "/logout") if !state.reject_logout => ("200 OK", json!({})),
        ("POST", "/logout") => denied(),
        ("GET", "/devices") => {
            let devices = ["A", "B"]
                .into_iter()
                .filter(|device| {
                    !state
                        .deleted_devices
                        .iter()
                        .any(|deleted| deleted == *device)
                })
                .map(|device| json!({"device_id":device}))
                .collect::<Vec<_>>();
            ("200 OK", json!({"devices": devices}))
        }
        ("POST", "/delete_devices") => {
            let devices = body["devices"].as_array().unwrap();
            if !devices.is_empty() {
                state
                    .target_deletion_auth
                    .push(body["auth"]["type"].as_str().unwrap_or_default().to_owned());
            }
            if !state.skip_delete_uiaa {
                if body.get("auth").is_none() {
                    return ("401 Unauthorized", password_challenge());
                }
                let session_matches = if devices.is_empty() {
                    body["auth"]["session"] == "passwd-session"
                } else {
                    body["auth"]["session"].is_null()
                };
                if !password_ok || !session_matches {
                    return denied();
                }
                state.skip_delete_uiaa = state.cache_delete_uiaa;
            }
            state
                .deleted_devices
                .extend(devices.iter().map(|id| id.as_str().unwrap().to_owned()));
            ("200 OK", json!({}))
        }
        ("GET", _) if path.ends_with("/displayname") => ("200 OK", json!({"displayname": "Alice"})),
        ("POST", "/keys/query") if !state.contact_keys.is_null() => {
            let mut result = state.contact_keys.clone();
            result["failures"] = json!({});
            ("200 OK", result)
        }
        ("POST", "/keys/query") => {
            let mut output = json!({"device_keys": {USER: state.device_keys}, "failures":{}});
            for key in ["master_key", "self_signing_key", "user_signing_key"] {
                if let Some(value) = state.signing_keys.get(key) {
                    output[format!("{key}s")] = json!({USER: value});
                }
            }
            ("200 OK", output)
        }
        ("POST", "/keys/claim") if state.claim.is_some() => ("200 OK", state.claim.take().unwrap()),
        ("POST", "/keys/upload") => {
            if let Some(keys) = body.get("device_keys") {
                state.device_keys.insert(device.to_owned(), keys.clone());
            }
            (
                "200 OK",
                json!({"one_time_key_counts":{"signed_curve25519":50}}),
            )
        }
        ("POST", "/keys/device_signing/upload") => {
            let probe = body["master_key"] == json!({});
            let session_matches = if probe {
                body["auth"]["session"] == "passwd-session"
            } else {
                body["auth"]["session"].is_null()
            };
            if state.signing_uploads > 0
                && !state.skip_signing_uiaa
                && (!password_ok || !session_matches)
            {
                let mut challenge = password_challenge();
                if body.get("auth").is_some() {
                    challenge["errcode"] = json!("M_FORBIDDEN");
                    challenge["error"] = json!("incorrect fixture password");
                }
                return ("401 Unauthorized", challenge);
            }
            if probe {
                return (
                    "400 Bad Request",
                    json!({"errcode":"M_INVALID_PARAM","error":"invalid master key"}),
                );
            }
            state.signing_uploads += 1;
            state.signing_keys = body;
            state.signing_keys.as_object_mut().unwrap().remove("auth");
            ("200 OK", json!({}))
        }
        ("POST", "/keys/signatures/upload") if !state.contact_keys.is_null() => {
            state.contact_uploads.push(device.to_owned());
            if !state.drop_contact_signature {
                for (target, documents) in body.as_object().unwrap() {
                    let signed = documents.as_object().unwrap().values().next().unwrap();
                    assert_eq!(signed["user_id"], target.as_str());
                    assert_eq!(signed["usage"], json!(["master"]));
                    state.contact_keys["master_keys"][target] = signed.clone();
                }
            }
            ("200 OK", json!({"failures":{}}))
        }
        ("POST", "/keys/signatures/upload") => {
            if let Some(signed) = body[USER].as_object() {
                for (target, document) in signed {
                    if let Some(keys) = state.device_keys.get_mut(target)
                        && let Some(signatures) = document["signatures"][USER].as_object()
                    {
                        keys["signatures"][USER]
                            .as_object_mut()
                            .unwrap()
                            .extend(signatures.clone());
                    }
                }
            }
            ("200 OK", json!({"failures":{}}))
        }
        ("PUT", _) if path.starts_with("/sendToDevice/") => {
            let event_type = path.split('/').nth(2).unwrap();
            if let Some(messages) = body["messages"][USER].as_object() {
                for (recipient, content) in messages {
                    state
                        .to_device
                        .entry(recipient.clone())
                        .or_default()
                        .push(json!({"type":event_type, "sender":USER, "content":content}));
                }
            }
            ("200 OK", json!({}))
        }
        (_, _) if path.contains("/account_data/") => {
            let key = path.rsplit_once("/account_data/").unwrap().1;
            match method {
                "PUT" => {
                    state.account_data.insert(key.to_owned(), body);
                    ("200 OK", json!({}))
                }
                "GET" => state
                    .account_data
                    .get(key)
                    .cloned()
                    .map_or_else(not_found, |data| ("200 OK", data)),
                _ => not_found(),
            }
        }
        ("POST", "/room_keys/version") => {
            let mut backup = body;
            backup["version"] = json!("1");
            backup["etag"] = json!("empty");
            backup["count"] = json!(0);
            state.backup = Some(backup);
            ("200 OK", json!({"version":"1"}))
        }
        ("GET", "/room_keys/version" | "/room_keys/version/1") => state
            .backup
            .clone()
            .map_or_else(not_found, |backup| ("200 OK", backup)),
        ("GET", "/room_keys/keys") => ("200 OK", json!({"rooms":{}})),
        ("DELETE", "/room_keys/version/1") => {
            state.backup = None;
            ("200 OK", json!({}))
        }
        ("GET", "/sync") if state.sync_rejection.is_some() => {
            state.rejected_syncs += 1;
            state.sync_rejection.clone().unwrap()
        }
        ("GET", "/sync") => {
            state.sync_generation += 1;
            let next_batch = format!("sync-{}", state.sync_generation);
            let since = query
                .split('&')
                .find_map(|pair| pair.strip_prefix("since="));
            let events = state.to_device.entry(device.to_owned()).or_default();
            if let Some((token, count)) = state.to_device_batches.remove(device)
                && since == Some(token.as_str())
            {
                events.drain(..count);
            }
            if !events.is_empty() {
                state
                    .to_device_batches
                    .insert(device.to_owned(), (next_batch.clone(), events.len()));
            }
            let mut sync = json!({
                "next_batch": next_batch,
                "device_one_time_keys_count": {"signed_curve25519":50},
                "device_lists": {"changed":[USER]},
                "to_device": {"events": events},
            });
            if let Some(messaging) = &state.messaging {
                sync["rooms"]["join"][MESSAGING_ROOM] = messaging.sync_room();
            }
            ("200 OK", sync)
        }
        _ => not_found(),
    }
}

#[cfg(all(target_os = "linux", feature = "verify-linux-vault"))]
#[tokio::test]
async fn logout_removes_linux_fixture_vault() {
    use crate::linux_fixture_vault::tests::{open, private_root};

    let server = MatrixFixture::start();
    let parent = rpc_profile_root();
    let root = private_root(parent.path());
    let mut master = zeroize::Zeroizing::new([0u8; 32]);
    getrandom::fill(master.as_mut()).unwrap();
    let vault = open(root.path(), "alice", &master);
    let path = root.path().join(".vault/alice.vault");
    let (output, _events) = mpsc::channel(128);
    let mut service = MatrixService::new(
        output,
        "alice".into(),
        Some(root.path().join("alice")),
        Ok(Box::new(vault)),
    );
    register_fixture_device(&mut service, server.address).await;
    assert!(path.is_file());
    let reply = rpc(&mut service, "auth.logout", Value::Null).await;
    assert_eq!(reply["result"]["loggedOut"], true, "{reply}");
    assert!(!path.try_exists().unwrap());
}

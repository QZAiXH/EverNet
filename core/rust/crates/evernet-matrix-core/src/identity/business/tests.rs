use std::{
    fs,
    io::{BufRead, BufReader, Write},
    path::Path,
    process::{Command, Stdio},
    thread,
};

use matrix_sdk::{
    SessionMeta,
    authentication::{SessionTokens, matrix::MatrixSession as SdkSession},
    ruma::{device_id, user_id},
};
use matrix_sdk_crypto::{
    OlmMachineBuilder,
    vodozemac::{Ed25519PublicKey, base64_encode, olm},
};

use super::{super::tests::rpc, *};
use crate::{secrets::MemorySecretStore, storage::rpc_profile_root};

const MXID: &str = "@a:example.test";
const AUD: &str = "https://control.example.test";
const NONCE: &str = "AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM";
const CHILD_ROOT: &str = "EVERNET_TEST_BUSINESS_CHILD_ROOT";
const QUEUE_MARKER: &str = "evernet-abrupt-exit-private-message-a772";
const QUEUE_ROOM: &str = "!room:example.test";

fn crash_actions() -> [Value; 4] {
    [
        json!({"kind":"text", "text":QUEUE_MARKER}),
        json!({"kind":"reply", "target_event_id":"$original", "text":QUEUE_MARKER}),
        json!({"kind":"edit", "target_event_id":"$original", "text":QUEUE_MARKER}),
        json!({"kind":"redact", "target_event_id":"$original"}),
    ]
}

#[tokio::test]
async fn registration_uses_the_shared_signing_vector() {
    const MATRIX_PUB: &str = "iojj3XQJ8ZX9UtstPLpdcspnCb8dlBIb83SIAbQPb1w";
    const BUSINESS_PUB: &str = "gTl3Dqh9F19Wo1Rmw0x-zMuNipG07jeiXfYPW4_Js5Q";
    const OPERATION: &str = "9DjbA3j1c3NTWQAqHAUzwlUl2swNC8Lo53dYuQNElRk";
    const MATRIX_SIG: &str =
        "pGKzZHt3ghqqFLRmXokECo0ZzozrhkUyq1-K3nP4kO32dK-Nl8kGrtXLxBBr8_8tNsAhzMjTam8NBLQ-o_ecCQ";
    const BUSINESS_SIG: &str =
        "x_iY-kN8s6GbCLAgmUXqi1AOHsYcyycz_UZqzAiVrAJ72-Fqu3O3VzaARiH0F5sY6loAr6ldSDKUSahoRnilDQ";

    let mut pickle = serde_json::to_value(olm::Account::new().pickle()).unwrap();
    pickle["signing_key"] = json!({"Normal": vec![1_u8; 32]});
    let account = olm::Account::from_pickle(serde_json::from_value(pickle).unwrap());
    let machine = OlmMachineBuilder::new(user_id!("@a:example.test"), device_id!("DEV-A"))
        .with_custom_account(Some(account))
        .build()
        .await
        .unwrap();
    let matrix = machine.store().load_account().await.unwrap().unwrap();
    let business = Ed25519SecretKey::from_slice(&[2; 32]);
    let challenge = RegistrationChallenge {
        aud: AUD,
        challenge_id: "challenge-1",
        nonce: NONCE,
        expires_at: 1800000000,
        operation_digest: OPERATION,
        mxid: MXID,
        device_id: "DEV-A",
        device_pub: BUSINESS_PUB,
    };
    let now = challenge.expires_at - 1;
    let message = challenge.signing_message(MXID, "DEV-A", now).unwrap();
    let original = concat!(
        "evernet.s2.registration.v1\n",
        "aHR0cHM6Ly9jb250cm9sLmV4YW1wbGUudGVzdA\n",
        "Y2hhbGxlbmdlLTE\n",
        "AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM\n",
        "1800000000\n",
        "9DjbA3j1c3NTWQAqHAUzwlUl2swNC8Lo53dYuQNElRk\n",
        "QGE6ZXhhbXBsZS50ZXN0\nREVWLUE\n",
        "gTl3Dqh9F19Wo1Rmw0x-zMuNipG07jeiXfYPW4_Js5Q\n",
    );
    assert_eq!(message, original);
    assert_eq!(b64(matrix.identity_keys().ed25519.as_bytes()), MATRIX_PUB);
    assert_eq!(b64(business.public_key().as_bytes()), BUSINESS_PUB);
    assert_eq!(
        b64(sign_matrix_device(&matrix, &challenge, &message)
            .unwrap()
            .to_bytes()),
        MATRIX_SIG
    );
    assert_eq!(
        b64(business.sign(message.as_bytes()).to_bytes()),
        BUSINESS_SIG
    );
    for (public, signature) in [(MATRIX_PUB, MATRIX_SIG), (BUSINESS_PUB, BUSINESS_SIG)] {
        assert!(verifies(public, signature, original));
        for (line_number, line) in original.lines().enumerate() {
            let mut lines: Vec<_> = original.lines().collect();
            let altered = format!("{line}A");
            lines[line_number] = &altered;
            assert!(!verifies(public, signature, &(lines.join("\n") + "\n")));
        }
    }
    assert_eq!(
        challenge.signing_message(MXID, "DEV-A", challenge.expires_at),
        Err(INVALID_PARAMS)
    );
}

fn read_business_public(stdout: impl BufRead) -> std::io::Result<Option<String>> {
    for line in stdout.lines() {
        if let Some(public) = line?.strip_prefix("business-public ") {
            return Ok(Some(public.to_owned()));
        }
    }
    Ok(None)
}

#[test]
fn business_public_distinguishes_stdout_read_error_from_eof() {
    assert_eq!(read_business_public(&b"starting\n"[..]).unwrap(), None);
    assert_eq!(
        read_business_public(&b"starting\n\xff\n"[..])
            .unwrap_err()
            .kind(),
        std::io::ErrorKind::InvalidData
    );
}

#[tokio::test]
async fn business_rpc_persists_through_crash_and_clean_restart_and_isolates_profiles() {
    let root = rpc_profile_root();

    let mut child = Command::new(std::env::current_exe().unwrap())
        .args([
            "--exact",
            "identity::business::tests::business_crash_child",
            "--nocapture",
        ])
        .env(CHILD_ROOT, root.path())
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit())
        .spawn()
        .unwrap();
    let stdout = child.stdout.take().unwrap();
    let (send, receive) = std::sync::mpsc::channel();
    thread::spawn(move || {
        let public = read_business_public(BufReader::new(stdout));
        let _ = send.send(public);
    });
    let public = receive.recv_timeout(Duration::from_secs(20));
    let killed = child.kill();
    let status = child.wait().unwrap();
    let public = public
        .unwrap_or_else(|err| panic!("waiting for business-public: {err} (child {status})"))
        .unwrap_or_else(|err| {
            panic!("reading child stdout for business-public: {err} (child {status})")
        })
        .unwrap_or_else(|| panic!("child closed stdout before business-public ({status})"));
    let public: Value = serde_json::from_str(&public).unwrap();
    killed.unwrap();
    assert!(!status.success());
    let first_path = root.path().join("profiles/first");
    let after_crash = raw_files(&first_path);
    assert_no_queued_body(&after_crash);

    let (mut first, _events) = fixture_service(root.path(), "first", "A").await;
    let (mut second, _events_second) = fixture_service(root.path(), "second", "B").await;

    let reopened = rpc(&mut first, "business.getPublicKey", Value::Null).await;
    assert_eq!(reopened["result"], public);
    let generation = first.account.as_ref().unwrap().session_generation;
    let operation = rpc(
        &mut first,
        "message.status",
        json!({
            "session_generation": generation,
            "operation_id": "crash-queue",
        }),
    )
    .await;
    assert_eq!(operation["result"]["txn_id"], "crash-queue");
    assert_eq!(operation["result"]["action"]["text"], QUEUE_MARKER);
    let interrupted = json!({"session_generation":generation, "operation_id":"interrupted"});
    assert_eq!(
        rpc(&mut first, "message.status", interrupted.clone()).await["error"]["code"],
        -32019
    );
    let submit = json!({
        "session_generation":generation, "operation_id":"interrupted", "room_id":QUEUE_ROOM,
        "action":{"kind":"text", "text":QUEUE_MARKER},
    });
    assert_eq!(
        rpc(&mut first, "message.enqueue", submit).await["result"]["txn_id"],
        "interrupted"
    );
    assert_eq!(
        rpc(&mut first, "message.cancel", interrupted).await["result"]["state"],
        "cancelled"
    );
    {
        let local = first.storage().unwrap().shared_local();
        let scope = crate::local::Scope {
            mxid: MXID,
            device: "A",
        };
        for action in crash_actions() {
            let id = action["kind"].as_str().unwrap();
            let mut params = json!({
                "session_generation":generation, "operation_id":id, "room_id":QUEUE_ROOM, "action":action,
            });
            let duplicate = rpc(&mut first, "message.enqueue", params.clone()).await;
            assert_eq!(duplicate["result"]["txn_id"], id);
            assert_eq!(duplicate["result"]["state"], "reconciling");
            assert_eq!(duplicate["result"]["action"], action);
            params["room_id"] = json!("!another:example.test");
            assert_eq!(
                rpc(&mut first, "message.enqueue", params.clone()).await["error"]["code"],
                -32018
            );
            params["room_id"] = json!(QUEUE_ROOM);
            if id == "text" {
                params["action"]["text"] = json!("changed");
            } else {
                params["action"]["target_event_id"] = json!("$other");
            }
            assert_eq!(
                rpc(&mut first, "message.enqueue", params).await["error"]["code"],
                -32018
            );
            let pending = local.get(&scope, id).unwrap();
            let prepared = pending.prepared.unwrap();
            assert_eq!(prepared.generation, "before-crash");
            assert_eq!(prepared.ciphertext["fixture"], id);
            assert_eq!(
                local.cancel(&scope, id).unwrap_err(),
                crate::local::LocalError::Conflict
            );
            let event = format!("$accepted-{id}");
            local.confirm(&scope, id, QUEUE_ROOM, &event).unwrap();
            local.confirm(&scope, id, QUEUE_ROOM, &event).unwrap();
            let retried = rpc(
                &mut first,
                "message.retry",
                json!({
                    "session_generation": generation, "operation_id": id,
                }),
            )
            .await;
            assert_eq!(retried["result"]["event_id"], event);
            assert_eq!(retried["result"]["state"], "sent");
        }
        assert_eq!(local.pending(&scope, 0).unwrap().len(), 1);
    }
    let other = rpc(&mut second, "business.getPublicKey", Value::Null).await;
    assert_eq!(other["result"]["mxid"], public["mxid"]);
    assert_eq!(other["result"]["device_id"], "B");
    assert_ne!(other["result"]["device_pub"], public["device_pub"]);
    let record = Zeroizing::new(
        first
            .client()
            .unwrap()
            .state_store()
            .get_custom_value(BUSINESS_KEY)
            .await
            .unwrap()
            .unwrap(),
    );
    let seed = bound_seed(
        &record,
        &format!("{}\n{}\n", b64(public["mxid"].as_str().unwrap()), b64("A")),
    )
    .unwrap();
    assert_eq!(
        b64(Ed25519SecretKey::from_slice(seed).public_key().as_bytes()),
        public["device_pub"]
    );
    assert_no_plaintext_seed(&after_crash, seed);

    assert_rpc_signatures(&mut first, &mut second, &public).await;
    first.close().await.unwrap();
    second.close().await.unwrap();
    assert_no_plaintext_seed(&raw_files(&first_path), seed);
    assert_no_queued_body(&raw_files(&first_path));

    let (mut first, _events) = fixture_service(root.path(), "first", "A").await;
    assert_eq!(
        rpc(&mut first, "business.getPublicKey", Value::Null).await["result"],
        public
    );
    first.close().await.unwrap();
}

#[tokio::test]
async fn business_crash_child() {
    let Some(root) = std::env::var_os(CHILD_ROOT) else {
        return;
    };
    let (mut service, _events) = fixture_service(Path::new(&root), "first", "A").await;
    let reply = rpc(&mut service, "business.getPublicKey", Value::Null).await;
    assert_eq!(reply["result"]["device_id"], "A", "{reply}");
    let generation = service.account.as_ref().unwrap().session_generation;
    let params = json!({
        "session_generation": generation,
        "room_id": "!room:example.test",
        "operation_id": "crash-queue",
        "action": {"kind": "text", "text": QUEUE_MARKER},
    });
    let queued = rpc(&mut service, "message.enqueue", params.clone()).await;
    assert_eq!(queued["result"]["state"], "sending");
    let duplicate = rpc(&mut service, "message.enqueue", params.clone()).await;
    assert_eq!(duplicate["result"]["txn_id"], queued["result"]["txn_id"]);
    assert!(duplicate["result"]["revision"].as_u64() > queued["result"]["revision"].as_u64());
    assert_eq!(duplicate["result"]["session_generation"], generation);
    let mut conflict = params.clone();
    conflict["action"] = json!({"kind": "text", "text": "different"});
    assert_eq!(
        rpc(&mut service, "message.enqueue", conflict).await["error"]["code"],
        -32018
    );
    let mut stale = params;
    stale["session_generation"] = json!(generation + 1);
    stale["operation_id"] = json!("stale-queue");
    assert_eq!(
        rpc(&mut service, "message.enqueue", stale).await["error"]["code"],
        -32021
    );
    let local = service.storage().unwrap().shared_local();
    let scope = crate::local::Scope {
        mxid: MXID,
        device: "A",
    };
    for action in crash_actions() {
        let id = action["kind"].as_str().unwrap();
        let params = json!({
            "session_generation":generation, "operation_id":id, "room_id":QUEUE_ROOM, "action":action,
        });
        let accepted = rpc(&mut service, "message.enqueue", params).await;
        assert_eq!(accepted["result"]["txn_id"], id);
        local
            .prepare(
                &scope,
                id,
                &crate::local::Prepared {
                    generation: "before-crash".into(),
                    trust_digest: "fixture".into(),
                    ciphertext: json!({"fixture":id}),
                },
            )
            .unwrap();
    }
    let path = service
        .storage()
        .unwrap()
        .profile()
        .store_directory()
        .join("evernet-local.sqlite3");
    let mut connection = rusqlite::Connection::open(path).unwrap();
    let incomplete = connection.transaction().unwrap();
    assert_eq!(incomplete.execute(
        "INSERT INTO outgoing(mxid, device, operation_id, txn_id, room_id, payload, digest, state)
         SELECT mxid, device, 'interrupted', 'interrupted', room_id, payload, digest, state
         FROM outgoing WHERE operation_id = 'crash-queue'", [],
    ).unwrap(), 1);
    println!("business-public {}", reply["result"]);
    std::io::stdout().flush().unwrap();
    std::io::stdin().read_line(&mut String::new()).unwrap();
}

fn assert_no_queued_body(files: &[Vec<u8>]) {
    assert!(files.iter().all(|data| {
        !data
            .windows(QUEUE_MARKER.len())
            .any(|bytes| bytes == QUEUE_MARKER.as_bytes())
    }));
}

async fn assert_rpc_signatures(
    first: &mut MatrixService,
    second: &mut MatrixService,
    public: &Value,
) {
    let mxid = public["mxid"].as_str().unwrap();
    let device_id = public["device_id"].as_str().unwrap();
    let device_pub = public["device_pub"].as_str().unwrap();
    let operation = format!(
        "evernet.s2.register-device.v1\n{}\n{}\n{device_pub}\n",
        b64(mxid),
        b64(device_id)
    );
    let expires_at = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs()
        + 120;
    let challenge = json!({
        "aud": AUD, "challenge_id": "challenge-1", "nonce": NONCE,
        "expires_at": expires_at, "operation_digest": sha256_b64(operation.as_bytes()).unwrap(),
        "mxid": mxid, "device_id": device_id, "device_pub": device_pub,
    });
    let message = RegistrationChallenge::deserialize(&challenge)
        .unwrap()
        .signing_message(mxid, device_id, expires_at - 1)
        .unwrap();
    let reply = rpc(
        first,
        "business.signRegistrationChallenge",
        challenge.clone(),
    )
    .await;
    let signatures = reply["result"].as_object().unwrap();
    assert_eq!(signatures.len(), 2);
    let machine = first.storage().unwrap().olm_machine().await.unwrap();
    let matrix_pub = b64(machine.identity_keys().ed25519.as_bytes());
    assert_ne!(matrix_pub, device_pub);
    assert!(verifies(
        &matrix_pub,
        signatures["matrix_signature"].as_str().unwrap(),
        &message
    ));
    assert!(verifies(
        device_pub,
        signatures["business_signature"].as_str().unwrap(),
        &message
    ));
    assert_eq!(
        rpc(
            second,
            "business.signRegistrationChallenge",
            challenge.clone()
        )
        .await["error"]["code"],
        -32602
    );
    for (field, value) in [
        ("mxid", json!("@other:example.test")),
        ("device_id", json!("B")),
        ("device_pub", json!(NONCE)),
        ("operation_digest", json!(NONCE)),
        ("expires_at", json!(1)),
        ("nonce", json!(format!("{NONCE}="))),
        ("aud", json!("https://control.example.test/path")),
        ("purpose", json!("tcp_pop")),
    ] {
        let mut bad = challenge.clone();
        bad[field] = value;
        let error = rpc(first, "business.signRegistrationChallenge", bad).await;
        assert_eq!(error["error"]["code"], -32602, "{field}: {error}");
        assert!(error.get("result").is_none());
    }

    let control = json!({
        "purpose": "control_request", "aud": AUD, "mxid": mxid, "device_id": device_id,
        "method": "POST", "path_and_query": "/api/%2F?b=2&a=1",
        "body_sha256": NONCE, "timestamp": expires_at - 120, "nonce": NONCE,
    });
    let pop = json!({
        "purpose": "tcp_pop", "aud": "provider-1", "resource_ref": "resource-1",
        "challenge_nonce": NONCE, "permit_sha256": NONCE,
    });
    let control_message = format!(
        "evernet.s2.control-request.v1\n{}\n{}\nQQ\nPOST\nL2FwaS8lMkY_Yj0yJmE9MQ\n{NONCE}\n{}\n{NONCE}\n",
        b64(AUD),
        b64(mxid),
        expires_at - 120
    );
    let pop_message =
        format!("evernet.s2.tcp-pop.v1\ncHJvdmlkZXItMQ\ncmVzb3VyY2UtMQ\n{NONCE}\n{NONCE}\n");
    for (params, message, other_message) in [
        (&control, &control_message, &pop_message),
        (&pop, &pop_message, &control_message),
    ] {
        let reply = rpc(first, "business.sign", params.clone()).await;
        let signature = reply["result"]["business_signature"].as_str().unwrap();
        assert!(verifies(device_pub, signature, message));
        assert!(!verifies(device_pub, signature, other_message));
    }
    let mut wrong = control;
    wrong["device_id"] = json!("B");
    assert_eq!(
        rpc(first, "business.sign", wrong).await["error"]["code"],
        -32602
    );
    let mut arbitrary = pop;
    arbitrary["message"] = json!("arbitrary bytes");
    assert_eq!(
        rpc(first, "business.sign", arbitrary).await["error"]["code"],
        -32602
    );
}

fn verifies(public_key: &str, signature: &str, message: &str) -> bool {
    let public = Base64::<UrlSafe, [u8; 32]>::parse(public_key).unwrap();
    let signature = Base64::<UrlSafe, [u8; 64]>::parse(signature).unwrap();
    Ed25519PublicKey::from_slice(public.as_inner())
        .unwrap()
        .verify(
            message.as_bytes(),
            &Ed25519Signature::from_slice(signature.as_bytes()).unwrap(),
        )
        .is_ok()
}

async fn fixture_service(
    root: &Path,
    profile: &str,
    device: &str,
) -> (MatrixService, mpsc::Receiver<Frame>) {
    let homeserver = "http://127.0.0.1:1";
    let secrets = MemorySecretStore::default();
    let key = Zeroizing::new(vec![device.as_bytes()[0]; 32]);
    secrets
        .set_secret(&format!("profile:{profile}:db-key"), &key)
        .unwrap();
    let storage = MatrixStorage::open(Profile::open(root, profile).unwrap(), homeserver, &secrets)
        .await
        .unwrap();
    storage
        .client()
        .restore_session(SdkSession {
            meta: SessionMeta {
                user_id: user_id!("@a:example.test").to_owned(),
                device_id: device.into(),
            },
            tokens: SessionTokens {
                access_token: format!("access-fixture-{device}"),
                refresh_token: None,
            },
        })
        .await
        .unwrap();
    let (sender, receiver) = mpsc::channel(64);
    let mut service = MatrixService::new(
        sender,
        profile.into(),
        Some(root.to_owned()),
        Ok(Box::new(secrets)),
    );
    service.storage = Some(storage);
    service
        .activate("fixture".into(), homeserver.into(), false, false)
        .await
        .unwrap();
    (service, receiver)
}

fn raw_files(directory: &Path) -> Vec<Vec<u8>> {
    let mut contents = Vec::new();
    for entry in fs::read_dir(directory).unwrap() {
        let entry = entry.unwrap();
        if entry.file_type().unwrap().is_dir() {
            contents.extend(raw_files(&entry.path()));
        } else {
            contents.push(fs::read(entry.path()).unwrap());
        }
    }
    contents
}

fn assert_no_plaintext_seed(files: &[Vec<u8>], seed: &[u8; SEED_LEN]) {
    assert!(files.iter().filter(|data| data.len() >= 4096).count() >= 4);
    let url_safe = Zeroizing::new(b64(seed));
    let standard = Zeroizing::new(base64_encode(seed));
    for data in files {
        for plaintext in [seed.as_slice(), url_safe.as_bytes(), standard.as_bytes()] {
            assert!(
                !data
                    .windows(plaintext.len())
                    .any(|window| window == plaintext)
            );
        }
    }
}
#[test]
fn file_manifest_and_pop_match_f2_shared_vectors() {
    let fixtures = super::super::files::vectors();
    for (purpose, account, seed) in [
        ("file_manifest", "@publisher:example.test", [4; 32]),
        ("file_pop", "@visitor:example.test", [2; 32]),
    ] {
        let mut request = fixtures[purpose].clone();
        let fields = request.as_object_mut().unwrap();
        let expected = fields.remove("signing_text").unwrap();
        let signature = fields.remove("signature").unwrap();
        fields.remove("origin_device_pub");
        fields.insert("purpose".into(), json!(purpose));
        if purpose == "file_pop" {
            let permit = fields.remove("file_permit").unwrap();
            let digest = sha256_b64(permit.as_str().unwrap().as_bytes()).unwrap();
            fields.insert("permit_sha256".into(), json!(digest));
        }
        let message = SigningRequest::deserialize(&request)
            .unwrap()
            .signing_message(account, "DEV")
            .unwrap();
        assert_eq!(message, expected.as_str().unwrap());
        let key = Ed25519SecretKey::from_slice(&seed);
        assert_eq!(
            b64(key.sign(message.as_bytes()).to_bytes()),
            signature.as_str().unwrap()
        );
        for length in [123, 124, 128, 129] {
            request["resource_ref"] = json!(format!("chat:{}", "s".repeat(length)));
            let result = SigningRequest::deserialize(&request)
                .unwrap()
                .signing_message(account, "DEV");
            assert_eq!(result.is_ok(), length <= 128);
        }
    }
}

use std::{
    collections::HashSet,
    fs,
    future::Future,
    io::{self, Read},
    path::PathBuf,
    time::Duration,
};

use crate::fixture_keychain::FixtureKeychain;
use evernet_matrix_core::{profile::Profile, secrets::SecretStore, storage::MatrixStorage};
use matrix_sdk::{
    Client, Room, SessionMeta,
    authentication::{SessionTokens, matrix::MatrixSession},
    config::SyncSettings,
    room::MessagesOptions,
    ruma::{
        EventId, OwnedEventId, OwnedRoomId, TransactionId, UserId,
        api::{
            client::{
                backup::{get_backup_keys_for_session, get_latest_backup_info},
                filter::{FilterDefinition, RoomEventFilter},
                room::{create_room, get_room_event},
            },
            error::{ErrorKind, RetryAfter},
        },
        events::{
            InitialStateEvent,
            room::{encryption::RoomEncryptionEventContent, message::RoomMessageEventContent},
        },
        uint,
    },
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use zeroize::Zeroizing;

type Check<T> = Result<T, &'static str>;

trait At<T> {
    fn at(self, label: &'static str) -> Check<T>;
}

impl<T, E> At<T> for Result<T, E> {
    fn at(self, label: &'static str) -> Check<T> {
        self.map_err(|_| label)
    }
}

#[derive(Deserialize)]
struct Input {
    #[serde(skip)]
    root: PathBuf,
    #[serde(default)]
    events: Vec<Fixture>,
    #[serde(default)]
    recovery_key: String,
    #[serde(default)]
    export_password: String,
    #[serde(default)]
    profiles: Vec<String>,
}

#[derive(Deserialize, Serialize)]
struct Fixture {
    room: OwnedRoomId,
    event: OwnedEventId,
    session: String,
    body: String,
}

fn require(condition: bool, label: &'static str) -> Check<()> {
    if condition { Ok(()) } else { Err(label) }
}

fn retry_delay(error: &matrix_sdk::Error) -> Option<Duration> {
    let Some(ErrorKind::LimitExceeded(data)) = error.client_api_error_kind() else {
        return None;
    };
    let delay = match data.retry_after {
        Some(RetryAfter::Delay(delay)) => delay,
        _ => Duration::from_secs(5),
    };
    Some(delay.max(Duration::from_millis(200)))
}

async fn deadline<T>(label: &'static str, future: impl Future<Output = Check<T>>) -> Check<T> {
    tokio::time::timeout(Duration::from_secs(40), future)
        .await
        .at(label)?
}

async fn open(fixture: &FixtureKeychain, device: &str) -> Check<MatrixStorage> {
    let store = fixture.store(device)?;
    let profile = Profile::open(&fixture.root().join(device), device).at("open fixture profile")?;
    let meta = profile
        .load_metadata()
        .at("read profile metadata")?
        .ok_or("missing metadata")?;
    let session = profile
        .load_session(&store)
        .at("read Keychain session")?
        .ok_or("missing session")?;
    let storage = MatrixStorage::open(profile, &meta.homeserver_url, &store)
        .await
        .at("open SQLCipher Matrix store")?;
    storage
        .client()
        .restore_session(MatrixSession {
            meta: SessionMeta {
                user_id: UserId::parse(&session.user_id).at("parse fixture MXID")?,
                device_id: session.device_id.into(),
            },
            tokens: SessionTokens {
                access_token: session.access_token.to_string(),
                refresh_token: session.refresh_token.as_deref().cloned(),
            },
        })
        .await
        .at("restore SDK session")?;
    storage
        .client()
        .encryption()
        .wait_for_e2ee_initialization_tasks()
        .await;
    Ok(storage)
}

async fn sync(client: &Client) -> Check<Vec<Value>> {
    let mut filter = FilterDefinition::default();
    filter.room.timeline = RoomEventFilter::default();
    filter.room.timeline.limit = Some(uint!(0));
    let result = client
        .sync_once(
            SyncSettings::new()
                .filter(filter.into())
                .timeout(Duration::ZERO),
        )
        .await
        .at("sync room state and to-device events")?;
    result
        .to_device
        .iter()
        .map(|event| {
            serde_json::from_str(event.as_raw().json().get()).at("decode SDK to-device event")
        })
        .collect()
}

async fn create_encrypted_room(client: &Client) -> Check<Room> {
    let room = loop {
        let mut request = create_room::v3::Request::new();
        request.initial_state = vec![
            InitialStateEvent::with_empty_state_key(
                RoomEncryptionEventContent::with_recommended_defaults(),
            )
            .to_raw_any(),
        ];
        match client.create_room(request).await {
            Ok(room) => break room,
            Err(error) => {
                let delay = retry_delay(&error).ok_or("create fixture room")?;
                tokio::time::sleep(delay).await;
            }
        }
    };
    sync(client).await?;
    Ok(room)
}

async fn send(client: &Client, room: &Room) -> Check<Fixture> {
    let mut random = [0; 24];
    getrandom::fill(&mut random).at("generate synthetic message")?;
    let body = format!("evernet-s1-message-{}", hex(&random));
    let txn = TransactionId::new();
    let event = loop {
        match room
            .send(RoomMessageEventContent::text_plain(&body))
            .with_transaction_id(txn.clone())
            .await
        {
            Ok(result) => break result.response.event_id,
            Err(error) => {
                let label = match error {
                    matrix_sdk::Error::Http(_) => "HTTP error sending encrypted fixture message",
                    matrix_sdk::Error::OlmError(_) => "Olm error sending encrypted fixture message",
                    _ => "send encrypted fixture message",
                };
                let delay = retry_delay(&error).ok_or(label)?;
                tokio::time::sleep(delay).await;
            }
        }
    };
    let encrypted = client
        .send(get_room_event::v3::Request::new(
            room.room_id().to_owned(),
            event.clone(),
        ))
        .await
        .at("fetch raw ciphertext from Synapse")?
        .event;
    let wire: Value =
        serde_json::from_str(encrypted.json().get()).at("decode fixture ciphertext")?;
    require(
        wire["type"] == "m.room.encrypted" && !encrypted.json().get().contains(&body),
        "Synapse event must contain only ciphertext",
    )?;
    let session = wire["content"]["session_id"]
        .as_str()
        .ok_or("missing Megolm session")?
        .into();
    Ok(Fixture {
        room: room.room_id().to_owned(),
        event,
        session,
        body,
    })
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|byte| format!("{byte:02x}")).collect()
}

fn room(client: &Client, fixture: &Fixture) -> Check<Room> {
    client
        .get_room(&fixture.room)
        .ok_or("fixture room absent after sync")
}

async fn has_key(client: &Client, fixture: &Fixture) -> Check<bool> {
    Ok(room(client, fixture)?
        .get_encryption_info(
            &fixture.session,
            client.user_id().ok_or("SDK session absent")?,
        )
        .await
        .is_some())
}

fn message(value: &Value, fixture: &Fixture) -> bool {
    value["type"] == "m.room.message" && value["content"]["body"] == fixture.body
}

async fn decrypt(client: &Client, fixture: &Fixture) -> Check<bool> {
    let event = room(client, fixture)?
        .event(&fixture.event, None)
        .await
        .at("fetch fixture event")?;
    let value = serde_json::from_str(event.raw().json().get()).at("decode decrypted fixture")?;
    Ok(event.event_id() == Some(fixture.event.as_ref()) && message(&value, fixture))
}

fn marker(events: &[Value], kind: &str, fixture: &Fixture) -> bool {
    events.iter().any(|event| {
        let content = &event["content"];
        let key = if kind == "m.room_key_request" {
            &content["body"]
        } else {
            content
        };
        event["type"] == kind
            && key["room_id"] == fixture.room.as_str()
            && key["session_id"] == fixture.session
    })
}

async fn known_device(source: &Client, target: &Client, verified: bool) -> Check<()> {
    let device = source
        .encryption()
        .get_device(
            target.user_id().ok_or("missing MXID")?,
            target.device_id().ok_or("missing device ID")?,
        )
        .await
        .at("query device keys")?
        .ok_or("peer device absent")?;
    require(
        device.is_verified() == verified,
        "SDK peer trust state differs",
    )
}

async fn before(a: &Client, b: &Client) -> Check<Value> {
    sync(a).await?;
    sync(b).await?;
    known_device(a, b, false).await?;
    let mut fixtures = Vec::new();
    let shared = deadline(
        "blocked-test room creation timed out",
        create_encrypted_room(a),
    )
    .await?;
    for _ in 0..3 {
        shared
            .discard_room_key()
            .await
            .at("rotate isolated Megolm session")?;
        fixtures.push(deadline("blocked-test send timed out", send(a, &shared)).await?);
    }
    for _ in 0..2 {
        let separate = deadline(
            "recovery fixture room creation timed out",
            create_encrypted_room(a),
        )
        .await?;
        fixtures.push(deadline("recovery fixture send timed out", send(a, &separate)).await?);
    }
    require(
        fixtures
            .iter()
            .map(|fixture| &fixture.session)
            .collect::<HashSet<_>>()
            .len()
            == fixtures.len(),
        "expected distinct fixture Megolm sessions",
    )?;
    let received = sync(b).await?;
    for fixture in &fixtures {
        require(
            !has_key(b, fixture).await?,
            "unverified B received a Megolm session",
        )?;
        require(
            marker(&received, "m.room_key.withheld", fixture),
            "unverified B did not receive a correlated withholding notice",
        )?;
    }
    require(
        !decrypt(b, &fixtures[0]).await?,
        "unverified B decrypted the blocked event",
    )?;
    Ok(json!({"events": fixtures, "unverifiedBlocked": {
        "withheldSessions": fixtures.len(), "decrypted": false, "strategy": "OnlyTrustedDevices"
    }}))
}

async fn verified(input: &Input, a: &Client, b: &Client) -> Check<Value> {
    let [_, forwarded, exported, ..] = input.events.as_slice() else {
        return Err("missing pre-verification fixtures");
    };
    sync(a).await?;
    sync(b).await?;
    known_device(a, b, true).await?;
    known_device(b, a, true).await?;

    let direct_room = deadline(
        "direct-test room creation timed out",
        create_encrypted_room(a),
    )
    .await?;
    let direct = deadline("direct-test send timed out", send(a, &direct_room)).await?;
    let received = sync(b).await?;
    require(
        marker(&received, "m.room_key", &direct) && decrypt(b, &direct).await?,
        "direct key delivery failed",
    )?;

    require(
        !has_key(b, forwarded).await? && !decrypt(b, forwarded).await?,
        "forwarding fixture was already readable",
    )?;
    let (mut requested, mut delivered) = (false, false);
    for _ in 0..20 {
        sync(b).await?;
        requested |= marker(&sync(a).await?, "m.room_key_request", forwarded);
        delivered |= marker(&sync(b).await?, "m.forwarded_room_key", forwarded);
        if requested && delivered {
            break;
        }
        tokio::time::sleep(Duration::from_millis(200)).await;
    }
    require(
        requested && delivered && decrypt(b, forwarded).await?,
        "correlated room key request and forward failed",
    )?;

    require(
        !has_key(b, exported).await?,
        "import fixture was already readable",
    )?;
    let path = input.root.join("room-key-export.asc");
    a.encryption()
        .export_room_keys(path.clone(), &input.export_password, |key| {
            key.room_id() == exported.room && key.session_id() == exported.session
        })
        .await
        .at("export exactly one encrypted room key")?;
    let bytes = fs::read(&path).at("read encrypted export")?;
    require(
        bytes.starts_with(b"-----BEGIN MEGOLM SESSION DATA-----"),
        "encrypted export absent",
    )?;
    let mut reader = bytes.as_slice();
    let keys = matrix_sdk_crypto::decrypt_room_key_export(&mut reader, &input.export_password)
        .at("read synthetic export key for scan")?;
    require(
        keys.len() == 1,
        "export did not contain exactly one room key",
    )?;
    let sample = keys[0].session_key.to_base64();
    let result = b
        .encryption()
        .import_room_keys(path.clone(), &input.export_password)
        .await
        .at("import encrypted room key export")?;
    require(
        result.total_count == 1 && result.imported_count == 1 && decrypt(b, exported).await?,
        "import did not unlock exactly the exported session",
    )?;
    Ok(json!({
        "events": [direct],
        "secretSamples": [sample],
        "directDistribution": {"receivedRoomKey": true, "decrypted": true},
        "requestForwarding": {"missingBefore": true, "requestObserved": true, "forwardObserved": true, "decrypted": true},
        "keyExportImport": {"missingBefore": true, "encryptedExportBytes": bytes.len(), "importedSessions": result.imported_count, "decrypted": true},
    }))
}

async fn history(room: &Room, fixture: &Fixture) -> Check<bool> {
    let result = room
        .messages(MessagesOptions::backward())
        .await
        .at("paginate actual room history")?;
    let event = result
        .chunk
        .iter()
        .find(|event| event.event_id() == Some(fixture.event.as_ref() as &EventId))
        .ok_or("original event absent from paginated history")?;
    let value = serde_json::from_str(event.raw().json().get()).at("decode paginated fixture")?;
    Ok(message(&value, fixture))
}

async fn recovered(input: &Input, a: &Client, b: &Client) -> Check<Value> {
    let [_, _, _, backup, historic] = input.events.as_slice() else {
        return Err("missing backup and history fixtures");
    };
    require(
        !has_key(b, backup).await? && !has_key(b, historic).await?,
        "backup or history fixture already has a local room key",
    )?;
    let a_encryption = a.encryption();
    let b_encryption = b.encryption();
    a_encryption
        .backups()
        .wait_for_steady_state()
        .await
        .at("upload A room keys")?;
    let server_backup = a
        .send(get_latest_backup_info::v3::Request::new())
        .await
        .at("fetch active Synapse backup version")?;
    let encrypted = b
        .send(get_backup_keys_for_session::v3::Request::new(
            server_backup.version,
            backup.room.clone(),
            backup.session.clone(),
        ))
        .await
        .at("fetch encrypted backup record from Synapse")?
        .key_data;
    let raw = encrypted.json().get();
    let record: Value = serde_json::from_str(raw).at("decode encrypted backup record")?;
    require(
        ["ciphertext", "mac", "ephemeral"].iter().all(|field| {
            record["session_data"][field]
                .as_str()
                .is_some_and(|value| !value.is_empty())
        }) && !raw.contains(&backup.body),
        "Synapse backup record must contain encryption fields",
    )?;
    let b_storage = b_encryption.secret_storage();
    let a_store = a_encryption
        .secret_storage()
        .open_secret_store(&input.recovery_key)
        .await
        .at("open A Secret Storage")?;
    require(
        b_storage
            .open_secret_store("invalid-synthetic-key")
            .await
            .is_err(),
        "SSSS wrong key accepted",
    )?;
    let b_store = b_storage
        .open_secret_store(&input.recovery_key)
        .await
        .at("open B Secret Storage")?;
    let mut samples = Vec::new();
    for name in [
        "m.cross_signing.master",
        "m.cross_signing.self_signing",
        "m.cross_signing.user_signing",
        "m.megolm_backup.v1",
    ] {
        let left = Zeroizing::new(
            a_store
                .get_secret(name)
                .await
                .at("read A SSSS secret")?
                .ok_or("missing A SSSS secret")?,
        );
        let right = Zeroizing::new(
            b_store
                .get_secret(name)
                .await
                .at("read B SSSS secret")?
                .ok_or("missing B SSSS secret")?,
        );
        require(
            left.len() >= 32 && *left == *right,
            "A and B SSSS secrets differ",
        )?;
        samples.push(right);
    }
    let history_room = room(b, historic)?;
    require(
        !history(&history_room, historic).await?,
        "history plaintext was readable before recovery",
    )?;
    b_store
        .import_secrets()
        .await
        .at("import SSSS secrets on B")?;
    let backups = b_encryption.backups();
    require(
        backups
            .download_room_key(&backup.room, &backup.session)
            .await
            .at("download the specific backup session")?
            && decrypt(b, backup).await?,
        "backup download did not unlock its event",
    )?;
    let mut readable = false;
    for _ in 0..20 {
        if history(&history_room, historic).await? {
            readable = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(250)).await;
    }
    require(
        readable && has_key(b, historic).await?,
        "historical pagination did not recover the original plaintext",
    )?;
    Ok(json!({
        "secretSamples": samples.iter().map(|sample| sample.as_str()).collect::<Vec<_>>(),
        "secretStorage": {"wrongKeyRejected": true, "matchingSecrets": samples.len()},
        "encryptedBackup": {"missingBefore": true, "uploadSteady": true, "serverCiphertextObserved": true, "downloadedExactSession": true, "decrypted": true},
        "historyRecovery": {"unreadableBefore": true, "sameHistoricalEventDecrypted": true, "source": "SDK pagination and one-shot backup recovery"},
    }))
}

fn credentials(fixture: &FixtureKeychain, input: &Input, mode: &str) -> Check<Value> {
    let mut samples = Vec::new();
    let mut tokens = Vec::new();
    for device in &input.profiles {
        let store = fixture.store(device)?;
        for purpose in ["db-key", "matrix-session"] {
            let account = format!("profile:{device}:{purpose}");
            if mode == "cleanup" {
                store
                    .delete_secret(&account)
                    .at("cleanup fixture Keychain entry")?;
            }
            let value = store
                .get_secret(&account)
                .at("inspect fixture Keychain entry")?;
            if mode != "credentials" {
                require(value.is_none(), "fixture Keychain entry still exists")?;
                continue;
            }
            let value = value.ok_or("missing fixture Keychain entry")?;
            if purpose == "db-key" {
                require(
                    value.len() == 32,
                    "SQLCipher Keychain key length is invalid",
                )?;
                samples.push(value.to_vec());
            } else {
                let session: Value = serde_json::from_slice(&value).at("decode fixture session")?;
                let access = session["access_token"]
                    .as_str()
                    .ok_or("missing Keychain access token")?;
                tokens.push(access.to_owned());
                samples.push(access.as_bytes().to_vec());
                if let Some(refresh) = session["refresh_token"].as_str() {
                    samples.push(refresh.as_bytes().to_vec());
                }
            }
        }
    }
    Ok(json!({"keychainSamples": samples, "accessTokens": tokens}))
}

async fn run(fixture: &FixtureKeychain, mode: &str, input: &Input) -> Check<Value> {
    if matches!(mode, "credentials" | "assert-cleared" | "cleanup") {
        return credentials(fixture, input, mode);
    }
    let a = deadline("SDK restore of A timed out", open(fixture, "a")).await?;
    let b = deadline("SDK restore of B timed out", open(fixture, "b")).await?;
    let result = match mode {
        "before" => before(a.client(), b.client()).await,
        "verified" => verified(input, a.client(), b.client()).await,
        "recovered" => recovered(input, a.client(), b.client()).await,
        _ => Err("unknown SDK verification stage"),
    };
    let b_close = b.close().await.at("close B SQLCipher store");
    let a_close = a.close().await.at("close A SQLCipher store");
    let result = result?;
    b_close?;
    a_close?;
    Ok(result)
}

pub async fn probe(fixture: &FixtureKeychain, mode: &str) -> std::process::ExitCode {
    std::panic::set_hook(Box::new(|_| eprintln!("SDK probe panicked")));
    if matches!(mode, "keychain-preflight" | "keychain-reopen") {
        return match fixture.preflight(mode) {
            Ok(()) => std::process::ExitCode::SUCCESS,
            Err(label) => {
                eprintln!("verify-s1 driver: {label}");
                std::process::ExitCode::FAILURE
            }
        };
    }
    let mut body = Zeroizing::new(Vec::new());
    let result = async {
        io::stdin()
            .read_to_end(&mut body)
            .at("read private probe input")?;
        let mut input: Input = serde_json::from_slice(&body).at("decode private probe input")?;
        input.root = fixture.root().to_owned();
        run(fixture, mode, &input).await
    };
    match tokio::time::timeout(Duration::from_secs(120), result).await {
        Ok(Ok(report)) => {
            if serde_json::to_writer(io::stdout().lock(), &report).is_err() {
                return std::process::ExitCode::FAILURE;
            }
            std::process::ExitCode::SUCCESS
        }
        Ok(Err(label)) => {
            eprintln!("verify-s1 driver: {label}");
            std::process::ExitCode::FAILURE
        }
        Err(_) => {
            eprintln!("verify-s1 driver: SDK probe timed out");
            std::process::ExitCode::FAILURE
        }
    }
}

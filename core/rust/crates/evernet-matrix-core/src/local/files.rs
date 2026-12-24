use rusqlite::Row;
use x25519_dalek::StaticSecret;
use zeroize::Zeroizing;

use super::*;
use crate::{
    INVALID_PARAMS, RpcResult,
    identity::files::{
        canonical_file_key, file_error, file_resource, hex_digest, text_field, token,
    },
};
use matrix_sdk::ruma::serde::{Base64, base64::UrlSafe};
use serde_json::json;

const SCHEMA: &str = "
CREATE TABLE IF NOT EXISTS file_transfers (
    mxid TEXT NOT NULL, device TEXT NOT NULL, transfer_id TEXT NOT NULL,
    resource_ref TEXT NOT NULL, source_id TEXT NOT NULL, content_id TEXT NOT NULL,
    completed_bytes INTEGER NOT NULL, ciphertext_size INTEGER NOT NULL, bitfield BLOB NOT NULL,
    status TEXT, error_stage TEXT, error_reason TEXT,
    PRIMARY KEY (mxid, device, transfer_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS file_cache (
    mxid TEXT NOT NULL, device TEXT NOT NULL, content_id TEXT NOT NULL,
    ciphertext_size INTEGER NOT NULL, accessed_at INTEGER NOT NULL,
    PRIMARY KEY (mxid, device, content_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS file_cache_lru ON file_cache(mxid, device, accessed_at, content_id);
CREATE TABLE IF NOT EXISTS file_keys (
    mxid TEXT NOT NULL, device TEXT NOT NULL, resource_ref TEXT NOT NULL, source_id TEXT NOT NULL,
    content_id TEXT NOT NULL, age_key TEXT, revoked INTEGER NOT NULL,
    CHECK ((revoked = 1 AND age_key IS NULL) OR (revoked = 0 AND age_key IS NOT NULL)),
    PRIMARY KEY (mxid, device, resource_ref, source_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS file_keys_live_content
    ON file_keys(mxid, device, content_id) WHERE revoked = 0;
CREATE TABLE IF NOT EXISTS file_key_access (
    mxid TEXT NOT NULL, device TEXT NOT NULL, source_id TEXT NOT NULL, resource_ref TEXT NOT NULL,
    grant_id TEXT NOT NULL, permit_id TEXT NOT NULL, space_id TEXT NOT NULL,
    room_id TEXT NOT NULL, recorded_seq TEXT NOT NULL,
    PRIMARY KEY (mxid, device, source_id, resource_ref)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS revocation_parts (
    mxid TEXT NOT NULL, device TEXT NOT NULL, stream TEXT NOT NULL,
    part INTEGER NOT NULL, version TEXT NOT NULL, payload TEXT NOT NULL,
    PRIMARY KEY (mxid, device, stream, part)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS file_revocation_events (
    mxid TEXT NOT NULL, device TEXT NOT NULL, stream TEXT NOT NULL,
    cursor INTEGER NOT NULL, snapshot_cursor INTEGER NOT NULL, head_cursor INTEGER NOT NULL,
    snapshot TEXT NOT NULL,
    PRIMARY KEY (mxid, device, stream)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS file_policy (
    mxid TEXT NOT NULL, device TEXT NOT NULL, device_seed BLOB,
    contribute INTEGER NOT NULL DEFAULT 0,
    rate_limit_bytes_per_second INTEGER NOT NULL DEFAULT 0,
    cache_quota_bytes INTEGER NOT NULL DEFAULT 2147483648,
    allow_on_battery INTEGER NOT NULL DEFAULT 0,
    allow_metered_network INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (mxid, device)
) WITHOUT ROWID;";

const LIST_LIMIT: usize = 16;
const MAX_BITFIELD: usize = 4096;
const MAX_SNAPSHOT: usize = 192 * 1024;
const LIST_TRANSFERS: &str =
    "SELECT transfer_id, resource_ref, source_id, content_id, completed_bytes, ciphertext_size, bitfield, status, error_stage, error_reason
     FROM file_transfers WHERE mxid=?1 AND device=?2 AND transfer_id>?3
     ORDER BY transfer_id LIMIT ?4";
const LIST_CACHE: &str = "SELECT content_id, ciphertext_size, accessed_at FROM file_cache
     WHERE mxid=?1 AND device=?2 AND (accessed_at,content_id)>(?3,?4)
     ORDER BY accessed_at,content_id LIMIT ?5";
const LIVE_CONTENT: &str = "SELECT EXISTS(SELECT 1 FROM file_keys WHERE mxid=?1 AND device=?2 AND content_id=?3 AND revoked=0)";
const SCRUB_ATTACHMENTS: &str =
    "UPDATE outgoing SET payload=json_remove(payload,'$.age_key','$.source_secret','$.thumbnail'),
         state=CASE WHEN state='queued' THEN 'cancelled' ELSE state END,
         pending_members='[]', last_error=NULL
     WHERE mxid=?1 AND device=?2 AND json_extract(payload,'$.kind')='attachment'
       AND json_extract(payload,'$.source_id')=?3";

pub(super) fn initialize(db: &Connection) -> rusqlite::Result<()> {
    db.execute_batch(SCHEMA)?;
    for column in ["error_stage", "error_reason"] {
        let exists: bool = db.query_row(
            "SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_transfers') WHERE name=?1)",
            [column],
            |row| row.get(0),
        )?;
        if !exists {
            db.execute(
                &format!("ALTER TABLE file_transfers ADD COLUMN {column} TEXT"),
                [],
            )?;
        }
    }
    let has_status: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM pragma_table_info('file_transfers') WHERE name='status')",
        [],
        |row| row.get(0),
    )?;
    if !has_status {
        db.execute("ALTER TABLE file_transfers ADD COLUMN status TEXT", [])?;
        let mut revoked = db.prepare(
            "SELECT mxid,device,source_id FROM file_keys WHERE revoked=1 AND resource_ref='chat:'||source_id",
        )?;
        let mut rows = revoked.query([])?;
        while let Some(row) = rows.next()? {
            db.execute(
                SCRUB_ATTACHMENTS,
                [row.get::<_, String>(0)?, row.get(1)?, row.get(2)?],
            )?;
        }
    }
    Ok(())
}

pub(super) fn key_revoked(
    db: &Connection,
    scope: &Scope<'_>,
    resource_ref: &str,
    source_id: &str,
    content_id: &str,
) -> rusqlite::Result<bool> {
    Ok(db.query_row(
        "SELECT revoked OR content_id<>?5 FROM file_keys WHERE mxid=?1 AND device=?2 AND resource_ref=?3 AND source_id=?4",
        params![scope.mxid, scope.device, resource_ref, source_id, content_id], |row| row.get(0),
    ).optional()?.unwrap_or(false))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Transfer<'a> {
    transfer_id: &'a str,
    resource_ref: &'a str,
    source_id: &'a str,
    content_id: &'a str,
    completed_bytes: i64,
    ciphertext_size: i64,
    bitfield: &'a str,
    status: Option<&'a str>,
    #[serde(borrow)]
    error: Option<TransferError<'a>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct TransferError<'a> {
    stage: &'a str,
    reason: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct TransferId<'a> {
    transfer_id: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct TransferPage<'a> {
    after: Option<&'a str>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Cache<'a> {
    content_id: &'a str,
    ciphertext_size: i64,
    accessed_at: i64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Touch<'a> {
    content_id: &'a str,
    accessed_at: i64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Content<'a> {
    content_id: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CachePage<'a> {
    #[serde(borrow)]
    after: Option<Touch<'a>>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FileKey<'a> {
    resource_ref: &'a str,
    source_id: &'a str,
    content_id: &'a str,
    age_key: &'a str,
    #[serde(borrow)]
    access: KeyAccess<'a>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct KeyAccess<'a> {
    grant_id: Option<&'a str>,
    permit_id: &'a str,
    space_id: Option<&'a str>,
    room_id: Option<&'a str>,
    recorded_seq: Option<&'a str>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct KeyEvent<'a> {
    source_kind: &'a str,
    resource_ref: &'a str,
    source_id: &'a str,
    content_id: &'a str,
    grant_id: &'a str,
    permit_id: &'a str,
    #[serde(rename = "space_id")]
    _space_id: &'a str,
    seq: Option<&'a str>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Revoke<'a> {
    resource_ref: &'a str,
    source_id: &'a str,
    content_id: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Source<'a> {
    resource_ref: &'a str,
    source_id: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Stream<'a> {
    #[serde(default)]
    part: usize,
    stream: &'a str,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RevocationState<'a> {
    #[serde(default)]
    authoritative_reset: bool,
    stream: &'a str,
    cursor: &'a str,
    snapshot_cursor: &'a str,
    head_cursor: &'a str,
    snapshot: Value,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Policy {
    contribute: bool,
    rate_limit_bytes_per_second: i64,
    cache_quota_bytes: i64,
    allow_on_battery: bool,
    allow_metered_network: bool,
}

impl LocalStore {
    pub(crate) fn file_key_revoked(
        &self,
        scope: &Scope<'_>,
        resource_ref: &str,
        source_id: &str,
        content_id: &str,
    ) -> Result<bool, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        Ok(key_revoked(
            &connection,
            scope,
            resource_ref,
            source_id,
            content_id,
        )?)
    }

    pub(crate) fn file_identity(&self, scope: &Scope<'_>) -> Result<StaticSecret, LocalError> {
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let stored: Option<Vec<u8>> = transaction
            .query_row(
                "SELECT device_seed FROM file_policy WHERE mxid=?1 AND device=?2",
                params![scope.mxid, scope.device],
                |row| row.get(0),
            )
            .optional()?
            .flatten();
        let secret = if let Some(stored) = stored {
            let stored = Zeroizing::new(stored);
            StaticSecret::from(
                <[u8; 32]>::try_from(stored.as_slice()).map_err(|_| LocalError::Storage)?,
            )
        } else {
            let mut seed = Zeroizing::new([0; 32]);
            getrandom::fill(seed.as_mut()).map_err(|_| LocalError::Storage)?;
            transaction.execute(
                "INSERT INTO file_policy(mxid, device, device_seed) VALUES (?1,?2,?3)
                 ON CONFLICT(mxid,device) DO UPDATE SET device_seed=excluded.device_seed",
                params![scope.mxid, scope.device, seed.as_slice()],
            )?;
            StaticSecret::from(*seed)
        };
        transaction.commit()?;
        Ok(secret)
    }

    pub(crate) fn file_state(&self, method: &str, scope: &Scope<'_>, value: &Value) -> RpcResult {
        let mut connection = self.0.lock().map_err(|_| file_error(LocalError::Storage))?;
        let result = match method {
            "file.put_transfer"
            | "file.get_transfer"
            | "file.list_transfers"
            | "file.delete_transfer" => transfers(&connection, method, scope, value),
            "file.put_cache" | "file.touch_cache" | "file.list_cache" | "file.delete_cache" => {
                cache(&connection, method, scope, value)
            }
            "file.put_key" | "file.get_key" | "file.revoke_key" => {
                keys(&mut connection, method, scope, value)
            }
            "file.put_revocation_state" | "file.get_revocation_state" => {
                revocation_state(&mut connection, method, scope, value)
            }
            "file.put_policy" | "file.get_policy" => policy(&connection, method, scope, value),
            _ => return Err(INVALID_PARAMS),
        };
        result.map_err(|error| match error {
            StateError::Invalid => INVALID_PARAMS,
            StateError::Local(error) => file_error(error),
        })
    }
}

enum StateError {
    Invalid,
    Local(LocalError),
}

impl From<rusqlite::Error> for StateError {
    fn from(error: rusqlite::Error) -> Self {
        Self::Local(error.into())
    }
}

fn parse<'a, T: Deserialize<'a>>(value: &'a Value) -> Result<T, StateError> {
    T::deserialize(value).map_err(|_| StateError::Invalid)
}

fn validate(ok: bool) -> Result<(), StateError> {
    ok.then_some(()).ok_or(StateError::Invalid)
}

fn changed(count: usize) -> Result<Value, StateError> {
    if count == 0 {
        return Err(StateError::Local(LocalError::Conflict));
    }
    Ok(json!({"ok": true}))
}

fn transfers(
    db: &Connection,
    method: &str,
    scope: &Scope<'_>,
    value: &Value,
) -> Result<Value, StateError> {
    match method {
        "file.put_transfer" => {
            let row: Transfer<'_> = parse(value)?;
            validate(
                token(row.transfer_id)
                    && file_resource(row.resource_ref)
                    && row.status.is_none_or(|status| {
                        matches!(
                            status,
                            "queued" | "active" | "paused" | "completed" | "failed" | "revoked"
                        )
                    })
                    && row.error.as_ref().is_none_or(|error| {
                        row.status == Some("failed")
                            && matches!(
                                error.stage,
                                "authorization" | "transport" | "verification" | "save"
                            )
                            && token(error.reason)
                    })
                    && token(row.source_id)
                    && hex_digest(row.content_id)
                    && row.ciphertext_size > 0
                    && (0..=row.ciphertext_size).contains(&row.completed_bytes)
                    && row.bitfield.len() <= MAX_BITFIELD.div_ceil(3) * 4,
            )?;
            let bitfield =
                Base64::<UrlSafe, Vec<u8>>::parse(row.bitfield).map_err(|_| StateError::Invalid)?;
            validate(
                bitfield.as_bytes().len() <= MAX_BITFIELD && bitfield.encode() == row.bitfield,
            )?;
            changed(db.execute(
                "INSERT INTO file_transfers (mxid,device,transfer_id,resource_ref,source_id,content_id,
                    completed_bytes,ciphertext_size,bitfield,status,error_stage,error_reason)
                 VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12)
                 ON CONFLICT(mxid,device,transfer_id) DO UPDATE SET
                    completed_bytes=excluded.completed_bytes, bitfield=excluded.bitfield,
                    status=COALESCE(excluded.status,status),
                    error_stage=CASE WHEN excluded.status IS NULL THEN error_stage ELSE excluded.error_stage END,
                    error_reason=CASE WHEN excluded.status IS NULL THEN error_reason ELSE excluded.error_reason END
                 WHERE resource_ref=excluded.resource_ref AND source_id=excluded.source_id
                   AND content_id=excluded.content_id AND ciphertext_size=excluded.ciphertext_size",
                params![
                    scope.mxid,
                    scope.device,
                    row.transfer_id,
                    row.resource_ref,
                    row.source_id,
                    row.content_id,
                    row.completed_bytes,
                    row.ciphertext_size,
                    bitfield.as_bytes(),
                    row.status,
                    row.error.as_ref().map(|e| e.stage),
                    row.error.as_ref().map(|e| e.reason)
                ],
            )?)
        }
        "file.list_transfers" => {
            let page: TransferPage<'_> = parse(value)?;
            validate(page.after.is_none_or(token))?;
            let mut statement = db.prepare(LIST_TRANSFERS)?;
            let mut rows = statement
                .query_map(
                    params![
                        scope.mxid,
                        scope.device,
                        page.after.unwrap_or(""),
                        LIST_LIMIT + 1
                    ],
                    transfer_row,
                )?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            let next =
                (rows.len() > LIST_LIMIT).then(|| rows[LIST_LIMIT - 1]["transfer_id"].clone());
            rows.truncate(LIST_LIMIT);
            Ok(json!({"items": rows, "next": next}))
        }
        _ => {
            let id: TransferId<'_> = parse(value)?;
            validate(token(id.transfer_id))?;
            let args = params![scope.mxid, scope.device, id.transfer_id];
            if method == "file.delete_transfer" {
                db.execute(
                    "DELETE FROM file_transfers WHERE mxid=?1 AND device=?2 AND transfer_id=?3",
                    args,
                )?;
                return Ok(json!({"ok": true}));
            }
            Ok(db.query_row(
                "SELECT transfer_id,resource_ref,source_id,content_id,completed_bytes,ciphertext_size,bitfield,status,error_stage,error_reason
                 FROM file_transfers WHERE mxid=?1 AND device=?2 AND transfer_id=?3", args, transfer_row,
            ).optional()?.unwrap_or(Value::Null))
        }
    }
}

fn transfer_row(row: &Row<'_>) -> rusqlite::Result<Value> {
    let mut item = json!({
        "transfer_id": row.get::<_, String>(0)?, "resource_ref": row.get::<_, String>(1)?,
        "source_id": row.get::<_, String>(2)?, "content_id": row.get::<_, String>(3)?,
        "completed_bytes": row.get::<_, i64>(4)?, "ciphertext_size": row.get::<_, i64>(5)?,
        "bitfield": Base64::<UrlSafe, _>::new(row.get::<_, Vec<u8>>(6)?).encode()
    });
    if let Some(status) = row.get::<_, Option<String>>(7)? {
        item["status"] = json!(status);
    }
    if let Some(stage) = row.get::<_, Option<String>>(8)? {
        item["error"] = json!({"stage":stage,"reason":row.get::<_, String>(9)?});
    }
    Ok(item)
}

fn cache(
    db: &Connection,
    method: &str,
    scope: &Scope<'_>,
    value: &Value,
) -> Result<Value, StateError> {
    match method {
        "file.put_cache" => {
            let row: Cache<'_> = parse(value)?;
            validate(
                hex_digest(row.content_id) && row.ciphertext_size > 0 && row.accessed_at >= 0,
            )?;
            changed(db.execute(
                "INSERT INTO file_cache VALUES (?1,?2,?3,?4,?5)
                 ON CONFLICT(mxid,device,content_id) DO UPDATE SET accessed_at=max(accessed_at,excluded.accessed_at)
                 WHERE ciphertext_size=excluded.ciphertext_size",
                params![scope.mxid, scope.device, row.content_id, row.ciphertext_size, row.accessed_at],
            )?)
        }
        "file.touch_cache" => {
            let row: Touch<'_> = parse(value)?;
            validate(hex_digest(row.content_id) && row.accessed_at >= 0)?;
            changed(db.execute(
                "UPDATE file_cache SET accessed_at=max(accessed_at,?4) WHERE mxid=?1 AND device=?2 AND content_id=?3",
                params![scope.mxid, scope.device, row.content_id, row.accessed_at],
            )?)
        }
        "file.list_cache" => {
            let page: CachePage<'_> = parse(value)?;
            let (time, content) = if let Some(after) = page.after {
                validate(hex_digest(after.content_id) && after.accessed_at >= 0)?;
                (after.accessed_at, after.content_id)
            } else {
                (-1, "")
            };
            let mut statement = db.prepare(LIST_CACHE)?;
            let mut rows = statement.query_map(params![scope.mxid, scope.device, time, content, LIST_LIMIT+1], |row| {
                Ok(json!({"content_id":row.get::<_, String>(0)?, "ciphertext_size":row.get::<_, i64>(1)?, "accessed_at":row.get::<_, i64>(2)?}))
            })?.collect::<rusqlite::Result<Vec<_>>>()?;
            let next = (rows.len() > LIST_LIMIT).then(|| {
                let last = &rows[LIST_LIMIT - 1];
                json!({"content_id": last["content_id"], "accessed_at": last["accessed_at"]})
            });
            rows.truncate(LIST_LIMIT);
            Ok(json!({"items": rows, "next": next}))
        }
        _ => {
            let id: Content<'_> = parse(value)?;
            validate(hex_digest(id.content_id))?;
            db.execute(
                "DELETE FROM file_cache WHERE mxid=?1 AND device=?2 AND content_id=?3",
                params![scope.mxid, scope.device, id.content_id],
            )?;
            Ok(json!({"ok": true}))
        }
    }
}

fn cursor(value: &str) -> Result<u64, StateError> {
    let parsed: u64 = value.parse().map_err(|_| StateError::Invalid)?;
    validate(parsed.to_string() == value)?;
    Ok(parsed)
}

// Fixed width keeps SQLite comparison exact across the full u64 cursor range.
fn ordered_seq(value: Option<&str>) -> Result<String, StateError> {
    Ok(format!(
        "{:020}",
        cursor(value.ok_or(StateError::Invalid)?)?
    ))
}

fn revoke_event(
    db: &mut Connection,
    scope: &Scope<'_>,
    event: KeyEvent<'_>,
) -> Result<Value, StateError> {
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let affected = match event.source_kind {
        "private_file" => {
            validate(
                token(event.source_id)
                    && (event.content_id.is_empty() || hex_digest(event.content_id)),
            )?;
            tx.execute(
                "UPDATE file_keys AS k SET age_key=NULL, revoked=1
                 WHERE mxid=?1 AND device=?2 AND source_id=?3 AND revoked=0
                   AND resource_ref LIKE 'priv:%' AND (?4='' OR resource_ref=?4)
                   AND (?5='' OR content_id=?5)
                   AND (?6='' OR EXISTS (SELECT 1 FROM file_key_access a
                       WHERE a.mxid=k.mxid AND a.device=k.device AND a.source_id=k.source_id
                         AND a.resource_ref=k.resource_ref AND a.grant_id=?6))",
                params![
                    scope.mxid,
                    scope.device,
                    event.source_id,
                    event.resource_ref,
                    event.content_id,
                    event.grant_id
                ],
            )?
        }
        "attachment" if event.permit_id.is_empty() => {
            validate(
                token(event.source_id)
                    && (event.content_id.is_empty() || hex_digest(event.content_id)),
            )?;
            tx.execute(
                SCRUB_ATTACHMENTS,
                params![scope.mxid, scope.device, event.source_id],
            )?;
            tx.execute(
                // A departure may already have deleted the key. The chat event
                // precedes the file event carrying the content ID.
                "INSERT INTO file_keys VALUES (?1,?2,'chat:'||?3,?3,?4,NULL,1)
                 ON CONFLICT DO UPDATE SET age_key=NULL, revoked=1,
                    content_id=CASE WHEN content_id='' THEN excluded.content_id ELSE content_id END",
                params![scope.mxid, scope.device, event.source_id,event.content_id],
            )?
        }
        "attachment" | "room" => {
            let (predicate, first, second) = if event.source_kind == "room" {
                validate(text_field(event.resource_ref))?;
                (
                    "a.room_id=?3 AND a.recorded_seq < ?4",
                    event.resource_ref,
                    ordered_seq(event.seq)?,
                )
            } else {
                validate(token(event.source_id))?;
                (
                    "a.source_id=?3 AND a.permit_id=?4",
                    event.source_id,
                    event.permit_id.to_owned(),
                )
            };
            let mut stmt = tx.prepare(&format!(
                "SELECT a.source_id FROM file_key_access a JOIN file_keys k
                   USING(mxid,device,source_id,resource_ref)
                 WHERE a.mxid=?1 AND a.device=?2 AND a.resource_ref='chat:'||a.source_id
                   AND k.revoked=0 AND {predicate}"
            ))?;
            let sources = stmt
                .query_map(params![scope.mxid, scope.device, first, second], |row| {
                    row.get::<_, String>(0)
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            for source in &sources {
                let args = params![scope.mxid, scope.device, source];
                tx.execute(SCRUB_ATTACHMENTS, args)?;
                tx.execute(
                    "DELETE FROM file_key_access WHERE mxid=?1 AND device=?2
                     AND source_id=?3 AND resource_ref='chat:'||source_id",
                    args,
                )?;
                tx.execute(
                    "DELETE FROM file_keys WHERE mxid=?1 AND device=?2 AND revoked=0
                     AND source_id=?3 AND resource_ref='chat:'||source_id",
                    args,
                )?;
                tx.execute(
                    "DELETE FROM file_transfers WHERE mxid=?1 AND device=?2
                     AND source_id=?3 AND resource_ref='chat:'||source_id",
                    args,
                )?;
            }
            sources.len()
        }
        _ => return Err(StateError::Invalid),
    };
    tx.commit()?;
    Ok(json!({"revoked":affected>0}))
}

fn keys(
    db: &mut Connection,
    method: &str,
    scope: &Scope<'_>,
    value: &Value,
) -> Result<Value, StateError> {
    match method {
        "file.put_key" => {
            let row: FileKey<'_> = parse(value)?;
            validate(
                file_resource(row.resource_ref)
                    && token(row.source_id)
                    && hex_digest(row.content_id)
                    && canonical_file_key(row.age_key),
            )?;
            let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
            let result = changed(tx.execute(
                "INSERT INTO file_keys VALUES (?1,?2,?3,?4,?5,?6,0)
                 ON CONFLICT(mxid,device,resource_ref,source_id) DO UPDATE SET age_key=excluded.age_key
                 WHERE revoked=0 AND content_id=excluded.content_id AND age_key=excluded.age_key",
                params![scope.mxid, scope.device, row.resource_ref, row.source_id, row.content_id, row.age_key]
            )?)?;
            let access = row.access;
            validate(access.permit_id.is_empty() || token(access.permit_id))?;
            let (grant, space, room, seq) = match (
                access.grant_id,
                access.space_id,
                access.room_id,
                access.recorded_seq,
            ) {
                (Some(grant), Some(space), None, None) if row.resource_ref.starts_with("priv:") => {
                    validate(token(grant) && (space.is_empty() || token(space)))?;
                    (grant, space, "", String::new())
                }
                (None, None, Some(room), seq)
                    if row.resource_ref.strip_prefix("chat:") == Some(row.source_id) =>
                {
                    validate(text_field(room))?;
                    ("", "", room, ordered_seq(seq)?)
                }
                _ => return Err(StateError::Invalid),
            };
            changed(tx.execute(
                "INSERT INTO file_key_access VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9)
                 ON CONFLICT DO UPDATE SET grant_id=excluded.grant_id,
                   permit_id=excluded.permit_id,space_id=excluded.space_id
                 WHERE room_id=excluded.room_id AND recorded_seq=excluded.recorded_seq",
                params![
                    scope.mxid,
                    scope.device,
                    row.source_id,
                    row.resource_ref,
                    grant,
                    access.permit_id,
                    space,
                    room,
                    seq
                ],
            )?)?;
            tx.commit()?;
            Ok(result)
        }
        "file.revoke_key" if value.get("source_kind").is_some() => {
            revoke_event(db, scope, parse(value)?)
        }
        "file.revoke_key" => {
            let row: Revoke<'_> = parse(value)?;
            validate(
                file_resource(row.resource_ref)
                    && token(row.source_id)
                    && hex_digest(row.content_id),
            )?;
            let transaction = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
            changed(transaction.execute(
                "INSERT INTO file_keys VALUES (?1,?2,?3,?4,?5,NULL,1)
                 ON CONFLICT(mxid,device,resource_ref,source_id) DO UPDATE SET age_key=NULL, revoked=1
                 WHERE content_id='' OR content_id=excluded.content_id",
                params![scope.mxid, scope.device, row.resource_ref, row.source_id, row.content_id],
            )?)?;
            if row.resource_ref.strip_prefix("chat:") == Some(row.source_id) {
                transaction.execute(
                    SCRUB_ATTACHMENTS,
                    params![scope.mxid, scope.device, row.source_id],
                )?;
            }
            let live: bool = transaction.query_row(
                LIVE_CONTENT,
                params![scope.mxid, scope.device, row.content_id],
                |row| row.get(0),
            )?;
            transaction.commit()?;
            Ok(json!({"revoked": true, "has_live_source": live}))
        }
        _ => {
            let row: Source<'_> = parse(value)?;
            validate(file_resource(row.resource_ref) && token(row.source_id))?;
            Ok(db.query_row(
                 "SELECT content_id,age_key,revoked,grant_id,permit_id,space_id,room_id,recorded_seq
                 FROM file_keys LEFT JOIN file_key_access USING(mxid,device,resource_ref,source_id)
                 WHERE mxid=?1 AND device=?2 AND resource_ref=?3 AND source_id=?4",
                params![scope.mxid, scope.device, row.resource_ref, row.source_id], |row| {
                    let revoked = row.get::<_, bool>(2)?;
                    let mut result = json!({"content_id":row.get::<_, String>(0)?, "age_key":row.get::<_, Option<String>>(1)?, "revoked":revoked});
                    if !revoked {
                        let permit = row.get::<_, String>(4)?;
                        let room = row.get::<_, String>(6)?;
                        result["access"] = if room.is_empty() {
                            json!({"grant_id":row.get::<_,String>(3)?, "permit_id":permit,"space_id":row.get::<_,String>(5)?})
                        } else {
                            let padded = row.get::<_,String>(7)?;
                            let seq = padded.trim_start_matches('0');
                            json!({"room_id":room,"permit_id":permit,"recorded_seq":if seq.is_empty() {"0"} else {seq}})
                        };
                    }
                    Ok(result)
                },
            ).optional()?.unwrap_or(Value::Null))
        }
    }
}

fn revocation_state(
    db: &mut Connection,
    method: &str,
    scope: &Scope<'_>,
    value: &Value,
) -> Result<Value, StateError> {
    if method == "file.put_revocation_state" {
        let row: RevocationState<'_> = parse(value)?;
        let (cursor, snapshot_cursor, head_cursor) = (
            cursor(row.cursor)?,
            cursor(row.snapshot_cursor)?,
            cursor(row.head_cursor)?,
        );
        let mut snapshot = serde_json::to_string(&row.snapshot).map_err(|_| StateError::Invalid)?;
        validate(
            token(row.stream)
                && snapshot_cursor <= cursor
                && cursor <= head_cursor
                && row.snapshot.is_object()
                && snapshot.len() <= MAX_SNAPSHOT,
        )?;
        if row.authoritative_reset {
            let global = row.stream == "global"
                || (row.stream.starts_with("s5:") && row.stream.ends_with(":global"));
            validate(global && cursor == snapshot_cursor && cursor == head_cursor)?;
        }
        // Keep the last committed cut readable while receiving a snapshot
        // larger than one helper frame. A retry starts a new staging set.
        let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let args = params![scope.mxid, scope.device, row.stream];
        if row.snapshot.get("part").is_some() {
            #[derive(Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Part<'a> {
                part: usize,
                count: usize,
                version: &'a str,
                data: &'a str,
            }
            let piece: Part<'_> = parse(&row.snapshot)?;
            validate(
                piece.part < piece.count
                    && piece.count <= 512
                    && token(piece.version)
                    && !piece.data.is_empty(),
            )?;
            if piece.part == 0 {
                tx.execute(
                    "DELETE FROM revocation_parts WHERE mxid=?1 AND device=?2 AND stream=?3",
                    args,
                )?;
            }
            let version = format!(
                "{cursor}:{snapshot_cursor}:{head_cursor}:{}:{}:{}",
                row.authoritative_reset, piece.version, piece.count
            );
            tx.execute(
                "INSERT OR REPLACE INTO revocation_parts VALUES (?1,?2,?3,?4,?5,?6)",
                params![
                    scope.mxid,
                    scope.device,
                    row.stream,
                    piece.part,
                    version,
                    snapshot
                ],
            )?;
            if piece.part + 1 < piece.count {
                tx.commit()?;
                return Ok(json!({"ok":true}));
            }
            let (count, combined):(usize,String) = tx.query_row(
                "SELECT count(*),json_group_array(json(payload) ORDER BY part) FROM revocation_parts
                 WHERE mxid=?1 AND device=?2 AND stream=?3 AND version=?4",
                params![scope.mxid,scope.device,row.stream,version],|r| Ok((r.get(0)?,r.get(1)?)))?;
            validate(count == piece.count)?;
            snapshot = combined;
        }
        tx.execute(
            "DELETE FROM revocation_parts WHERE mxid=?1 AND device=?2 AND stream=?3",
            args,
        )?;
        if row.authoritative_reset {
            // Commit dependent watermarks with the final snapshot part. Only
            // content checkpoints in this control-plane namespace are stale.
            let prefix = format!("{}content:", row.stream.trim_end_matches("global"));
            tx.execute(
                "DELETE FROM file_revocation_events
                 WHERE mxid=?1 AND device=?2 AND substr(stream,1,length(?3))=?3
                   AND (head_cursor<0,head_cursor)>(?4<0,?4)",
                params![scope.mxid, scope.device, prefix, head_cursor as i64],
            )?;
            tx.execute(
                "UPDATE file_key_access SET recorded_seq=?3
                 WHERE mxid=?1 AND device=?2 AND room_id<>'' AND recorded_seq>?3",
                params![
                    scope.mxid,
                    scope.device,
                    ordered_seq(Some(row.head_cursor))?
                ],
            )?;
        }
        let result = changed(tx.execute(
            "INSERT INTO file_revocation_events VALUES (?1,?2,?3,?4,?5,?6,?7)
             ON CONFLICT(mxid,device,stream) DO UPDATE SET cursor=excluded.cursor,
                 snapshot_cursor=excluded.snapshot_cursor, head_cursor=excluded.head_cursor, snapshot=excluded.snapshot
             WHERE ?8 OR ((cursor<0,cursor)<=(excluded.cursor<0,excluded.cursor)
               AND (snapshot_cursor<0,snapshot_cursor)<=(excluded.snapshot_cursor<0,excluded.snapshot_cursor)
               AND (head_cursor<0,head_cursor)<=(excluded.head_cursor<0,excluded.head_cursor)
               AND (cursor<>excluded.cursor OR snapshot_cursor<>excluded.snapshot_cursor OR snapshot=excluded.snapshot))",
            params![scope.mxid, scope.device, row.stream, cursor as i64, snapshot_cursor as i64, head_cursor as i64, snapshot,row.authoritative_reset],
        )?)?;
        tx.commit()?;
        return Ok(result);
    }
    let row: Stream<'_> = parse(value)?;
    validate(token(row.stream) && row.part < 512)?;
    let Some((cursor, snapshot_cursor, head_cursor, snapshot)) = db.query_row(
        "SELECT cursor,snapshot_cursor,head_cursor,
         CASE WHEN substr(snapshot,1,1)='[' THEN json_extract(snapshot,'$['||?4||']') ELSE snapshot END
         FROM file_revocation_events WHERE mxid=?1 AND device=?2 AND stream=?3",
        params![scope.mxid, scope.device, row.stream,row.part], |row| Ok((row.get::<_, i64>(0)?, row.get::<_, i64>(1)?,
            row.get::<_, i64>(2)?, row.get::<_, String>(3)?))
    ).optional()? else { return Ok(Value::Null); };
    let snapshot: Value =
        serde_json::from_str(&snapshot).map_err(|_| StateError::Local(LocalError::Storage))?;
    Ok(
        json!({"cursor":(cursor as u64).to_string(), "snapshot_cursor":(snapshot_cursor as u64).to_string(),
        "head_cursor":(head_cursor as u64).to_string(), "snapshot":snapshot}),
    )
}

fn policy(
    db: &Connection,
    method: &str,
    scope: &Scope<'_>,
    value: &Value,
) -> Result<Value, StateError> {
    if method == "file.put_policy" {
        let row: Policy = parse(value)?;
        validate(row.rate_limit_bytes_per_second >= 0 && row.cache_quota_bytes >= 0)?;
        return changed(db.execute(
            "INSERT INTO file_policy(mxid,device,contribute,rate_limit_bytes_per_second,cache_quota_bytes,allow_on_battery,allow_metered_network)
             VALUES (?1,?2,?3,?4,?5,?6,?7)
             ON CONFLICT(mxid,device) DO UPDATE SET contribute=excluded.contribute,
                rate_limit_bytes_per_second=excluded.rate_limit_bytes_per_second, cache_quota_bytes=excluded.cache_quota_bytes,
                allow_on_battery=excluded.allow_on_battery, allow_metered_network=excluded.allow_metered_network",
            params![scope.mxid, scope.device, row.contribute, row.rate_limit_bytes_per_second,
                row.cache_quota_bytes, row.allow_on_battery, row.allow_metered_network],
        )?);
    }
    validate(value.is_null() || value.as_object().is_some_and(|fields| fields.is_empty()))?;
    Ok(db.query_row(
        "SELECT contribute,rate_limit_bytes_per_second,cache_quota_bytes,allow_on_battery,allow_metered_network
         FROM file_policy WHERE mxid=?1 AND device=?2", params![scope.mxid, scope.device], |row| {
            Ok(json!({"contribute":row.get::<_, bool>(0)?, "rate_limit_bytes_per_second":row.get::<_, i64>(1)?,
                "cache_quota_bytes":row.get::<_, i64>(2)?, "allow_on_battery":row.get::<_, bool>(3)?, "allow_metered_network":row.get::<_, bool>(4)?}))
        }
    ).optional()?.unwrap_or_else(|| json!({"contribute":false, "rate_limit_bytes_per_second":0,
        "cache_quota_bytes":2147483648_u64, "allow_on_battery":false, "allow_metered_network":false})))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scope() -> Scope<'static> {
        Scope {
            mxid: "@alice:test",
            device: "A",
        }
    }

    #[test]
    fn file_transfer_status_survives_upgrades_updates_and_restart() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let db = Connection::open(&path).unwrap();
        db.execute_batch(
            "CREATE TABLE file_transfers (
                mxid TEXT NOT NULL, device TEXT NOT NULL, transfer_id TEXT NOT NULL,
                resource_ref TEXT NOT NULL, source_id TEXT NOT NULL, content_id TEXT NOT NULL,
                completed_bytes INTEGER NOT NULL, ciphertext_size INTEGER NOT NULL, bitfield BLOB NOT NULL,
                PRIMARY KEY (mxid,device,transfer_id)
             ) WITHOUT ROWID;",
        ).unwrap();
        let content = "ab".repeat(32);
        db.execute(
            "INSERT INTO file_transfers VALUES ('@alice:test','A','job','priv:abc','source',?1,12,100,X'80')",
            [&content],
        ).unwrap();
        drop(db);
        let job = json!({"transfer_id":"job"});
        let mut transfer = json!({"transfer_id":"job","resource_ref":"priv:abc","source_id":"source",
            "content_id":content,"completed_bytes":12,"ciphertext_size":100,"bitfield":"gA"});
        let get = |store: &LocalStore| {
            store
                .file_state("file.get_transfer", &scope(), &job)
                .unwrap()
        };
        assert_eq!(get(&LocalStore::open(&path).unwrap()), transfer);
        for status in [
            "queued",
            "active",
            "paused",
            "failed",
            "completed",
            "revoked",
        ] {
            transfer["status"] = json!(status);
            if status == "failed" {
                transfer["error"] = json!({"stage":"transport","reason":"REASON_UNAVAILABLE"});
            } else {
                transfer.as_object_mut().unwrap().remove("error");
            }
            LocalStore::open(&path)
                .unwrap()
                .file_state("file.put_transfer", &scope(), &transfer)
                .unwrap();
            let reopened = LocalStore::open(&path).unwrap();
            assert_eq!(get(&reopened), transfer);
            assert_eq!(
                reopened
                    .file_state("file.list_transfers", &scope(), &json!({}))
                    .unwrap()["items"],
                json!([transfer])
            );
        }
        transfer["status"] = json!("unknown");
        assert_eq!(
            LocalStore::open(&path)
                .unwrap()
                .file_state("file.put_transfer", &scope(), &transfer),
            Err(INVALID_PARAMS)
        );
    }

    #[test]
    fn unified_snapshot_commits_only_after_all_parts_and_survives_restart() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let call = |method, value| {
            LocalStore::open(&path)
                .unwrap()
                .file_state(method, &scope(), &value)
        };
        let part = |index, version| {
            json!({"stream":"s5:registration:global","cursor":"42","snapshot_cursor":"42","head_cursor":"45",
            "snapshot":{"part":index,"count":2,"version":version,"data":"a".repeat(120000)}})
        };
        let query = json!({"stream":"s5:registration:global"});
        call("file.put_revocation_state", part(0, "a")).unwrap();
        assert_eq!(
            call("file.get_revocation_state", query.clone()).unwrap(),
            Value::Null
        );
        assert!(call("file.put_revocation_state", part(1, "b")).is_err());
        call("file.put_revocation_state", part(1, "a")).unwrap();
        assert_eq!(
            call("file.get_revocation_state", query).unwrap()["snapshot"],
            part(0, "a")["snapshot"]
        );
        assert_eq!(
            call(
                "file.get_revocation_state",
                json!({"stream":"s5:registration:global","part":1})
            )
            .unwrap()["snapshot"],
            part(1, "a")["snapshot"]
        );
        assert_eq!(
            call(
                "file.get_revocation_state",
                json!({"stream":"s5:other:global"})
            )
            .unwrap(),
            Value::Null
        );
    }

    #[test]
    fn authoritative_global_snapshot_can_replace_a_higher_cursor() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let call = |method, value| {
            LocalStore::open(&path)
                .unwrap()
                .file_state(method, &scope(), &value)
        };
        let stream = "s5:device:global";
        let state = |n: &str| {
            json!({"stream":stream,"cursor":n,"snapshot_cursor":n,"head_cursor":n,
            "snapshot":{"active_revoked_source_ids":["gone"]}})
        };
        call("file.put_revocation_state", state("42")).unwrap();
        let content = "s5:device:content:abc";
        let mut cut = state("42");
        cut["stream"] = json!(content);
        call("file.put_revocation_state", cut.clone()).unwrap();
        cut["stream"] = json!("s5:other:content:abc");
        call("file.put_revocation_state", cut).unwrap();
        let lookup = json!({"source_id":"one","resource_ref":"chat:one"});
        let mut key = lookup.clone();
        key["age_key"] = json!(Base64::<UrlSafe, _>::new([42; 32]).encode());
        key["content_id"] = json!("ab".repeat(32));
        key["access"] = json!({"room_id":"!room:test","recorded_seq":"42","permit_id":"p"});
        call("file.put_key", key).unwrap();
        assert!(call("file.put_revocation_state", state("40")).is_err());
        let mut reset = state("40");
        reset["authoritative_reset"] = json!(true);
        call("file.put_revocation_state", reset.clone()).unwrap();
        reset["head_cursor"] = json!("41");
        assert_eq!(
            call("file.put_revocation_state", reset),
            Err(INVALID_PARAMS)
        );
        assert!(call("file.put_revocation_state", state("39")).is_err());
        let stored = call("file.get_revocation_state", json!({"stream":stream})).unwrap();
        assert_eq!(stored["cursor"], "40");
        assert_eq!(stored["snapshot"], state("40")["snapshot"]);
        assert_eq!(
            call("file.get_key", lookup.clone()).unwrap()["access"]["recorded_seq"],
            "40"
        );
        call(
            "file.revoke_key",
            json!({"source_kind":"room","source_id":"binding","resource_ref":"!room:test",
            "seq":"41","space_id":"space","permit_id":"","grant_id":"","content_id":""}),
        )
        .unwrap();
        assert_eq!(call("file.get_key", lookup), Ok(Value::Null));
        assert_eq!(
            call("file.get_revocation_state", json!({"stream":content})),
            Ok(Value::Null)
        );
        assert_eq!(
            call(
                "file.get_revocation_state",
                json!({"stream":"s5:other:content:abc"})
            )
            .unwrap()["cursor"],
            "42"
        );
        let mut fresh = state("40");
        fresh["stream"] = json!(content);
        call("file.put_revocation_state", fresh).unwrap();
    }

    #[test]
    fn file_revocation_cursors_compare_full_decimal_uint64_after_restart() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let state = |value: &str| {
            json!({"stream":"visitor","cursor":value,"snapshot_cursor":value,
            "head_cursor":value,"snapshot":{"version":value}})
        };
        let put = |value: &Value| {
            LocalStore::open(&path).unwrap().file_state(
                "file.put_revocation_state",
                &scope(),
                value,
            )
        };
        let mut previous = state("0");
        put(&previous).unwrap();
        for number in [i64::MAX as u64, 1 << 63, u64::MAX - 1, u64::MAX] {
            let current = state(&number.to_string());
            put(&current).unwrap();
            assert!(put(&previous).is_err());
            let stored = LocalStore::open(&path)
                .unwrap()
                .file_state(
                    "file.get_revocation_state",
                    &scope(),
                    &json!({"stream":"visitor"}),
                )
                .unwrap();
            for field in ["cursor", "snapshot_cursor", "head_cursor", "snapshot"] {
                assert_eq!(stored[field], current[field]);
            }
            previous = current;
        }
        for invalid in ["18446744073709551616", "-1", "+1", "01"] {
            assert_eq!(put(&state(invalid)), Err(INVALID_PARAMS));
        }
    }

    #[test]
    fn scoped_tombstone_precedes_chat_restart() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let call = |method, value| {
            LocalStore::open(&path)
                .unwrap()
                .file_state(method, &scope(), &value)
        };
        let lookup = json!({"resource_ref":"priv:v","source_id":"one"});
        let mut key = lookup.clone();
        key["content_id"] = json!("ab".repeat(32));
        key["age_key"] = json!(Base64::<UrlSafe, _>::new([42; 32]).encode());
        assert_eq!(call("file.put_key", key.clone()), Err(INVALID_PARAMS));
        key["access"] = json!({"grant_id":"","permit_id":"P","space_id":"A"});
        assert_eq!(call("file.put_key", key.clone()), Err(INVALID_PARAMS));
        assert_eq!(call("file.get_key", lookup.clone()), Ok(Value::Null));
        key["access"]["grant_id"] = json!("G");
        call("file.put_key", key.clone()).unwrap();
        assert_eq!(
            call("file.get_key", lookup.clone()).unwrap()["access"],
            key["access"]
        );
        let mut event = json!({"source_kind":"private_file","resource_ref":"priv:v","source_id":"one","content_id":"ab".repeat(32),"grant_id":"other","permit_id":"expired","space_id":"B"});
        call("file.revoke_key", event.clone()).unwrap();
        assert_eq!(
            call("file.get_key", lookup.clone()).unwrap()["revoked"],
            false
        );
        let mut other = key.clone();
        other["source_id"] = json!("two");
        other["access"]["permit_id"] = json!("");
        call("file.put_key", other.clone()).unwrap();
        event["grant_id"] = json!("G");
        call("file.revoke_key", event.clone()).unwrap();
        let other_lookup = json!({"resource_ref":"priv:v","source_id":"two"});
        assert_eq!(
            call("file.get_key", other_lookup.clone()).unwrap()["revoked"],
            false
        );
        event["source_id"] = json!("two");
        call("file.revoke_key", event).unwrap();
        assert_eq!(call("file.get_key", other_lookup).unwrap()["revoked"], true);
        assert_eq!(
            call("file.get_key", lookup).unwrap()["age_key"],
            Value::Null
        );
        assert!(call("file.put_key", key).is_err());
    }

    #[test]
    fn attachment_departure_allows_rejoin_but_withdrawal_is_permanent() {
        let local = LocalStore::open(Path::new(":memory:")).unwrap();
        let call = |method, value| local.file_state(method, &scope(), &value);
        let lookup = |id: &str| json!({"source_id":id,"resource_ref":format!("chat:{id}")});
        let put = |id: &str, room: &str, seq: &str, permit: &str| {
            let mut row = lookup(id);
            row["content_id"] = json!("ab".repeat(32));
            row["age_key"] = json!(Base64::<UrlSafe, _>::new([42; 32]).encode());
            row["access"] = json!({"room_id":room,"recorded_seq":seq,"permit_id":permit});
            call("file.put_key", row)
        };
        let room = "!room:test";
        assert_eq!(put("one", "", "0", ""), Err(INVALID_PARAMS));
        put("one", room, "0", "").unwrap();
        put("two", room, "9", "old").unwrap();
        assert_eq!(
            call("file.get_key", lookup("two")).unwrap()["access"],
            json!({"room_id":room,"recorded_seq":"9","permit_id":"old"})
        );
        put("other", "!other:test", "0", "").unwrap();
        let leave = json!({"source_kind":"room","source_id":"$join","resource_ref":room,
            "seq":"10","space_id":"space","permit_id":"","grant_id":"","content_id":""});
        call("file.revoke_key", leave.clone()).unwrap();
        for id in ["one", "two"] {
            assert_eq!(call("file.get_key", lookup(id)), Ok(Value::Null));
        }
        assert_eq!(
            call("file.get_key", lookup("other")).unwrap()["revoked"],
            false
        );
        // The file-domain withdrawal may follow a departure that already erased the key.
        let withdrawal = json!({"source_kind":"attachment","source_id":"one","resource_ref":"chat:one",
            "space_id":"","permit_id":"","grant_id":"","content_id":"ab".repeat(32)});
        call("file.revoke_key", withdrawal).unwrap();
        assert!(put("one", room, "10", "").is_err());
        put("two", room, "10", "new").unwrap();
        call("file.revoke_key", leave).unwrap();
        let mut event = json!({"source_kind":"attachment","source_id":"two","resource_ref":"",
            "space_id":"space","permit_id":"old","grant_id":"","content_id":""});
        call("file.revoke_key", event.clone()).unwrap();
        assert_eq!(
            call("file.get_key", lookup("two")).unwrap()["revoked"],
            false
        );
        event["permit_id"] = json!("new");
        call("file.revoke_key", event.clone()).unwrap();
        assert_eq!(call("file.get_key", lookup("two")), Ok(Value::Null));
        put("two", room, "12", "latest").unwrap();
        event["permit_id"] = json!("");
        call("file.revoke_key", event.clone()).unwrap();
        event["permit_id"] = json!("latest");
        call("file.revoke_key", event).unwrap();
        assert_eq!(
            call("file.get_key", lookup("two")).unwrap()["revoked"],
            true
        );
        assert!(put("two", room, "13", "").is_err());
    }

    #[test]
    fn file_chat_resource_accepts_the_entire_source_id() {
        let local = LocalStore::open(Path::new(":memory:")).unwrap();
        let call = |method, value| local.file_state(method, &scope(), &value);
        for length in [123, 124, 128, 129] {
            let source = "a".repeat(length);
            let lookup = json!({"resource_ref":format!("chat:{source}"),"source_id":source});
            let mut key = lookup.clone();
            key["content_id"] = json!("ab".repeat(32));
            let revoke = key.clone();
            key["access"] = json!({"room_id":"!room:test","recorded_seq":"0","permit_id":""});
            key["age_key"] = json!(Base64::<UrlSafe, _>::new([42; 32]).encode());
            if length == 129 {
                assert_eq!(call("file.put_key", key), Err(INVALID_PARAMS));
                continue;
            }
            call("file.put_key", key.clone()).unwrap();
            assert_eq!(
                call("file.get_key", lookup.clone()).unwrap()["age_key"],
                key["age_key"]
            );
            call("file.revoke_key", revoke).unwrap();
            assert_eq!(call("file.get_key", lookup).unwrap()["revoked"], true);
        }
    }

    #[test]
    fn file_revoke_scrubs_outgoing_secrets_and_preserves_idempotency_after_restart() {
        let directory = crate::storage::rpc_profile_root();
        let (path, _key) = crate::storage::test_local_database(directory.path());
        let local = LocalStore::open(&path).unwrap();
        let content = "ab".repeat(32);
        let age_key = Base64::<UrlSafe, _>::new([42; 32]).encode();
        let secret = Base64::<UrlSafe, _>::new([43; 32]).encode();
        let message = |source: &str| {
            serde_json::from_value::<Message>(json!({
                "kind":"attachment","media_kind":"file","filename":"data","mime_type":"text/plain",
                "plaintext_size":1,"ciphertext_size":100,"plaintext_sha256":"01".repeat(32),
                "content_id":content,"source_id":source,"age_key":age_key,"source_secret":secret
            }))
            .unwrap()
        };
        let room = "!room:test";
        let action = message("one");
        let scope = scope();
        for id in ["sent", "queued", "flight"] {
            local.enqueue(&scope, id, room, &action).unwrap();
            if id != "queued" {
                local
                    .prepare(
                        &scope,
                        id,
                        &Prepared {
                            generation: "first".into(),
                            trust_digest: "digest".into(),
                            ciphertext: json!({}),
                        },
                    )
                    .unwrap();
            }
        }
        local.confirm(&scope, "sent", room, "$sent").unwrap();
        local
            .enqueue(&scope, "other", room, &message("two"))
            .unwrap();
        let revoke = json!({"resource_ref":"chat:one","source_id":"one","content_id":content});
        local
            .file_state("file.revoke_key", &scope, &revoke)
            .unwrap();
        drop(local);
        let store = LocalStore::open(&path).unwrap();
        let payload = |id| {
            store
                .0
                .lock()
                .unwrap()
                .query_row(
                    "SELECT payload FROM outgoing WHERE operation_id=?1",
                    [id],
                    |row| row.get::<_, String>(0),
                )
                .unwrap()
        };
        for id in ["sent", "queued", "flight"] {
            let stored = payload(id);
            assert!(!stored.contains(&age_key) && !stored.contains(&secret));
            assert!(store.get(&scope, id).is_ok());
        }
        assert!(payload("other").contains(&secret));
        assert_eq!(
            store
                .enqueue(&scope, "sent", room, &action)
                .unwrap()
                .event_id
                .as_deref(),
            Some("$sent")
        );
        assert_eq!(
            store.get(&scope, "queued").unwrap().state,
            SendState::Cancelled
        );
        assert!(store.get(&scope, "flight").unwrap().prepared.is_some());
        assert!(
            store
                .enqueue(&scope, "sent", room, &message("two"))
                .is_err()
        );
        assert!(store.enqueue(&scope, "new", room, &action).is_err());
        assert!(!payload("sent").contains(&secret));
        store
            .file_state("file.revoke_key", &scope, &revoke)
            .unwrap();
        {
            let db = store.0.lock().unwrap();
            db.execute("ALTER TABLE file_transfers DROP COLUMN status", [])
                .unwrap();
            db.execute(
                "UPDATE outgoing SET payload=?1 WHERE operation_id='sent'",
                [serde_json::to_string(&action).unwrap()],
            )
            .unwrap();
        }
        drop(store);
        let upgraded = LocalStore::open(&path).unwrap();
        let restored = upgraded.enqueue(&scope, "sent", room, &action).unwrap();
        assert_eq!(restored.event_id.as_deref(), Some("$sent"));
        let Message::Attachment(attachment) = restored.payload else {
            panic!("missing attachment")
        };
        assert!(attachment.age_key.is_empty() && attachment.source_secret.is_empty());
    }

    #[test]
    fn file_queries_use_scope_and_lru_indexes() {
        let store = LocalStore::open(Path::new(":memory:")).unwrap();
        let db = store.0.lock().unwrap();
        for (query, args, index) in [
            (
                LIST_TRANSFERS,
                params!["user", "device", "", 17],
                "SEARCH file_transfers USING PRIMARY KEY",
            ),
            (
                LIST_CACHE,
                params!["user", "device", 0, "", 17],
                "SEARCH file_cache USING INDEX file_cache_lru",
            ),
            (
                LIVE_CONTENT,
                params!["user", "device", "content"],
                "INDEX file_keys_live_content",
            ),
            (
                "SELECT revoked OR content_id<>?5 FROM file_keys WHERE mxid=?1 AND device=?2 AND resource_ref=?3 AND source_id=?4",
                params!["user", "device", "resource", "source", "content"],
                "SEARCH file_keys USING PRIMARY KEY",
            ),
            (
                "SELECT cursor,snapshot_cursor,head_cursor,snapshot FROM file_revocation_events WHERE mxid=?1 AND device=?2 AND stream=?3",
                params!["user", "device", "stream"],
                "SEARCH file_revocation_events USING PRIMARY KEY",
            ),
            (
                SENT_ATTACHMENT,
                params!["user", "device", "room", "event"],
                "INDEX outgoing_event",
            ),
            (
                SCRUB_ATTACHMENTS,
                params!["user", "device", "source"],
                "INDEX outgoing_attachment_source",
            ),
        ] {
            let mut statement = db.prepare(&format!("EXPLAIN QUERY PLAN {query}")).unwrap();
            let plan: Vec<String> = statement
                .query_map(args, |row| row.get(3))
                .unwrap()
                .collect::<rusqlite::Result<_>>()
                .unwrap();
            assert!(plan.iter().any(|step| step.contains(index)), "{plan:?}");
            assert!(
                plan.iter().all(|step| !step.contains("TEMP B-TREE")),
                "{plan:?}"
            );
        }
    }

    #[test]
    fn file_state_tracks_resume_lru_and_irreversible_per_source_revocation() {
        let local = LocalStore::open(Path::new(":memory:")).unwrap();
        let scope = Scope {
            mxid: "@alice:test",
            device: "A",
        };
        let other = Scope {
            mxid: "@alice:test",
            device: "B",
        };
        let call = |method, value| local.file_state(method, &scope, &value);
        let content = "ab".repeat(32);
        let aged = "cd".repeat(32);
        let source = json!({"resource_ref":"chat:source-1","source_id":"source-1"});
        let mut key = source.clone();
        key["content_id"] = json!(content);
        let revoke = key.clone();
        key["access"] = json!({"room_id":"!room:test","recorded_seq":"0","permit_id":""});
        key["age_key"] = json!(Base64::<UrlSafe, _>::new([42; 32]).encode());
        assert_eq!(call("file.get_key", source.clone()), Ok(Value::Null));
        call("file.put_key", key.clone()).unwrap();
        let mut second_key = key.clone();
        second_key["source_id"] = json!("source-2");
        second_key["resource_ref"] = json!("chat:source-2");
        call("file.put_key", second_key.clone()).unwrap();
        assert_eq!(
            call("file.get_key", source.clone()).unwrap()["age_key"],
            key["age_key"]
        );
        assert_eq!(
            call("file.revoke_key", revoke).unwrap()["has_live_source"],
            true
        );
        assert!(call("file.put_key", key).is_err());
        assert_eq!(
            call("file.get_key", source.clone()).unwrap(),
            json!({"age_key":null,"content_id":content,"revoked":true})
        );
        assert_eq!(
            local.file_state("file.get_key", &other, &source),
            Ok(Value::Null)
        );
        second_key.as_object_mut().unwrap().remove("age_key");
        second_key.as_object_mut().unwrap().remove("access");
        assert_eq!(
            call("file.revoke_key", second_key).unwrap()["has_live_source"],
            false
        );

        let mut transfer = json!({"transfer_id":"job","resource_ref":"priv:example","source_id":"source-1",
            "content_id":content,"ciphertext_size":10000,"completed_bytes":12,"bitfield":"gA"});
        call("file.put_transfer", transfer.clone()).unwrap();
        transfer["completed_bytes"] = json!(99);
        transfer["bitfield"] = json!("wA");
        call("file.put_transfer", transfer.clone()).unwrap();
        let job = json!({"transfer_id":"job"});
        assert_eq!(call("file.get_transfer", job.clone()), Ok(transfer.clone()));
        assert_eq!(
            call("file.list_transfers", json!({})).unwrap()["items"],
            json!([transfer])
        );
        call("file.delete_transfer", job.clone()).unwrap();
        assert_eq!(call("file.get_transfer", job), Ok(Value::Null));

        for id in [&content, &aged] {
            call(
                "file.put_cache",
                json!({"content_id":id,"ciphertext_size":10000,"accessed_at":10}),
            )
            .unwrap();
        }
        call(
            "file.touch_cache",
            json!({"content_id":content,"accessed_at":20}),
        )
        .unwrap();
        call(
            "file.touch_cache",
            json!({"content_id":content,"accessed_at":5}),
        )
        .unwrap();
        assert_eq!(
            call("file.list_cache", json!({})).unwrap()["items"][0]["content_id"],
            aged
        );
        call("file.delete_cache", json!({"content_id":aged})).unwrap();
        assert_eq!(
            call("file.list_cache", json!({})).unwrap()["items"][0]["accessed_at"],
            20
        );

        let mut snapshot = json!({"stream":content,"cursor":"5","head_cursor":"7",
            "snapshot_cursor":"5","snapshot":{"active_revoked_source_ids":["source-1"]}});
        call("file.put_revocation_state", snapshot.clone()).unwrap();
        let stream = json!({"stream":content});
        assert_eq!(
            call("file.get_revocation_state", stream.clone()).unwrap()["snapshot"],
            snapshot["snapshot"]
        );
        snapshot["snapshot"] = json!({});
        assert!(call("file.put_revocation_state", snapshot).is_err());
        assert_eq!(
            call("file.get_revocation_state", stream).unwrap()["head_cursor"],
            "7"
        );

        let policy = json!({"contribute":true,"rate_limit_bytes_per_second":128,
            "cache_quota_bytes":99,"allow_on_battery":true,"allow_metered_network":false});
        assert_eq!(
            call("file.get_policy", json!({})).unwrap()["cache_quota_bytes"],
            2147483648_u64
        );
        let initial = local.file_identity(&scope).unwrap();
        call("file.put_policy", policy.clone()).unwrap();
        assert_eq!(call("file.get_policy", json!({})), Ok(policy));
        assert_eq!(
            initial.as_bytes(),
            local.file_identity(&scope).unwrap().as_bytes()
        );
        assert_ne!(
            initial.as_bytes(),
            local.file_identity(&other).unwrap().as_bytes()
        );
    }
}

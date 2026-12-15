use std::{path::Path, sync::Mutex};

use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use zeroize::Zeroizing;

use crate::storage::sha256;

mod files;

pub(crate) const SENDER_JOIN_EXPIRED: &str = "sender_join_expired";
const SENT_ATTACHMENT: &str =
    "SELECT EXISTS(SELECT 1 FROM outgoing WHERE mxid=?1 AND device=?2 AND room_id=?3
     AND event_id=?4 AND state='sent' AND json_extract(payload, '$.kind')='attachment')";

pub(crate) struct LocalStore(Mutex<Connection>);

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum LocalError {
    Storage,
    Conflict,
    Missing,
}

impl From<rusqlite::Error> for LocalError {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}

pub(crate) struct Scope<'a> {
    pub mxid: &'a str,
    pub device: &'a str,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Watermark {
    pub event_id: Option<String>,
    pub token: String,
    pub join_event_id: String,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub(crate) enum Message {
    Attachment(crate::identity::files::Attachment),
    Text {
        #[serde(rename = "text")]
        body: String,
    },
    Reply {
        #[serde(rename = "target_event_id")]
        target: String,
        #[serde(rename = "text")]
        body: String,
    },
    Edit {
        #[serde(rename = "target_event_id")]
        target: String,
        #[serde(rename = "text")]
        body: String,
    },
    Redact {
        #[serde(rename = "target_event_id")]
        target: String,
    },
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub(crate) enum SendState {
    #[serde(rename = "sending")]
    Queued,
    #[serde(rename = "reconciling")]
    InFlight,
    Sent,
    Cancelled,
}

#[derive(Debug, Serialize)]
pub(crate) struct Operation {
    pub operation_id: String,
    pub txn_id: String,
    pub room_id: String,
    pub state: SendState,
    pub event_id: Option<String>,
    pub pending_members: Vec<String>,
    pub last_error: Option<String>,
    #[serde(rename = "action")]
    pub payload: Message,
    #[serde(skip)]
    pub sender_join_event_id: Option<String>,
    #[serde(skip)]
    sender_join_changed: bool,
    #[serde(skip)]
    pub prepared: Option<Prepared>,
    #[serde(skip)]
    pub cleared: bool,
    #[serde(skip)]
    pub redacted: bool,
}

impl Operation {
    pub fn sender_join_expired(&self) -> bool {
        self.state == SendState::Queued && self.last_error.as_deref() == Some(SENDER_JOIN_EXPIRED)
    }

    pub fn retry_blocked(&self) -> bool {
        self.state == SendState::Queued
            && (self.sender_join_expired() || self.sender_join_for_send().is_none())
    }

    pub fn sender_join_for_send(&self) -> Option<&str> {
        if self.sender_join_changed {
            None
        } else {
            self.sender_join_event_id.as_deref()
        }
    }
}

#[derive(Clone, Debug, Deserialize, Serialize)]
pub(crate) struct Prepared {
    pub generation: String,
    pub trust_digest: String,
    pub ciphertext: Value,
}

impl LocalStore {
    pub fn open(path: &Path) -> Result<Self, LocalError> {
        let mut connection = Connection::open(path)?;
        connection.execute_batch(
            "PRAGMA journal_mode = WAL;
             PRAGMA synchronous = FULL;",
        )?;
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS queue_memberships (
                mxid TEXT NOT NULL,
                device TEXT NOT NULL,
                room_id TEXT NOT NULL,
                join_event_id TEXT NOT NULL,
                PRIMARY KEY (mxid, device, room_id)
             );
             CREATE TABLE IF NOT EXISTS outgoing (
                mxid TEXT NOT NULL,
                device TEXT NOT NULL,
                operation_id TEXT NOT NULL,
                txn_id TEXT NOT NULL CHECK(txn_id = operation_id),
                room_id TEXT NOT NULL,
                payload TEXT NOT NULL,
                digest BLOB NOT NULL,
                state TEXT NOT NULL CHECK(state IN ('queued', 'in_flight', 'sent', 'cancelled')),
                prepared TEXT,
                event_id TEXT,
                pending_members TEXT NOT NULL DEFAULT '[]',
                last_error TEXT,
                sender_join_event_id TEXT,
                sender_join_changed INTEGER NOT NULL DEFAULT 0,
                PRIMARY KEY (mxid, device, operation_id)
             );
             CREATE INDEX IF NOT EXISTS outgoing_event ON outgoing(mxid, device, room_id, event_id);
             CREATE INDEX IF NOT EXISTS outgoing_attachment_source
                ON outgoing(mxid, device, json_extract(payload, '$.source_id'))
                WHERE json_extract(payload, '$.kind') = 'attachment';
             CREATE INDEX IF NOT EXISTS outgoing_redaction
                ON outgoing(mxid, room_id, json_extract(payload, '$.target_event_id'))
                WHERE state = 'sent' AND json_extract(payload, '$.kind') = 'redact';
             CREATE TABLE IF NOT EXISTS room_redactions (
                mxid TEXT NOT NULL,
                room_id TEXT NOT NULL,
                event_id TEXT NOT NULL,
                PRIMARY KEY (mxid, room_id, event_id)
             );
             CREATE TABLE IF NOT EXISTS contacts (
                mxid TEXT NOT NULL,
                device TEXT NOT NULL,
                peer TEXT NOT NULL,
                fingerprint TEXT NOT NULL,
                PRIMARY KEY (mxid, device, peer)
             );
             CREATE TABLE IF NOT EXISTS room_clear (
                mxid TEXT NOT NULL,
                device TEXT NOT NULL,
                room_id TEXT NOT NULL,
                boundary_event_id TEXT NOT NULL,
                PRIMARY KEY (mxid, device, room_id)
             );
             CREATE TABLE IF NOT EXISTS member_confirmations (
                mxid TEXT NOT NULL,
                device TEXT NOT NULL,
                room_id TEXT NOT NULL,
                generation TEXT NOT NULL,
                peer TEXT NOT NULL,
                peer_device TEXT NOT NULL,
                proof TEXT NOT NULL,
                reply_pending INTEGER NOT NULL,
                PRIMARY KEY (mxid, device, room_id, generation, peer, peer_device)
             );",
        )?;
        files::initialize(&transaction)?;
        let has_sender_join: bool = transaction.query_row(
            "SELECT EXISTS(SELECT 1 FROM pragma_table_info('outgoing') WHERE name = 'sender_join_event_id')",
            [],
            |row| row.get(0),
        )?;
        if !has_sender_join {
            transaction.execute(
                "ALTER TABLE outgoing ADD COLUMN sender_join_event_id TEXT",
                [],
            )?;
        }
        let has_sender_join_changed: bool = transaction.query_row(
            "SELECT EXISTS(SELECT 1 FROM pragma_table_info('outgoing') WHERE name = 'sender_join_changed')",
            [],
            |row| row.get(0),
        )?;
        if !has_sender_join_changed {
            transaction.execute_batch(
                "ALTER TABLE outgoing ADD COLUMN sender_join_changed INTEGER NOT NULL DEFAULT 0;
                 UPDATE outgoing SET sender_join_changed = 1
                 WHERE state IN ('queued', 'in_flight') AND sender_join_event_id IS NOT NULL
                    AND EXISTS(SELECT 1 FROM queue_memberships
                        WHERE mxid = outgoing.mxid AND device = outgoing.device
                        AND room_id = outgoing.room_id AND join_event_id <> outgoing.sender_join_event_id);",
            )?;
        }
        let has_blocked: bool = transaction.query_row(
            "SELECT EXISTS(SELECT 1 FROM pragma_table_info('queue_memberships') WHERE name = 'blocked')",
            [],
            |row| row.get(0),
        )?;
        if !has_blocked {
            transaction.execute_batch(
                "ALTER TABLE queue_memberships ADD COLUMN blocked INTEGER NOT NULL DEFAULT 0;
                 INSERT INTO queue_memberships (mxid, device, room_id, join_event_id, blocked)
                 SELECT mxid, device, room_id, sender_join_event_id, 1 FROM outgoing
                 WHERE sender_join_event_id IS NOT NULL AND state IN ('queued', 'in_flight')
                 ON CONFLICT (mxid, device, room_id) DO UPDATE SET blocked = 1
                 WHERE queue_memberships.join_event_id <> excluded.join_event_id;",
            )?;
        }
        transaction.commit()?;
        Ok(Self(Mutex::new(connection)))
    }

    pub fn observe_join(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
        join: &str,
    ) -> Result<bool, LocalError> {
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let previous = transaction
            .query_row(
                "SELECT join_event_id, blocked FROM queue_memberships
                 WHERE mxid = ?1 AND device = ?2 AND room_id = ?3",
                params![scope.mxid, scope.device, room_id],
                |row| Ok((row.get::<_, String>(0)?, row.get::<_, bool>(1)?)),
            )
            .optional()?;
        let Some((original, blocked)) = previous else {
            return Ok(false);
        };
        if original != join {
            transaction.execute(
                "UPDATE queue_memberships SET blocked = 1
                 WHERE mxid = ?1 AND device = ?2 AND room_id = ?3 AND blocked = 0",
                params![scope.mxid, scope.device, room_id],
            )?;
            Self::expire_previous_join(&transaction, scope, room_id, join)?;
        }
        transaction.commit()?;
        Ok(blocked || original != join)
    }

    fn expire_previous_join(
        connection: &Connection,
        scope: &Scope<'_>,
        room_id: &str,
        join: &str,
    ) -> Result<(), LocalError> {
        connection.execute(
            "UPDATE outgoing SET sender_join_changed = 1
             WHERE mxid = ?1 AND device = ?2 AND room_id = ?3
                AND state IN ('queued', 'in_flight') AND sender_join_changed = 0
                AND sender_join_event_id <> ?4",
            params![scope.mxid, scope.device, room_id, join],
        )?;
        Ok(())
    }

    pub fn record_queue_membership(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
        join_event_id: Option<&str>,
    ) -> Result<(), LocalError> {
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let Some(join) = join_event_id else {
            connection.execute(
                "UPDATE queue_memberships SET blocked = 1
                 WHERE mxid = ?1 AND device = ?2 AND room_id = ?3",
                params![scope.mxid, scope.device, room_id],
            )?;
            return Ok(());
        };
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let changed = transaction.execute(
            "INSERT INTO queue_memberships (mxid, device, room_id, join_event_id)
             VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT (mxid, device, room_id) DO UPDATE SET join_event_id = excluded.join_event_id, blocked = 0
             WHERE join_event_id <> excluded.join_event_id OR blocked <> 0",
            params![scope.mxid, scope.device, room_id, join],
        )?;
        if changed != 0 {
            Self::expire_previous_join(&transaction, scope, room_id, join)?;
        }
        transaction.commit()?;
        Ok(())
    }

    pub fn enqueue(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
        room_id: &str,
        payload: &Message,
    ) -> Result<Operation, LocalError> {
        self.try_enqueue(scope, operation_id, room_id, payload, false)?
            .ok_or(LocalError::Storage)
    }

    pub fn try_enqueue(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
        room_id: &str,
        payload: &Message,
        require_known: bool,
    ) -> Result<Option<Operation>, LocalError> {
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        if require_known && transaction.query_row(
            "SELECT NOT EXISTS(SELECT 1 FROM outgoing WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3)
                AND NOT EXISTS(SELECT 1 FROM queue_memberships WHERE mxid = ?1 AND device = ?2 AND room_id = ?4)",
            params![scope.mxid, scope.device, operation_id, room_id],
            |row| row.get::<_, bool>(0),
        )? {
            return Ok(None);
        }
        if let Message::Edit { target, .. } = payload
            && transaction.query_row(
                SENT_ATTACHMENT,
                params![scope.mxid, scope.device, room_id, target],
                |row| row.get::<_, bool>(0),
            )?
        {
            return Err(LocalError::Conflict);
        }
        let blocked = if let Message::Attachment(attachment) = payload {
            files::key_revoked(
                &transaction,
                scope,
                &attachment.resource_ref(),
                &attachment.source_id,
                &attachment.content_id,
            )?
        } else {
            false
        };
        let payload =
            Zeroizing::new(serde_json::to_string(payload).map_err(|_| LocalError::Storage)?);
        let digest = sha256(payload.as_bytes()).ok_or(LocalError::Storage)?;
        if !blocked {
            transaction.execute(
                "INSERT INTO outgoing (mxid, device, operation_id, txn_id, room_id, payload, digest, state, sender_join_event_id)
                 VALUES (?1, ?2, ?3, ?3, ?4, ?5, ?6, 'queued',
                    (SELECT join_event_id FROM queue_memberships
                     WHERE mxid = ?1 AND device = ?2 AND room_id = ?4 AND blocked = 0))
                 ON CONFLICT (mxid, device, operation_id) DO NOTHING",
                params![scope.mxid, scope.device, operation_id, room_id, payload.as_str(), digest.as_slice()],
            )?;
        }
        let (operation, stored_digest) =
            Self::lookup(&transaction, scope, operation_id).map_err(|error| match error {
                LocalError::Missing if blocked => LocalError::Conflict,
                other => other,
            })?;
        if operation.room_id != room_id || stored_digest != digest {
            return Err(LocalError::Conflict);
        }
        transaction.commit()?;
        Ok(Some(operation))
    }

    pub fn get(&self, scope: &Scope<'_>, operation_id: &str) -> Result<Operation, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        Self::lookup(&connection, scope, operation_id).map(|(operation, _)| operation)
    }

    pub fn confirmed_operation(
        &self,
        scope: &Scope<'_>,
        room: &str,
        event: &str,
    ) -> Result<Option<String>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        Ok(connection
            .query_row(
                "SELECT operation_id FROM outgoing
             WHERE mxid = ?1 AND device = ?2 AND room_id = ?3 AND event_id = ?4 AND state = 'sent'
             GROUP BY event_id HAVING count(*) = 1",
                params![scope.mxid, scope.device, room, event],
                |row| row.get(0),
            )
            .optional()?)
    }

    fn lookup(
        connection: &Connection,
        scope: &Scope<'_>,
        operation_id: &str,
    ) -> Result<(Operation, Vec<u8>), LocalError> {
        let (txn_id, room_id, state, payload, prepared, event_id, digest, pending, last_error, cleared, sender_join_event_id, sender_join_changed) = connection
            .query_row(
                "SELECT txn_id, room_id, state, payload, prepared, event_id, digest, pending_members, last_error,
                     EXISTS(SELECT 1 FROM room_clear WHERE room_clear.mxid = outgoing.mxid
                            AND room_clear.device = outgoing.device AND room_clear.room_id = outgoing.room_id
                            AND outgoing.rowid <= COALESCE(json_extract(boundary_event_id, '$.operation_position'), 9223372036854775807)),
                     sender_join_event_id, sender_join_changed
                 FROM outgoing WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3",
                params![scope.mxid, scope.device, operation_id],
                |row| {
                    Ok((
                        row.get(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, String>(2)?,
                        row.get::<_, String>(3)?,
                        row.get::<_, Option<String>>(4)?,
                        row.get::<_, Option<String>>(5)?,
                        row.get(6)?,
                        row.get::<_, String>(7)?,
                        row.get(8)?,
                        row.get(9)?,
                        row.get(10)?,
                        row.get(11)?,
                    ))
                },
            )
            .optional()?
            .ok_or(LocalError::Missing)?;
        let state = match state.as_str() {
            "queued" => SendState::Queued,
            "in_flight" => SendState::InFlight,
            "sent" => SendState::Sent,
            "cancelled" => SendState::Cancelled,
            _ => return Err(LocalError::Storage),
        };
        let payload = Zeroizing::new(payload);
        let payload = serde_json::from_str(&payload).map_err(|_| LocalError::Storage)?;
        let edit_target = match &payload {
            Message::Edit { target, .. } => Some(target.as_str()),
            _ => None,
        };
        let redacted = Self::lookup_redaction(
            connection,
            scope,
            &room_id,
            event_id.as_deref(),
            edit_target,
        )?;
        let prepared = prepared
            .map(|value| serde_json::from_str(&value))
            .transpose()
            .map_err(|_| LocalError::Storage)?;
        Ok((
            Operation {
                operation_id: operation_id.to_owned(),
                txn_id,
                room_id,
                state,
                event_id,
                pending_members: serde_json::from_str(&pending).map_err(|_| LocalError::Storage)?,
                last_error,
                payload,
                sender_join_event_id,
                sender_join_changed,
                prepared,
                cleared,
                redacted,
            },
            digest,
        ))
    }

    pub fn pending(&self, scope: &Scope<'_>, after: i64) -> Result<Vec<(i64, String)>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let mut statement = connection.prepare(
            "SELECT rowid, operation_id FROM outgoing
             WHERE mxid = ?1 AND device = ?2 AND rowid > ?3
             AND (state = 'in_flight' OR (state = 'queued' AND last_error IS NOT ?4))
             ORDER BY rowid LIMIT 4",
        )?;
        let rows = statement.query_map(
            params![scope.mxid, scope.device, after, SENDER_JOIN_EXPIRED],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        Ok(rows.collect::<rusqlite::Result<_>>()?)
    }

    pub fn operations(
        &self,
        scope: &Scope<'_>,
        room: &str,
        after: i64,
        limit: usize,
    ) -> Result<Vec<(i64, Operation)>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let mut statement = connection.prepare(
            "SELECT rowid, operation_id FROM outgoing WHERE mxid = ?1 AND device = ?2
             AND room_id = ?3 AND rowid > ?4 ORDER BY rowid LIMIT ?5",
        )?;
        let rows = statement.query_map(
            params![scope.mxid, scope.device, room, after, limit],
            |row| Ok((row.get(0)?, row.get::<_, String>(1)?)),
        )?;
        rows.map(|row| {
            let (position, operation_id) = row?;
            let (operation, _) = Self::lookup(&connection, scope, &operation_id)?;
            Ok((position, operation))
        })
        .collect()
    }

    pub fn prepare(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
        prepared: &Prepared,
    ) -> Result<(), LocalError> {
        let prepared = serde_json::to_string(prepared).map_err(|_| LocalError::Storage)?;
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let changed = connection.execute(
            "UPDATE outgoing SET state = 'in_flight', prepared = ?4
             WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3 AND state = 'queued'
             AND last_error IS NOT ?5 AND sender_join_changed = 0",
            params![
                scope.mxid,
                scope.device,
                operation_id,
                prepared,
                SENDER_JOIN_EXPIRED
            ],
        )?;
        if changed != 1 {
            return Err(LocalError::Conflict);
        }
        Ok(())
    }

    pub fn confirm(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
        room_id: &str,
        event_id: &str,
    ) -> Result<(), LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let changed = connection.execute(
            "UPDATE outgoing SET state = 'sent', event_id = ?5, prepared = NULL,
                pending_members = '[]', last_error = NULL
             WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3 AND room_id = ?4
             AND (state = 'in_flight' OR (state = 'sent' AND event_id = ?5))",
            params![scope.mxid, scope.device, operation_id, room_id, event_id],
        )?;
        if changed != 1 {
            return Err(LocalError::Conflict);
        }
        Ok(())
    }

    pub fn mark_unsent(&self, scope: &Scope<'_>, operation_id: &str) -> Result<(), LocalError> {
        let changed = self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "UPDATE outgoing SET state = 'queued', prepared = NULL
             WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3 AND state = 'in_flight'",
            params![scope.mxid, scope.device, operation_id],
        )?;
        if changed != 1 {
            return Err(LocalError::Conflict);
        }
        Ok(())
    }

    pub fn expire_sender_join(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
    ) -> Result<(), LocalError> {
        let changed = self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "UPDATE outgoing SET state = 'queued', prepared = NULL,
                pending_members = '[]', last_error = ?4
             WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3 AND state IN ('queued', 'in_flight')",
            params![scope.mxid, scope.device, operation_id, SENDER_JOIN_EXPIRED],
        )?;
        if changed != 1 {
            return Err(LocalError::Conflict);
        }
        Ok(())
    }

    pub fn send_problem(
        &self,
        scope: &Scope<'_>,
        operation_id: &str,
        error: &str,
        pending_members: Option<&[&str]>,
    ) -> Result<(), LocalError> {
        let pending_members = pending_members
            .map(serde_json::to_string)
            .transpose()
            .map_err(|_| LocalError::Storage)?;
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "UPDATE outgoing SET pending_members = COALESCE(?4, pending_members), last_error = ?5
             WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3
             AND (state = 'in_flight' OR (state = 'queued' AND last_error IS NOT ?6))",
            params![
                scope.mxid,
                scope.device,
                operation_id,
                pending_members,
                error,
                SENDER_JOIN_EXPIRED
            ],
        )?;
        Ok(())
    }

    pub fn cancel(&self, scope: &Scope<'_>, operation_id: &str) -> Result<Operation, LocalError> {
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let (mut operation, _) = Self::lookup(&transaction, scope, operation_id)?;
        match operation.state {
            SendState::Queued => {
                transaction.execute(
                    "UPDATE outgoing SET state = 'cancelled', pending_members = '[]', last_error = NULL
                     WHERE mxid = ?1 AND device = ?2 AND operation_id = ?3",
                    params![scope.mxid, scope.device, operation_id],
                )?;
                operation.state = SendState::Cancelled;
                operation.pending_members.clear();
                operation.last_error = None;
            }
            SendState::Cancelled => {}
            SendState::InFlight | SendState::Sent => return Err(LocalError::Conflict),
        }
        transaction.commit()?;
        Ok(operation)
    }

    pub fn set_contact(
        &self,
        scope: &Scope<'_>,
        user: &str,
        fingerprint: &str,
    ) -> Result<(), LocalError> {
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "INSERT INTO contacts VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT (mxid, device, peer) DO UPDATE SET fingerprint = excluded.fingerprint",
            params![scope.mxid, scope.device, user, fingerprint],
        )?;
        Ok(())
    }

    pub fn restore_contact(
        &self,
        scope: &Scope<'_>,
        user: &str,
        root: &str,
    ) -> Result<(), LocalError> {
        let changed = self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "INSERT INTO contacts VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT(mxid, device, peer) DO UPDATE SET fingerprint = excluded.fingerprint
             WHERE contacts.fingerprint = excluded.fingerprint",
            params![scope.mxid, scope.device, user, root],
        )?;
        if changed != 1 {
            return Err(LocalError::Conflict);
        }
        Ok(())
    }

    pub fn contact(&self, scope: &Scope<'_>, user: &str) -> Result<Option<String>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        Ok(connection
            .query_row(
                "SELECT fingerprint FROM contacts WHERE mxid = ?1 AND device = ?2 AND peer = ?3",
                params![scope.mxid, scope.device, user],
                |row| row.get(0),
            )
            .optional()?)
    }

    pub fn boundary(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
    ) -> Result<Option<Watermark>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let boundary: Option<String> = connection
            .query_row(
                "SELECT boundary_event_id FROM room_clear WHERE mxid = ?1 AND device = ?2
                 AND room_id = ?3",
                params![scope.mxid, scope.device, room_id],
                |row| row.get(0),
            )
            .optional()?;
        boundary
            .map(|value| serde_json::from_str(&value))
            .transpose()
            .map_err(|_| LocalError::Storage)
    }

    pub fn record_redactions(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
        targets: &[String],
    ) -> Result<(), LocalError> {
        if targets.is_empty() {
            return Ok(());
        }
        let mut connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let transaction = connection.transaction()?;
        for target in targets {
            transaction.execute(
                "INSERT INTO room_redactions VALUES (?1, ?2, ?3) ON CONFLICT DO NOTHING",
                params![scope.mxid, room_id, target],
            )?;
        }
        transaction.commit()?;
        Ok(())
    }

    pub fn is_redacted(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
        event_id: &str,
    ) -> Result<bool, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        Self::lookup_redaction(&connection, scope, room_id, Some(event_id), None)
    }

    fn lookup_redaction(
        connection: &Connection,
        scope: &Scope<'_>,
        room_id: &str,
        event_id: Option<&str>,
        edit_target: Option<&str>,
    ) -> Result<bool, LocalError> {
        if event_id.is_none() && edit_target.is_none() {
            return Ok(false);
        }
        Ok(connection.query_row(
            "SELECT EXISTS(
                SELECT 1 FROM room_redactions
                WHERE mxid = ?1 AND room_id = ?2 AND event_id IN (?3, ?4)
                UNION ALL
                SELECT 1 FROM outgoing
                WHERE mxid = ?1 AND room_id = ?2 AND state = 'sent'
                  AND json_extract(payload, '$.kind') = 'redact'
                  AND json_extract(payload, '$.target_event_id') IN (?3, ?4)
             )",
            params![scope.mxid, room_id, event_id, edit_target],
            |row| row.get(0),
        )?)
    }

    pub fn clear(
        &self,
        scope: &Scope<'_>,
        room_id: &str,
        boundary: &Watermark,
    ) -> Result<(), LocalError> {
        let boundary = serde_json::to_string(boundary).map_err(|_| LocalError::Storage)?;
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "INSERT INTO room_clear VALUES (?1, ?2, ?3, json_set(?4, '$.operation_position',
                (SELECT COALESCE(MAX(rowid), 0) FROM outgoing WHERE mxid = ?1 AND device = ?2 AND room_id = ?3)))
             ON CONFLICT (mxid, device, room_id)
             DO UPDATE SET boundary_event_id = excluded.boundary_event_id",
            params![scope.mxid, scope.device, room_id, boundary],
        )?;
        Ok(())
    }

    pub fn restore(&self, scope: &Scope<'_>, room_id: &str) -> Result<(), LocalError> {
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "DELETE FROM room_clear WHERE mxid = ?1 AND device = ?2 AND room_id = ?3",
            params![scope.mxid, scope.device, room_id],
        )?;
        Ok(())
    }

    pub fn record_proof(
        &self,
        scope: &Scope<'_>,
        room: &str,
        generation: &str,
        peer: (&str, &str),
        proof: &Value,
        reply_pending: bool,
    ) -> Result<(), LocalError> {
        let proof = serde_json::to_string(proof).map_err(|_| LocalError::Storage)?;
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "INSERT INTO member_confirmations VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
             ON CONFLICT (mxid, device, room_id, generation, peer, peer_device) DO UPDATE
                SET proof = excluded.proof, reply_pending = MAX(reply_pending, excluded.reply_pending)",
            params![scope.mxid, scope.device, room, generation, peer.0, peer.1, proof, reply_pending],
        )?;
        Ok(())
    }

    pub fn proofs(
        &self,
        scope: &Scope<'_>,
        room: &str,
        generation: &str,
        peer: &str,
    ) -> Result<Vec<(String, Value)>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let mut statement = connection.prepare(
            "SELECT peer_device, proof FROM member_confirmations WHERE mxid = ?1 AND device = ?2
                AND room_id = ?3 AND generation = ?4 AND peer = ?5",
        )?;
        let proofs = statement.query_map(
            params![scope.mxid, scope.device, room, generation, peer],
            |row| Ok((row.get(0)?, row.get::<_, String>(1)?)),
        )?;
        proofs
            .map(|row| {
                let (device, proof) = row?;
                Ok((
                    device,
                    serde_json::from_str(&proof).map_err(|_| LocalError::Storage)?,
                ))
            })
            .collect()
    }

    pub fn next_proof_reply(
        &self,
        scope: &Scope<'_>,
        after: i64,
    ) -> Result<Option<(i64, Value)>, LocalError> {
        let connection = self.0.lock().map_err(|_| LocalError::Storage)?;
        let result = connection
            .query_row(
                "SELECT rowid, proof FROM member_confirmations WHERE mxid = ?1 AND device = ?2
             AND rowid > ?3 AND reply_pending = 1 ORDER BY rowid LIMIT 1",
                params![scope.mxid, scope.device, after],
                |row| Ok((row.get(0)?, row.get::<_, String>(1)?)),
            )
            .optional()?;
        result
            .map(|(row, proof)| {
                Ok((
                    row,
                    serde_json::from_str(&proof).map_err(|_| LocalError::Storage)?,
                ))
            })
            .transpose()
    }

    pub fn finish_proof_reply(&self, row: i64) -> Result<(), LocalError> {
        self.0.lock().map_err(|_| LocalError::Storage)?.execute(
            "UPDATE member_confirmations SET reply_pending = 0 WHERE rowid = ?1",
            [row],
        )?;
        Ok(())
    }
}

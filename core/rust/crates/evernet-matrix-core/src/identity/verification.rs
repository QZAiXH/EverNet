use std::collections::BTreeMap;

use matrix_sdk::{
    encryption::verification::{
        SasState, Verification, VerificationRequest, VerificationRequestState,
    },
    ruma::{
        UserId,
        events::key::verification::{
            VerificationMethod, request::ToDeviceKeyVerificationRequestEvent,
        },
    },
};
use tokio::sync::{Mutex, Notify};

use super::*;

const MAX_FLOWS: usize = 16;

#[derive(Default)]
struct FlowState {
    requests: Mutex<BTreeMap<String, VerificationRequest>>,
    changed: Notify,
}

#[derive(Clone, Default)]
pub(super) struct Flows(Arc<FlowState>);

impl Flows {
    async fn insert(&self, request: VerificationRequest) -> Result<(), RpcError> {
        let mut requests = self.0.requests.lock().await;
        if requests.len() >= MAX_FLOWS && !requests.contains_key(request.flow_id()) {
            return Err(VERIFICATION_ERROR);
        }
        requests.insert(request.flow_id().to_owned(), request);
        self.0.changed.notify_one();
        Ok(())
    }

    pub(super) async fn clear(&self) {
        self.0.requests.lock().await.clear();
    }

    pub(super) async fn project(self, events: Events, generation: u64) {
        use futures_util::{StreamExt, stream::FuturesUnordered};

        let mut watchers = FuturesUnordered::new();
        let mut watched = std::collections::BTreeSet::new();
        loop {
            tokio::select! {
                Some(flow) = watchers.next() => {
                    self.0.requests.lock().await.remove(&flow);
                    watched.remove(&flow);
                }
                _ = self.0.changed.notified() => {
                    for (flow, request) in self.0.requests.lock().await.iter() {
                        if watched.insert(flow.clone()) {
                            watchers.push(watch_flow(request.clone(), events.clone(), generation));
                        }
                    }
                }
            }
        }
    }
}

impl MatrixService {
    pub(super) fn install_verification_handler(&self, client: &Client, user: &UserId) {
        let flows = Arc::downgrade(&self.verification.0);
        let user = user.to_owned();
        client.add_event_handler(
            move |event: ToDeviceKeyVerificationRequestEvent, client: Client| {
                let flows = flows.clone();
                let user = user.clone();
                async move {
                    if event.sender != user
                        || client.device_id() == Some(&event.content.from_device)
                    {
                        return;
                    }
                    let Some(flows) = flows.upgrade() else {
                        return;
                    };
                    if let Some(request) = client
                        .encryption()
                        .get_verification_request(&event.sender, &event.content.transaction_id)
                        .await
                        && !request.is_passive()
                    {
                        let _ = Flows(flows).insert(request).await;
                    }
                }
            },
        );
    }

    pub(super) async fn request_self(&self) -> RpcResult {
        let client = self.client()?;
        let user = client.user_id().ok_or(NO_SESSION)?;
        let encryption = client.encryption();
        let identity = encryption
            .request_user_identity(user)
            .await
            .map_err(|_| VERIFICATION_ERROR)?
            .ok_or(VERIFICATION_ERROR)?;
        if !encryption
            .has_devices_to_verify_against()
            .await
            .map_err(|_| VERIFICATION_ERROR)?
        {
            return Err(VERIFICATION_ERROR);
        }
        let request = identity
            .request_verification_with_methods(vec![VerificationMethod::SasV1])
            .await
            .map_err(|_| VERIFICATION_ERROR)?;
        let state = request_state(&request);
        self.verification.insert(request).await?;
        Ok(state)
    }

    pub(super) async fn verification_action(&self, method: &str, flow: &str) -> RpcResult {
        self.client()?;
        let request = self
            .verification
            .0
            .requests
            .lock()
            .await
            .get(flow)
            .cloned()
            .ok_or(VERIFICATION_ERROR)?;
        if request.is_done() || request.is_cancelled() || request.is_passive() {
            return Err(VERIFICATION_ERROR);
        }
        match method {
            "verification.accept" => {
                if !matches!(request.state(), VerificationRequestState::Requested { .. }) {
                    return Err(VERIFICATION_ERROR);
                }
                request
                    .accept_with_methods(vec![VerificationMethod::SasV1])
                    .await
                    .map_err(|_| VERIFICATION_ERROR)?;
            }
            "verification.start_sas" => {
                if !request.is_ready() {
                    return Err(VERIFICATION_ERROR);
                }
                request
                    .start_sas()
                    .await
                    .map_err(|_| VERIFICATION_ERROR)?
                    .ok_or(VERIFICATION_ERROR)?;
            }
            "verification.cancel" => request.cancel().await.map_err(|_| VERIFICATION_ERROR)?,
            "verification.confirm_sas" | "verification.mismatch_sas" => {
                let VerificationRequestState::Transitioned {
                    verification: Verification::SasV1(sas),
                } = request.state()
                else {
                    return Err(VERIFICATION_ERROR);
                };
                if !matches!(sas.state(), SasState::KeysExchanged { .. }) {
                    return Err(VERIFICATION_ERROR);
                }
                if method == "verification.confirm_sas" {
                    sas.confirm().await
                } else {
                    sas.mismatch().await
                }
                .map_err(|_| VERIFICATION_ERROR)?;
            }
            _ => return Err(INVALID_PARAMS),
        }
        Ok(request_state(&request))
    }
}

async fn watch_flow(request: VerificationRequest, events: Events, generation: u64) -> String {
    use futures_util::{StreamExt, stream};

    let flow = request.flow_id().to_owned();
    let changes = request.changes();
    let mut request_changes = std::pin::pin!(stream::iter([request.state()]).chain(changes));
    let mut latest = Value::Null;
    while let Some(state) = request_changes.next().await {
        match state {
            VerificationRequestState::Transitioned {
                verification: Verification::SasV1(sas),
            } => {
                let changes = sas.changes();
                if !sas.we_started()
                    && matches!(sas.state(), SasState::Started { .. })
                    && sas.accept().await.is_err()
                {
                    emit(&events, generation, json!({
                        "flowId": flow, "stage": "error", "error": "Matrix verification could not proceed"
                    })).await;
                    break;
                }
                let mut changes = std::pin::pin!(stream::iter([sas.state()]).chain(changes));
                while let Some(state) = changes.next().await {
                    let terminal = matches!(state, SasState::Done { .. } | SasState::Cancelled(_));
                    let current = sas_state(&flow, state);
                    if current != latest {
                        emit(&events, generation, current.clone()).await;
                        latest = current;
                    }
                    if terminal {
                        break;
                    }
                }
                break;
            }
            _ => {
                let terminal = matches!(
                    state,
                    VerificationRequestState::Done | VerificationRequestState::Cancelled(_)
                );
                let current = project_request(&flow, state);
                if current != latest {
                    emit(&events, generation, current.clone()).await;
                    latest = current;
                }
                if terminal {
                    break;
                }
            }
        }
    }
    flow
}

async fn emit(events: &Events, generation: u64, mut state: Value) {
    state["sessionGeneration"] = json!(generation);
    events.send("event.verification_updated", state).await;
}

fn request_state(request: &VerificationRequest) -> Value {
    project_request(request.flow_id(), request.state())
}

fn project_request(flow: &str, state: VerificationRequestState) -> Value {
    let stage = match state {
        VerificationRequestState::Created { .. } => "created",
        VerificationRequestState::Requested { .. } => "requested",
        VerificationRequestState::Ready { .. } => "ready",
        VerificationRequestState::Transitioned {
            verification: Verification::SasV1(sas),
        } => {
            return sas_state(flow, sas.state());
        }
        VerificationRequestState::Transitioned { .. } => "error",
        VerificationRequestState::Done => "done",
        VerificationRequestState::Cancelled(_) => "cancelled",
    };
    verification_data(flow, stage)
}

fn sas_state(flow: &str, state: SasState) -> Value {
    let stage = match state {
        SasState::Created { .. } | SasState::Started { .. } | SasState::Accepted { .. } => {
            "started"
        }
        SasState::KeysExchanged { emojis, decimals } => {
            let emojis = emojis.map(|value| {
                value
                    .emojis
                    .map(|emoji| json!({"symbol": emoji.symbol, "description": emoji.description}))
            });
            return json!({
                "flowId": flow, "stage": "keys_exchanged", "emojis": emojis, "decimals": decimals,
            });
        }
        SasState::Confirmed => "confirmed",
        SasState::Done { .. } => "done",
        SasState::Cancelled(_) => "cancelled",
    };
    verification_data(flow, stage)
}

fn verification_data(flow: &str, stage: &str) -> Value {
    json!({
        "flowId": flow, "stage": stage,
        "error": match stage {
            "cancelled" => Some("Matrix verification was cancelled"),
            "error" => Some("Matrix verification could not proceed"),
            _ => None,
        },
    })
}

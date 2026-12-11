import type { ErrorResponse } from '../gen/ts/evernet/v1/reason'
import type { RevocationBatch, WatchRevocationsWebSocketResponse } from '../gen/ts/evernet/v1/s2_control_plane'

type Assert<Condition extends true> = Condition
type IsFrame<Value> = Value extends WatchRevocationsWebSocketResponse ? true : false

export type WebSocketFrameContract = [
  Assert<IsFrame<{ batch: RevocationBatch }>>,
  Assert<IsFrame<{ error: ErrorResponse }>>,
  Assert<IsFrame<Record<never, never>> extends false ? true : false>,
  Assert<IsFrame<{ batch: RevocationBatch; error: ErrorResponse }> extends false ? true : false>,
  Assert<IsFrame<{ outcome: { batch: RevocationBatch } }> extends false ? true : false>,
]

import type { ErrorResponse } from '../gen/ts/evernet/v1/reason'
import type { S5RevocationBatch, S5WatchRevocationsWebSocketResponse } from '../gen/ts/evernet/v1/s5'

type Assert<Condition extends true> = Condition
type IsFrame<Value> = Value extends S5WatchRevocationsWebSocketResponse ? true : false

export type WebSocketFrameContract = [
  Assert<IsFrame<{ batch: S5RevocationBatch }>>,
  Assert<IsFrame<{ error: ErrorResponse }>>,
  Assert<IsFrame<Record<never, never>> extends false ? true : false>,
  Assert<IsFrame<{ batch: S5RevocationBatch; error: ErrorResponse }> extends false ? true : false>,
  Assert<IsFrame<{ outcome: { batch: S5RevocationBatch } }> extends false ? true : false>,
]

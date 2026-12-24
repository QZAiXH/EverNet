import { expect, test } from 'vitest'
import vectors from '../../../protocol/testdata/s5-vectors.json'
import {
  validLoginReset, validDiagnosticHeaders, validDiagnosticReceipt, validServiceAccess,
  type S5WatchRevocationsWebSocketResponse, type ServiceAccess,
  type GetRevocationSnapshotResponse,
} from './index'

test('S5 login reset preserves opt-in and rejects malformed credentials', () => {
  for (const { body, valid } of vectors.reset) {
    expect(validLoginReset(body)).toBe(valid)
  }
})

test('S5 ZIP upload headers and retention receipts', () => {
  for (const { body, valid } of vectors.upload) {
    expect(validDiagnosticHeaders(body.contentType, body.contentLength)).toBe(valid)
  }
  for (const { body, valid } of vectors.receipt) {
    expect(validDiagnosticReceipt(body)).toBe(valid)
  }
})

test('S5 service access and DNS label', () => {
  for (const { body, valid } of vectors.publish) {
    expect(validServiceAccess(body.access, body.alias)).toBe(valid)
  }
})

test('unified snapshot sequence numbers round trip beyond MAX_SAFE_INTEGER', () => {
  const snapshot: GetRevocationSnapshotResponse = JSON.parse(JSON.stringify(vectors.snapshot[0].body))
  const frame: S5WatchRevocationsWebSocketResponse = { batch: snapshot.batch! }
  expect(frame.batch.events?.map(event => event.seq)).toEqual([
    '9007199254740993', '9007199254740994', '9007199254740995',
  ])
  expect(snapshot.snapshotCursor).toBe(frame.batch.headCursor)
})

// @ts-expect-error S5 has no wildcard transport
const wildcard: ServiceAccess = { protocol: '*', ports: [80] }

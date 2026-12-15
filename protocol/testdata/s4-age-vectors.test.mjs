import assert from 'node:assert/strict'
import { createDecipheriv, createHmac, createPrivateKey, createPublicKey, diffieHellman, hkdfSync } from 'node:crypto'
import { readFileSync } from 'node:fs'
import test from 'node:test'

const vector = JSON.parse(readFileSync(new URL('./s4-vectors.json', import.meta.url)))
const raw = (value) => Buffer.from(value, 'base64url')

function agePublicKey(publicKey) {
  const alphabet = 'qpzry9x8gf2tvdw0s3jn54khce6mua7l'
  const bits = Array.from(publicKey, (byte) => byte.toString(2).padStart(8, '0')).join('')
  const words = bits.match(/.{1,5}/g).map((word) => Number.parseInt(word.padEnd(5, '0'), 2))
  const prefix = [...'age'].map((character) => character.charCodeAt(0))
  const generators = [0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3]
  let checksum = 1
  for (const word of [...prefix.map((code) => code >> 5), 0, ...prefix.map((code) => code & 31), ...words, 0, 0, 0, 0, 0, 0]) {
    const top = checksum >> 25
    checksum = ((checksum & 0x1ffffff) << 5) ^ word
    for (const [index, generator] of generators.entries()) {
      if ((top >> index) & 1) checksum ^= generator
    }
  }
  checksum ^= 1
  return 'age1' + [...words, ...[25, 20, 15, 10, 5, 0].map((shift) => (checksum >> shift) & 31)]
    .map((word) => alphabet[word]).join('')
}

function decryptSingleChunkAge(ciphertext, identity) {
  const header = /^age-encryption\.org\/v1\n-> X25519 ([A-Za-z0-9+/]{43})\n([A-Za-z0-9+/]{43})\n--- ([A-Za-z0-9+/]{43})\n/.exec(ciphertext.toString('latin1'))
  assert.ok(header)
  const [, ephemeralB64, stanzaB64, macB64] = header
  const ephemeral = Buffer.from(ephemeralB64, 'base64')
  const privateKey = createPrivateKey({
    key: Buffer.concat([Buffer.from('302e020100300506032b656e04220420', 'hex'), identity]),
    format: 'der', type: 'pkcs8',
  })
  const recipientJWK = createPublicKey(privateKey).export({ format: 'jwk' })
  const ephemeralKey = createPublicKey({ key: { ...recipientJWK, x: ephemeral.toString('base64url') }, format: 'jwk' })
  const shared = diffieHellman({ privateKey, publicKey: ephemeralKey })
  const derive = (key, salt, info) => hkdfSync('sha256', key, salt, info, 32)
  const decrypt = (key, nonce, data) => {
    const cipher = createDecipheriv('chacha20-poly1305', key, nonce, { authTagLength: 16 })
    cipher.setAuthTag(data.subarray(-16))
    return Buffer.concat([cipher.update(data.subarray(0, -16)), cipher.final()])
  }

  const wrapKey = derive(shared, Buffer.concat([ephemeral, raw(recipientJWK.x)]), 'age-encryption.org/v1/X25519')
  const fileKey = decrypt(wrapKey, Buffer.alloc(12), Buffer.from(stanzaB64, 'base64'))
  assert.equal(fileKey.length, 16)
  const headerMAC = createHmac('sha256', derive(fileKey, Buffer.alloc(0), 'header'))
    .update(header[0].slice(0, -(macB64.length + 2))).digest()
  assert.deepEqual(headerMAC, Buffer.from(macB64, 'base64'))

  const body = ciphertext.subarray(header[0].length)
  assert.ok(body.length <= 65536 + 16 + 16)
  const nonce = Buffer.alloc(12)
  nonce[11] = 1
  return decrypt(derive(fileKey, body.subarray(0, 16), 'payload'), nonce, body.subarray(16))
}

test('decrypts the age v1 X25519 grant fixture with Node crypto', () => {
  const envelope = vector.key_envelope
  const encrypted = raw(envelope.ciphertext)
  const identity = raw(envelope.recipient_x25519_private_key)
  const payload = decryptSingleChunkAge(encrypted, identity).toString('utf8')
  assert.equal(payload, envelope.plaintext_json)
  assert.deepEqual(JSON.parse(payload), envelope.plaintext)
  assert.equal(agePublicKey(raw(envelope.plaintext.visitor_device_age_pub)), envelope.recipient)
  assert.equal(envelope.plaintext.visitor_device_age_pub, vector.file_enc_key_bind.device_age_pub)
  assert.equal(envelope.plaintext.visitor_device_ref, vector.file_enc_key_bind.device_ref)
  assert.equal(envelope.plaintext.resource_ref, vector.file_manifest.resource_ref)
  assert.equal(envelope.plaintext.content_id, vector.canonical_info.content_id)
  assert.equal(envelope.plaintext.source_id, vector.file_permits[0].payload.source_id)

  const tampered = Buffer.from(encrypted)
  tampered[tampered.length - 1] ^= 1
  assert.throws(() => decryptSingleChunkAge(tampered, identity))
  assert.throws(() => decryptSingleChunkAge(encrypted, Buffer.alloc(32, 99)))
  assert.equal(decryptSingleChunkAge(raw(vector.canonical_info.ciphertext), raw(envelope.plaintext.file_key)).toString('utf8'), 'EverNet S4 demo\n')
})

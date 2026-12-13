import { createHash } from 'node:crypto'
import { expect, it } from 'vitest'
import { decodeQr, decodeQrRaster, encodeQr, qrSvg } from './s3-qr'
import { spaceInviteCode } from './s3-invitations'

const invitation = 'evernet://space-invite?v=1&code=independent-fixture'
const contact = `evernet://contact?v=1&mxid=${'a'.repeat(500)}&mk=abc`
const quartileMaskFive = `
1111111011001110010011011100101111111
1000001010011000100100000000101000001
1011101001001000111111001001101011101
1011101001001111000011001100001011101
1011101000011010100111010000001011101
1000001001001001001001100000001000001
1111111010101010101010101010101111111
0000000000110101011100000010100000000
0100001110111001011010101001010000011
1101110111001010010101111100010110000
0101001001110110101000100100001100011
1111110011110111001110001001100101001
0110011110101111010000010010001100001
0011110101010101001011110101100101000
0110111101000110111010100111111100001
1101110011111011101011111000000001111
0010111000000011111011101111011110111
0010110010000011100000000011100101100
1010011111101110101001101101100100101
0001100001000010100100110010100111010
1011111001101100110010111111111111101
1011010000100101100110110111000111100
0000011101101111100110001111101100011
1111000000010110010000100100100100000
0011001101100000001000010101101000001
1101100101011011110000011100000100100
1011101001011110001111100111110001011
1011100111110010100000100000000111110
1000101111110010100000010101111110110
0000000010000101011010010000100011000
1111111010100111010001110000101011001
1000001000100111010100110001100011010
1011101000100001110001010101111111101
1011101001111111110001001100111000010
1011101001101110011101100110000100001
1000001010101001101110101001100101001
1111111001110001000010011000101001001
`.trim().split('\n').map((row) => Array.from(row, Number))

it.each([
  ['空间邀请', invitation, '7b5afcb63b1bd38e4d9ebbc35faa4c9d4280f430bf5de79be139269e442f5bbc'],
  ['长名片', contact, '6c19bcb2596343812d7925a306bc307eb31608e04cdd0d39f457e4522b3dc405'],
])('%s 生成的矩阵与独立实现的参考向量一致', (_scenario, value, digest) => {
  const grid = encodeQr(value)
  expect(createHash('sha256').update(grid.map((row) => row.join('')).join('')).digest('hex')).toBe(digest)
  expect(decodeQr(grid)).toBe(value)
  expect(qrSvg(value)).toMatchObject({ size: grid.length + 8, source: expect.stringContaining('shape-rendering="crispEdges"') })
})

it('读取其他纠错级别和掩模，拒绝旋转及破损符号', () => {
  expect(decodeQr(quartileMaskFive)).toBe(invitation)
  const rotated = quartileMaskFive.map((row, index) => row.map((_, column) => quartileMaskFive[row.length - 1 - column][index]))
  expect(() => decodeQr(rotated)).toThrow(/无法识别/)
  const damaged = quartileMaskFive.map((row) => row.slice())
  damaged.at(-1)![damaged.length - 1] ^= 1
  expect(() => decodeQr(damaged)).toThrow(/无法识别/)
})

it('从非整数缩放且边距不等的正向像素图定位二维码', () => {
  const scale = 3.7
  const readPixel = (x: number, y: number) =>
    quartileMaskFive[Math.floor((y - 11) / scale)]?.[Math.floor((x - 22) / scale)] ?? 0
  expect(decodeQrRaster(174, 165, readPixel)).toBe(invitation)
  expect(() => decodeQrRaster(174, 165, () => 0)).toThrow(/无法识别/)
})

it('只从规范邀请链接提取加入码，并兼容裸码', () => {
  expect(spaceInviteCode(` ${invitation} `)).toBe('independent-fixture')
  expect(spaceInviteCode('independent-fixture')).toBe('independent-fixture')
  for (const malformed of [`${invitation}&code=other`, `${invitation}#extra`, invitation.replace('v=1', 'v=2'), contact]) {
    expect(() => spaceInviteCode(malformed)).toThrow(/有效/)
  }
})

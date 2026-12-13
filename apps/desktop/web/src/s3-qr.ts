type Module = [number, number]
type Grid = number[][]

const parityPerBlock = [
  [7, 10, 15, 20, 26, 18, 20, 24, 30, 18, 20, 24, 26, 30, 22, 24, 28, 30, 28, 28, 28, 28, 30, 30, 26, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30],
  [10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26, 26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28],
  [13, 22, 18, 26, 18, 24, 18, 22, 20, 24, 28, 26, 24, 20, 30, 24, 28, 28, 26, 30, 28, 30, 30, 30, 30, 28, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30],
  [17, 28, 22, 16, 22, 28, 26, 26, 24, 28, 24, 28, 22, 24, 24, 30, 28, 28, 26, 28, 30, 24, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30, 30],
]

const blockCount = [
  [1, 1, 1, 1, 1, 2, 2, 2, 2, 4, 4, 4, 4, 4, 6, 6, 6, 6, 7, 8, 8, 9, 9, 10, 12, 12, 12, 13, 14, 15, 16, 17, 18, 19, 19, 20, 21, 22, 24, 25],
  [1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16, 17, 17, 18, 20, 21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49],
  [1, 1, 2, 2, 4, 4, 6, 6, 8, 8, 8, 10, 12, 16, 12, 17, 16, 18, 21, 20, 23, 23, 25, 27, 29, 34, 34, 35, 38, 40, 43, 45, 48, 51, 53, 56, 59, 62, 65, 68],
  [1, 1, 2, 4, 4, 4, 5, 6, 8, 8, 11, 11, 16, 16, 18, 16, 19, 21, 25, 25, 25, 34, 30, 32, 35, 37, 40, 42, 45, 48, 51, 54, 57, 60, 63, 66, 70, 74, 77, 81],
]

const formatLevel = [1, 0, 3, 2]
const masks = [
  (x: number, y: number) => (x + y) % 2 === 0,
  (_x: number, y: number) => y % 2 === 0,
  (x: number) => x % 3 === 0,
  (x: number, y: number) => (x + y) % 3 === 0,
  (x: number, y: number) => (Math.floor(x / 3) + Math.floor(y / 2)) % 2 === 0,
  (x: number, y: number) => x * y % 2 + x * y % 3 === 0,
  (x: number, y: number) => (x * y % 2 + x * y % 3) % 2 === 0,
  (x: number, y: number) => ((x + y) % 2 + x * y % 3) % 2 === 0,
]

const bit = (value: number, offset: number) => (value >>> offset) & 1
const side = (version: number) => 17 + 4 * version
const scanError = () => new Error('无法识别二维码。请选择正向、清晰的 PNG 或 SVG。')

function checkBits(data: number, width: number, polynomial: number) {
  let remainder = data << width
  for (let index = 30; index >= width; index--) {
    if (bit(remainder, index)) remainder ^= polynomial << (index - width)
  }
  return (data << width) | remainder
}

function formatPositions(size: number): [Module[], Module[]] {
  const first: Module[] = [[8, 0], [8, 1], [8, 2], [8, 3], [8, 4], [8, 5], [8, 7], [8, 8], [7, 8]]
  for (let column = 5; column >= 0; column--) first.push([column, 8])
  const second: Module[] = []
  for (let offset = 1; offset <= 8; offset++) second.push([size - offset, 8])
  for (let offset = 7; offset >= 1; offset--) second.push([8, size - offset])
  return [first, second]
}

function formatValue(level: number, mask: number) {
  return checkBits(formatLevel[level] * 8 + mask, 10, 0x537) ^ 0x5412
}

function functionGrid(version: number, level: number, mask: number): Grid {
  const size = side(version)
  const grid = Array.from({ length: size }, () => Array<number>(size).fill(-1))
  function square(x: number, y: number, radius: number, colors: number[]) {
    for (let row = Math.max(0, y - radius); row <= Math.min(size - 1, y + radius); row++) {
      for (let column = Math.max(0, x - radius); column <= Math.min(size - 1, x + radius); column++) {
        grid[row][column] = colors[Math.max(Math.abs(x - column), Math.abs(y - row))]
      }
    }
  }
  for (let offset = 0; offset < size; offset++) {
    grid[6][offset] = grid[offset][6] = 1 - offset % 2
  }
  square(3, 3, 4, [1, 1, 0, 1, 0])
  square(size - 4, 3, 4, [1, 1, 0, 1, 0])
  square(3, size - 4, 4, [1, 1, 0, 1, 0])

  if (version > 1) {
    const count = Math.floor(version / 7) + 2
    const step = Math.floor((version * 8 + count * 3 + 5) / (4 * count - 4)) * 2
    const centers = [6, ...Array.from({ length: count - 1 }, (_, index) => size - 7 - step * index).reverse()]
    const last = centers.at(-1)
    for (const y of centers) {
      for (const x of centers) {
        if ((x === 6 && (y === 6 || y === last)) || (x === last && y === 6)) continue
        square(x, y, 2, [1, 0, 1])
      }
    }
  }
  if (version >= 7) {
    const info = checkBits(version, 12, 0x1f25)
    for (let index = 0; index < 18; index++) {
      const near = Math.floor(index / 3)
      const far = size - 11 + index % 3
      grid[near][far] = grid[far][near] = bit(info, index)
    }
  }
  const format = formatValue(level, mask)
  for (const copy of formatPositions(size)) copy.forEach(([x, y], index) => { grid[y][x] = bit(format, index) })
  grid[size - 8][8] = 1
  return grid
}

function dataPositions(grid: Grid) {
  const positions: Module[] = []
  let upward = true
  for (let column = grid.length - 1; column > 0; column -= 2) {
    if (column === 6) column--
    for (let index = 0; index < grid.length; index++) {
      const row = upward ? grid.length - 1 - index : index
      if (grid[row][column] < 0) positions.push([column, row])
      if (grid[row][column - 1] < 0) positions.push([column - 1, row])
    }
    upward = !upward
  }
  return positions
}

const powers = new Uint8Array(510)
const logarithms = new Uint8Array(256)
for (let index = 0, value = 1; index < 255; index++) {
  powers[index] = powers[index + 255] = value
  logarithms[value] = index
  value <<= 1
  if (value > 255) value ^= 0x11d
}

const multiply = (left: number, right: number) => left && right ? powers[logarithms[left] + logarithms[right]] : 0

function parity(data: Uint8Array, count: number) {
  let polynomial = Uint8Array.of(1)
  for (let index = 0; index < count; index++) {
    const next = new Uint8Array(polynomial.length + 1)
    polynomial.forEach((coefficient, position) => {
      next[position] ^= coefficient
      next[position + 1] ^= multiply(coefficient, powers[index])
    })
    polynomial = next
  }
  const remainder = new Uint8Array(data.length + count)
  remainder.set(data)
  for (let offset = 0; offset < data.length; offset++) {
    const lead = remainder[offset]
    polynomial.forEach((coefficient, index) => { remainder[offset + index] ^= multiply(lead, coefficient) })
  }
  return remainder.subarray(data.length)
}

function layout(version: number, level: number, total: number) {
  const count = blockCount[level][version - 1]
  const ecc = parityPerBlock[level][version - 1]
  const shortSize = Math.floor(total / count) - ecc
  const lengths = Array.from({ length: count }, (_, index) => shortSize + Number(index >= count - total % count))
  const interleaving: [number, number][] = []
  for (let column = 0; column <= shortSize; column++) {
    lengths.forEach((length, block) => { if (column < length) interleaving.push([block, column]) })
  }
  for (let column = 0; column < ecc; column++) {
    lengths.forEach((length, block) => { interleaving.push([block, length + column]) })
  }
  return { ecc, lengths, interleaving, dataBytes: total - count * ecc }
}

export function encodeQr(text: string): Grid {
  const bytes = new TextEncoder().encode(text)
  for (let version = 1; version <= 40; version++) {
    const level = 0
    const mask = 0
    const grid = functionGrid(version, level, mask)
    const positions = dataPositions(grid)
    const plan = layout(version, level, Math.floor(positions.length / 8))
    const countBits = version < 10 ? 8 : 16
    if (4 + countBits + bytes.length * 8 > plan.dataBytes * 8) continue
    const data = new Uint8Array(plan.dataBytes)
    let offset = 0
    function write(value: number, width: number) {
      for (let place = width - 1; place >= 0; place--, offset++) {
        data[offset >>> 3] |= bit(value, place) << (7 - offset % 8)
      }
    }
    write(4, 4)
    write(bytes.length, countBits)
    bytes.forEach((value) => write(value, 8))
    for (let index = Math.ceil((offset + 4) / 8), pad = 0xec; index < data.length; index++, pad ^= 0xfd) data[index] = pad
    let start = 0
    const blocks = plan.lengths.map((length) => {
      const blockData = data.subarray(start, start += length)
      const block = new Uint8Array(length + plan.ecc)
      block.set(blockData)
      block.set(parity(blockData, plan.ecc), length)
      return block
    })
    const words = plan.interleaving.map(([block, column]) => blocks[block][column])
    positions.forEach(([x, y], index) => {
      grid[y][x] = bit(words[index >>> 3] ?? 0, 7 - index % 8) ^ Number(masks[mask](x, y))
    })
    return grid
  }
  throw new Error('链接过长，无法生成二维码。')
}

export function qrSvg(text: string) {
  const grid = encodeQr(text)
  const size = grid.length + 8
  const path = grid.map((row, y) => row.map((dark, x) => dark ? `M${x + 4} ${y + 4}h1v1h-1z` : '').join('')).join('')
  return { size, path, source: `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${size} ${size}" width="${size * 8}" height="${size * 8}" shape-rendering="crispEdges"><rect fill="white" width="${size}" height="${size}"/><path fill="black" d="${path}"/></svg>` }
}

function segments(data: Uint8Array, version: number) {
  let cursor = 0
  let result = ''
  const group = version < 10 ? 0 : version < 27 ? 1 : 2
  const alphabet = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ $%*+-./:'
  function read(width: number) {
    if (cursor + width > data.length * 8) throw scanError()
    let value = 0
    for (let index = 0; index < width; index++, cursor++) value = value * 2 + bit(data[cursor >>> 3], 7 - cursor % 8)
    return value
  }
  while (cursor + 4 <= data.length * 8) {
    const mode = read(4)
    if (mode === 0) break
    if (mode === 7) {
      if (read(8) !== 26) throw scanError()
    } else if (mode === 4) {
      const size = read(group === 0 ? 8 : 16)
      const bytes = Uint8Array.from({ length: size }, () => read(8))
      result += new TextDecoder('utf-8', { fatal: true }).decode(bytes)
    } else if (mode === 2) {
      let size = read(9 + group * 2)
      for (; size >= 2; size -= 2) {
        const code = read(11)
        if (code >= 45 * 45) throw scanError()
        result += alphabet[Math.floor(code / 45)] + alphabet[code % 45]
      }
      if (size) {
        const code = read(6)
        if (code >= 45) throw scanError()
        result += alphabet[code]
      }
    } else if (mode === 1) {
      for (let size = read(10 + group * 2); size > 0; size -= 3) {
        const count = Math.min(size, 3)
        const digits = String(read(count * 3 + 1))
        if (digits.length > count) throw scanError()
        result += digits.padStart(count, '0')
      }
    } else throw scanError()
  }
  if (!result) throw scanError()
  return result
}

export function decodeQr(grid: Grid) {
  const version = (grid.length - 17) / 4
  if (version < 1 || version > 40 || !Number.isInteger(version) || grid.some((row) => row.length !== grid.length)) throw scanError()
  const formats = formatPositions(grid.length).map((copy) =>
    copy.reduce((value, [x, y], index) => value | (grid[y][x] << index), 0))
  for (let level = 0; level < formatLevel.length; level++) {
    for (let mask = 0; mask < masks.length; mask++) {
      const format = formatValue(level, mask)
      if (formats.some((value) => value !== format)) continue
      const reserved = functionGrid(version, level, mask)
      if (reserved.some((row, y) => row.some((value, x) => value >= 0 && grid[y][x] !== value))) throw scanError()
      const positions = dataPositions(reserved)
      const plan = layout(version, level, Math.floor(positions.length / 8))
      const blocks = plan.lengths.map((length) => new Uint8Array(length + plan.ecc))
      plan.interleaving.forEach(([block, column], index) => {
        let word = 0
        for (const [x, y] of positions.slice(index * 8, index * 8 + 8)) word = word * 2 + (grid[y][x] ^ Number(masks[mask](x, y)))
        blocks[block][column] = word
      })
      const data = new Uint8Array(plan.dataBytes)
      let offset = 0
      blocks.forEach((block, index) => {
        const length = plan.lengths[index]
        const content = block.subarray(0, length)
        if (parity(content, plan.ecc).some((value, position) => value !== block[length + position])) throw scanError()
        data.set(content, offset)
        offset += length
      })
      return segments(data, version)
    }
  }
  throw scanError()
}

export function decodeQrRaster(width: number, height: number, dark: (x: number, y: number) => number) {
  let left = width, top = height, right = -1, bottom = -1
  for (let y = 0; y < height; y++) {
    for (let x = 0; x < width; x++) {
      if (!dark(x, y)) continue
      left = Math.min(left, x)
      top = Math.min(top, y)
      right = Math.max(right, x)
      bottom = y
    }
  }
  if (right < left || bottom < top) throw scanError()
  let edge = left
  while (edge <= right && dark(edge, top)) edge++
  const horizontal = right - left + 1
  const vertical = bottom - top + 1
  for (let version = 1; version <= 40; version++) {
    const count = side(version)
    if (Math.abs(horizontal * 7 / count - (edge - left)) > 2 || horizontal < count || vertical < count) continue
    const grid = Array.from({ length: count }, (_, y) => Array.from({ length: count }, (_, x) =>
      dark(left + Math.floor((x + .5) * horizontal / count), top + Math.floor((y + .5) * vertical / count))))
    try { return decodeQr(grid) } catch { continue }
  }
  throw scanError()
}

export async function readQrImage(file: File) {
  const mime = file.type || (file.name.toLowerCase().endsWith('.svg') ? 'image/svg+xml' : 'image/png')
  if (!['image/png', 'image/svg+xml'].includes(mime) || file.size > 4 * 1024 * 1024) throw scanError()
  const url = URL.createObjectURL(new Blob([file], { type: mime }))
  try {
    const image = new Image()
    image.src = url
    await image.decode()
    const width = image.naturalWidth
    const height = image.naturalHeight
    if (width < 21 || height < 21 || width > 4096 || height > 4096) throw scanError()
    const canvas = document.createElement('canvas')
    canvas.width = width
    canvas.height = height
    const context = canvas.getContext('2d', { willReadFrequently: true })
    if (!context) throw scanError()
    context.fillStyle = 'white'
    context.fillRect(0, 0, width, height)
    context.drawImage(image, 0, 0)
    const pixels = context.getImageData(0, 0, width, height).data
    return decodeQrRaster(width, height, (x, y) => {
      const index = (y * width + x) * 4
      return Number(pixels[index] + pixels[index + 1] + pixels[index + 2] < 384)
    })
  } finally {
    URL.revokeObjectURL(url)
  }
}

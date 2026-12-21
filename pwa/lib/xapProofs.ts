import { proofCache } from './storage-adapter'
import { sha256Hex } from './verifiedBytes'
import { isRegtestBuild } from '@/utils/networkMode'

const endpoint = 'http://127.0.0.1:18088/v1/xap/account/proving-key/'
const limit = 64 * 1024 * 1024

// Use the release catalog, never a digest supplied with the HTTP response.
export async function loadXapProof(relation: string, signal: AbortSignal) {
  if (!isRegtestBuild || !relation) throw new Error('Invalid XAP relation')
  const raw = Uint8Array.from(atob(__XAP_DEV_VERIFY__.files['parameters.json']), c => c.charCodeAt(0))
  if (await sha256Hex(raw.buffer) !== __XAP_DEV_VERIFY__.proofs) throw new Error('Invalid XAP catalog')
  const catalog = JSON.parse(new TextDecoder().decode(raw))
  const row = catalog.Keys.find((key: { Relation: string }) => key.Relation === relation)
  if (!row) throw new Error('Missing XAP relation')
  if (!row.WebKey || row.WebBytes > limit) return null
  const hash: string = row.WebKey
  const size: number = row.WebBytes
  if (!/^[0-9a-f]{64}$/.test(hash) || !Number.isSafeInteger(size) || size < 1) {
    throw new Error('Invalid XAP proving key metadata')
  }
  // Storage can be evicted or unavailable. Neither a cache hit nor the
  // IndexedDB key authenticates the bytes.
  const cached = await proofCache.get(hash).catch(() => undefined)
  if (cached instanceof Blob && cached.size === size) {
    const data = await cached.arrayBuffer()
    if (await sha256Hex(data) === hash) return { bytes: new Uint8Array(data), saved: Promise.resolve(true) }
  }

  const response = await fetch(endpoint + hash, {
    signal, redirect: 'error', cache: 'no-store', credentials: 'omit', referrerPolicy: 'no-referrer',
  })
  if (response.status !== 200 || response.headers.get('content-type') !== 'application/octet-stream' ||
      response.headers.get('content-length') !== String(size) || !response.body) {
    await response.body?.cancel()
    throw new Error('Invalid XAP proving key response')
  }
  // Bound memory even if a response is transparently decoded by the browser.
  const reader = response.body.getReader()
  const bytes = new Uint8Array(size)
  let offset = 0
  try {
    for (;;) {
      const { value, done } = await reader.read()
      if (done) break
      if (value.length > size - offset) throw new Error('Oversize XAP proving key')
      bytes.set(value, offset)
      offset += value.length
    }
  } finally {
    await reader.cancel()
  }
  if (offset !== size || await sha256Hex(bytes.buffer) !== hash) {
    throw new Error('Invalid XAP proving key')
  }
  // The Blob owns its copy. Let IndexedDB write it while WASM authenticates
  // and prepares its own copy. The caller still reports any storage failure.
  const saved = proofCache.put(hash, new Blob([bytes])).then(() => true, () => false)
  return { bytes, saved }
}

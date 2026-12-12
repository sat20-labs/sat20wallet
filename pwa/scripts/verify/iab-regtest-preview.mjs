import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { createReadStream, existsSync, readFileSync, realpathSync, statSync, writeFileSync } from 'node:fs'
import { dirname, isAbsolute, join } from 'node:path'
import { setTimeout } from 'node:timers/promises'
import { createServer } from 'vite'
import { createOwnedVite, createRunnerResources } from './pwa-runner-resources.mjs'

const [manifestPath] = process.argv.slice(2)
assert.ok(manifestPath && isAbsolute(manifestPath) && process.argv.length === 3)
assert.equal(statSync(manifestPath).mode & 0o077, 0)
assert.ok(!Object.hasOwn(process.env, 'NODE_OPTIONS') && !Object.hasOwn(process.env, 'ESBUILD_BINARY_PATH'))
const { port, indexerL1, indexerL2, peers, wasm, runtime } = JSON.parse(readFileSync(manifestPath, 'utf8'))
const localURL = (text, path) => {
  const url = new URL(text)
  assert.ok(url.protocol === 'http:' && url.hostname === '127.0.0.1' && url.port &&
    url.pathname === path && !url.username && !url.password && !url.search && !url.hash, 'expected the owned regtest service')
  return url
}
assert.ok(Number.isInteger(port) && port >= 1024 && port <= 65535)
const l1 = localURL(indexerL1, '/btc/regtest')
const l2 = localURL(indexerL2, '/regtest')
assert.ok(Array.isArray(peers) && peers.length === 2)
const peerOrigins = peers.map((peer, i) => {
  const match = /^([bs])@(0[23][0-9a-f]{64})@(http:\/\/[^\s]+)$/.exec(peer)
  assert.ok(match && match[1] === ['b', 's'][i], 'expected the owned Bootstrap and Core')
  return localURL(match[3], '/regtest').origin
})
const files = [
  { role: 'go-runtime', path: '__wallet_e2e__/wasm_exec.js', mimeTypes: ['text/javascript'], file: runtime },
  { role: 'wallet-wasm', path: '__wallet_e2e__/wallet.wasm', mimeTypes: ['application/wasm'], file: wasm },
].map(file => {
  assert.ok(isAbsolute(file.file) && statSync(file.file).isFile())
  const bytes = readFileSync(file.file)
  return { ...file, size: bytes.length, sha256: createHash('sha256').update(bytes).digest('hex') }
})
const source = realpathSync(process.cwd())
const work = dirname(realpathSync(manifestPath))
const resources = createRunnerResources({ preserveOnUnconfirmed: true, retainEvidence: true, expected: { vite: 'vite' } })
const vite = resources.own('vite', createOwnedVite())
const origin = 'http://127.0.0.1:' + port
const endpointOrigins = [...new Set([l1.origin, l2.origin, ...peerOrigins])].join(' ')
// Only the test preview is restricted. Real application code/SDK/storage paths
// run unchanged. The browser never receives the test runtime or wallet fixture.
const contentPolicy = "default-src 'self'; script-src 'self' blob: 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; " +
  "img-src 'self' data: blob:; worker-src 'self' blob:; base-uri 'self'; form-action 'self'; " +
  "connect-src 'self' " + endpointOrigins
let releaseId, error, stopped = false
const stop = () => { stopped = true }
process.once('SIGINT', stop)
process.once('SIGTERM', stop)
const plugin = {
  name: 'pwa-owned-iab-regtest',
  enforce: 'pre',
  configResolved(config) {
    assert.equal(config.mode, 'regtest')
    releaseId = JSON.parse(config.define.__SAT20_APP_VERSION__) + '-' + JSON.parse(config.define.__SAT20_BUILD_ID__)
  },
  configureServer(server) {
    server.middlewares.use((req, res, next) => {
      let url
      try { url = new URL(req.url, origin) } catch { return next() }
      const file = files.find(file => url.pathname === '/' + file.path)
      if (!file) return next()
      const releases = url.searchParams.getAll('release')
      const dev = url.searchParams.getAll('dev')
      if (req.method !== 'GET' || url.origin !== origin || req.url !== url.pathname + url.search ||
          releases.length !== 1 || releases[0] !== releaseId || dev.length > 1 ||
          (dev.length && !/^\d{1,16}$/.test(dev[0])) ||
          [...url.searchParams.keys()].some(key => key !== 'release' && key !== 'dev')) {
        res.writeHead(400)
        return res.end()
      }
      res.setHeader('Content-Type', file.mimeTypes[0])
      res.setHeader('Content-Length', file.size)
      res.setHeader('Cache-Control', 'no-store')
      const stream = createReadStream(file.file)
      stream.once('error', () => res.destroy())
      res.once('close', () => stream.destroy())
      stream.pipe(res)
    })
  },
  transform(code, id) {
    const file = id.split('?')[0]
    if (file === join(source, 'config/index.ts')) {
      return code + '\nObject.assign(config.regtest, ' + JSON.stringify({ ordxBaseUrl: l1.origin, satnetBaseUrl: l2.origin }) + ');\n'
    }
    if (file === join(source, 'config/wasm.ts')) {
      return code + "\nObject.assign(getConfig('dev',Network.REGTEST)," + JSON.stringify({
        Peers: peers,
        IndexerL1: { Scheme: 'http', Host: l1.host, Proxy: 'btc/regtest' },
        IndexerL2: { Scheme: 'http', Host: l2.host, Proxy: 'regtest' },
      }) + ');\n'
    }
    if (file === join(source, 'generated/wasm-integrity.ts')) {
      return 'export const WASM_INTEGRITY_MANIFEST = ' + JSON.stringify({
        schemaVersion: 1, releaseId, assets: files.map(({ file: _file, ...asset }) => asset),
      })
    }
  },
}
try {
  const server = await vite.start(() => createServer({
    mode: 'regtest', base: '/', cacheDir: resources.cacheDir, plugins: [plugin],
    server: {
      host: '127.0.0.1', port, strictPort: true, open: false, hmr: false,
      headers: { 'Content-Security-Policy': contentPolicy },
    },
  }), instance => instance.listen())
  const bound = server.httpServer.address()
  assert.equal(bound.address, '127.0.0.1')
  assert.equal(bound.port, port)
  for (const file of files) {
    const url = new URL('/' + file.path, origin)
    url.searchParams.set('release', releaseId)
    url.searchParams.set('dev', String(Date.now()))
    const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(15000) })
    assert.equal(response.status, 200, file.role + ' did not respond to the actual loader URL')
    assert.equal(response.headers.get('content-type'), file.mimeTypes[0])
    const sha = createHash('sha256')
    let bytes = 0
    for await (const chunk of response.body) {
      bytes += chunk.length
      sha.update(chunk)
    }
    assert.equal(bytes, file.size)
    assert.equal(sha.digest('hex'), file.sha256)
  }
  writeFileSync(join(work, 'ready.json'), JSON.stringify({
    event: 'iab-regtest-ready', origin, network: 'regtest', releaseId,
    wasmSHA256: files[1].sha256, runtimeSHA256: files[0].sha256,
  }) + '\n', { mode: 0o600, flag: 'wx' })
  while (!stopped && !existsSync(join(work, 'stop'))) await setTimeout(250)
} catch (err) {
  error = err
  console.error('IAB Regtest preview failed:', err.name)
} finally {
  process.off('SIGINT', stop)
  process.off('SIGTERM', stop)
  const receipt = await resources.close(error)
  const ok = !error && receipt.status === 'confirmed' && !receipt.mayHoldRunnerOpen
  writeFileSync(join(work, 'closed.json'), JSON.stringify({
    event: 'iab-regtest-closed', status: ok ? 'confirmed' : 'unconfirmed',
  }) + '\n', { mode: 0o600, flag: 'wx' })
  if (!ok) process.exitCode = 1
}

import { createI18n } from 'vue-i18n'
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import { solcArtifact } from '../../config/solc-artifact.ts'

const origin = 'https://wallet.test'
const scope = `${origin}/pwa/`
const releaseId = '0.1.38-new-build'
const currentCacheName = `sat20-wallet-pwa-${releaseId}`
const oldCacheName = 'sat20-wallet-pwa-0.1.37-old-build'
const obsoleteCacheName = 'sat20-wallet-pwa-0.1.36-obsolete-build'

const normalizeCacheKey = (key) => {
  if (key instanceof Request) return key.url
  return new URL(String(key), origin).toString()
}

const createCacheStorage = () => {
  const stores = new Map()
  const open = async (name) => {
    if (!stores.has(name)) stores.set(name, new Map())
    const entries = stores.get(name)
    return {
      put: async (key, response) => entries.set(normalizeCacheKey(key), response.clone()),
      match: async (key) => entries.get(normalizeCacheKey(key))?.clone(),
      delete: async (key) => entries.delete(normalizeCacheKey(key)),
    }
  }
  return {
    stores,
    api: {
      open,
      has: async (name) => stores.has(name),
      keys: async () => [...stores.keys()],
      delete: async (name) => stores.delete(name),
    },
  }
}

const loadWorker = async ({ manifest: customManifest, cacheStorage = createCacheStorage(), fetch: customFetch, solc = null } = {}) => {
  const sourcePath = new URL('../../public/service-worker.js', import.meta.url)
  let source = await readFile(sourcePath, 'utf8')
  const manifest = customManifest || {
    releaseId,
    assets: [
      { path: '/index.html', mime: 'text/html', size: 1, sha256: 'unused' },
      { path: '/assets/new.js', mime: 'text/javascript', size: 1, sha256: 'unused' },
      { path: '/wasm/sat20wallet.wasm', mime: 'application/wasm', size: 1, sha256: 'unused' },
    ],
  }
  source = source
    .replace('/* __SAT20_SOLC__ */ null', JSON.stringify(solc))
    .replace('/* __SAT20_BUILD_ASSETS__ */ []', `/* __SAT20_BUILD_ASSETS__ */ ${JSON.stringify(manifest.assets.map((asset) => asset.path))}`)
    .replace('/* __SAT20_RELEASE_MANIFEST__ */ {}', `/* __SAT20_RELEASE_MANIFEST__ */ ${JSON.stringify(manifest)}`)

  const listeners = new Map()
  let claimCalls = 0
  let networkFetchCalls = 0
  const self = {
    registration: {
      scope,
      unregister: async () => true,
    },
    location: { origin },
    clients: {
      claim: async () => { claimCalls++ },
      matchAll: async () => [],
    },
    skipWaiting: async () => {},
    addEventListener: (type, listener) => listeners.set(type, listener),
  }
  const context = vm.createContext({
    self,
    caches: cacheStorage.api,
    fetch: async (request) => {
      networkFetchCalls++
      if (customFetch) return customFetch(request)
      if (new URL(request.url).pathname === '/pwa/') {
        return new Response(`<meta name="sat20-release" content="${releaseId}">new page`, {
          status: 200,
          headers: { 'Content-Type': 'text/html' },
        })
      }
      return new Response('network fallback', { status: 200 })
    },
    crypto: globalThis.crypto,
    URL,
    Request,
    Response,
    setTimeout,
    clearTimeout,
    console,
  })
  vm.runInContext(source, context, { filename: sourcePath.pathname })

  const dispatch = async (type, event = {}) => {
    const waits = []
    let response
    event.waitUntil = (promise) => waits.push(Promise.resolve(promise))
    event.respondWith = (promise) => { response = Promise.resolve(promise) }
    listeners.get(type)?.(event)
    await Promise.all(waits)
    return response ? response : undefined
  }

  return {
    cacheStorage,
    dispatch,
    claimCalls: () => claimCalls,
    networkFetchCalls: () => networkFetchCalls,
  }
}

const seedReleaseCache = async (cacheStorage, name, release = releaseId, assetBody = 'new asset') => {
  const cache = await cacheStorage.api.open(name)
  await cache.put(`${origin}/pwa/index.html`, new Response(`<meta name="sat20-release" content="${release}">`))
  await cache.put(`${origin}/pwa/assets/new.js`, new Response(assetBody, {
    headers: { 'Content-Type': 'text/javascript' },
  }))
}

test('cross-origin wallet queries do not extend the service worker lifetime', async () => {
  const worker = await loadWorker()
  const response = await worker.dispatch('fetch', {
    request: new Request('https://indexer.example.test/btc/bestheight'),
  })
  assert.equal(response, undefined)
  assert.equal(worker.networkFetchCalls(), 0)
})

test('manual version check requires network while automatic checking still works offline', async () => {
  const local = { version: '0.2.0', buildId: '20261219T131256Z', minVersion: '0.2.0', forceUpdate: false }
  const latest = { ...local, buildId: '20261219T145521Z' }
  const versionUrl = `${scope}version.json?channel=stable`
  let online = () => { throw new TypeError('version source offline') }
  const worker = await loadWorker({ fetch: (request) => {
    assert.equal(request.cache, 'no-store')
    return online()
  } })
  const releaseCache = await worker.cacheStorage.api.open(currentCacheName)
  await releaseCache.put(`${scope}version.json`, Response.json(local))

  const load = async (path, globals = {}) => {
    const source = await readFile(new URL(path, import.meta.url), 'utf8')
    const { outputText } = ts.transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    })
    const exports = {}
    vm.runInNewContext(outputText, { exports, ...globals })
    return exports
  }
  const policy = await load('../../utils/versionPolicy.ts')
  const versionPolicy = new policy.VersionPolicy(local.version, local.buildId)
  const toasts = []
  const requests = []
  let updates = 0
  const { useAppVersion } = await load('../../composables/useAppVersion.ts', {
    require: (name) => {
      if (name === 'vue') return { ref: (value) => ({ value }), computed: (get) => ({ get value() { return get() } }) }
      if (name === 'vue-i18n') return { useI18n: () => ({ t: (key) => key }) }
      if (name === '@/utils/versionPolicy') return policy
      if (name === '@/utils/pwaVersionPolicy') return {
        versionPolicy, policyRevision: { value: 0 }, versionUrl,
        acceptVersionPolicy: (data) => versionPolicy.accept(data),
      }
      if (name === '@/components/ui/toast-new/use-toast') return { useToast: () => ({ toast: (value) => toasts.push(value) }) }
      if (name === './usePwaUpdate') return { usePwaUpdate: () => ({ isUpdating: { value: false }, reloadApp: async () => { updates++ } }) }
      throw new Error(`Unexpected import: ${name}`)
    },
    __SAT20_APP_VERSION__: local.version,
    __SAT20_BUILD_ID__: local.buildId,
    fetch: (url, init) => {
      const request = new Request(url, init)
      requests.push(request)
      return worker.dispatch('fetch', { request })
    },
    console: { error: () => {} },
  })
  const app = useAppVersion()

  assert.equal(await app.checkForUpdates(true), false)
  assert.equal(versionPolicy.remote.buildId, local.buildId, 'automatic checking accepts the installed version offline')
  assert.equal(new URL(requests.at(-1).url).searchParams.has('networkOnly'), false)
  assert.equal(toasts.length, 0)

  const expectManualFeedback = async (check, result, title) => {
    toasts.length = 0
    assert.equal(await check(), result)
    assert.deepEqual(toasts.map((toast) => toast.title), [title])
    const request = requests.at(-1)
    const params = new URL(request.url).searchParams
    assert.equal(params.get('channel'), 'stable')
    assert.equal(params.get('networkOnly'), '1')
    assert.equal(request.cache, 'no-store')
    assert.equal(app.isChecking.value, false)
  }
  const checkFailed = 'setting.updateCheckFailed'
  await expectManualFeedback(app.checkAndUpdate, false, checkFailed) // Offline, with installed version cached.
  await expectManualFeedback(app.manualCheck, false, checkFailed)
  online = () => new Response(null, { status: 503 })
  await expectManualFeedback(app.checkAndUpdate, false, checkFailed)
  online = () => Response.json(local)
  await expectManualFeedback(app.checkAndUpdate, false, 'setting.latestVersionTitle')
  assert.equal(updates, 0)
  online = () => Response.json(latest)
  await expectManualFeedback(app.checkAndUpdate, true, 'setting.updateAvailableTitle')
  assert.equal(versionPolicy.remote.buildId, latest.buildId)
  assert.equal(updates, 1)
})

test('upgrade keeps the old page and cache until the new page reports READY', async () => {
  const worker = await loadWorker()
  await seedReleaseCache(worker.cacheStorage, oldCacheName, '0.1.37-old-build', 'old asset')
  await seedReleaseCache(worker.cacheStorage, currentCacheName, releaseId, 'new asset')
  await seedReleaseCache(worker.cacheStorage, obsoleteCacheName, '0.1.36-obsolete-build', 'obsolete asset')
  const control = await worker.cacheStorage.api.open('sat20-wallet-control-v1')
  await control.put(`${origin}/pwa/__sat20_active_release__`, new Response(JSON.stringify({
    releaseId: '0.1.37-old-build',
  })))

  await worker.dispatch('activate')
  assert.equal(worker.claimCalls(), 0, 'activation must not claim the running old page')
  assert.equal(await worker.cacheStorage.api.has(oldCacheName), true, 'old release cache must remain before READY')
  assert.equal(await worker.cacheStorage.api.has(obsoleteCacheName), true, 'no old cache is cleaned before READY')
  assert.ok(await control.match(`${origin}/pwa/__sat20_pending_release__`), 'upgrade transition must be recorded')

  const navigate = (path) => {
    const request = new Request(scope + path)
    Object.defineProperty(request, 'mode', { value: 'navigate' })
    return worker.dispatch('fetch', { request })
  }
  assert.equal(await navigate('other'), undefined)
  assert.equal(worker.networkFetchCalls(), 0)
  for (const path of ['#/wallet', 'index.html']) {
    const before = worker.networkFetchCalls()
    const navigation = await navigate(path)
    assert.equal(await navigation.text(), `<meta name="sat20-release" content="${releaseId}">`)
    assert.equal(worker.networkFetchCalls(), before + 1, 'only remote control may use the network')
  }
  const targetAsset = await worker.dispatch('fetch', {
    request: new Request(`${origin}/pwa/assets/new.js`),
  })
  assert.equal(await (await targetAsset).text(), 'new asset', 'pending worker must select target assets')
  assert.equal(await worker.cacheStorage.api.has(oldCacheName), true, 'pending reload must not clean the running old release')
  assert.equal((await (await control.match(`${origin}/pwa/__sat20_active_release__`)).json()).releaseId,
    '0.1.37-old-build', 'pending reload must not commit active release before READY')

  const replies = []
  await worker.dispatch('message', {
    data: { type: 'SAT20_PAGE_READY', releaseId },
    source: { url: `${origin}/pwa/` },
    ports: [{ postMessage: (message) => replies.push(message) }],
  })
  assert.equal(replies.length, 1)
  assert.equal(replies[0].ok, true)
  assert.equal(replies[0].releaseId, releaseId)
  assert.equal(worker.claimCalls(), 1, 'READY may claim the verified new page')
  assert.equal(await worker.cacheStorage.api.has(oldCacheName), false, 'replaced release is retired after READY')
  assert.equal(await worker.cacheStorage.api.has(obsoleteCacheName), true, 'unrelated cache is not an explicit retirement candidate')
  assert.equal(await control.match(`${origin}/pwa/__sat20_pending_release__`), undefined)
  assert.equal((await (await control.match(`${origin}/pwa/__sat20_active_release__`)).json()).releaseId, releaseId)
})

test('current worker serves its own hashed assets before the active pointer is committed', async () => {
  const worker = await loadWorker()
  await seedReleaseCache(worker.cacheStorage, oldCacheName, '0.1.37-old-build', 'old asset')
  await seedReleaseCache(worker.cacheStorage, currentCacheName, releaseId, 'new asset')
  const control = await worker.cacheStorage.api.open('sat20-wallet-control-v1')
  await control.put(`${origin}/pwa/__sat20_active_release__`, new Response(JSON.stringify({
    releaseId: '0.1.37-old-build',
  })))

  const targetAsset = await worker.dispatch('fetch', {
    request: new Request(`${origin}/pwa/assets/new.js`),
  })
  assert.equal(await (await targetAsset).text(), 'new asset')
})

test('first install activates normally without an upgrade handshake', async () => {
  const worker = await loadWorker()
  await seedReleaseCache(worker.cacheStorage, currentCacheName)
  await seedReleaseCache(worker.cacheStorage, obsoleteCacheName)
  await worker.dispatch('activate')
  assert.equal(worker.claimCalls(), 1)
  assert.equal(await worker.cacheStorage.api.has(obsoleteCacheName), true)
  const control = await worker.cacheStorage.api.open('sat20-wallet-control-v1')
  const active = await control.match(`${origin}/pwa/__sat20_active_release__`)
  assert.equal((await active.json()).releaseId, releaseId)
})

test('missing hashed and manifest resources fail without network fallback', async () => {
  const worker = await loadWorker()
  await seedReleaseCache(worker.cacheStorage, currentCacheName)
  await worker.dispatch('activate')

  const unknown = await worker.dispatch('fetch', {
    request: new Request(`${origin}/pwa/assets/old-hash.js`),
  })
  assert.equal((await unknown).status, 404)

  const missingManifest = await worker.dispatch('fetch', {
    request: new Request(`${origin}/pwa/integrity-manifest.json`),
  })
  assert.equal((await missingManifest).status, 503)
  const missingWasm = await worker.dispatch('fetch', {
    request: new Request(`${origin}/pwa/wasm/sat20wallet.wasm`),
  })
  assert.equal((await missingWasm).status, 503)
  assert.equal(worker.networkFetchCalls(), 0)
  const current = await worker.cacheStorage.api.open(currentCacheName)
  await current.put(scope, new Response('root alias'))
  await current.delete(scope + 'index.html')
  await seedReleaseCache(worker.cacheStorage, oldCacheName, '0.1.37-old-build')
  const request = new Request(scope)
  Object.defineProperty(request, 'mode', { value: 'navigate' })
  assert.equal((await worker.dispatch('fetch', { request })).status, 503)
  assert.equal(worker.networkFetchCalls(), 1, 'missing shell must not fetch HTML')
})

const deferred = () => {
  let resolve
  const promise = new Promise((done) => { resolve = done })
  return { promise, resolve }
}

const releaseFixture = (id, beforeScript = async () => {}) => {
  const scriptPath = '/assets/index-C0KD_h7c.js'
  const html = `<meta name="sat20-release" content="${id}"><script type="module" src="/pwa${scriptPath}"></script>`
  const script = `globalThis.fixtureRelease = ${JSON.stringify(id)};`
  const bodies = new Map([['/index.html', html], [scriptPath, script]])
  const manifest = {
    releaseId: id,
    assets: [...bodies].map(([path, body]) => ({
      path,
      mime: path.endsWith('.js') ? 'text/javascript' : 'text/html',
      size: Buffer.byteLength(body),
      sha256: createHash('sha256').update(body).digest('hex'),
    })),
  }
  const fetch = async (request) => {
    const path = new URL(request.url).pathname.slice('/pwa'.length)
    if (path === scriptPath) await beforeScript()
    if (path === '/') return new Response(html, { headers: { 'Content-Type': 'text/html' } })
    const asset = manifest.assets.find((item) => item.path === path)
    return new Response(bodies.get(path) || '{}', {
      headers: { 'Content-Type': asset?.mime || 'application/json' },
    })
  }
  return { manifest, fetch, scriptPath, script }
}

test('solc virtual module requires the current build and verified uncached bytes', async () => {
  const pin = solcArtifact('new-build')
  assert.equal(pin.path, '/solc-0.8.36-bkLe_NDp.js')
  assert.equal(pin.mime, 'text/javascript')
  assert.equal(pin.size, 9_332_417)
  assert.equal(pin.sha256, '575d4ddf13c3e7c35c665e266acaf0985de96be12e78b485b0c9f2477a0a4125')
  assert.equal(pin.virtualPath, `/assets/solc-0.8.36-new-build-${pin.sha256}.mjs`)

  // Use a tiny module in place of the separately deployed artifact.
  const body = 'export default 1'
  const sha256 = createHash('sha256').update(body).digest('hex')
  const solc = { ...pin, sha256, size: body.length, virtualPath: pin.virtualPath.replace(pin.sha256, sha256) }
  const url = `${origin}/pwa${solc.virtualPath}`
  const real = `${origin}/pwa${pin.path}`
  const fixture = releaseFixture(releaseId)
  const requests = []
  const moduleResponse = (text = body, mime = pin.mime, status = 200) =>
    new Response(text, { status, headers: { 'Content-Type': mime } })
  let respond = moduleResponse
  const sw = await loadWorker({ manifest: fixture.manifest, solc, fetch: (request) => {
    if (request.url !== real) return fixture.fetch(request)
    requests.push(request)
    return respond()
  } })
  const get = (target, worker = sw) => worker.dispatch('fetch', { request: new Request(target) })
  await sw.dispatch('install')
  assert.equal(requests.length, 0)
  const before = sw.networkFetchCalls()
  assert.equal(await get(url.replace(origin, 'https://other.test')), undefined)
  assert.equal(await sw.dispatch('fetch', { request: new Request(url, { method: 'POST' }) }), undefined)
  for (const other of [url + '?v=1', url.replace('new-build', 'old-build'), url.replace(sha256, pin.sha256),
    scope + 'assets/missing.js', scope + 'wasm/missing.wasm']) {
    assert.equal((await get(other)).status, 404)
  }
  assert.equal((await get(origin + '/pwa' + fixture.scriptPath)).status, 200)
  assert.equal(sw.networkFetchCalls(), before)
  const old = await loadWorker()
  assert.equal((await get(url, old)).status, 404)
  assert.equal(old.networkFetchCalls(), 0)

  const source = await readFile(new URL('../../workers/solc.worker.ts', import.meta.url), 'utf8')
  const { outputText } = ts.transpileModule(source.replace('import.meta.env.BASE_URL', "'/pwa/'"), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  let imports = 0
  let responses = 0
  const compile = async (controller) => {
    let reply
    const self = { location: { origin }, postMessage: (value) => { reply = value } }
    // Model dynamic import at the SW response boundary, without executing remote code.
    vm.runInNewContext(outputText, {
      self, URL, navigator: { serviceWorker: { controller } }, __SAT20_SOLC_PATH__: solc.virtualPath,
      require: async (path) => {
        imports++
        assert.equal(origin + path, url)
        const response = await get(url)
        responses++
        assert.equal(response.headers.get('Content-Type'), pin.mime)
        assert.equal(response.headers.get('Cache-Control'), 'no-store')
        assert.equal(await response.text(), body)
        return { default: { version: () => '0.8.36', compile: (input) => input } }
      },
    })
    await self.onmessage({ data: { id: 0, input: null } })
    assert.equal(reply, undefined)
    await self.onmessage({ data: { id: 1, input: '{}' } })
    return reply
  }
  assert.match((await compile(null)).error, /controlling service worker/)
  assert.equal(imports, 0)
  assert.equal(sw.networkFetchCalls(), before)
  assert.equal((await compile({})).output, '{}')
  assert.equal(sw.networkFetchCalls(), before + 1)
  assert.equal(requests.length, 1)
  assert.equal(requests[0].redirect, 'error')
  assert.equal(requests[0].credentials, 'omit')
  assert.equal(requests[0].cache, 'no-store')
  for (const failure of [
    () => moduleResponse(body, pin.mime, 206),
    () => Object.defineProperty(moduleResponse(), 'redirected', { value: true }),
    () => moduleResponse(body, 'application/javascript'),
    () => moduleResponse(body + ' '),
    () => moduleResponse('export default 2'),
    () => { throw new Error('network error') },
  ]) {
    respond = failure
    const calls = sw.networkFetchCalls()
    assert.ok((await compile({})).error)
    assert.equal(sw.networkFetchCalls(), calls + 1)
    assert.equal(responses, 1, 'failed verification must reject before handing a response to import')
  }
  for (const cache of sw.cacheStorage.stores.values()) {
    assert.equal(cache.has(url) || cache.has(real), false)
  }
})

test('installed release serves matching HTML, JS and WASM online and offline without rollback controls', async () => {
  const oldId = '0.1.37-old-build'
  const fixture = releaseFixture(releaseId)
  const legacyPolicy = { rollbackReleaseId: oldId, activateRollback: true }
  fixture.manifest.serviceWorker = legacyPolicy
  const wasmPath = '/wasm/sat20wallet.wasm'
  const wasmBody = 'new wasm fixture'
  fixture.manifest.assets.push({
    path: wasmPath, mime: 'application/wasm', size: Buffer.byteLength(wasmBody),
    sha256: createHash('sha256').update(wasmBody).digest('hex'),
  })
  let offline = false
  const worker = await loadWorker({
    manifest: fixture.manifest,
    fetch: async (request) => {
      if (offline) throw new Error('offline')
      const path = new URL(request.url).pathname.slice('/pwa'.length)
      if (path === '/version.json') return Response.json({ serviceWorker: legacyPolicy })
      if (path === '/integrity-manifest.json') return Response.json({ releaseId })
      if (path === wasmPath) return new Response(wasmBody, { headers: { 'Content-Type': 'application/wasm' } })
      if (path === '/') return new Response(`<meta name="sat20-release" content="${oldId}">old page`)
      return fixture.fetch(request)
    },
  })
  await seedReleaseCache(worker.cacheStorage, oldCacheName, oldId, 'old asset')
  const control = await worker.cacheStorage.api.open('sat20-wallet-control-v1')
  const activeKey = `${scope}__sat20_active_release__`
  await control.put(activeKey, Response.json({ releaseId: oldId }))
  await worker.dispatch('install')
  await worker.dispatch('activate')
  const pending = await (await control.match(`${scope}__sat20_pending_release__`)).json()
  assert.deepEqual(pending, { releaseId, previousReleaseId: oldId })

  const replies = []
  await worker.dispatch('message', {
    data: { type: 'ROLLBACK_RELEASE' }, ports: [{ postMessage: (message) => replies.push(message) }],
  })
  assert.equal(replies.length, 0, 'removed command must not select an older release')
  await worker.dispatch('message', {
    data: { type: 'GET_RELEASE_STATE' }, ports: [{ postMessage: (message) => replies.push(message) }],
  })
  assert.equal(replies[0].releaseId, releaseId)
  assert.equal('rollbackReleaseId' in replies[0], false)

  for (offline of [false, true]) {
    const request = new Request(scope)
    Object.defineProperty(request, 'mode', { value: 'navigate' })
    const html = await worker.dispatch('fetch', { request })
    assert.equal(html.status, 200)
    assert.match(await html.text(), new RegExp(`content="${releaseId}"`))
    const networkBefore = worker.networkFetchCalls()
    for (const [path, expected] of [
      [fixture.scriptPath, fixture.script],
      [`${wasmPath}?release=${releaseId}`, wasmBody],
      ['/integrity-manifest.json', JSON.stringify({ releaseId })],
    ]) {
      const response = await worker.dispatch('fetch', { request: new Request(`${origin}/pwa${path}`) })
      assert.equal(response.status, 200)
      assert.equal(await response.text(), expected)
    }
    assert.equal(worker.networkFetchCalls(), networkBefore, 'release assets remain cache-only')
  }
  assert.equal((await (await control.match(activeKey)).json()).releaseId, oldId, 'only READY commits the upgrade')
  await worker.dispatch('message', { data: { type: 'SAT20_PAGE_READY', releaseId }, source: { url: scope } })
  assert.equal((await (await control.match(activeKey)).json()).releaseId, releaseId)
  assert.equal(await worker.cacheStorage.api.has(oldCacheName), false)
})

test('install retains MIME, size and SHA-256 verification', async (t) => {
  for (const [field, value, error] of [
    ['mime', 'application/wasm', /unexpected MIME type/],
    ['size', 0, /size mismatch/],
    ['sha256', 'invalid', /SHA-256 mismatch/],
  ]) {
    await t.test(field, async () => {
      const fixture = releaseFixture(releaseId)
      const manifest = structuredClone(fixture.manifest)
      manifest.assets[1][field] = value
      const worker = await loadWorker({ manifest, fetch: fixture.fetch })
      await seedReleaseCache(worker.cacheStorage, oldCacheName, '0.1.37-old-build', 'old asset')
      const control = await worker.cacheStorage.api.open('sat20-wallet-control-v1')
      const activeKey = `${scope}__sat20_active_release__`
      await control.put(activeKey, Response.json({ releaseId: '0.1.37-old-build' }))
      await assert.rejects(worker.dispatch('install'), error)
      assert.equal((await (await control.match(activeKey)).json()).releaseId, '0.1.37-old-build')
      assert.equal(await worker.cacheStorage.api.has(oldCacheName), true, 'failed download must not retire the running release')
      assert.equal(worker.claimCalls(), 0)
    })
  }
})

test('170258 READY preserves 171805 installation and subsequent HTML/JS across reloads', { timeout: 5000 }, async (t) => {
  const middleId = '0.1.38-20260827T170258Z'
  const latestId = '0.1.38-20260827T171805Z'
  const previousId = '0.1.38-20260827T084520Z'
  const cacheName = (id) => `sat20-wallet-pwa-${id}`
  const storage = createCacheStorage()
  const middleFixture = releaseFixture(middleId)
  const middle = await loadWorker({ ...middleFixture, cacheStorage: storage })
  await middle.dispatch('install')
  await seedReleaseCache(storage, cacheName(previousId), previousId)
  const control = await storage.api.open('sat20-wallet-control-v1')
  const activeKey = `${scope}__sat20_active_release__`
  const pendingKey = `${scope}__sat20_pending_release__`
  await control.put(activeKey, new Response(JSON.stringify({ releaseId: previousId })))
  await middle.dispatch('activate')

  const downloadStarted = deferred()
  const resumeDownload = deferred()
  t.after(() => resumeDownload.resolve())
  const latestFixture = releaseFixture(latestId, async () => {
    downloadStarted.resolve()
    await resumeDownload.promise
  })
  const latest = await loadWorker({ ...latestFixture, cacheStorage: storage })
  const installing = latest.dispatch('install')
  await downloadStarted.promise
  assert.equal(await storage.api.has(cacheName(latestId)), true)
  const ready = (worker, id) => worker.dispatch('message', {
    data: { type: 'SAT20_PAGE_READY', releaseId: id }, source: { url: scope },
  })
  await ready(middle, middleId)
  assert.equal(await storage.api.has(cacheName(previousId)), false, 'explicitly replaced release is retired')
  assert.equal(await storage.api.has(cacheName(latestId)), true, 'installing release must survive old READY')
  resumeDownload.resolve()
  await installing
  assert.equal(await storage.api.has(cacheName(latestId)), true)
  // A repeated READY while the next worker is waiting must also be harmless.
  await ready(middle, middleId)
  await latest.dispatch('activate')
  const pendingBefore = await (await control.match(pendingKey)).text()
  await ready(latest, middleId)
  assert.equal(await (await control.match(pendingKey)).text(), pendingBefore, 'wrong-version READY cannot clear pending')

  for (let i = 0; i < 3; i++) {
    const request = new Request(scope)
    Object.defineProperty(request, 'mode', { value: 'navigate' })
    const html = await latest.dispatch('fetch', { request })
    assert.equal(html.status, 200)
    assert.ok((await html.text()).includes(latestFixture.scriptPath))
    const networkBefore = latest.networkFetchCalls()
    const js = await latest.dispatch('fetch', { request: new Request(`${origin}/pwa${latestFixture.scriptPath}`) })
    assert.equal(js.status, 200)
    assert.equal(await js.text(), latestFixture.script)
    assert.equal(latest.networkFetchCalls(), networkBefore, 'JS remains cache-only')
  }
  await ready(latest, latestId)
  assert.equal((await (await control.match(activeKey)).json()).releaseId, latestId)
  assert.equal(await control.match(pendingKey), undefined)
  assert.equal(await storage.api.has(cacheName(middleId)), false)
  assert.equal(await storage.api.has(cacheName(latestId)), true)
})

const updateTarget = { version: '0.1.39', buildId: '20260912T090000Z', minVersion: '0.1.0', forceUpdate: false }
const updateTargetId = `${updateTarget.version}-${updateTarget.buildId}`
const updateWorker = (state, releaseId = updateTargetId) => {
  const listeners = new Set()
  const messages = []
  const observed = deferred()
  const requested = deferred()
  const worker = {
    state,
    releaseId,
    addEventListener: (_, listener) => {
      listeners.add(listener)
      observed.resolve()
    },
    removeEventListener: (_, listener) => listeners.delete(listener),
    postMessage: (message, [reply] = []) => {
      messages.push(message.type)
      if (message.type === 'GET_RELEASE_STATE') {
        reply.postMessage({ releaseId: worker.releaseId })
        reply.close()
        return
      }
      assert.equal(message.type, 'SAT20_ACTIVATE_UPDATE')
      requested.resolve()
    },
  }
  const change = (next) => {
    worker.state = next
    for (const listener of [...listeners]) listener()
  }
  return { worker, observed, requested, change, listeners, messages }
}

const updateRegistration = (workers = {}, check = async () => {}) => {
  const listeners = new Set()
  const checking = deferred()
  let checks = 0
  const registration = {
    installing: null, waiting: null, active: null, ...workers,
    addEventListener: (_, callback) => listeners.add(callback),
    removeEventListener: (_, callback) => listeners.delete(callback),
    update: () => { checks++; checking.resolve(); return check() },
  }
  return {
    registration, listeners, checking, checks: () => checks,
    startInstall: (next) => {
      registration.installing = next.worker
      for (const callback of [...listeners]) callback()
    },
    finishInstall: (next) => {
      registration.installing = null
      registration.waiting = next.worker
      next.change('installed')
    },
    activate: (next, state = 'activated') => {
      registration.waiting = null
      registration.active = next.worker
      next.change(state)
    },
  }
}

const loadUpdater = async (registration, { remote = updateTarget, deadlineError } = {}) => {
  const en = JSON.parse(await readFile(new URL('../../locales/en.json', import.meta.url), 'utf8'))
  const i18n = createI18n({ legacy: false, locale: 'en', messages: { en } })
  const source = await readFile(new URL('../../composables/usePwaUpdate.ts', import.meta.url), 'utf8')
  const viteSource = source.replaceAll('import.meta.env.DEV', 'false')
    .replaceAll('import.meta.env.BASE_URL', "'/pwa/'")
  const { outputText } = ts.transpileModule(viteSource, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  })
  const exports = {}
  // Use the real B03 policy with an isolated, initially idle release state.
  const policySource = await readFile(new URL('../../utils/versionPolicy.ts', import.meta.url), 'utf8')
  const policyExports = {}
  vm.runInNewContext(ts.transpileModule(policySource, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText, { exports: policyExports })
  const policyRevision = { value: 0 }
  const writeGate = deferred()
  const versionPolicy = new policyExports.VersionPolicy('0.1.38', '20260912T083628Z', () => {
    policyRevision.value++
    if (versionPolicy.updating) writeGate.resolve()
  })
  if (remote) versionPolicy.accept(remote)
  const document = { title: '', body: { innerHTML: '' } }
  let reloadCalls = 0
  const deadlines = []
  vm.runInNewContext(outputText, {
    exports,
    require: (name) => {
      if (name === 'vue') return { ref: (value) => ({ value }), computed: (get) => ({ get value() { return get() } }) }
      if (name === 'vue-i18n') return { useI18n: () => i18n.global }
      if (name === '@/utils/pwaVersionPolicy') return { versionPolicy, policyRevision }
      if (name === '@/components/ui/toast-new/use-toast') return { useToast: () => ({ toast: () => {} }) }
      throw new Error(`Unexpected import: ${name}`)
    },
    navigator: { language: 'en', serviceWorker: { getRegistration: async () => registration } },
    window: { location: { reload: () => { reloadCalls++ } } },
    document,
    console,
    MessageChannel,
    AbortSignal: { timeout(ms) {
      assert.equal(ms, 60000)
      if (deadlineError) throw deadlineError
      const controller = new AbortController()
      deadlines.push(controller)
      return controller.signal
    } },
  })
  return { updater: exports.usePwaUpdate(), anotherUpdater: exports.usePwaUpdate(), document,
    versionPolicy, writeGate, deadlines, reloadCalls: () => reloadCalls }
}

test('slow install outlives discovery and drains writes only before activating the requested release', { timeout: 5000 }, async (t) => {
  const selected = updateWorker('installing')
  const queued = deferred()
  t.after(() => queued.resolve())
  const sw = updateRegistration({}, () => queued.promise)
  const ui = await loadUpdater(sw.registration)
  const updating = ui.updater.reloadApp()
  await sw.checking.promise
  assert.equal(ui.updater.updateStatus.value, 'setting.updating')
  sw.startInstall(selected)
  await selected.observed.promise
  assert.equal(ui.updater.updateStatus.value, 'setting.updateInstalling')
  assert.equal(ui.deadlines.length, 1)
  ui.deadlines[0].abort()
  await ui.anotherUpdater.reloadApp()
  assert.equal(sw.checks(), 1, 'another UI entrance must join the busy state, not start another update')
  assert.equal(ui.updater.isUpdating.value, true)
  assert.equal(ui.versionPolicy.updating, false)
  assert.equal(ui.updater.isWaitingForOperations.value, false)
  // A later version check must not change the target picked by the original click.
  ui.versionPolicy.accept({ ...updateTarget, buildId: '20260912T091500Z' })
  const finishWrite = ui.versionPolicy.begin(false)
  const finishRead = ui.versionPolicy.begin(true)
  sw.finishInstall(selected)
  await ui.writeGate.promise
  assert.equal(ui.updater.updateStatus.value, 'setting.updateWaitingOperations')
  assert.equal(ui.deadlines.length, 2)
  assert.equal(selected.messages.includes('SAT20_ACTIVATE_UPDATE'), false)
  assert.throws(() => ui.versionPolicy.begin(false), /update required/)
  finishWrite()
  await selected.requested.promise
  assert.equal(ui.document.body.innerHTML, '')
  assert.equal(ui.reloadCalls(), 0)
  sw.activate(selected, 'activating')
  await new Promise(setImmediate)
  assert.equal(ui.document.body.innerHTML, '')
  assert.equal(ui.reloadCalls(), 0)
  assert.equal(ui.updater.isUpdating.value, true)
  selected.change('activated')
  await updating
  finishRead()
  assert.equal(ui.document.body.innerHTML, '')
  assert.equal(ui.reloadCalls(), 1)
  assert.equal(selected.listeners.size, 0)
  assert.equal(sw.listeners.size, 0)
})

test('update prefers the newly installing worker over an older waiting release', { timeout: 5000 }, async () => {
  const stale = updateWorker('installed')
  let staleRequested = false
  stale.worker.postMessage = () => { staleRequested = true }
  const selected = updateWorker('installing')
  const sw = updateRegistration({ installing: selected.worker, waiting: stale.worker })
  const ui = await loadUpdater(sw.registration)
  const updating = ui.updater.reloadApp()
  await selected.observed.promise
  assert.equal(sw.checks(), 0)
  sw.finishInstall(selected)
  await selected.requested.promise
  assert.equal(staleRequested, false)
  sw.activate(selected)
  await updating
  assert.equal(ui.reloadCalls(), 1)
  assert.equal(selected.listeners.size, 0)
})

test('an unresponsive waiting worker cannot block the one check for the requested build', { timeout: 5000 }, async () => {
  const stale = updateWorker('installed', '0.1.39-20260912T085900Z')
  stale.worker.postMessage = (message) => { stale.messages.push(message.type) }
  const selected = updateWorker('installing')
  const sw = updateRegistration({ waiting: stale.worker }, async () => sw.startInstall(selected))
  const ui = await loadUpdater(sw.registration)
  const updating = ui.updater.reloadApp()
  await selected.observed.promise
  assert.deepEqual(stale.messages, [])
  assert.equal(sw.checks(), 1)
  sw.finishInstall(selected)
  await selected.requested.promise
  sw.activate(selected)
  await updating
  assert.equal(ui.reloadCalls(), 1)
})

test('missing or unverifiable update workers do not report installation', async (t) => {
  for (const [name, check, expected, expire] of [
    ['no worker', async () => {}, /No new PWA update worker/, false],
    ['browser rejects the check', async () => { throw new Error('worker script unavailable') }, /script unavailable/, false],
    ['discovery deadline', () => new Promise(() => {}), /did not finish in time/, true],
  ]) {
    await t.test(name, { timeout: 5000 }, async () => {
      const sw = updateRegistration({}, check)
      const ui = await loadUpdater(sw.registration)
      const failed = assert.rejects(ui.updater.reloadApp(), expected)
      await sw.checking.promise
      assert.equal(ui.updater.updateStatus.value, 'setting.updating')
      if (expire) ui.deadlines[0].abort()
      await failed
      assert.equal(ui.versionPolicy.updating, false)
      assert.equal(ui.updater.isUpdating.value, false)
      assert.equal(ui.reloadCalls(), 0)
      assert.equal(sw.checks(), 1)
      assert.equal(sw.listeners.size, 0)
    })
  }
})

test('missing timeout support does not leave the shared update state busy', async () => {
  const sw = updateRegistration()
  const ui = await loadUpdater(sw.registration, { deadlineError: new Error('timeout unavailable') })
  await assert.rejects(ui.updater.reloadApp(), /timeout unavailable/)
  assert.equal(ui.anotherUpdater.isUpdating.value, false)
  assert.equal(ui.versionPolicy.updating, false)
  assert.equal(sw.checks(), 0)
})

test('redundant update worker leaves the page intact without reload', async (t) => {
  for (const state of ['installing', 'installed']) {
    await t.test(state, { timeout: 5000 }, async () => {
      const selected = updateWorker(state)
      const sw = updateRegistration({
        installing: state === 'installing' ? selected.worker : null,
        waiting: state === 'installed' ? selected.worker : null,
      })
      const ui = await loadUpdater(sw.registration)
      const failure = assert.rejects(ui.updater.reloadApp(), /redundant/)
      await (state === 'installed' ? selected.requested.promise : selected.observed.promise)
      if (state === 'installing') ui.deadlines[0].abort()
      selected.change('redundant')
      await failure
      assert.equal(ui.updater.isUpdating.value, false)
      assert.equal(ui.document.body.innerHTML, '')
      assert.equal(ui.reloadCalls(), 0)
      assert.equal(selected.listeners.size, 0)
    })
  }
})

test('update observes activation before posting the activation request', { timeout: 5000 }, async () => {
  const selected = updateWorker('installed')
  const sw = updateRegistration({ waiting: selected.worker })
  const postMessage = selected.worker.postMessage
  selected.worker.postMessage = (message, ports) => {
    postMessage(message, ports)
    if (message.type === 'SAT20_ACTIVATE_UPDATE') {
      sw.activate(selected)
    }
  }
  const ui = await loadUpdater(sw.registration)
  await ui.updater.reloadApp()
  assert.equal(ui.reloadCalls(), 1)
  assert.equal(sw.checks(), 1)
  assert.equal(selected.listeners.size, 0)
})

test('an already active worker can match the requested build even with a known stale waiting worker', { timeout: 5000 }, async () => {
  const active = updateWorker('activated', '0.1.39-20260912T085900Z')
  const stale = updateWorker('installed', '0.1.39-20260912T091500Z')
  const sw = updateRegistration({ active: active.worker, waiting: stale.worker })
  const { updater, reloadCalls } = await loadUpdater(sw.registration)
  await assert.rejects(updater.reloadApp(), /No new PWA update worker/)
  assert.equal(reloadCalls(), 0)
  sw.registration.active = updateWorker('activated').worker
  await updater.reloadApp()
  assert.equal(reloadCalls(), 1)
  assert.equal(sw.checks(), 2)
  assert.deepEqual(stale.messages, ['GET_RELEASE_STATE', 'GET_RELEASE_STATE'])
})

test('an observed install with a different build never activates or reloads', { timeout: 5000 }, async () => {
  const selected = updateWorker('installing', '0.1.39-20260912T100000Z')
  const sw = updateRegistration({ installing: selected.worker })
  const ui = await loadUpdater(sw.registration)
  const failed = assert.rejects(ui.updater.reloadApp(), /No new PWA update worker/)
  await selected.observed.promise
  sw.finishInstall(selected)
  await failed
  assert.deepEqual(selected.messages, ['GET_RELEASE_STATE'])
  assert.equal(sw.checks(), 0)
  assert.equal(ui.reloadCalls(), 0)
  assert.equal(ui.updater.isUpdating.value, false)
  assert.equal(ui.document.body.innerHTML, '')
})

test('replacing the selected waiting worker while writes drain leaves the old page intact', { timeout: 5000 }, async () => {
  const selected = updateWorker('installed')
  const replacement = updateWorker('installed')
  const sw = updateRegistration({ waiting: selected.worker })
  const ui = await loadUpdater(sw.registration)
  const finish = ui.versionPolicy.begin(false)
  const failed = assert.rejects(ui.updater.reloadApp(), /No new PWA update worker/)
  await ui.writeGate.promise
  sw.registration.waiting = replacement.worker
  finish()
  await failed
  assert.deepEqual(selected.messages, ['GET_RELEASE_STATE'])
  assert.equal(replacement.messages.length, 0)
  assert.equal(ui.updater.isUpdating.value, false)
  assert.equal(ui.versionPolicy.updating, false)
  assert.equal(ui.reloadCalls(), 0)
})

test('a matching release reply cannot reload after its worker becomes redundant', { timeout: 5000 }, async () => {
  const selected = updateWorker('activated')
  const requested = deferred()
  const postMessage = selected.worker.postMessage
  let reads = 0
  selected.worker.postMessage = (message, [reply]) => {
    assert.equal(message.type, 'GET_RELEASE_STATE')
    if (++reads === 1) postMessage(message, [reply])
    else requested.resolve(reply)
  }
  const sw = updateRegistration({ active: selected.worker })
  const ui = await loadUpdater(sw.registration)
  const failed = assert.rejects(ui.updater.reloadApp(), /No new PWA update worker/)
  const reply = await requested.promise
  selected.change('redundant')  // The registration still refers to this object.
  reply.postMessage({ releaseId: updateTargetId })
  reply.close()
  await failed
  assert.equal(ui.reloadCalls(), 0)
  assert.equal(ui.updater.isUpdating.value, false)
})

test('a stale update action for the already running release does not reload', async () => {
  const remote = { ...updateTarget, version: '0.1.38', buildId: '20260912T083628Z' }
  const { worker: active } = updateWorker('activated', `${remote.version}-${remote.buildId}`)
  const sw = updateRegistration({ active })
  const { updater, reloadCalls } = await loadUpdater(sw.registration, { remote })
  await assert.rejects(updater.reloadApp(), /No new PWA update worker/)
  assert.equal(reloadCalls(), 0)
  assert.equal(updater.isUpdating.value, false)
})

test('update timeout releases the write gate while a dispatched operation can still finish', { timeout: 5000 }, async () => {
  const selected = updateWorker('installed')
  const sw = updateRegistration({ waiting: selected.worker })
  const { updater, versionPolicy, reloadCalls, writeGate, deadlines } = await loadUpdater(sw.registration)
  const finish = versionPolicy.begin(false)
  const failed = assert.rejects(updater.reloadApp(), /did not finish in time/)
  assert.equal(updater.isUpdating.value, true)
  await writeGate.promise
  deadlines[1].abort()
  await failed
  assert.equal(updater.isUpdating.value, false)
  assert.equal(versionPolicy.activeWrites, 1)
  versionPolicy.begin(false)()
  finish()
  assert.equal(versionPolicy.activeWrites, 0)
  assert.equal(reloadCalls(), 0)
  assert.deepEqual(selected.messages, ['GET_RELEASE_STATE'])
})

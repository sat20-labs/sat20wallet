import assert from 'node:assert/strict'
import { mkdir, readFile, readdir, realpath, stat, symlink } from 'node:fs/promises'
import { existsSync } from 'node:fs'
import { createHash, randomBytes } from 'node:crypto'
import { createServer } from 'node:http'
import { spawn } from 'node:child_process'
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium, expect } from '@playwright/test'
import { createRunnerResources } from './pwa-runner-resources.mjs'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../..')
const [temporary] = process.argv.slice(2)
assert.ok(temporary, 'launch via TestPWAProductionReleaseE2E')
const regtestMode = process.argv.includes('--regtest')
const previousDist = process.env.SAT20_PWA_PREVIOUS_DIST
if (previousDist) assert.ok(!regtestMode && isAbsolute(previousDist), 'previous release must be an absolute production dist directory')
const pageErrorsOnly = process.argv.includes('--page-errors-only')
const continueAfterBuild = pageErrorsOnly || process.argv.includes('--continue-after-build')
assert.ok(!continueAfterBuild || regtestMode, 'focused continuation is only for the existing regtest gate')
const fundedPath = process.env.SAT20_PWA_FUNDED_RELEASE_FIXTURE
const ownedFunded = process.argv.includes('--owned-funded')
const fundedMarker = process.env.SAT20_REAL_PWA_FUNDED_RELEASE
const fundedAdmission = 'owned funded release requires its exact workspace stage and prepared fixture'
const fundedCase = 9
if (ownedFunded || fundedPath !== undefined || fundedMarker !== undefined) {
  assert.ok(ownedFunded && fundedPath && fundedMarker === '1', fundedAdmission)
  assert.ok(regtestMode && !previousDist && !continueAfterBuild && isAbsolute(fundedPath),
    'funded release requires the ordinary same-source A/B regtest build with a private fixture')
  assert.ok(!process.env.PWDEBUG && !process.env.DEBUG && process.env.NODE_DEBUG == null,
    'disable API/debug tracing for synthetic wallet credentials')
  const runtime = process.env.SAT20_REAL_REGTEST_RUNTIME ?? ''
  assert.ok(process.env.SAT20_E2E_LOCAL_REAL === '1' && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
    isAbsolute(runtime), fundedAdmission)
  const privateFixture = await (async () => {
    const [ownedRoot, file] = await Promise.all([realpath(runtime), realpath(fundedPath)])
    const under = relative(ownedRoot, file)
    if (file !== fundedPath || !under || under === '..' || under.startsWith('..' + sep) || isAbsolute(under)) return false
    const [dir, info] = await Promise.all([stat(ownedRoot), stat(file)])
    return dir.isDirectory() && dir.uid === process.getuid() && !(dir.mode & 0o077) &&
      info.isFile() && info.uid === process.getuid() && !(info.mode & 0o077) &&
      info.nlink === 1 && info.size > 0 && info.size <= 8192
  })().catch(() => false)
  assert.ok(privateFixture, fundedAdmission)
}
assert.ok(isAbsolute(temporary), 'release output directory must be absolute')
const required = [
  'Release PWA: current production WASM passes the ordinary typechecked release build',
  'Release PWA: all emitted release assets match size hash MIME and release metadata',
  regtestMode ? 'Release PWA: regtest onboarding boots without development hooks' : 'Release PWA: production onboarding boots with CSP and without development hooks',
  'Release PWA: real service worker installs a complete verified release cache',
  'Release PWA: offline cold page boots the same release and persisted local catalog',
  'Release PWA: update preserves the running page then switches and retires the old cache after READY',
  'Release PWA: corrupted WASM rejects startup and cannot activate an incomplete release',
  'Release PWA: production online offline and update flows have no unhandled page errors',
  'Release PWA: current release CSS keeps Tools Confirm reachable at 375x564',
]
if (fundedPath) required.push('Release PWA: funded child and its spendable output survive a same-source A/B update')
const activeRequired = pageErrorsOnly ? [required[7]] : continueAfterBuild ? required.slice(1) : required
const verdicts = new Map()
const errors = []
const hash = bytes => createHash('sha256').update(bytes).digest('hex')
let browser, server, dist, origin, tamper = false, tamperedWasmRequests = 0
const resources = ownedFunded ? createRunnerResources() : null
const closeServer = () => new Promise((resolve, reject) => {
  if (!server || !server.listening) { resolve(); return }
  server.close(error => error ? reject(error) : resolve())
  server.closeAllConnections()
})
const mime = path => path.endsWith('.wasm') ? 'application/wasm' : path.endsWith('.js') ? 'text/javascript' :
  path.endsWith('.css') ? 'text/css' : path.endsWith('.html') ? 'text/html' :
  path.endsWith('.json') || path.endsWith('.webmanifest') ? 'application/json' :
  path.endsWith('.png') ? 'image/png' : path.endsWith('.svg') ? 'image/svg+xml' : 'application/octet-stream'
const check = async (index, action) => {
  const name = required[index], started = Date.now()
  if (pageErrorsOnly && index !== 7) {
    // These actions establish online/offline/update contexts for the failed
    // error-collection gate; their earlier functional verdicts stay reused.
    await action()
    return
  }
  console.log(JSON.stringify({ case: name, status: 'running', started_at: new Date(started).toISOString() }))
  try {
    await action(); verdicts.set(name, 'pass')
    console.log(JSON.stringify({ case: name, status: 'pass', duration_ms: Date.now() - started }))
  } catch (error) {
    verdicts.set(name, 'fail')
    console.error(JSON.stringify({ case: name, status: 'fail', duration_ms: Date.now() - started,
      message: index === fundedCase ? error.message : error.stack }))
    if (index === fundedCase) throw error // Do not print any funded page contents.
    for (const context of browser?.contexts() ?? []) for (const page of context.pages()) {
      const observation = await page.evaluate(async () => {
        const registration = await navigator.serviceWorker.getRegistration()
        const describe = worker => worker ? { url: worker.scriptURL, state: worker.state } : null
        return { release: document.querySelector('meta[name="sat20-release"]')?.content,
          controller: describe(navigator.serviceWorker.controller), active: describe(registration?.active),
          installing: describe(registration?.installing), waiting: describe(registration?.waiting),
          selected: describe(window.__sat20ReleaseTestWorker), caches: await caches.keys(),
          alerts: [...document.querySelectorAll('[role="alert"]')].map(node => node.textContent) }
      }).catch(error => ({ unavailable: error.message }))
      console.error(JSON.stringify({ observation: 'release failure state', ...observation }))
    }
    throw error
  }
}
const build = async label => {
  const buildDir = join(temporary, `build-${label}`)
  // A/B own fresh output directories; never reuse an existing checkout or build.
  await mkdir(buildDir, { mode: 0o700 })
  const publicDir = join(buildDir, 'public')
  await mkdir(join(publicDir, 'wasm'), { recursive: true, mode: 0o700 })
  for (const name of await readdir(join(root, 'public'))) {
    if (['wasm', 'version.json', 'integrity-manifest.json'].includes(name)) continue
    await symlink(join(root, 'public', name), join(publicDir, name))
  }
  await new Promise((resolve, reject) => {
    const child = spawn('npm', ['run', regtestMode ? 'build:regtest' : 'build'], {
      cwd: root, stdio: 'inherit', env: { ...process.env, SAT20_PWA_BUILD_DIR: buildDir,
        SAT20_PWA_BUILD_ID: `e2e-${process.pid}-${label}`,
        SAT20_PWA_BUILD_STATUS_DIR: join(temporary, `build-status-${label}`), VITE_PWA_BASE_PATH: '/pwa/' },
    })
    child.once('error', reject)
    child.once('exit', (code, signal) => code === 0 ? resolve() : reject(new Error(`release build ${label}: ${signal || code}`)))
  })
  return join(buildDir, 'dist')
}
const manifests = async directory => {
  const load = async name => JSON.parse(await readFile(join(directory, name), 'utf8'))
  const [release, version, integrity] = await Promise.all(['release-manifest.json', 'version.json', 'integrity-manifest.json'].map(load))
  assert.equal(release.releaseId, `${version.version}-${version.buildId}`)
  assert.equal(integrity.releaseId, release.releaseId)
  for (const asset of release.assets) {
    const path = join(directory, asset.path.replace(/^\//, ''))
    const bytes = await readFile(path)
    assert.equal(bytes.length, asset.size, asset.path); assert.equal(hash(bytes), asset.sha256, asset.path)
    assert.equal(mime(path), asset.mime)
  }
  const html = await readFile(join(directory, 'index.html'), 'utf8')
  if (!regtestMode) assert.ok(html.includes(`name="sat20-release" content="${release.releaseId}"`))
  if (!regtestMode) assert.ok(html.includes('Content-Security-Policy') && html.includes("wasm-unsafe-eval"))
  const sw = await readFile(join(directory, 'service-worker.js'), 'utf8')
  assert.ok(sw.includes(release.releaseId)); assert.ok(!sw.includes('__SAT20_RELEASE_MANIFEST__'))
  const manifest = await load('manifest.webmanifest')
  assert.equal(manifest.display, 'standalone'); assert.ok(manifest.icons.some(icon => icon.purpose?.includes('maskable')))
  return release
}
const cacheName = release => `sat20-wallet-pwa-${release.releaseId}`
const runningPageRelease = page => regtestMode
  ? page.evaluate(() => window.__pwaObservedReadyReleases?.at(-1) ?? null)
  : page.locator('meta[name="sat20-release"]').getAttribute('content')
const boot = async (page, release) => {
  await page.waitForFunction(() => Boolean(window.sat20), undefined, { timeout: 120000 })
  await expect.poll(() => runningPageRelease(page), { timeout: 120000 }).toBe(release.releaseId)
  assert.equal(await page.evaluate(() => typeof window.__SAT20_PWA_VERIFY__), 'undefined')
  await expect(page.locator('#app')).not.toBeEmpty()
}
const newContext = async (extraOrigins = []) => {
  const context = await browser.newContext()
  context.setDefaultTimeout(60000)
  if (regtestMode) await context.addInitScript(() => {
    window.__pwaObservedReadyReleases = []
    // addInitScript also executes in the initial, insecure about:blank document.
    if (typeof ServiceWorker === 'undefined') return
    const post = ServiceWorker.prototype.postMessage
    ServiceWorker.prototype.postMessage = function (message, ...args) {
      if (message?.type === 'SAT20_PAGE_READY') window.__pwaObservedReadyReleases.push(message.releaseId)
      return post.call(this, message, ...args)
    }
  })
  const allowed = fundedPath ? new Set([new URL(origin).origin, ...extraOrigins]) : null
  await context.route('**/*', route => {
    const url = new URL(route.request().url())
    const local = allowed ? allowed.has(url.origin) : ['localhost', '127.0.0.1'].includes(url.hostname)
    return local ? route.continue() : route.abort('blockedbyclient')
  })
  if (fundedPath) await context.routeWebSocket('**/*', ws => ws.close())
  context.on('page', page => page.on('pageerror', error =>
    errors.push(extraOrigins.length ? 'Unhandled funded release page error' : error.message)))
  return context
}
const cacheKeys = page => page.evaluate(() => caches.keys())
const state = (page, selected = false) => page.evaluate(async selected => {
  // getRegistration can return an installing registration with active=null.
  // First await initial activation, then obtain the latest registration.
  const ready = await navigator.serviceWorker.ready
  const registration = await navigator.serviceWorker.getRegistration() ?? ready
  const worker = selected ? window.__sat20ReleaseTestWorker : registration.active
  assertWorker(worker)
  function assertWorker(worker) { if (!worker) throw new Error('selected SW is unavailable') }
  return await new Promise((resolve, reject) => {
    const channel = new MessageChannel()
    const timeout = setTimeout(() => reject(new Error('SW release state response timeout')), 10000)
    channel.port1.onmessage = event => { clearTimeout(timeout); resolve(event.data) }
    worker.postMessage({ type: 'GET_RELEASE_STATE' }, [channel.port2])
  })
}, selected)

const verifyExports = async page => {
  const missing = await page.evaluate(() => [
    [window.sat20account_wasm, ['getAccountView', 'preflightRecovery']],
    [window.sat20wallet_wasm, ['getRGB11View', 'confirmRGB11Transfer']],
  ].flatMap(([api, methods]) => methods.filter(method => typeof api?.[method] !== 'function')))
  assert.deepEqual(missing, [], 'release WASM must provide the account and RGB11 entry points')
}
const password = previousDist && randomBytes(24).toString('hex')
const readCatalog = async (page, unlock = false) => page.evaluate(async ({unlock, password}) => {
  const api = window.sat20wallet_wasm
  if (password && unlock && (await api.unlockWallet(password)).code !== 0) throw new Error('previous wallet did not unlock')
  const result = await api.getWalletCatalog()
  if (result.code !== 0) throw new Error('wallet catalog unavailable')
  return result.data
}, { unlock, password })
const switchRelease = async (page, context, releaseA, releaseB) => {
  assert.notEqual(releaseB.releaseId, releaseA.releaseId)
  await page.evaluate(async () => { const registration = await navigator.serviceWorker.ready; await registration.update() })
  await expect.poll(() => page.evaluate(async () => Boolean((await navigator.serviceWorker.ready).waiting)), { timeout: 120000 }).toBe(true)
  assert.equal(await runningPageRelease(page), releaseA.releaseId)
  // Follow the same worker object observed by usePwaUpdate. The old page's
  // controller deliberately remains the previous release until restart.
  await page.evaluate(async () => {
    const registration = await navigator.serviceWorker.getRegistration()
    window.__sat20ReleaseTestWorker = registration.waiting
    if (!window.__sat20ReleaseTestWorker) throw new Error('waiting update worker missing')
    window.__sat20ReleaseTestWorker.postMessage({ type: 'SAT20_ACTIVATE_UPDATE' })
  })
  await expect.poll(() => page.evaluate(() => window.__sat20ReleaseTestWorker.state), { timeout: 120000 }).toBe('activated')
  await expect.poll(async () => (await state(page, true)).releaseId, { timeout: 120000 }).toBe(releaseB.releaseId)
  assert.equal(await runningPageRelease(page), releaseA.releaseId)
  assert.ok((await cacheKeys(page)).includes(cacheName(releaseA)), 'old cache retired before new page READY')
  await page.close(); page = await context.newPage(); await page.goto(origin); await boot(page, releaseB)
  await expect.poll(async () => (await cacheKeys(page)).includes(cacheName(releaseA)), { timeout: 60000 }).toBe(false)
  assert.ok((await cacheKeys(page)).includes(cacheName(releaseB)))
  await verifyExports(page)
  return page
}

let primary
try {
  let releaseA, releaseB, context, page, catalog, candidateDist, nextDist
  const prepareBuild = async () => { candidateDist = dist = await build(previousDist ? 'b' : 'a') }
  if (continueAfterBuild) {
    await prepareBuild()
    console.log(JSON.stringify({ setup: 'rebuilt private artifacts through the ordinary typechecked npm entry for unfinished cases' }))
  } else await check(0, prepareBuild)
  await check(1, async () => { releaseA = await manifests(dist) })
  if (!pageErrorsOnly) await check(8, async () => {
    await new Promise((resolve, reject) => {
      const child = spawn(process.execPath, ['--test', 'scripts/diagnostic/tools-confirm-viewport.test.mjs'], {
        cwd: root, stdio: 'inherit', env: { ...process.env, SAT20_PWA_VIEWPORT_DIST: dist },
      })
      const timeout = setTimeout(() => child.kill('SIGTERM'), 60000)
      child.once('error', error => { clearTimeout(timeout); reject(error) })
      child.once('exit', (code, signal) => {
        clearTimeout(timeout)
        code === 0 ? resolve() : reject(new Error(`Tools viewport gate: ${signal || code}`))
      })
    })
  })
  if (previousDist) {
    dist = resolve(previousDist)
    releaseA = await manifests(dist)
  }
  server = createServer(async (request, response) => {
    try {
      const url = new URL(request.url, 'http://127.0.0.1')
      const name = decodeURIComponent(url.pathname).replace(/^\/pwa\/?/, '') || 'index.html'
      const path = resolve(dist, name)
      if (!path.startsWith(dist + sep)) { response.writeHead(403).end(); return }
      const info = await stat(path)
      assert.ok(info.isFile())
      let bytes = await readFile(path)
      if (tamper && name === 'wasm/sat20wallet.wasm') { tamperedWasmRequests++; bytes = Buffer.from(bytes); bytes[0] ^= 1 }
      response.writeHead(200, { 'Content-Type': mime(path), 'Cache-Control': 'no-store' }); response.end(bytes)
    } catch { response.writeHead(404).end() }
  })
  let port = 0
  if (ownedFunded) {
    const raw = process.env.SAT20_PWA_E2E_PORT
    assert.match(raw ?? '', /^\d+$/)
    port = Number(raw)
    assert.ok(port > 1023 && port <= 65535 && ![30143, 30262, 30253, 30263].includes(port),
      'funded release requires the original owned browser port')
  }
  if (resources) resources.own('release-server', { close: closeServer })
  await new Promise((resolve, reject) => {
    server.once('error', reject)
    server.listen({ host: '127.0.0.1', port, exclusive: true }, resolve)
  })
  origin = `http://127.0.0.1:${server.address().port}/pwa/`
  const executable = process.env.SAT20_BROWSER_EXECUTABLE || [
    '/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge',
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  ].find(existsSync)
  browser = await chromium.launch({ headless: true, ...(executable ? { executablePath: executable } : {}) })
  if (resources) resources.own('release-browser', browser)
  await check(2, async () => {
    context = await newContext(); page = await context.newPage(); await page.goto(origin); await boot(page, releaseA)
    if (!previousDist) await verifyExports(page)
    catalog = await readCatalog(page)
    assert.deepEqual(catalog.wallets, [])
    if (previousDist) {
      assert.equal(await page.evaluate(async pw => (await window.sat20wallet_wasm.createWallet(pw)).code, password), 0)
      catalog = await readCatalog(page)
      assert.equal(catalog.wallets.length, 1)
    }
  })
  await check(3, async () => {
    await expect.poll(async () => (await cacheKeys(page)).includes(cacheName(releaseA)), { timeout: 120000 }).toBe(true)
    await expect.poll(async () => (await state(page)).releaseId, { timeout: 120000 }).toBe(releaseA.releaseId)
    await expect.poll(() => page.evaluate(() => Boolean(navigator.serviceWorker.controller)), { timeout: 60000 }).toBe(true)
    const cached = await page.evaluate(async ({ cache, assets }) => {
      const store = await caches.open(cache)
      return await Promise.all(assets.map(async asset => {
        const response = await store.match(`/pwa${asset.path}`)
        if (!response) return { path: asset.path, missing: true }
        const bytes = await response.arrayBuffer()
        const sha256 = [...new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))].map(byte => byte.toString(16).padStart(2, '0')).join('')
        return { path: asset.path, size: bytes.byteLength, sha256 }
      }))
    }, { cache: cacheName(releaseA), assets: releaseA.assets })
    for (const [index, asset] of releaseA.assets.entries()) assert.deepEqual(cached[index], { path: asset.path, size: asset.size, sha256: asset.sha256 })
  })
  await check(4, async () => {
    await context.setOffline(true); await page.close()
    page = await context.newPage(); await page.goto(origin); await boot(page, releaseA)
    assert.deepEqual(await readCatalog(page, true), catalog)
    assert.equal((await state(page)).releaseId, releaseA.releaseId)
    await context.setOffline(false)
  })
  await check(5, async () => {
    const next = previousDist ? candidateDist : await build('b')
    releaseB = await manifests(next); dist = next; nextDist = next
    page = await switchRelease(page, context, releaseA, releaseB)
    assert.deepEqual(await readCatalog(page, true), catalog)
    await context.setOffline(true); await page.close(); page = await context.newPage()
    await page.goto(origin); await boot(page, releaseB)
    assert.deepEqual(await readCatalog(page, true), catalog)
    await context.setOffline(false)
  })
  await check(6, async () => {
    tamper = true
    const broken = await newContext(); const failed = await broken.newPage()
    try {
      await failed.goto(origin)
      await expect(failed.getByRole('alert')).toBeVisible({ timeout: 120000 })
      assert.equal(await failed.evaluate(() => typeof window.sat20), 'undefined')
      // Require both the actual loader and actual worker to fetch the bad
      // artifact before checking that installation reached a failed state.
      await expect.poll(() => tamperedWasmRequests, { timeout: 120000 }).toBeGreaterThanOrEqual(2)
      await expect.poll(() => failed.evaluate(async () => {
        const registrations = await navigator.serviceWorker.getRegistrations()
        return registrations.some(registration => Boolean(registration.active || registration.installing || registration.waiting))
      }), { timeout: 120000 }).toBe(false)
    } finally { await broken.close(); tamper = false }
  })
  await check(7, async () => assert.deepEqual(errors, []))
  if (fundedPath) await check(fundedCase, async () => {
    const { runFundedRelease } = await import('./pwa-release-funded-e2e.mjs')
    await context.close()
    dist = candidateDist
    const baselineErrors = errors.length
    try {
      await runFundedRelease({
        fixturePath: fundedPath, origin, openContext: newContext,
        releaseIds: [releaseA.releaseId, releaseB.releaseId],
        bootA: async ctx => {
          const fresh = await ctx.newPage()
          await fresh.goto(origin)
          await boot(fresh, releaseA)
          await expect.poll(() => fresh.evaluate(() => Boolean(navigator.serviceWorker.controller)),
            { timeout: 60000 }).toBe(true)
          return fresh
        },
        update: async (oldPage, ctx) => {
          dist = nextDist
          return switchRelease(oldPage, ctx, releaseA, releaseB)
        },
      })
      assert.equal(errors.length, baselineErrors, 'funded release has unhandled page errors')
    } finally { dist = nextDist }
  })
} catch (error) {
  primary = error
  throw error
} finally {
  for (const name of activeRequired) if (!verdicts.has(name)) console.log(JSON.stringify({ case: name, status: 'not-run' }))
  console.log(JSON.stringify({ caseSummary: { required: activeRequired.length, pass: [...verdicts.values()].filter(value => value === 'pass').length,
    fail: [...verdicts.values()].filter(value => value === 'fail').length, not_run: activeRequired.filter(name => !verdicts.has(name)).length } }))
  if (resources) {
    try { await resources.close(primary) }
    catch (error) {
      console.error(JSON.stringify({ event: 'runner-cleanup-errors', count: 1, primary_preserved: false }))
      throw error
    }
  }
  else {
    try { await browser?.close() } finally { await closeServer() }
  }
  if (activeRequired.some(name => verdicts.get(name) !== 'pass')) process.exitCode = 1
}

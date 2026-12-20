import assert from 'node:assert/strict'
import { createHash, randomBytes } from 'node:crypto'
import { mkdtemp, readFile, readdir, realpath, rm } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { isAbsolute, join } from 'node:path'
import { parseArgs } from 'node:util'
import { chromium, expect as playwrightExpect } from '@playwright/test'

const appPath = '/pwa/'
const fixturePath = '/reset-fixture'
const expect = playwrightExpect.configure({ timeout: 25_000 })
const testnetAuth = 'sat20-wallet-pwa-auth-v1-testnet4'
const testnetWallet = 'sat20-wallet-pwa-v1-testnet4'
const canaryDbs = [
  'sat20-wallet-pwa-auth-v1-mainnet', testnetAuth, 'sat20-wallet-pwa-prefs-v1',
  'sat20-wallet-pwa-asset-cache-v1', 'sat20-wallet-sdk', 'sat20-wallet-pwa',
]
const button = (page, name) => page.getByRole('button', { name, exact: true })
const createLink = page => page.getByRole('link', { name: 'Create New Wallet', exact: true })
const networkButton = page => button(page, 'Select Network')
const confirmation = page => page.getByLabel('Type 清空 to confirm', { exact: true })
const resetButton = page => button(page, 'Clear local wallet')
const digest = bytes => createHash('sha256').update(bytes).digest('hex')
let stage = 'artifact'

async function preview(dist) {
  assert.ok(dist && isAbsolute(dist), 'provide --dist with a private production build')
  const root = await realpath(dist)
  const raw = await readFile(join(root, 'release-manifest.json'))
  const { releaseId, assets } = JSON.parse(raw)
  const files = new Map([[appPath + 'release-manifest.json', { bytes: raw, mime: 'application/json' }]])
  for (const { path, sha256, size, mime } of assets) {
    assert.match(path, /^\/[A-Za-z0-9._/-]+$/)
    assert.ok(!path.slice(1).split('/').some(part => ['', '.', '..'].includes(part)))
    const file = join(root, path.slice(1))
    assert.equal(await realpath(file), file)
    const bytes = await readFile(file)
    assert.equal(digest(bytes), sha256)
    assert.equal(bytes.length, size)
    files.set(appPath + path.slice(1), { bytes, mime })
  }
  const icons = (await readdir(join(root, 'icon'))).filter(name => /^[a-z0-9-]+\.png$/i.test(name))
  for (const [name, mime] of [
    ['service-worker.js', 'text/javascript'],
    ['version.json', 'application/json'],
    ['integrity-manifest.json', 'application/json'],
    ['manifest.webmanifest', 'application/manifest+json'],
    ...icons.map(name => [`icon/${name}`, 'image/png']),
  ]) {
    const file = join(root, name)
    assert.equal(await realpath(file), file)
    files.set(appPath + name, { bytes: await readFile(file), mime })
  }
  files.set(appPath, files.get(appPath + 'index.html'))
  assert.ok(files.get(appPath)?.bytes.toString().includes(`name="sat20-release" content="${releaseId}"`))
  assert.ok(files.get(appPath + 'wasm/sat20wallet.wasm')?.mime === 'application/wasm')
  const server = createServer((req, res) => {
    const path = new URL(req.url, 'http://127.0.0.1').pathname
    const file = path === fixturePath ? { bytes: '<!doctype html><title>Local test fixture</title>', mime: 'text/html' } : files.get(path)
    if (req.method !== 'GET' || !file) return res.writeHead(404).end()
    res.writeHead(200, {
      'Content-Type': file.mime,
      'Cache-Control': 'no-store',
      'Content-Security-Policy': "connect-src 'self'; worker-src 'self'",
    }).end(file.bytes)
  })
  await new Promise((resolve, reject) => {
    server.once('error', reject)
    server.listen(0, '127.0.0.1', resolve)
  })
  return { server, origin: `http://127.0.0.1:${server.address().port}` }
}

async function switchNetwork(page, network) {
  await networkButton(page).click()
  const menu = page.getByRole('dialog', { name: 'Select Network', exact: true })
  await Promise.all([page.waitForEvent('load'), button(menu, network).click()])
  await expect(networkButton(page)).toHaveText(network)
}

const readCatalog = page => page.evaluate(async () => {
  const result = await window.sat20wallet_wasm.getWalletCatalog()
  if (result.code !== 0) throw new Error('cannot read the fixture wallet catalog')
  return result.data.wallets.map(({ id, fingerprint }) => ({ id, fingerprint }))
})

async function createWallet(page) {
  const password = 'Fixture-' + randomBytes(18).toString('hex') + '!'
  await createLink(page).click()
  await page.getByLabel('Password', { exact: true }).fill(password)
  await page.getByLabel('Confirm Password', { exact: true }).fill(password)
  await button(page, 'Continue').click()
  await expect(page.getByRole('heading', { name: 'Save your recovery phrase', exact: true })).toBeVisible()
  await page.getByRole('link', { name: "I've saved my recovery phrase", exact: true }).click()
  await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
  return { password, catalog: await readCatalog(page) }
}

async function openReset(page, checkTaps = false) {
  const logo = button(page, 'ORDX')
  const entry = button(page, 'Reset local wallet')
  await expect(button(page, 'Unlock')).toBeVisible()
  for (let i = 0; i < 7; i++) {
    await logo.click()
    if (checkTaps && i < 6) await expect(entry).toHaveCount(0)
  }
  await expect(entry).toBeVisible()
  await entry.click()
  await expect(page.getByText('Current network: Testnet', { exact: true })).toBeVisible()
  await expect(page.getByText(/Unbacked local RGB data cannot be recovered/)).toBeVisible()
}

async function submitReset(page) {
  await confirmation(page).fill('清空')
  await resetButton(page).click()
}

const events = page => page.evaluate(() => JSON.parse(sessionStorage.getItem('reset-test-events') || '[]'))

const readCanary = (page, name, write) => page.evaluate(async ({ name, write }) => {
  const db = await new Promise((resolve, reject) => {
    const request = indexedDB.open(name)
    request.onupgradeneeded = () => request.result.createObjectStore('wallet-state')
    request.onsuccess = () => resolve(request.result)
    request.onerror = reject
  })
  try {
    return await new Promise((resolve, reject) => {
      const tx = db.transaction('wallet-state', write ? 'readwrite' : 'readonly')
      const store = tx.objectStore('wallet-state')
      if (write) store.put(name, 'reset-test-canary')
      const request = store.get('reset-test-canary')
      tx.oncomplete = () => resolve(request.result)
      tx.onabort = reject
    })
  } finally { db.close() }
}, { name, write })

const holdTestAuth = fixture => fixture.evaluate(name => new Promise((resolve, reject) => {
  const request = indexedDB.open(name)
  request.onsuccess = () => { window.blockingWalletDb = request.result; resolve() }
  request.onerror = reject
}), testnetAuth)

async function main() {
  const { values } = parseArgs({ options: { dist: { type: 'string' } } })
  const profile = await mkdtemp(join(tmpdir(), 'wallet-local-reset-'))
  let context, server
  try {
    const previewInfo = await preview(values.dist)
    const { origin } = previewInfo
    server = previewInfo.server
    stage = 'browser-launch'
    const executablePath = process.env.SAT20_BROWSER_EXECUTABLE
    context = await chromium.launchPersistentContext(profile, {
      headless: true, locale: 'en-US', ...(executablePath ? { executablePath } : {}),
    })
    stage = 'browser-fixture'
    context.setDefaultTimeout(25_000)
    await context.route('**/*', route => route.request().method() === 'GET' &&
      new URL(route.request().url()).origin === origin ? route.continue() : route.abort())
    await context.routeWebSocket('**/*', socket => socket.close())
    await context.addInitScript(ownedOrigin => {
      if (location.origin !== ownedOrigin || location.pathname !== '/pwa/') return
      const documentId = crypto.randomUUID()
      window.resetTestDoc = documentId
      const log = (name, result) => {
        const key = 'reset-test-events'
        const prior = JSON.parse(sessionStorage.getItem(key) || '[]')
        sessionStorage.setItem(key, JSON.stringify([...prior, { name, result, documentId, wasm: !!window.sat20wallet_wasm }]))
      }
      const nativeDelete = indexedDB.deleteDatabase
      indexedDB.deleteDatabase = function (name) {
        log(name, 'requested')
        const request = nativeDelete.call(this, name)
        for (const event of ['success', 'blocked']) request.addEventListener(event, () => log(name, event))
        return request
      }
    }, origin)
    const page = context.pages()[0] || await context.newPage()
    const fixture = await context.newPage()
    await fixture.goto(origin + fixturePath)
    const activeWorker = () => fixture.evaluate(async scope =>
      (await navigator.serviceWorker.getRegistration(scope))?.active?.scriptURL, origin + appPath)

    stage = 'service-worker'
    await page.goto(origin + appPath)
    await expect.poll(activeWorker).toBe(origin + appPath + 'service-worker.js')

    stage = 'two-wallets'
    const mainnet = await createWallet(page)
    await switchNetwork(page, 'Testnet')
    const testnet = await createWallet(page)
    assert.equal(mainnet.catalog.length, 1)
    assert.equal(testnet.catalog.length, 1)
    assert.notDeepEqual(testnet.catalog, mainnet.catalog)
    for (const name of canaryDbs) assert.equal(await readCanary(fixture, name, true), name)
    await page.reload()

    stage = 'notice-and-confirmation'
    await openReset(page, true)
    assert.deepEqual(await events(page), [])
    await confirmation(page).fill('清空 ')
    await expect(resetButton(page)).toBeDisabled()
    await confirmation(page).press('Enter')
    await button(page, 'Cancel').click()
    assert.deepEqual(await events(page), [])
    await button(page, 'Reset local wallet').click()

    stage = 'real-reset'
    const oldDocument = await page.evaluate(() => window.resetTestDoc)
    // An old-document reader deliberately retains its connection. A same-page
    // delete would block even if the SDK happened to close its own connection.
    await page.evaluate(name => new Promise((resolve, reject) => {
      const request = indexedDB.open(name)
      request.onsuccess = () => { window.oldWalletRead = request.result; resolve() }
      request.onerror = reject
    }), testnetWallet)
    await submitReset(page)
    await expect(createLink(page)).toBeVisible()
    await expect(networkButton(page)).toHaveText('Testnet')
    assert.equal(new URL(page.url()).hash, '#/')
    const deleted = await events(page)
    assert.deepEqual(deleted.map(({ name, result }) => [name, result]), [
      [testnetAuth, 'requested'], [testnetAuth, 'success'], [testnetWallet, 'requested'], [testnetWallet, 'success'],
    ])
    assert.equal(new Set(deleted.map(event => event.documentId)).size, 1)
    assert.ok(deleted.every(event => event.documentId !== oldDocument && !event.wasm))
    assert.deepEqual(await readCatalog(page), [])

    stage = 'other-network'
    await expect.poll(activeWorker).toBe(origin + appPath + 'service-worker.js')
    for (const name of canaryDbs.filter(name => name !== testnetAuth)) assert.equal(await readCanary(fixture, name, false), name)
    await switchNetwork(page, 'Mainnet')
    await page.locator('form input[type="password"]').fill(mainnet.password)
    await button(page, 'Unlock').click()
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
    assert.deepEqual(await readCatalog(page), mainnet.catalog)

    stage = 'instance-lock'
    await switchNetwork(page, 'Testnet')
    await createWallet(page)
    await page.reload()
    await openReset(page)
    await readCanary(fixture, testnetAuth, true)
    await fixture.evaluate(() => {
      void navigator.locks.request('sat20-wallet-manager-v1', () => new Promise(resolve => {
        window.releaseFixtureLock = resolve
      }))
    })
    await expect.poll(() => fixture.evaluate(async () =>
      (await navigator.locks.query()).pending.some(lock => lock.name === 'sat20-wallet-manager-v1'))).toBe(true)
    await submitReset(page)
    await expect(page.getByText(/Another page holds the wallet lock/)).toBeVisible()
    assert.equal((await events(page)).length, deleted.length)
    await fixture.evaluate(() => window.releaseFixtureLock())
    await button(page, 'Return to confirmation').click()
    await expect(confirmation(page)).toBeVisible()
    assert.equal((await events(page)).length, deleted.length)

    stage = 'blocked-then-released'
    await holdTestAuth(fixture)
    const waitingDocument = await page.evaluate(() => window.resetTestDoc)
    await submitReset(page)
    await expect(page.getByText(/A wallet database is still open/)).toBeVisible()
    await expect(createLink(page)).toHaveCount(0)
    await expect(button(page, 'Return to confirmation')).toHaveCount(0)
    assert.equal((await events(page)).length, deleted.length + 2)
    await fixture.evaluate(() => window.blockingWalletDb.close())
    await expect(createLink(page)).toBeVisible()
    const resumed = (await events(page)).slice(deleted.length)
    assert.deepEqual(resumed.map(({ name, result }) => [name, result]), [
      [testnetAuth, 'requested'], [testnetAuth, 'blocked'], [testnetAuth, 'success'],
      [testnetWallet, 'requested'], [testnetWallet, 'success'],
    ])
    assert.ok(resumed.every(event => event.documentId === waitingDocument))

    stage = 'interrupted'
    await createWallet(page)
    await page.reload()
    await openReset(page)
    await readCanary(fixture, testnetAuth, true)
    await holdTestAuth(fixture)
    const beforeInterrupt = (await events(page)).length
    await submitReset(page)
    await expect(page.getByText(/A wallet database is still open/)).toBeVisible()
    await page.reload()
    await expect(confirmation(page)).toBeVisible()
    assert.deepEqual((await events(page)).slice(beforeInterrupt).map(({ name, result }) => [name, result]),
      [[testnetAuth, 'requested'], [testnetAuth, 'blocked']])
    await fixture.evaluate(() => window.blockingWalletDb.close())
    await expect(createLink(page)).toHaveCount(0)
    await submitReset(page)
    await expect(createLink(page)).toBeVisible()
    await expect(networkButton(page)).toHaveText('Testnet')
  } finally {
    try {
      await context?.close()
      await rm(profile, { recursive: true })
    } finally {
      if (server?.listening) {
        await new Promise((resolve, reject) => {
          server.close(error => error ? reject(error) : resolve())
          server.closeAllConnections()
        })
      }
    }
  }
  console.log('PASS wallet-local-reset (isolated browser, synthetic wallets)')
}

main().catch(error => {
  const launchError = stage === 'browser-launch' ? String(error?.message || '') : ''
  const reason = /not permitted|permission denied|EACCES|EPERM/i.test(launchError) ? 'launch-permission' :
    /Executable doesn't exist|ENOENT/i.test(launchError) ? 'browser-executable' :
      /process did exit|Target page, context or browser has been closed/i.test(launchError) ? 'browser-exited' :
        error instanceof assert.AssertionError ? 'assertion' : error?.name === 'TimeoutError' ? 'timeout' : 'execution'
  console.error(JSON.stringify({ case: 'wallet-local-reset', stage,
    error: reason }))
  process.exitCode = 1
})

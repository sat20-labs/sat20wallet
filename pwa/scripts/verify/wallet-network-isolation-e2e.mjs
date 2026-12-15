import assert from 'node:assert/strict'
import { createHash, randomBytes } from 'node:crypto'
import { mkdtemp, readFile, realpath, rm } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { extname, isAbsolute, join, resolve, sep } from 'node:path'
import { parseArgs } from 'node:util'
import { chromium, expect } from '@playwright/test'
import { address as bitcoinAddress } from 'bitcoinjs-lib'

// Opt in with a prebuilt, ordinary /pwa/ production release. This script owns
// one loopback origin and one disposable profile for the entire case.
const usage = 'node scripts/verify/wallet-network-isolation-e2e.mjs --dist /absolute/production/dist [--biometric]'
const base = '/pwa/'
const timeout = 30_000
const wait = { timeout }
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const heading = (scope, name) => scope.getByRole('heading', { name, exact: true })
const createLink = page => page.getByRole('link', { name: 'Create New Wallet', exact: true })
const networkButton = page => button(page, 'Select Network')
const bitcoinTab = page => page.getByRole('tab', { name: 'Bitcoin', exact: true })
const biometricName = /^Use (?:Biometric Unlock|Touch ID|Face ID|Fingerprint)$/
const sha256 = data => createHash('sha256').update(data).digest('hex')

async function releaseFiles(path) {
  assert.ok(path && isAbsolute(path), usage)
  const dist = await realpath(path)
  const file = async name => {
    const path = await realpath(resolve(dist, name))
    assert.ok(path.startsWith(dist + sep), 'release file is outside dist')
    return readFile(path)
  }
  const manifest = await file('release-manifest.json')
  const { releaseId, assets } = JSON.parse(manifest)
  const entries = new Map(assets.map(asset => [asset.path, asset]))
  const checked = async name => {
    const bytes = await file(name)
    const entry = entries.get('/' + name)
    assert.ok(entry?.sha256 === sha256(bytes) && entry.size === bytes.length, 'release asset integrity mismatch')
    return bytes
  }
  const html = (await checked('index.html')).toString('utf8')
  assert.ok(html.includes(`name="sat20-release" content="${releaseId}"`) &&
    html.includes('Content-Security-Policy') && html.includes(`${base}assets/`), 'expected a /pwa/ production build')
  const wasm = await checked('wasm/sat20wallet.wasm')
  return { file, entries, releaseId, manifestSHA256: sha256(manifest), wasmSHA256: sha256(wasm) }
}

function preview(release) {
  const staticTypes = { '.json': 'application/json', '.webmanifest': 'application/manifest+json',
    '.js': 'text/javascript', '.svg': 'image/svg+xml', '.png': 'image/png', '.woff2': 'font/woff2' }
  return createServer(async (request, response) => {
    try {
      const path = decodeURIComponent(new URL(request.url, 'http://localhost').pathname)
      if (request.method !== 'GET' || !path.startsWith(base)) return response.writeHead(404).end()
      const name = path.slice(base.length) || 'index.html'
      const bytes = await release.file(name)
      const contentType = release.entries.get('/' + name)?.mime || staticTypes[extname(name)] || 'application/octet-stream'
      response.writeHead(200, { 'Content-Type': contentType, 'Cache-Control': 'no-store' }).end(bytes)
    } catch {
      response.writeHead(404).end()
    }
  })
}

function closePreview(server) {
  return new Promise((done, reject) => {
    if (!server.listening) return done()
    server.close(error => error ? reject(error) : done())
    server.closeAllConnections()
  })
}

async function home(page, network) {
  await expect(bitcoinTab(page)).toBeVisible(wait)
  await expect(networkButton(page)).toHaveText(network, wait)
}

async function empty(page, network) {
  await expect(createLink(page)).toBeVisible(wait)
  await expect(networkButton(page)).toHaveText(network, wait)
  assert.equal(new URL(page.url()).hash.replace(/^#/, '') || '/', '/')
  await expect(button(page, 'Unlock')).toBeHidden()
  await expect(bitcoinTab(page)).toBeHidden()
}

async function switchNetwork(page, network, origin) {
  await networkButton(page).click()
  const menu = page.getByRole('dialog', { name: 'Select Network', exact: true })
  await Promise.all([page.waitForEvent('load', wait), button(menu, network).click()])
  assert.equal(new URL(page.url()).origin, origin, 'network switch changed the browser origin')
}

async function locked(page) {
  await expect.poll(() => new URL(page.url()).hash.split('?')[0], wait).toBe('#/unlock')
  await expect(bitcoinTab(page)).toBeHidden()
}

async function unlock(page, password) {
  await locked(page)
  const field = page.locator('form input[type="password"]')
  const fallback = button(page, 'Use Password Instead')
  await expect(field.or(fallback)).toBeVisible(wait)
  if (await fallback.isVisible()) await fallback.click()
  await field.fill(password)
  await button(page, 'Unlock').click()
}

// The visible home address links to its exact address. Read the link locally
// without navigating to the explorer or using the system clipboard.
async function shownAddress(page, hrp) {
  const link = page.getByTitle('View Trade History', { exact: true })
  await expect(link).toBeVisible(wait)
  async function read() {
    try {
      const address = new URL(await link.getAttribute('href')).pathname.split('/').at(-1)
      const parsed = bitcoinAddress.fromBech32(address)
      return parsed.prefix === hrp ? { address, program: `${parsed.version}:${Buffer.from(parsed.data).toString('hex')}` } : null
    } catch { return null }
  }
  await expect.poll(async () => Boolean(await read()), wait).toBe(true)
  return read()
}

async function createWallet(page, password, network, hrp, children) {
  await expect(createLink(page)).toBeVisible(wait)
  await createLink(page).click()
  await page.getByLabel('Password', { exact: true }).fill(password)
  await page.getByLabel('Confirm Password', { exact: true }).fill(password)
  await button(page, 'Continue').click()
  await expect(heading(page, 'Save your recovery phrase')).toBeVisible(wait)
  await page.getByRole('link', { name: "I've saved my recovery phrase", exact: true }).click()
  await home(page, network)
  const root = await shownAddress(page, hrp)
  for (const name of children) {
    await button(page, 'Account Manager').click()
    await button(page, 'Create New Account').click()
    const dialog = page.getByRole('dialog', { name: 'Create New Account', exact: true })
    await dialog.getByLabel('Name', { exact: true }).fill(name)
    await button(dialog, 'Create Account').click()
    await home(page, network)
  }
  const selected = await shownAddress(page, hrp)
  assert.ok(selected.address !== root.address, 'a child account was not selected')
  return { network, hrp, children, root, selected }
}

async function expectWallet(page, wallet) {
  await home(page, wallet.network)
  assert.ok((await shownAddress(page, wallet.hrp)).address === wallet.selected.address, 'selected address changed')
  await page.locator('header').getByRole('button', { name: /\bWallet 1$/ }).click()
  await expect(heading(page, 'Wallet Manager')).toBeVisible(wait)
  await expect(button(page, 'Show Recovery Phrase')).toHaveCount(1, wait)
  await button(page, 'Back').click()
  await button(page, 'Account Manager').click()
  await expect(heading(page, 'Account Manager')).toBeVisible(wait)
  const accounts = page.locator('main')
  await expect(button(accounts, 'Copy address')).toHaveCount(wallet.children.length + 1, wait)
  const root = wallet.root.address
  await expect(accounts.getByText(`#0 · ${root.slice(0, 6)}*****${root.slice(-6)}`, { exact: true })).toBeVisible(wait)
  for (const name of wallet.children) await expect(accounts.getByText(name, { exact: true })).toBeVisible(wait)
  const current = accounts.getByText('Current', { exact: true }).locator('../..')
  await expect(current.getByText(wallet.children.at(-1), { exact: true })).toBeVisible(wait)
  await expect(current.getByText(new RegExp(`^#${wallet.children.length} · `))).toBeVisible(wait)
  await button(page, 'Back').click()
  await home(page, wallet.network)
}

async function enroll(page, cdp, password) {
  // Same real CTAP2.1 PRF options as wallet-biometric-e2e.mjs, without its
  // dev imports or debug APIs. The UI performs the only registration.
  await cdp.send('WebAuthn.enable', { enableUI: false })
  const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
    protocol: 'ctap2', ctap2Version: 'ctap2_1', transport: 'internal', hasResidentKey: true,
    hasUserVerification: true, isUserVerified: true, hasPrf: true, automaticPresenceSimulation: true,
  } })
  await button(page, 'Setting').click()
  await page.getByRole('button', { name: /Security Options/ }).click()
  const security = heading(page, 'Security Options').locator('../../..')
  await button(security, 'Enable').click()
  const prompt = page.getByRole('dialog').filter({ has: page.locator('input[type="password"]') })
  await prompt.getByLabel('Password', { exact: true }).fill(password)
  await button(prompt, 'Confirm').click()
  const success = page.getByRole('dialog').filter({ hasText: 'Biometric credential created successfully!' })
  await button(success, 'Confirm').click()
  await expect(button(security, 'Delete Biometric Credential')).toBeVisible(wait)
  await button(page, 'Home').click()
  return authenticatorId
}

async function credentials(cdp, authenticatorId) {
  const { credentials } = await cdp.send('WebAuthn.getCredentials', { authenticatorId })
  assert.equal(credentials.length, 1, 'expected exactly one enrolled credential')
  const { credentialId, signCount, rpId } = credentials[0]
  assert.equal(rpId, 'localhost')
  return { credentialId, signCount }
}

let stage = 'arguments'
async function main() {
  const { values } = parseArgs({ options: { dist: { type: 'string' }, biometric: { type: 'boolean' }, help: { type: 'boolean' } } })
  if (values.help) return console.log(usage)
  stage = 'production-artifact'
  const release = await releaseFiles(values.dist)
  console.log(JSON.stringify({ stage, releaseId: release.releaseId, manifestSHA256: release.manifestSHA256, wasmSHA256: release.wasmSHA256 }))
  const profile = await mkdtemp(join(tmpdir(), 'sat20-network-isolation-'))
  const server = preview(release)
  let context, failed = false
  try {
    stage = 'loopback-preview'
    await new Promise((done, reject) => {
      server.once('error', reject)
      server.listen(0, '127.0.0.1', done)
    })
    const origin = `http://localhost:${server.address().port}`
    const open = async () => {
      context = await chromium.launchPersistentContext(profile, {
        headless: true, locale: 'en-US', serviceWorkers: 'block', timeout,
      })
      context.setDefaultTimeout(timeout)
      // Site isolation only. Do not substitute API responses or modify requests.
      await context.route('**/*', route => new URL(route.request().url()).origin === origin
        ? route.continue() : route.abort('blockedbyclient'))
      await context.routeWebSocket('**/*', socket => socket.close())
      const page = context.pages()[0] || await context.newPage()
      await page.goto(origin + base)
      await expect(page.locator('meta[name="sat20-release"]')).toHaveAttribute('content', release.releaseId, wait)
      assert.equal(await page.evaluate(() => typeof window.__SAT20_PWA_VERIFY__), 'undefined')
      return page
    }

    stage = 'mainnet-create'
    let page = await open()
    const password = 'Pwa-' + randomBytes(18).toString('hex') + '!'
    const a = await createWallet(page, password, 'Mainnet', 'bc', ['Mainnet child'])
    await expectWallet(page, a)

    stage = 'mainnet-empty-testnet-mainnet'
    await switchNetwork(page, 'Testnet', origin)
    await empty(page, 'Testnet')
    await switchNetwork(page, 'Mainnet', origin)
    await unlock(page, password)
    await expectWallet(page, a)

    stage = 'explicit-testnet-create'
    await switchNetwork(page, 'Testnet', origin)
    await empty(page, 'Testnet')
    const b = await createWallet(page, password, 'Testnet', 'tb', ['Testnet first child', 'Testnet selected child'])
    assert.ok(b.root.program !== a.root.program, 'the two root keys must be distinct even without address network prefixes')
    await expectWallet(page, b)
    await switchNetwork(page, 'Mainnet', origin)
    await unlock(page, password)
    await expectWallet(page, a)

    stage = 'mainnet-testnet-mainnet'
    await switchNetwork(page, 'Testnet', origin)
    await unlock(page, password)
    await expectWallet(page, b)
    await switchNetwork(page, 'Mainnet', origin)
    await unlock(page, password)
    await expectWallet(page, a)

    if (values.biometric) {
      stage = 'one-mainnet-biometric-enrollment'
      const cdp = await context.newCDPSession(page)
      const id = await enroll(page, cdp, password)
      const before = await credentials(cdp, id)
      stage = 'same-biometric-credential-unlocks-testnet'
      await switchNetwork(page, 'Testnet', origin)
      await locked(page)
      await button(page, biometricName).click()
      await expectWallet(page, b)
      const after = await credentials(cdp, id)
      assert.ok(after.credentialId === before.credentialId && after.signCount > before.signCount,
        'testnet unlock did not assert the one enrolled credential')
      await cdp.send('WebAuthn.removeVirtualAuthenticator', { authenticatorId: id })
      await cdp.detach()
    } else {
      stage = 'mainnet-back-to-testnet'
      await switchNetwork(page, 'Testnet', origin)
      await unlock(page, password)
      await expectWallet(page, b)
    }

    stage = 'testnet-reload'
    await page.reload()
    await unlock(page, password)
    await expectWallet(page, b)

    stage = 'testnet-browser-reopen'
    // Closing the persistent context closes its browser. Reopen the same
    // profile against the same still-running origin.
    await context.close()
    context = undefined
    page = await open()
    await unlock(page, password)
    await expectWallet(page, b)
  } catch (error) {
    failed = true
    throw error
  } finally {
    const [browser, listener] = await Promise.allSettled([context?.close(), closePreview(server)])
    const browserClosed = browser.status === 'fulfilled'
    const profileRemoved = browserClosed && await rm(profile, { recursive: true }).then(() => true, () => false)
    if (!browserClosed || listener.status !== 'fulfilled' || !profileRemoved) {
      console.error(JSON.stringify({ stage: 'cleanup', browserClosed, listenerClosed: listener.status === 'fulfilled', profileRemoved }))
      if (!failed) {
        stage = 'cleanup'
        throw new Error('test resources did not close')
      }
    }
  }
  console.log(JSON.stringify({ case: 'wallet-network-isolation', status: 'pass', biometric: values.biometric ? 'pass' : 'notRun' }))
}

main().catch(error => {
  // Playwright errors can contain input values and visible recovery material.
  console.error(JSON.stringify({ case: 'wallet-network-isolation', status: 'fail', stage,
    error: error instanceof assert.AssertionError ? 'assertion' : error?.name === 'TimeoutError' ? 'timeout' : 'execution' }))
  if (stage === 'arguments' || stage === 'production-artifact') console.error(usage)
  process.exitCode = 1
})

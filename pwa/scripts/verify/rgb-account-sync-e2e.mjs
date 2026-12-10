import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { types } from 'node:util'
import { expect } from '@playwright/test'
import { address as btcAddress, Transaction } from 'bitcoinjs-lib'

const en = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = en.rgb11Transfer
const invoice = en.rgb11Invoice
const accounts = en.subWalletManager
const am = en.accountManagement
const poll = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const dialog = (page, name) => page.getByRole('dialog', { name, exact: true })
const card = (page, asset) => page.locator(`[data-asset-key=${JSON.stringify(asset.asset)}]`)
const hash = /^[a-f0-9]{64}$/
const pointRE = /^[a-f0-9]{64}:(?:0|[1-9][0-9]*)$/
export const rgbAccountSyncCase = 'RGB PWA: two devices converge root and child RGB data on reconnect and sync the original child spend'

// Playwright 1.61.1 attaches the original transport action log to its own
// error. Only emit fixed markers; locator previews and messages can contain data.
function pickerActionMarks(error) {
  const seen = {}
  try {
    if (!types.isNativeError(error)) return seen
    const header = Object.getOwnPropertyDescriptor(error, 'message')?.value
    if (typeof header === 'string') {
      const first = header.slice(0, 160).split('\n', 1)[0]
      if (/^(?:locator\.click: )?(?:Error: )?strict mode violation:/.test(first)) seen.strict = true
      if (/^(?:locator\.click: )?Target page, context or browser has been closed$/.test(first)) seen.target_closed = true
      if (/^(?:locator\.click: )?Page crashed$/.test(first)) seen.page_crashed = true
    }
    const calls = Object.getOwnPropertyDescriptor(error, 'log')?.value
    if (!Array.isArray(calls)) return seen
    seen.action_log_present = calls.length > 0
    for (const line of calls.slice(-64)) {
      if (typeof line !== 'string') continue
      // compressCallLog emits either a dash or a repeat count, not both.
      const item = line.trim().replace(/^(?:- |\d+ × )/, '')
      if (item.endsWith(' intercepts pointer events')) seen.intercepted = true
      if (item === 'element is not visible') seen.not_visible = true
      if (item === 'element is not enabled') seen.not_enabled = true
      if (item === 'element is not stable') seen.not_stable = true
      if (item === 'element is outside of the viewport') seen.outside_viewport = true
      if (item === 'element was detached from the DOM, retrying') seen.detached = true
      if (item === 'click action done') seen.playwright_click_done = true
      if (item === 'waiting for scheduled navigations to finish') seen.navigation_wait_logged = true
    }
  } catch {} // An unknown error shape must not replace the click failure.
  return seen
}

async function pickerFailureEvidence(page, error, entry) {
  const marks = pickerActionMarks(error)
  let timer
  try {
    if (page.isClosed()) return { marks, snapshot_status: 'page-closed' }
    const input = { origin: entry.origin, path: entry.pathname, search: entry.search,
      label: accounts.title, startup: en.startup.title }
    const snapshot = await Promise.race([
      page.evaluate(({ origin, path, search, label, startup }) => {
        const url = new URL(location.href)
        if (url.origin !== origin || url.pathname !== path || url.search !== search ||
            url.username || url.password) return { route: 'other' }
        const route = url.hash === '#/wallet' || url.hash === '#/wallet?tab=l1' ? 'wallet-home'
          : url.hash === '#/wallet/sub-wallet-manager' ? 'picker'
            : /^#\/unlock(?:\?|$)/.test(url.hash) ? 'unlock' : 'other'
        const labeled = [...document.querySelectorAll('button[aria-label]')]
          .filter(el => el.getAttribute('aria-label') === label)
        const visible = labeled.filter(el => {
          const rect = el.getBoundingClientRect()
          return rect.width > 0 && rect.height > 0 && getComputedStyle(el).visibility === 'visible'
        })
        const count = rows => rows.length === 0 ? 'none' : rows.length === 1 ? 'one' : 'multiple'
        const sample = { route, labeled: count(labeled), visible: count(visible) }
        if (visible.length !== 1) return sample
        const el = visible[0]
        const rect = el.getBoundingClientRect()
        const x = rect.left + rect.width / 2, y = rect.top + rect.height / 2
        const inViewport = x >= 0 && y >= 0 && x < innerWidth && y < innerHeight
        const hit = inViewport ? document.elementFromPoint(x, y) : null
        const hitType = !inViewport ? 'outside-viewport'
          : !hit ? 'no-hit'
            : el.contains(hit) ? 'own-button'
              : hit.closest('[data-sonner-toast]') ? 'toast'
                : hit.closest('[role="dialog"][aria-labelledby="install-title"]') ? 'install'
                  : hit.closest('[role="dialog"], dialog[open]') ? 'dialog'
                    : hit.closest('div[role="alert"].fixed.inset-x-0.top-0') ? 'update-banner'
                      : hit.closest('main')?.querySelector(':scope > h1')?.textContent?.trim() === startup
                        ? 'startup' : 'other'
        return { ...sample, hit: hitType, attached: el.isConnected, disabled: el.matches(':disabled'),
          aria_disabled: !!el.closest('[aria-disabled="true"]'), inert: !!el.closest('[inert]'),
          pointer_events_none: getComputedStyle(el).pointerEvents === 'none' }
      }, input),
      new Promise(resolve => { timer = setTimeout(resolve, 500) }),
    ])
    if (!snapshot) return { marks, snapshot_status: 'timed-out' }
    // The snapshot is post-failure only, not evidence of the pointer target
    // throughout the click or of actual trusted-event delivery.
    const safeEnum = (key, values) => values.includes(snapshot[key]) ? snapshot[key] : undefined
    const safeBool = key => typeof snapshot[key] === 'boolean' ? snapshot[key] : undefined
    return { marks, snapshot_status: 'sampled-after-failure', route: safeEnum('route', ['wallet-home', 'picker', 'unlock', 'other']),
      labeled: safeEnum('labeled', ['none', 'one', 'multiple']), visible: safeEnum('visible', ['none', 'one', 'multiple']),
      hit: safeEnum('hit', ['outside-viewport', 'no-hit', 'own-button', 'toast', 'install', 'dialog', 'update-banner', 'startup', 'other']),
      attached: safeBool('attached'), disabled: safeBool('disabled'), aria_disabled: safeBool('aria_disabled'),
      inert: safeBool('inert'), pointer_events_none: safeBool('pointer_events_none') }
  } catch {
    return { marks, snapshot_status: 'unavailable' }
  } finally {
    clearTimeout(timer)
  }
}

function loopback(raw) {
  const url = new URL(raw)
  assert.ok(url.protocol === 'http:' && ['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname) && url.port &&
    !url.username && !url.password && !url.search && !url.hash, 'expected the owned local Regtest service')
  return url
}

function endpoint(cfg, path) {
  const base = loopback(`${cfg.Scheme}://${cfg.Host}`)
  base.pathname = `/${[String(cfg.Proxy ?? '').replace(/^\/+|\/+$/g, ''), path].filter(Boolean).join('/')}`
  return base.href
}

function invoiceWitnessScript(text) {
  // The PWA creates a canonical RGB v0.11 Regtest Witness invoice with an
  // independent P2TR receive key. Verify its embedded BAID64 checksum before
  // interpreting the Pay2Vout payload as a Bitcoin output key.
  const parts = text.split('?', 1)[0].split('/')
  const match = /^bcrt:wvout:([A-Za-z0-9_~]{8}(?:-[A-Za-z0-9_~]{7}){6})\+[0-9a-f]{64}$/.exec(parts[3] ?? '')
  assert.ok(parts.length === 4 && parts[0].startsWith('rgb:') && match,
    'the original invoice must have a canonical Regtest Witness beneficiary')
  const encoded = match[1].replaceAll('-', '').replaceAll('_', '+').replaceAll('~', '/')
  const bytes = Buffer.from(encoded, 'base64')
  assert.ok(bytes.length === 37 && bytes[0] === 5 && bytes.toString('base64').replace(/=+$/, '') === encoded,
    'the original invoice must bind a canonical P2TR Pay2Vout key')
  const payload = bytes.subarray(0, 33)
  const label = createHash('sha256').update('wvout').digest()
  const digest = createHash('sha256').update(label).update(payload).digest()
  assert.ok(bytes.subarray(33).equals(Buffer.from([digest[0], digest[1], digest[1], digest[2]])),
    'the original Witness beneficiary checksum did not match')
  return Buffer.concat([Buffer.from([0x51, 0x20]), payload.subarray(1)])
}

function optionalWireBytes(value) {
  // A Go nil []byte becomes null in the CAS ACK. The wire decoder
  // allocates a zero-length []byte, which ActiveSync/Watch emits as "".
  // Both have the same canonical DKVS bytes; malformed fields do not.
  if (value === null || value === '') return ''
  assert.ok(typeof value === 'string' && Buffer.from(value, 'base64').toString('base64') === value,
    'signed record contains invalid Base64 bytes')
  return value
}

function sigMark(record) {
  // Compare the signed wire record seen on both devices, not a global revision
  // or an unverified body. Store only an in-memory digest, never its payload.
  assert.ok(typeof record?.Key === 'string' && Number.isSafeInteger(record.Seq) && record.Seq > 0 &&
    typeof record.Value === 'string' && record.Value && typeof record.Signature === 'string' && record.Signature,
  'signed record evidence is missing')
  return createHash('sha256').update(JSON.stringify([
    record.Version, record.Key, record.Value, optionalWireBytes(record.PubKey), record.Signature, record.Seq,
    record.IssueHeight, record.TTL, optionalWireBytes(record.FeeProof), record.Flags,
  ])).digest('hex')
}

function watchScope(context, endpoints, ownerID) {
  const reads = new Map()
  const writes = new Map()
  const attempts = new Map()
  const casRequests = new Map()
  const cas = new Set(endpoints.map(cfg => endpoint(cfg, 'v3/dkvs/records/batch-cas')))
  const active = new Set(endpoints.flatMap(cfg => [
    endpoint(cfg, 'v3/dkvs/active/watch'), endpoint(cfg, 'v3/dkvs/active/sync'),
  ]))
  const isOwnBlob = key => typeof key === 'string' && key.startsWith(`/blob/${ownerID}/`) &&
    hash.test(key.slice(`/blob/${ownerID}/`.length))
  let phase
  let broken = false
  const requests = request => {
    if (!phase || request.method() !== 'POST' || !cas.has(request.url())) return
    casRequests.set(request, phase)
    try {
      const mutations = request.postDataJSON()?.mutations
      if (Array.isArray(mutations) && mutations.some(item => isOwnBlob(item?.record?.Key))) {
        attempts.set(phase, (attempts.get(phase) ?? 0) + 1)
      }
    } catch { broken = true }
  }
  const clear = request => casRequests.delete(request)
  const responses = async response => {
    const request = response.request()
    const ownPhase = casRequests.get(request)
    clear(request)
    if (request.method() !== 'POST' || !response.ok() || !(ownPhase || active.has(response.url()))) return
    try {
      const result = await response.json()
      if (result.code !== 0) return
      if (ownPhase) {
        for (const [i, row] of (result.data?.records ?? []).entries()) {
          if (!isOwnBlob(row?.Key)) continue
          const etag = result.data.etags?.[i]
          assert.ok(hash.test(etag ?? ''), 'exact signed record acknowledgement is missing')
          const byKey = writes.get(ownPhase) ?? new Map()
          const previous = byKey.get(row.Key)
          if (!previous || previous.seq <= row.Seq) byKey.set(row.Key, { key: row.Key, seq: row.Seq, etag, digest: sigMark(row) })
          writes.set(ownPhase, byKey)
        }
      } else {
        const page = result.data?.page ?? result.data
        for (const row of page?.records ?? []) {
          if (!isOwnBlob(row?.Key)) continue
          // Retain the set, since a subsequently delivered stale page must
          // not erase the proof that this exact revision was received.
          const latest = reads.get(row.Key) ?? new Map()
          const stamp = sigMark(row)
          latest.set(row.Seq, stamp)
          reads.set(row.Key, latest)
        }
      }
    } catch {
      broken = true
    }
  }
  context.on('request', requests)
  context.on('requestfailed', clear)
  context.on('response', responses)
  const check = () => assert.ok(!broken, 'could not read metadata from the original signed account stream')
  const has = row => reads.get(row.key)?.get(row.seq) === row.digest
  return {
    stage: next => { phase = next },
    one(name, expected) {
      check()
      const rows = writes.get(name) ?? new Map()
      assert.ok(rows.size <= 1, 'more than one scoped blob was written during the isolated user action')
      if (rows.size === 0) return null
      const [row] = rows.values()
      assert.ok(!expected || row.key === expected, 'the write used a different signed scope')
      return row
    },
    attempted(name) { check(); return attempts.get(name) ?? 0 },
    seen(row) { check(); return has(row) },
    evidence(root, child) { return { broken, root: !!root && has(root), child: !!child && has(child) } },
    detach() { context.off('request', requests); context.off('requestfailed', clear); context.off('response', responses) },
  }
}

async function verifyRecord(cfg, expectRow) {
  const url = new URL(endpoint(cfg, 'v3/dkvs/key-state'))
  url.searchParams.set('key', expectRow.key)
  const response = await fetch(url, { signal: AbortSignal.timeout(10000), redirect: 'error' })
  assert.equal(response.ok, true, 'the regular DKVS record oracle must answer')
  const value = await response.json()
  assert.equal(value.code, 0)
  return value.data?.key === expectRow.key && value.data.status === 'active' &&
    value.data.seq === expectRow.seq && value.data.etag === expectRow.etag
}

async function replicaReadFence(context, configs) {
  const posts = new Set(configs.flatMap(cfg => [
    endpoint(cfg, 'v3/dkvs/active/watch'), endpoint(cfg, 'v3/dkvs/active/sync'),
    endpoint(cfg, 'v3/dkvs/prefixes/read'),
  ]))
  const gets = new Set(configs.flatMap(cfg => [
    endpoint(cfg, 'v3/dkvs/record'), endpoint(cfg, 'v3/dkvs/key-state'),
  ]))
  const get = url => gets.has(url.origin + url.pathname) && url.searchParams.get('key')?.startsWith('/blob/')
  const matches = url => posts.has(url.href) || Boolean(get(url))
  const pending = new Set()
  let closed = false
  let opened = 0, ended = 0, blocked = 0, atCut = 0
  let drained = null
  const finished = request => {
    if (!pending.delete(request)) return
    ended++
    if (!pending.size) drained?.()
  }
  const handler = async route => {
    const request = route.request()
    const url = new URL(request.url())
    if (posts.has(url.href) ? request.method() !== 'POST' : request.method() !== 'GET' || !get(url)) {
      return route.fallback()
    }
    if (closed) {
      blocked++
      return route.abort('internetdisconnected')
    }
    // Leave healthy reads on the real browser transport. In particular, do
    // not proxy the long poll or replace its signed response.
    pending.add(request)
    opened++
    return route.fallback()
  }
  await context.route(matches, handler)
  context.on('requestfinished', finished)
  context.on('requestfailed', finished)
  return {
    async cut() {
      closed = true
      assert.ok(opened > 0, 'replica has not used the observed DKVS read transport')
      atCut = pending.size
      if (!pending.size) return
      // Allow the healthy Core's 20-second ActiveWatch plus network and
      // browser delivery time; terminal request events continue immediately.
      let timer
      try {
        await new Promise((resolve, reject) => {
          drained = resolve
          timer = setTimeout(() => reject(new Error('previous replica DKVS reads did not drain')), 25000)
        })
      } finally {
        clearTimeout(timer)
        drained = null
      }
      assert.equal(pending.size, 0)
    },
    resume() {
      assert.ok(closed && pending.size === 0, 'resume requires a drained replica DKVS fence')
      closed = false
    },
    stop() { closed = true },
    detach() { context.off('requestfinished', finished); context.off('requestfailed', finished) },
    evidence() { return { closed, opened, ended, blocked, atCut, pending: pending.size } },
  }
}

// The owning runner provides its existing RGB UI helpers and its existing
// Bitcoin controller. Each actor must be a fresh synthetic Regtest actor.
// The owner requires distinct real BTC fee funding for account 0 and account
// 1; the caller prepares it using the group fixture, not a browser API write.
// If supplied, scope_keys[0/1] are independently verified managed RGB blob
// keys for those accounts; otherwise require exactly one distinct signed blob
// acknowledgement during each isolated wallet mutation and bind reverse to it.
export async function runRgbAccountSync({ t, fixture, issue, importContract, receive, prepare, observe, receivePackage }) {
  const caseStart = performance.now()
  const { device, ready, walletCall, accountCall, rgbPriClick, rgbPriImport } = t
  const { owner, peer, scope_keys: scopeKeys } = fixture.rgbAccountSync ?? {}
  assert.ok(fixture.config.Chain === 'regtest' && fixture.realBitcoinControl === true && owner && peer)
  const control = loopback(fixture.control_url)
  const l1 = [fixture.config.IndexerL1, fixture.config.SlaveIndexerL1].filter(cfg => cfg?.Host)
  const l2 = fixture.config.IndexerL2
  const l2Readers = [l2, fixture.config.SlaveIndexerL2].filter(cfg => cfg?.Host)
  assert.ok(l1.length && l2?.Host)
  for (const address of [owner.address, owner.child_address, peer.address]) assert.match(address, /^bcrt1[0-9a-z]+$/)
  assert.ok(new Set([owner.address, owner.child_address, peer.address]).size === 3)
  const childAddress = btcAddress.fromBech32(owner.child_address)
  assert.ok(childAddress.prefix === 'bcrt' && childAddress.version === 1 && childAddress.data.length === 32 &&
    owner.child_pk_script === `5120${childAddress.data.toString('hex')}`,
  'the fixture child script must identify the ordinary Bitcoin fee account')
  const pages = []
  const appDocuments = new WeakMap()
  const account = page => accountCall(page, 'getAccountView')
  const view = page => walletCall(page, 'getRGB11View')
  const synced = state => state.active && state.state === 'ready' && state.backup_state === 'backed_up' &&
    state.modules?.some(module => module.name === 'rgb11' && module.can_write && !module.error_code)
  const waitSynced = page => expect.poll(async () => Boolean(synced(await account(page))), poll).toBe(true)
  const syncLink = (page, state) => page.getByRole('link', { name: am.syncLabel.replace('{status}', am.syncBadge[state]), exact: true })
  const selected = async (page, index, mark, requireIndex = false) => {
    mark?.('selected-wallet-index')
    const readIndex = async () => (await walletCall(page, 'getWalletCatalog')).current_account_index
    if (requireIndex) assert.equal(await readIndex(), index, 'the reopened replica must already select root account 0')
    else await expect.poll(readIndex, poll).toBe(index)
    mark?.('selected-wallet-address')
    const address = (await walletCall(page, 'getWalletAddress', index)).address
    assert.equal(address, index === 1 ? owner.child_address : owner.address)
    mark?.('selected-rgb-scope')
    await expect.poll(async () => (await view(page)).lock_scope.account_index, poll).toBe(index)
  }
  const switchTo = async (page, index, mark, replicaInitial = false) => {
    mark?.('read-selected-wallet')
    const catalog = await walletCall(page, 'getWalletCatalog')
    if (replicaInitial) assert.equal(catalog.current_account_index, 0, 'the replica must switch from root through the picker')
    if (catalog.current_account_index !== index) {
      const entry = appDocuments.get(page)
      const sameApp = url => url.origin === entry.origin && url.pathname === entry.pathname &&
        url.search === entry.search && !url.username && !url.password
      const walletHome = url => sameApp(url) && (url.hash === '#/wallet' || url.hash === '#/wallet?tab=l1')
      const nav = { timeout: poll.timeout }
      mark?.('wallet-home-before-picker')
      await page.waitForURL(walletHome, nav)
      const picker = button(page, accounts.title).filter({ visible: true })
      mark?.('unique-account-picker-button')
      await expect(picker).toHaveCount(1, poll)
      mark?.('open-account-picker')
      try {
        await picker.click()
      } catch (error) {
        if (replicaInitial) {
          try { pickerFailure = await pickerFailureEvidence(page, error, entry) } catch {}
        }
        throw error
      }
      mark?.('account-picker-route')
      await page.waitForURL(url => sameApp(url) && url.hash === '#/wallet/sub-wallet-manager', nav)
      mark?.('account-picker-heading')
      await expect(page.getByRole('heading', { name: accounts.title, exact: true })).toBeVisible(poll)
      const address = index === 1 ? owner.child_address : owner.address
      const label = `#${index} · ${address.slice(0, 6)}*****${address.slice(-6)}`
      const row = page.locator('div.rounded-xl').filter({
        has: page.getByText(label, { exact: true }), visible: true,
      })
      mark?.('unique-account-row')
      await expect(row).toHaveCount(1, poll)
      const switchButton = button(row, accounts.switch).filter({ visible: true })
      mark?.('unique-switch-button')
      await expect(switchButton).toHaveCount(1, poll)
      mark?.('switch-account')
      await switchButton.click()
      mark?.('wallet-home-after-switch')
      await page.waitForURL(walletHome, nav)
    }
    await selected(page, index, mark)
  }
  const rgb = async (page, mark) => {
    mark?.('bitcoin-tab')
    await page.getByRole('tab', { name: 'Bitcoin', exact: true }).click()
    mark?.('rgb-button')
    await button(page.getByRole('tabpanel', { name: 'Bitcoin', exact: true }), 'RGB').click()
  }
  let readFence
  const create = async (actor, label, backedUp = false, fenceReplica = false) => {
    const page = fenceReplica ? await device(undefined, false) : await device()
    pages.push(page)
    appDocuments.set(page, new URL(page.url()))
    if (fenceReplica) {
      // The original device factory creates a fresh context. Register while
      // it is still on the empty onboarding page; rgbPriImport also checks
      // the catalog has no wallet before it generates any account traffic.
      readFence = await replicaReadFence(page.context(), l2Readers)
      await ready(page)
    }
    await rgbPriImport(page, actor, label, backedUp)
    return page
  }
  const reopen = async (page, actor, phase, mark) => {
    mark?.('reload-and-unlock')
    const context = page.context()
    await page.reload({ waitUntil: 'domcontentloaded' })
    assert.equal(page.context(), context)
    await ready(page)
    const input = page.locator('form input[type=password]')
    await expect(input).toBeVisible(poll)
    await input.fill(actor.password).catch(() => { throw new Error('could not enter the fixture password') })
    await rgbPriClick(page.locator('form button[type=submit]'), phase, () =>
      expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible(poll))
    mark?.('wait-synced')
    await waitSynced(page)
  }
  const close = async form => {
    await button(form, tr.close).last().click()
    await expect(form).not.toBeVisible(poll)
  }
  const rpc = async (url, body) => {
    const response = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body), signal: AbortSignal.timeout(240000), redirect: 'error' })
    assert.equal(response.ok, true, 'the original Regtest oracle must answer')
    return response.json()
  }
  const chain = async (commit = false) => {
    const result = await rpc(new URL(commit ? '/confirm-l1' : '/snapshot', control),
      commit ? { wait_anchors: false, empty_blocks: 1 } : {})
    assert.ok(!result.error && Array.isArray(result.l1?.pending_txids) && Array.isArray(result.l1?.confirmed_txids))
    return result.l1
  }
  const indexRow = async point => {
    const result = await rpc(endpoint(l1[0], 'v3/bitcoin/utxos/status'), { outpoints: [point] })
    assert.ok(result.code === 0 && result.data.length === 1 &&
      result.data[0].outpoint === point && !result.data[0].error)
    return result.data[0]
  }
  const rawTransaction = async txid => {
    const response = await fetch(endpoint(l1[0], `btc/rawtx/${txid}`), {
      redirect: 'error', signal: AbortSignal.timeout(10000),
    })
    assert.ok(response.ok, 'the canonical Regtest raw transaction must be readable')
    const result = await response.json()
    assert.equal(result.code, 0)
    const tx = Transaction.fromHex(result.data)
    assert.equal(tx.getId(), txid)
    return tx
  }
  const exchange = async (from, to, issued, amount, phase) => {
    const asset = issued.asset
    const request = await receive(to, asset, amount, 'witness', 'manual')
    const script = invoiceWitnessScript(request.invoice)
    const { form, prepared } = await prepare(from, asset, [request], false, issued.displayName)
    assert.ok(prepared.needs_receipts && prepared.recipients.length === 1 &&
      prepared.recipients[0].destination === request.invoice && prepared.recipients[0].amount.asset === asset.asset &&
      prepared.recipients[0].amount.amount === amount)
    const files = await observe(from, 'exportRGB11Transfer', () => button(form, tr.downloadConsignment).click())
    const consignment = files.find(item => item.recipient_index === 0 && item.file.name.endsWith('.asc'))
    assert.ok(consignment)
    const verified = await receivePackage(to, asset, request, consignment.file.data, true)
    assert.ok(verified?.receipt && verified.id === request.id && verified.status === 'awaiting_confirmation')
    assert.equal(verified.tx_id, prepared.tx_id)
    assert.match(verified.tx_id, hash)
    assert.ok(verified.invoice === request.invoice && verified.receive_mode === 'witness' && verified.transport === 'manual' &&
      verified.amount.asset === asset.asset && verified.amount.amount === amount,
    'the persisted receive record must be the original Witness invoice and amount')
    let proof
    try { proof = JSON.parse(verified.receipt) } catch { assert.fail('the actual wallet did not return a structured manual receipt') }
    assert.ok(proof?.version === 1 && proof.stage === 'validated-awaiting-broadcast' &&
      proof.invoice_hash === createHash('sha256').update(request.invoice).digest('hex') &&
      proof.contract_id === asset.contract_id && proof.witness_txid === verified.tx_id &&
      pointRE.test(proof.recipient_outpoint ?? '') && proof.recipient_outpoint.startsWith(`${verified.tx_id}:`) &&
      proof.precision === verified.amount.precision &&
      proof.amount_raw === (BigInt(amount) * 10n ** BigInt(verified.amount.precision)).toString(),
    'the authenticated manual receipt must bind the original invoice, outpoint, contract and amount')
    await form.getByPlaceholder(tr.pasteRecipientSummary, { exact: true }).fill(verified.receipt)
      .catch(() => { throw new Error('could not enter the original receipt') })
    const before = await chain()
    assert.ok(!before.pending_txids.length && !before.confirmed_txids.includes(verified.tx_id))
    const sent = await observe(from, 'confirmRGB11Transfer', () =>
      rgbPriClick(button(form, invoice.confirmAndBroadcast), phase,
        () => expect(form.getByRole('status').filter({ hasText: en.walletComponents.states_pending_chain })).toBeVisible(poll)))
    assert.equal(sent.id, prepared.id)
    assert.equal(sent.tx_id, verified.tx_id)
    await close(form)
    await expect.poll(async () => (await chain()).pending_txids, poll).toEqual([sent.tx_id])
    const start = performance.now()
    const confirmed = await chain(true)
    const chainControllerMS = Math.round(performance.now() - start)
    assert.deepEqual(confirmed.pending_txids, [])
    assert.deepEqual(confirmed.confirmed_txids.filter(id => !before.confirmed_txids.includes(id)), [sent.tx_id])
    const receipt = dialog(to, invoice.title)
    await expect(receipt.getByRole('status').filter({ hasText: en.walletComponents.states_completed })).toBeVisible(poll)
    await close(receipt)
    return { request, sent, chainControllerMS, recipientPoint: proof.recipient_outpoint, script }
  }
  const amountFor = (state, asset) => {
    const rows = state.assets.filter(row => row.asset === asset.asset)
    assert.ok(rows.length <= 1, 'the asset must not be duplicated within a scope')
    if (rows.length) assert.equal(rows[0].contract_id, asset.contract_id)
    return [rows[0]?.available ?? '0', rows[0]?.pending ?? '0']
  }
  const receiptFrom = (state, asset, txid) => state.receives.filter(row => row.amount.asset === asset.asset && row.tx_id === txid)
    .map(row => [row.id, row.status, row.amount.amount])
  const sendsFrom = (state, asset, txid) => state.transfers.filter(row => row.tx_id === txid &&
    row.recipients.some(r => r.amount.asset === asset.asset)).map(row => [row.id, row.status, row.recipients[0].amount.amount])
  const visibleAmount = (page, asset, amount) => expect(card(page, asset).getByText(`${tr.availableAmount}: ${amount}`, { exact: true })).toBeVisible(poll)
  let sourceWatch, targetWatch, rootRecord, childRecord, watchDeviceB
  let phase = 'onboard-devices', failed = false
  let checkpoint, pickerFailure
  const markReplica = next => { checkpoint = next }
  let rootAmountOK = null, childAmountOK = null, childProofOK = null
  let unrequestedBroadcasts = 0
  try {
    const a = await create(owner, 'sync-owner-onboarding')
    await selected(a, 0)
    assert.equal((await account(a)).state, 'local')
    await button(a, accounts.title).click()
    await button(a, accounts.createNewAccount).click()
    const createDialog = dialog(a, accounts.createNewAccount)
    await createDialog.getByLabel(accounts.name, { exact: true }).fill('RGB sync child')
    await button(createDialog, accounts.createAccount).click()
    await selected(a, 1)
    await switchTo(a, 0)
    await rgbPriClick(syncLink(a, 'local'), 'sync-backup-settings', () =>
      expect(a.getByRole('heading', { name: am.ui.managementTitle, exact: true })).toBeVisible(poll))
    const passwordBox = dialog(a, en.walletPasswordPrompt.title)
    await rgbPriClick(button(a, am.ui.startBackupSetup), 'sync-backup-setup', () => expect(passwordBox).toBeVisible())
    await passwordBox.locator('input[type=password]').fill(owner.password).catch(() => {
      throw new Error('could not enter the fixture password')
    })
    const enable = button(a, am.ui.enableBackup)
    await rgbPriClick(passwordBox.locator('button[type=submit]'), 'sync-backup-password', () => expect(enable).toBeEnabled(poll))
    await rgbPriClick(enable, 'sync-enable-backup', () =>
      expect(a.getByText(am.ui.backupStatusLabel, { exact: true }).locator('+ dd')).toHaveText(am.backupState.backed_up, poll))
    await waitSynced(a)
    await button(a, en.common.back).click()
    const b = await create(owner, 'sync-replica-onboarding', true, true)
    const remote = await create(peer, 'sync-invoice-peer')
    assert.equal(new Set(pages.map(page => page.context())).size, 3, 'each device must retain an independent browser database')
    await reopen(a, owner, 'sync-owner-cold-open')
    await switchTo(a, 1)
    const ownerPrior = await view(a)
    assert.ok(!ownerPrior.assets.length && !ownerPrior.receives.length && !ownerPrior.transfers.length,
      'the fresh child fixture should have no previous RGB history')
    await switchTo(a, 0)
    await expect(syncLink(a, 'synced')).toBeVisible(poll)

    phase = 'replica-cold-open'
    await reopen(b, owner, 'sync-replica-cold-open', markReplica)
    phase = 'replica-root-ready'
    await selected(b, 0, markReplica, true)
    markReplica('root-synced-badge')
    await expect(syncLink(b, 'synced')).toBeVisible(poll)
    phase = 'replica-same-root'
    markReplica('owner-root-id')
    const ownerID = (await account(a)).account_id
    assert.match(ownerID, hash)
    markReplica('replica-root-id')
    assert.equal((await account(b)).account_id, ownerID)
    markReplica('scope-key-boundary')
    if (scopeKeys) {
      assert.ok(Array.isArray(scopeKeys) && scopeKeys.length === 2 && scopeKeys[0] !== scopeKeys[1])
      for (const key of scopeKeys) assert.ok(key.startsWith(`/blob/${ownerID}/`) && hash.test(key.split('/').at(-1)))
    }
    // Enter child 1 once from the verified cold root and keep the same B
    // document. No account switch, reload or refresh may restore the data.
    phase = 'replica-initial-child'
    markReplica('keep-current-document')
    const replicaDocument = await b.evaluateHandle(() => document)
    await switchTo(b, 1, markReplica, true)
    markReplica('read-empty-child')
    const replicaPrior = await view(b)
    markReplica('verify-empty-child')
    assert.ok(!replicaPrior.assets.length && !replicaPrior.receives.length && !replicaPrior.transfers.length,
      'the fresh child fixture should have no previous RGB history')
    phase = 'replica-child-before-fence'
    await rgb(b, markReplica)
    markReplica('child-write-ready')
    await waitSynced(b)
    markReplica('prepare-dkvs-observers')
    sourceWatch = watchScope(a.context(), l2Readers, ownerID)
    targetWatch = watchScope(b.context(), l2Readers, ownerID)
    targetWatch.stage('before-spend')
    // Hold only pre-existing DKVS reads across the ordinary offline interval.
    // After reconnect, all account, Bitcoin and RGB responses come from the real services.
    phase = 'drain-replica-dkvs-reads'
    checkpoint = undefined
    await readFence.cut()
    await b.context().setOffline(true)
    await rgb(remote)
    const child = await issue(remote, 'NIA', 'PWASCHD')
    sourceWatch.stage('root-update')
    await rgb(a)
    const root = await issue(a, 'NIA', 'PWASCROT')
    phase = 'verify-root-publication'
    await expect.poll(async () => Boolean((rootRecord = sourceWatch.one('root-update', scopeKeys?.[0])) &&
      await verifyRecord(l2, rootRecord)), poll).toBe(true)
    await waitSynced(a)
    rootRecord = sourceWatch.one('root-update', scopeKeys?.[0])
    assert.ok(rootRecord && await verifyRecord(l2, rootRecord))

    await switchTo(a, 1)
    await rgb(a)
    sourceWatch.stage('child-update')
    await importContract(a, child)
    phase = 'confirm-original-child-receipt'
    const incoming = await exchange(remote, a, child, '35', 'sync-child-receipt')
    const incomingID = incoming.sent.tx_id
    const expectedReceipt = [[incoming.request.id, 'completed', '35']]
    const childPoint = incoming.recipientPoint
    const originalInvoice = state => state.receives.some(row => row.id === incoming.request.id &&
      row.tx_id === incomingID && row.invoice === incoming.request.invoice && row.receive_mode === 'witness' &&
      row.transport === 'manual' && row.status === 'completed')
    await expect.poll(async () => {
      const state = await view(a)
      const matches = state.locks.filter(lock => lock.scope === 'current' && lock.chain === 'btc' && lock.reason === 'rgb' &&
        lock.outpoint === childPoint && !lock.damaged && !lock.verification_pending &&
        lock.assets?.some(row => row.asset === child.asset.asset && row.amount === '35'))
      return state.lock_scope.account_index === 1 && originalInvoice(state) && matches.length === 1
    }, poll).toBe(true)
    assert.deepEqual(receiptFrom(await view(a), child.asset, incomingID), expectedReceipt)
    assert.deepEqual(amountFor(await view(a), child.asset), ['35', '0'])
    const carrier = await indexRow(childPoint)
    assert.ok(carrier.exists && carrier.unspent && carrier.confirmations > 0)
    const receiveTx = await rawTransaction(incomingID)
    const vout = Number(childPoint.split(':')[1])
    const output = receiveTx.outs[vout]
    assert.ok(Number.isSafeInteger(vout) && output && receiveTx.ins.length &&
      receiveTx.ins.every(input => input.witness.length), 'the original confirmed Witness output and inputs must be present')
    assert.ok(output.script.equals(incoming.script) && carrier.pk_script === output.script.toString('hex') &&
      Number.isSafeInteger(carrier.value) && carrier.value > 0 && BigInt(carrier.value) === BigInt(output.value),
    'the receipt outpoint must match the original invoice script and actual confirmed Bitcoin value')
    phase = 'verify-child-publication'
    await expect.poll(async () => Boolean((childRecord = sourceWatch.one('child-update', scopeKeys?.[1])) &&
      await verifyRecord(l2, childRecord)), poll).toBe(true)
    await waitSynced(a)
    childRecord = sourceWatch.one('child-update', scopeKeys?.[1])
    assert.ok(childRecord && childRecord.key !== rootRecord.key, 'root and child must publish different managed scope keys')
    assert.equal(await verifyRecord(l2, childRecord), true)
    sourceWatch.stage(null)
    phase = 'verify-replica-offline'
    assert.ok(!targetWatch.seen(rootRecord) && !targetWatch.seen(childRecord))
    const offlineChild = await view(b)
    assert.equal(offlineChild.lock_scope.account_index, 1)
    assert.deepEqual(amountFor(offlineChild, child.asset), ['0', '0'])
    assert.deepEqual(receiptFrom(offlineChild, child.asset, incomingID), [])
    assert.ok(!offlineChild.locks.some(row => row.outpoint === childPoint))

    const beforeReconnect = await chain()
    const broadcasts = new Set(l1.map(cfg => endpoint(cfg, 'v3/bitcoin/tx/broadcast')))
    const onBroadcast = request => {
      if (request.method() === 'POST' && broadcasts.has(request.url())) unrequestedBroadcasts++
    }
    b.context().on('request', onBroadcast)
    watchDeviceB = () => b.context().off('request', onBroadcast)
    const resumed = Date.now()
    phase = 'reconnect-replica'
    readFence.resume()
    await b.context().setOffline(false)
    phase = 'wait-signed-revisions'
    await expect.poll(() => targetWatch.seen(rootRecord) && targetWatch.seen(childRecord), poll).toBe(true)
    // Reads only until child 1 converges. No retry, navigation, refresh, reopening or switching.
    phase = 'wait-restored-child-evidence'
    await expect.poll(async () => {
      const state = await view(b)
      assert.equal(state.lock_scope.account_index, 1)
      const actual = { amount: amountFor(state, child.asset), history: receiptFrom(state, child.asset, incomingID),
        invoice: originalInvoice(state), exact: state.locks.filter(row => row.scope === 'current' && row.outpoint === childPoint &&
          !row.damaged && !row.verification_pending).length }
      childAmountOK = actual.amount[0] === '35' && actual.amount[1] === '0'
      childProofOK = actual.invoice && actual.exact === 1
      return actual
    }, poll).toEqual({ amount: ['35', '0'], history: expectedReceipt, invoice: true, exact: 1 })
    await visibleAmount(b, child.asset, '35')
    assert.ok(await replicaDocument.evaluate(doc => doc === document), 'B was reloaded during automatic convergence')
    const convergenceMS = Date.now() - resumed
    phase = 'verify-original-revisions'
    assert.equal(await verifyRecord(l2, rootRecord), true)
    assert.equal(await verifyRecord(l2, childRecord), true)
    assert.equal(targetWatch.attempted('before-spend'), 0, 'an applied remote revision must not become a stale CAS')
    const afterReconnect = await chain()
    assert.deepEqual(afterReconnect.pending_txids, beforeReconnect.pending_txids)
    assert.deepEqual(afterReconnect.confirmed_txids, beforeReconnect.confirmed_txids)
    assert.equal(unrequestedBroadcasts, 0, 'receiving a remote update must not broadcast a Bitcoin transaction')
    watchDeviceB()
    watchDeviceB = null
    phase = 'spend-recovered-output'
    // Stay in the original selected child. Switching to root and back can
    // rebuild locks or reconcile DKVS, invalidating proof of a passive recovery.
    const beforeSpend = await view(b)
    assert.equal(beforeSpend.lock_scope.account_index, 1)
    assert.ok(!beforeSpend.assets.some(row => row.asset === root.asset.asset),
      'the source root asset must not appear in the child account')
    assert.deepEqual(amountFor(beforeSpend, child.asset), ['35', '0'])
    await visibleAmount(b, child.asset, '35')
    targetWatch.stage('replica-spend')
    const spending = await exchange(b, remote, child, '5', 'sync-replica-spend')
    assert.equal((await view(b)).lock_scope.account_index, 1)
    assert.ok(await replicaDocument.evaluate(doc => doc === document), 'B was reloaded before spending the received output')
    await replicaDocument.dispose()
    const spendID = spending.sent.tx_id
    const transaction = await rawTransaction(spendID)
    assert.ok(transaction.ins.some(input => `${Buffer.from(input.hash).reverse().toString('hex')}:${input.index}` === childPoint),
      'the replica must spend the exact original synchronized output')
    assert.equal((await indexRow(childPoint)).unspent, false)
    phase = 'verify-reverse-sync'
    let newRecord
    // A must receive B's exact authenticated child write, without consulting either account's write gate.
    await expect.poll(async () => Boolean((newRecord = targetWatch.one('replica-spend', childRecord.key)) &&
      newRecord.seq > childRecord.seq && await verifyRecord(l2, newRecord) && sourceWatch.seen(newRecord)), poll).toBe(true)
    for (const page of [a, b]) {
      await expect.poll(async () => {
        const state = await view(page)
        assert.equal(state.lock_scope.account_index, 1)
        return { amount: amountFor(state, child.asset), in: receiptFrom(state, child.asset, incomingID),
          out: sendsFrom(state, child.asset, spendID),
          rootAssetPresent: state.assets.some(row => row.asset === root.asset.asset),
          spent: state.locks.some(row => row.scope === 'current' && row.outpoint === childPoint) }
      }, poll).toEqual({ amount: ['30', '0'], in: expectedReceipt,
        out: [[spending.sent.id, 'completed', '5']], rootAssetPresent: false, spent: false })
      await visibleAmount(page, child.asset, '30')
    }
    // Both devices first showed the same authenticated reverse transfer in child 1.
    // Only now visit either root; these switches cannot repair the spend or the reverse observation.
    phase = 'verify-root-isolation'
    for (const page of [a, b]) {
      await switchTo(page, 0)
      await rgb(page)
      const rootState = await view(page)
      assert.equal(rootState.lock_scope.account_index, 0)
      assert.deepEqual(amountFor(rootState, root.asset), ['100', '0'])
      assert.ok(!rootState.assets.some(row => row.asset === child.asset.asset),
        'the child asset must not appear in root account 0')
      assert.deepEqual(amountFor(rootState, child.asset), ['0', '0'])
      assert.deepEqual(receiptFrom(rootState, child.asset, incomingID), [])
      assert.deepEqual(sendsFrom(rootState, child.asset, spendID), [])
      await visibleAmount(page, root.asset, '100')
    }
    rootAmountOK = true
    assert.equal(await verifyRecord(l2, rootRecord), true)
    assert.equal(await verifyRecord(l2, newRecord), true)
    return { metrics: { reconnect_to_child_ms: convergenceMS, unsolicited_broadcasts: unrequestedBroadcasts,
      incoming_chain_controller_ms: incoming.chainControllerMS, outgoing_chain_controller_ms: spending.chainControllerMS,
      healthy_root: '100', recovered_child: '35', final_child: '30', original_output_consumed: true } }
  } catch (error) {
    // Emitted once on failure. Do not serialize exceptions, records, wallet
    // views or request/response bodies: only fixed labels and scalar evidence.
    const wire = targetWatch?.evidence(rootRecord, childRecord)
    failed = true
    const reads = readFence?.evidence()
    console.log(JSON.stringify({
      event: 'rgb-account-sync-failure', phase, checkpoint, elapsed_ms: Math.round(performance.now() - caseStart),
      picker_failure: pickerFailure,
      root_seen: wire?.root ?? null, child_seen: wire?.child ?? null, watch_broken: wire?.broken ?? null,
      dkvs_fence_closed: reads?.closed ?? null, dkvs_pending_at_cut: reads?.atCut ?? null,
      dkvs_pending_reads: reads?.pending ?? null, dkvs_opened_reads: reads?.opened ?? null,
      dkvs_ended_reads: reads?.ended ?? null, dkvs_blocked_reads: reads?.blocked ?? null,
      unsolicited_broadcasts: unrequestedBroadcasts,
      root_amount_ok: rootAmountOK, child_amount_ok: childAmountOK, child_proof_ok: childProofOK,
    }))
    await t.preserveBrowserFailureState?.()
    throw error
  } finally {
    readFence?.stop()
    watchDeviceB?.()
    sourceWatch?.detach()
    targetWatch?.detach()
    let closed
    try { closed = await Promise.allSettled(pages.map(page => page.context().close())) }
    finally { readFence?.detach() }
    const clean = closed.every(result => result.status === 'fulfilled')
    console.log(JSON.stringify({ event: 'rgb-account-sync-cleanup', contexts: closed.length, closed: clean }))
    if (!failed) assert.ok(clean && closed.length === 3, 'the owned browser contexts did not all close')
  }
}

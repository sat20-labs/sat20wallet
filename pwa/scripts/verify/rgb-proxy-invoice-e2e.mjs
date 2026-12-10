import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { expect } from '@playwright/test'
import { address as btcAddress, Transaction } from 'bitcoinjs-lib'

const locale = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = locale.rgb11Transfer
const invoiceText = locale.rgb11Invoice
const poll = { timeout: 120_000, intervals: [250, 500, 1000, 2000] }
const txID = /^[0-9a-f]{64}$/
const outPoint = /^[0-9a-f]{64}:(0|[1-9][0-9]*)$/
const byPoint = (a, b) => a.outpoint.localeCompare(b.outpoint)
export const rgbProxyInvoiceCases = [
  'RGB PWA: Witness Proxy Invoice cold-reopens before ACK and broadcasts the original once',
  'RGB PWA: Witness Proxy Invoice receiver rejection releases the original inputs without broadcast',
]

export const rgbBlindColdCase = 'RGB PWA: Blind Proxy Invoice cold-reopens before ACK and broadcasts the original once'
export const rgbBlindPreparedCase = 'RGB PWA: prepared Blind Proxy Invoice can continue after reopening from the pending list'
export const rgbWitnessBatchCase = 'RGB PWA: one Witness Proxy batch cold-reopens and broadcasts once after both original recipients acknowledge'
export const rgbBlindAssetCase = 'RGB PWA: another confirmed asset sends while original Proxy intents remain protected'

export const rgbBlindGroupCases = Object.freeze([
  rgbBlindColdCase, rgbBlindPreparedCase, rgbWitnessBatchCase, rgbBlindAssetCase,
])

function batchWitnessTarget(invoice) {
  const parts = invoice.split('?', 1)[0].split('/')
  const m = /^bcrt:wvout:([A-Za-z0-9_~]{8}(?:-[A-Za-z0-9_~]{7}){6})\+[0-9a-f]{64}$/.exec(parts[3] ?? '')
  assert.ok(parts.length === 4 && parts[0].startsWith('rgb:') && m)
  const encoded = m[1].replaceAll('-', '').replaceAll('_', '+').replaceAll('~', '/')
  const raw = Buffer.from(encoded, 'base64')
  assert.ok(raw.length === 37 && raw[0] === 5 && raw.toString('base64').replace(/=+$/, '') === encoded)
  const tag = createHash('sha256').update(Buffer.concat([createHash('sha256').update('wvout').digest(), raw.subarray(0, 33)])).digest()
  assert.ok(raw.subarray(33).equals(Buffer.from([tag[0], tag[1], tag[1], tag[2]])))
  return { key: parts[3], script: '5120' + raw.subarray(1, 33).toString('hex') }
}

function ownedURL(raw, protocol = ['http:', 'https:']) {
  const url = new URL(raw)
  assert.ok(protocol.includes(url.protocol) && ['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname) &&
    url.port && !url.username && !url.password && !url.search && !url.hash, 'expected an owned loopback test endpoint')
  return url
}

function endpoints(fixture) {
  assert.ok(fixture.config?.Chain === 'regtest' && fixture.realBitcoinControl === true,
    'Proxy Invoice acceptance requires a real owned Regtest')
  const relay = ownedURL(fixture.rgbProxy, ['rpc:'])
  assert.equal(relay.pathname, '/0.2/json-rpc', 'use the existing browser RGB relay endpoint')
  const controller = ownedURL(fixture.control_url)
  assert.equal(controller.pathname, '/', 'use the original Bitcoin control origin')
  const esplora = ownedURL(fixture.rgbProxyEsplora)
  const broadcasts = new Set([fixture.config.IndexerL1, fixture.config.SlaveIndexerL1].filter(row => row?.Host).map(row => {
    const prefix = String(row.Proxy || '').replace(/^\/+|\/+$/g, '')
    assert.equal(prefix, 'btc/regtest', 'refuse a Bitcoin broadcast observer outside Regtest')
    return ownedURL(row.Scheme + '://' + row.Host + '/' + prefix + '/v3/bitcoin/tx/broadcast').href
  }))
  assert.ok(broadcasts.size, 'need the actual configured L1 Bitcoin broadcast route')
  return { relay: 'http://' + relay.host + relay.pathname, controller, esplora, broadcasts }
}

function localAssetLocks(view, asset) {
  return view.locks.filter(row => row.chain === 'btc' && row.scope === 'current' && row.assets?.some(value => value.asset === asset.asset))
}

function reserved(view, id) {
  return view.locks.filter(row => row.chain === 'btc' && row.scope === 'current' &&
    row.reason === 'pending-rgb' && row.transfer_ids.includes(id))
    .map(row => ({ outpoint: row.outpoint, reason: row.reason })).sort(byPoint)
}

function record(view, field, id) {
  const rows = view[field].filter(row => row.id === id)
  assert.equal(rows.length, 1, 'expected one original RGB lifecycle record')
  return rows[0]
}

function safeHoldings(view, asset) {
  const rows = view.assets.filter(row => row.asset === asset.asset && row.contract_id === asset.contract_id)
  assert.equal(rows.length, 1, 'expected one holding for the original RGB contract')
  return [rows[0].available, rows[0].pending]
}

async function privateUI(task, message) {
  // Do not include a failed Playwright action's invoice, proof, or credential
  // in test errors. Success is followed by separate, nonsensitive assertions.
  try { return await task() } catch { throw new Error(message) }
}

async function chainSnapshot(controller, action = '/snapshot') {
  const response = await fetch(new URL(action, controller), {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, redirect: 'error',
    body: JSON.stringify(action === '/confirm-l1' ? { wait_anchors: false, empty_blocks: 1 } : {}),
    signal: AbortSignal.timeout(action === '/confirm-l1' ? 240_000 : 15_000),
  })
  assert.ok(response.ok, 'owned Bitcoin control must answer')
  const { l1, error } = await response.json()
  assert.ok(!error && Number.isSafeInteger(l1?.height) && l1.height > 0 && txID.test(l1.hash) &&
    Array.isArray(l1.pending_txids) && Array.isArray(l1.confirmed_txids),
  'owned Bitcoin control must return chain and mempool evidence')
  return l1
}

// Read-only building blocks for separately registered real Proxy journeys.
export const rgbProxyEvidence = Object.freeze({ endpoints, ownedURL, chainSnapshot, localAssetLocks, record, reserved, safeHoldings })

function watchTraffic(sender, receiver, urls, secondReceiver, related = new Set()) {
  // The wallet's WASM monitor broadcasts after the original sender tab has
  // been destroyed. Observe the BrowserContexts, not just those first pages.
  const posts = []
  const ackRead = new Map()
  const senderDecisions = []
  const decisions = []
  const senderPolls = new WeakMap()
  const ackRequests = new WeakMap()
  let unreadable = 0
  let sequence = 0
  const parse = request => {
    const body = request.postData()
    if (!body || body.length > (8 << 20)) throw new Error('unreadable request body')
    return JSON.parse(body)
  }
  const observeBroadcast = request => {
    if (request.method() !== 'POST' || !urls.broadcasts.has(request.url())) return
    try {
      const raw = parse(request).raw_tx
      if (typeof raw !== 'string' || raw.length % 2 || !/^[0-9a-f]+$/i.test(raw)) throw new Error('invalid raw transaction')
      posts.push({ id: Transaction.fromHex(raw).getId(), step: ++sequence })
    } catch { unreadable++ }
  }
  const senderRequest = request => {
    observeBroadcast(request)
    if (request.method() !== 'POST' || request.url() !== urls.relay) return
    // Consignment upload is multipart. Only read the JSON-RPC ACK polling.
    if (!request.headers()['content-type']?.startsWith('application/json')) return
    try {
      const rpc = parse(request)
      if (rpc.method === 'ack.get') {
        const key = rpc.params?.recipient_id
        if (typeof key !== 'string' || !key) throw new Error('unreadable relay subject')
        ackRead.set(key, (ackRead.get(key) ?? 0) + 1)
        senderPolls.set(request, key)
      }
    } catch { unreadable++ }
  }
  const receiverRequest = request => {
    observeBroadcast(request)
    if (request.method() !== 'POST' || request.url() !== urls.relay ||
      !request.headers()['content-type']?.startsWith('application/json')) return
    try {
      const rpc = parse(request)
      if (rpc.method === 'ack.post') {
        if (!rpc.params?.recipient_id || typeof rpc.params.ack !== 'boolean') throw new Error('unreadable ACK')
        ackRequests.set(request, { key: rpc.params.recipient_id, accepted: rpc.params.ack })
      }
    } catch { unreadable++ }
  }
  const receiverResponse = async response => {
    const decision = ackRequests.get(response.request())
    if (!decision) return
    try {
      if (response.ok() && (await response.json()).result === true) decisions.push(decision)
    } catch { unreadable++ }
  }
  const senderResponse = async response => {
    const key = senderPolls.get(response.request())
    if (!key) return
    const step = ++sequence
    try {
      if (!response.ok()) return
      const { result } = await response.json()
      if (typeof result === 'boolean') senderDecisions.push({ key, accepted: result, step })
    } catch { unreadable++ }
  }
  sender.on('request', senderRequest)
  sender.on('response', senderResponse)
  receiver.on('request', receiverRequest)
  receiver.on('response', receiverResponse)
  secondReceiver?.on('request', receiverRequest)
  secondReceiver?.on('response', receiverResponse)
  return {
    reads: key => key ? ackRead.get(key) ?? 0 : [...ackRead.values()].reduce((a, b) => a + b, 0),
    postsFor: id => {
      assert.equal(unreadable, 0, 'owned relay or Indexer observation became unreadable')
      assert.ok(posts.every(post => post.id === id || related.has(post.id)), 'unexpected Bitcoin broadcast for a different transaction')
      return posts.filter(post => post.id === id).length
    },
    decisions: () => decisions.slice(),
    hasPositiveAck: key => senderDecisions.some(row => row.key === key && row.accepted),
    sawAckBefore: (key, id) => posts.filter(post => post.id === id).length === 1 &&
      senderDecisions.some(row => row.key === key && row.accepted && row.step < posts.find(post => post.id === id).step),
    observedDecision: (key, accepted) => {
      const scoped = posts.filter(post => !related.has(post.id))
      return senderDecisions.some(row => row.key === key && row.accepted === accepted &&
        (!accepted || scoped.length === 1 && row.step < scoped[0].step))
    },
    stop() {
      sender.off('request', senderRequest)
      sender.off('response', senderResponse)
      receiver.off('request', receiverRequest)
      receiver.off('response', receiverResponse)
      secondReceiver?.off('request', receiverRequest)
      secondReceiver?.off('response', receiverResponse)
    },
  }
}

function blindScopeRevision(ctx, configs, rootID) {
  assert.ok(txID.test(rootID))
  const bases = configs.filter(c => c?.Host).map(c => {
    const base = ownedURL(c.Scheme + '://' + c.Host)
    base.pathname = '/' + [String(c.Proxy ?? '').replace(/^\/+|\/+$/g, ''), 'v3/dkvs/'].filter(Boolean).join('/')
    return base.href
  })
  assert.ok(bases.length)
  const cas = new Set(bases.map(base => base + 'records/batch-cas'))
  let key, rev, bad = false, writes = 0, coldWrites = 0
  let phase = 'preparation'
  const stages = new WeakMap()
  const request = req => {
    if (!cas.has(req.url()) || req.method() !== 'POST') return
    stages.set(req, phase)
    if (phase !== 'cold') return
    try {
      const mutations = req.postDataJSON()?.mutations
      assert.ok(Array.isArray(mutations))
      if (mutations.some(item => item?.record?.Key === key)) coldWrites++
    } catch { bad = true }
  }
  const preparedRevs = new Map(), relayRevisions = new Map()
  const response = async res => {
    if (!cas.has(res.url()) || res.request().method() !== 'POST' || !res.ok()) return
    try {
      const body = await res.json()
      if (body.code !== 0) return
      for (const [i, row] of (body.data?.records ?? []).entries()) {
        if (!row.Key?.startsWith('/blob/' + rootID + '/')) continue
        assert.ok(txID.test(row.Key.split('/').at(-1)) && Number.isSafeInteger(row.Seq) && row.Seq > 0)
        const etag = body.data.etags[i]
        assert.ok(txID.test(etag) && typeof row.Signature === 'string' && row.Signature.length > 0)
        // Only RGB on this one already backed-up root is written during the
        // isolated issuance. No ambiguous second blob may stand in for it.
        assert.ok(key === undefined || key === row.Key)
        key = row.Key
        if (rev && rev.seq === row.Seq) assert.ok(rev.etag === etag)
        if (!rev || rev.seq < row.Seq) rev = { seq: row.Seq, etag }
        const requestPhase = stages.get(res.request())
        if (requestPhase === 'prepare-transfer') preparedRevs.set(row.Seq, etag)
        if (requestPhase === 'relay-confirm') relayRevisions.set(row.Seq, etag)
        writes++
      }
    } catch { bad = true }
  }
  ctx.on('request', request)
  ctx.on('response', response)
  return { stop: () => { ctx.off('request', request); ctx.off('response', response) },
    stage: value => { phase = value },
    prepared: () => { assert.ok(!bad); return rev && preparedRevs.get(rev.seq) === rev.etag ? rev : null },
    relayed: () => { assert.ok(!bad); return rev && relayRevisions.get(rev.seq) === rev.etag ? rev : null },
    noColdWrite: () => { assert.ok(!bad); return coldWrites === 0 },
    generation: () => { assert.ok(!bad); return writes },
    latest: () => { assert.ok(!bad); return rev },
    matches: async expected => {
      assert.ok(!bad && key && expected)
      const u = new URL('key-state', bases[0])
      u.searchParams.set('key', key)
      const res = await fetch(u, { redirect: 'error', signal: AbortSignal.timeout(15_000) })
      assert.ok(res.ok)
      const result = await res.json()
      return result.code === 0 && result.data?.key === key && result.data.status === 'active' &&
        result.data.seq === expected.seq && result.data.etag === expected.etag && JSON.stringify(expected) === JSON.stringify(rev)
    } }
}

// The SDK stores this one versioned device-local projection key, not part of
// the exported backup. Read only the exact selected synthetic wallet/account.
async function readBlindCheckpoint(page, catalog) {
  const id = catalog.current_wallet_id
  const index = catalog.current_account_index
  assert.ok(typeof id === 'string' && /^[1-9]\d*$/.test(id) && Number.isSafeInteger(index) && index === 0)
  const key = `rgb11-local-wallet-${id}-account-${index}-rgb11v2-dev-regtest-l1-monitor-v1`
  return page.evaluate(async name => {
    const db = await new Promise((resolve, reject) => {
      const request = indexedDB.open('sat20-wallet-sdk', 1)
      request.onupgradeneeded = () => request.transaction.abort()
      request.onsuccess = () => resolve(request.result)
      request.onerror = () => reject(new Error('existing wallet storage is unavailable'))
    })
    try {
      const value = await new Promise((resolve, reject) => {
        const tx = db.transaction('kv', 'readonly')
        const get = tx.objectStore('kv').get(name)
        tx.oncomplete = () => resolve(get.result)
        tx.onabort = () => reject(new Error('could not inspect the selected checkpoint'))
      })
      if (value === undefined) return null
      if (typeof value !== 'string' || value.length > 4096) throw new Error('invalid checkpoint encoding')
      const checkpoint = JSON.parse(atob(value))
      if (!Array.isArray(checkpoint?.blocks)) throw new Error('invalid checkpoint structure')
      return { version: checkpoint.version, tip: checkpoint.tip, blocks: checkpoint.blocks }
    } finally { db.close() }
  }, key)
}

function checkpointMatches(saved, mined) {
  if (!saved || saved.version !== 1 || !saved.blocks.length || saved.blocks.length > 7 ||
    saved.tip?.height !== mined.height || saved.tip?.hash !== mined.hash) return false
  return saved.blocks.every((item, i) => item.height === mined.height - saved.blocks.length + i + 1 &&
    txID.test(item.hash ?? '')) && saved.blocks.at(-1).hash === mined.hash
}

// Only the owned test browser's exact local read. Race once and reject any
// result delivered after the deadline, even if the timer was delayed.
async function boundedBlindCheckpointRead(read, deadline) {
  let timeout
  const expired = () => new Error('local checkpoint read did not complete')
  try {
    const remaining = deadline - performance.now()
    if (remaining <= 0) throw expired()
    const checkpoint = await Promise.race([
      new Promise((_, reject) => {
        timeout = setTimeout(() => reject(expired()), Math.ceil(remaining))
      }),
      read(),
    ])
    if (performance.now() >= deadline) throw expired()
    return checkpoint
  } finally { clearTimeout(timeout) }
}

// Wait only for a naturally created entry. Failed or unfinished reads are
// invalid; only completed reads of actual absence can yield a missing result.
async function waitNaturalBlindCheckpoint(read, budget = 20000) {
  const deadline = performance.now() + budget
  for (;;) {
    const checkpoint = await boundedBlindCheckpointRead(read, deadline)
    if (checkpoint !== null) return checkpoint
    const pause = Math.min(1000, deadline - performance.now())
    if (pause > 0) await new Promise(resolve => setTimeout(resolve, Math.ceil(pause)))
    if (performance.now() >= deadline) return null
  }
}

// Supplement the exact no-prior leaf, never reinterpret it. The checkpoint
// can be behind the parked Core tip, but every persisted reference must be on
// that canonical chain, as independently read from this owned Electrs.
async function assertCanonicalBlindCheckpoint(saved, core, esplora) {
  assert.ok(Number.isSafeInteger(saved.tip?.height) && saved.tip.height >= 0 &&
    saved.tip.height <= core.height && txID.test(saved.tip.hash) &&
    checkpointMatches(saved, saved.tip) && saved.blocks[0].height >= 0,
  'expected a complete bounded local checkpoint')
  const blockAt = async height => {
    const url = new URL(esplora.pathname.replace(/\/$/, '') + '/block-height/' + height, esplora)
    const response = await fetch(url, { signal: AbortSignal.timeout(10000), redirect: 'error' })
    assert.ok(response.ok, 'owned Electrs did not supply the canonical block hash')
    const value = (await response.text()).trim()
    assert.match(value, txID)
    return value
  }
  assert.equal(await blockAt(core.height), core.hash, 'owned Electrs and Core disagree on the parked tip')
  for (const reference of saved.blocks) {
    if (reference.height === core.height) assert.equal(reference.hash, core.hash)
    else assert.equal(await blockAt(reference.height), reference.hash, 'checkpoint references a different chain')
  }
}

const sameSet = (left, right) => JSON.stringify(left) === JSON.stringify(right)
const backupReady = state => state.active && state.state === 'ready' &&
  state.backup_state === 'backed_up' && !state.backup_risk

async function readRelay(url, method, key) {
  const response = await fetch(url, { method: 'POST', redirect: 'error', signal: AbortSignal.timeout(15_000),
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ id: 'pwa-blind-read', jsonrpc: '2.0', method, params: { recipient_id: key } }) })
  assert.ok(response.ok)
  const body = await response.json()
  assert.ok(!body.error && Object.hasOwn(body, 'result'))
  return body.result
}

function locksMatch(current, original) {
  return current.length === original.length && current.every((row, i) =>
    row.outpoint === original[i].outpoint && row.reason === original[i].reason &&
    sameSet(row.ids, original[i].ids) &&
    (row.sats === null || original[i].sats === null || row.sats === original[i].sats))
}

function exactLocks(view, id) {
  return view.locks.filter(row => row.chain === 'btc' && row.scope === 'current' &&
    row.reason === 'pending-rgb' && row.transfer_ids.includes(id)).map(row => {
    assert.ok(outPoint.test(row.outpoint) && !row.damaged && (row.value === undefined || Number.isSafeInteger(row.value) && row.value > 0))
    return { outpoint: row.outpoint, reason: row.reason, ids: [...row.transfer_ids].sort(), sats: row.value ?? null }
  }).sort(byPoint)
}

// Internal building blocks for the separately selected real manual cold cases.
export const rgbColdEvidence = Object.freeze({ watchTraffic, blindScopeRevision, readBlindCheckpoint,
  waitNaturalBlindCheckpoint, boundedBlindCheckpointRead, assertCanonicalBlindCheckpoint,
  backupReady, readRelay, exactLocks, batchWitnessTarget })

/**
 * ui reuses the scoped wallet-rgb-e2e helpers: button, card, dialog, close,
 * issue, importContract, receive(page, asset, amount, mode, transport),
 * observe(page, method, click, null), view, device(sharedContext), and
 * waitForWrite(page) [existing waitForAccountWrite bound to accountCall].
 * actors are the two provisioned, already opened synthetic pages and their
 * fixture passwords. Allocate independent funding per scenario or fresh NIA
 * contracts/confirmed carriers within the same owned chain.
 * fixture adds only rgbProxyEsplora (this group's owned Electrs endpoint),
 * and reuses rgbProxy, config, control_url, realBitcoinControl.
 * register both names explicitly; call once per name, never run implicitly.
 */
export async function runRgbProxyInvoice(caseName, { sender, receiver, secondReceiver, alternateReceiver }, fixture, ui) {
  const preparedCold = caseName === rgbBlindPreparedCase
  const batch = caseName === rgbWitnessBatchCase
  const blind = caseName === rgbBlindColdCase || preparedCold
  const scoped = blind || batch
  assert.equal(Boolean(secondReceiver), batch)
  const secondAmount = '17'
  assert.ok(scoped || rgbProxyInvoiceCases.includes(caseName), 'unexpected Proxy Invoice acceptance case')
  const mode = blind ? 'blind' : 'witness'
  const rejecting = caseName === rgbProxyInvoiceCases[1]
  const miss = () => new Error('BLIND_COLD_NOT_HIT')
  const actualAck = async (watcher, key) => {
    const relay = await readRelay(urls.relay, 'ack.get', key)
    if (relay !== null || watcher.decisions().length !== 0) throw miss()
  }
  const urls = endpoints(fixture)
  const [amount, expectedChange, ticker] = rejecting ? ['7', '100', 'WPNACK'] : ['13', batch ? '70' : '87', batch ? 'WPBATCH' : blind ? 'WPBLIND' : 'WPROXY']
  const timings = {}
  // Only the positive case uses this private failure breadcrumb. Never emit
  // messages, stacks, locators, receipts, identifiers or raw wallet state.
  let phase = 'prepare-invoice'
  const proof = {}
  const report = error => {
    if (rejecting) return
    try {
      const lines = []
      const prefix = import.meta.url + ':'
      for (const frame of String(error?.stack ?? '').slice(0, 16384).split('\n').slice(1, 40)) {
        if (!/^\s+at /.test(frame)) continue
        const pos = frame.lastIndexOf(prefix)
        if (pos < 0) continue
        const match = /^(\d{1,4}):\d{1,4}\)?$/.exec(frame.slice(pos + prefix.length))
        if (match && !lines.includes(+match[1])) lines.push(+match[1])
        if (lines.length === 2) break
      }
      if (scoped) console.error(JSON.stringify({ event: 'rgb-proxy-scoped-failure', phase,
        result: ['BLIND_COLD_REAL_ACK_ZERO_BROADCAST', 'PROXY_PREPARED_ACK_ZERO_BROADCAST',
          'PROXY_WITNESS_BATCH_ACK_ZERO_BROADCAST'].includes(error?.message) ? 'ack-zero-broadcast-same-custody' : 'not-verified',
        attribution: 'behavior-only-internal-startup-and-import-not-observed', proof }))
      else console.error(JSON.stringify({ event: 'rgb-proxy-positive-failure', phase, lines, proof }))
    } catch { /* diagnostics must not replace the original failure */ }
  }
  const measure = async (phase, action) => {
    const start = performance.now()
    try { return await action() } finally { timings[phase] = Math.round(performance.now() - start) }
  }
  let from = sender.page
  let to = receiver.page
  let second = secondReceiver?.page
  const alternate = alternateReceiver?.page
  const senderCtx = from.context()
  const receiverCtx = to.context()
  assert.notEqual(senderCtx, receiverCtx, 'recipient must have independent browser storage')
  const btc = page => page.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
  const rgb = async page => {
    await ui.button(btc(page), 'RGB').click()
    await expect(ui.button(btc(page), tr.issue)).toBeVisible()
  }
  const uiAmount = async (page, asset, value) => {
    await privateUI(() => expect(ui.card(btc(page), asset)
      .getByText(tr.availableAmount + ': ' + value, { exact: true })).toBeVisible(poll),
    'PWA asset card did not show the expected available amount')
  }
  const esplora = path => fetch(urls.esplora.href.replace(/\/+$/, '') + '/' + path, {
    redirect: 'error', signal: AbortSignal.timeout(15_000),
  })
  const identities = page => page.evaluate(() => {
    const store = window.__SAT20_PWA_VERIFY__.useWalletStore()
    return [store.network, store.walletId, store.accountIndex, store.address]
  })
  const noServiceWorker = async page => assert.ok(await page.evaluate(() => !navigator.serviceWorker?.controller),
    'the dev-browser observer cannot certify a service-worker-proxied broadcast')
  const reopened = async (page, actor, original, afterClose) => {
    const context = page.context()
    const oldTime = await page.evaluate(() => performance.timeOrigin)
    await page.close()
    assert.equal(context.pages().length, 0, 'another live tab could be servicing the original wallet')
    afterClose?.()
    const next = await ui.device(context)
    assert.ok(page.isClosed() && next !== page && next.context() === context &&
      await next.evaluate(previous => performance.timeOrigin !== previous, oldTime), 'must reopen a new document in the original wallet storage')
    await noServiceWorker(next)
    const password = next.locator('form input[type=password]')
    const submit = next.locator('form button[type=submit]')
    await expect(password).toBeVisible(poll)
    assert.ok(typeof actor.password === 'string' && actor.password.length, 'test credential is missing')
    await privateUI(() => password.fill(actor.password), 'could not enter the fixture unlock credential')
    await expect(submit).toBeEnabled(poll)
    const reply = await ui.observe(next, 'unlockWallet', () => submit.click(), null)
    assert.equal(reply.code, 0, 'the actual unlock form must reopen the synthetic wallet')
    await expect.poll(() => new URL(next.url()).hash, poll).toBe('#/wallet')
    if (scoped) await expect.poll(async () => backupReady(await ui.accountView(next)), poll).toBe(true)
    else await ui.waitForWrite(next)
    assert.ok(JSON.stringify(await identities(next)) === JSON.stringify(original), 'reopen selected a different wallet or account')
    await rgb(next)
    return next
  }
  await rgb(from)
  await rgb(to)
  if (batch) {
    assert.ok(second.context() !== senderCtx && second.context() !== receiverCtx)
    await rgb(second)
    await noServiceWorker(second)
  }
  await noServiceWorker(from)
  await noServiceWorker(to)
  if (alternate) {
    assert.ok(alternate.context() !== senderCtx && alternate.context() !== receiverCtx &&
      alternate.context() !== second?.context())
    await rgb(alternate)
    await noServiceWorker(alternate)
  }
  const originalSender = await identities(from)
  const originalReceiver = await identities(to)
  const originalSecond = batch ? await identities(second) : null
  if (batch) assert.ok(originalSecond[0] === 'regtest' && originalSecond[2] === 0 &&
    originalSecond[3] === fixture.rgbProxyWallets[1].receiver.address &&
    originalSecond[3] !== originalReceiver[3] && originalSecond[3] !== originalSender[3])
  assert.ok(originalSender[0] === 'regtest' && originalReceiver[0] === 'regtest' &&
    originalSender[3] && originalReceiver[3] && originalSender[3] !== originalReceiver[3],
  'the two actors must have different verified Regtest addresses')

  let revision, pinnedRevision, pinnedWrites, receiverSeal, preparedRev, priorCheckpoint, scopeCatalog
  let rootID
  if (scoped) {
    const account = await ui.accountView(from)
    assert.ok(backupReady(account) && originalSender[2] === 0 && originalReceiver[2] === 0)
    rootID = account.account_id
    scopeCatalog = await ui.walletCatalog(from)
    assert.ok(String(originalSender[1]) === scopeCatalog.current_wallet_id && scopeCatalog.current_account_index === 0)
    revision = blindScopeRevision(senderCtx, [fixture.config.IndexerL2, fixture.config.SlaveIndexerL2], rootID)
  }
  try {
  let other, otherCarrierFact
  if (alternate) {
    other = await ui.issue(from, 'NIA', 'WPIALT')
    await ui.importContract(alternate, other, true)
    const holding = await ui.view(from)
    const points = localAssetLocks(holding, other.asset)
    assert.ok(points.length === 1 && outPoint.test(points[0].outpoint) &&
      !points[0].damaged && !points[0].verification_pending)
    assert.ok(sameSet(safeHoldings(holding, other.asset), ['100', '0']))
    const [id, index] = points[0].outpoint.split(':')
    const tx = await esplora('tx/' + id), spend = await esplora('tx/' + id + '/outspend/' + index)
    assert.ok(tx.ok && spend.ok && (await spend.json()).spent === false)
    const mined = await tx.json(), output = mined.vout?.[+index]
    assert.ok(mined.txid === id && mined.status?.confirmed === true &&
      output?.scriptpubkey === fixture.rgbProxyWallets[0].sender.pk_script &&
      Number.isSafeInteger(output.value) && output.value > 0)
    otherCarrierFact = { outpoint: points[0].outpoint, sats: output.value }
  }
  const issued = await ui.issue(from, 'NIA', ticker)
  const asset = issued.asset
  if (other) assert.ok(other.asset.asset !== asset.asset && other.asset.contract_id !== asset.contract_id)
  await ui.importContract(to, issued, scoped)
  if (batch) {
    await ui.importContract(second, issued, true)
    await expect.poll(async () => safeHoldings(await ui.view(second), asset), poll).toEqual(['0', '0'])
  }
  await expect.poll(async () => safeHoldings(await ui.view(from), asset), poll).toEqual(['100', '0'])
  await expect.poll(async () => safeHoldings(await ui.view(to), asset), poll).toEqual(['0', '0'])
  await uiAmount(from, asset, '100')
  const originalCarriers = localAssetLocks(await ui.view(from), asset)
  assert.equal(originalCarriers.length, 1, 'one newly issued contract must start with a single carrier')
  const originalCarrier = originalCarriers[0]
  assert.ok(outPoint.test(originalCarrier.outpoint) && originalCarrier.reason === 'rgb' &&
    !originalCarrier.damaged && !originalCarrier.verification_pending, 'the issued carrier must already be healthy and protected')

  const related = new Set()
  const traffic = watchTraffic(senderCtx, receiverCtx, urls, second?.context(), related)
  let release = false
  let prepared
  let delivery
  let beneficiary
  let delivered = 0
  const matchRelay = url => url.href === urls.relay
  const receiveRelay = async route => {
    const http = route.request()
    if (http.method() !== 'POST' || !http.headers()['content-type']?.startsWith('application/json')) return route.fallback()
    let rpc
    try {
      const body = http.postData()
      if (body && body.length < 16384) rpc = JSON.parse(body)
    } catch { /* unrecognized requests go to the original handler */ }
    if (rpc?.method !== 'consignment.get' || !beneficiary || rpc.params?.recipient_id !== beneficiary) return route.fallback()
    const origin = (await http.allHeaders()).origin
    const pageOrigin = new URL(to.url()).origin
    assert.equal(origin, pageOrigin, 'only the fixture receiver origin may read the test relay')
    const headers = { 'access-control-allow-origin': pageOrigin, 'cache-control': 'no-store' }
    if (!release) return route.fulfill({ status: 200, headers, json: { result: null } })
    // Never create an ACK or fake the main consignment. The receiver must
    // retrieve the original uploaded object from the real localhost relay.
    const response = await route.fetch({ maxRedirects: 0, timeout: 15000 })
    if (!response.ok()) return route.fulfill({ response })
    const original = await response.json()
    const value = original.result
    if (!value || value.txid !== prepared.tx_id) return route.fulfill({ response })
    const key = rpc.params?.recipient_id
    assert.ok(typeof key === 'string' && key && typeof value.consignment === 'string' && value.consignment &&
      Number.isSafeInteger(value.vout) && value.vout >= 0, 'Witness upload must identify the real recipient output')
    if (delivery) assert.ok(delivery.key === key && delivery.vout === value.vout, 'the same invoice changed witness output')
    else delivery = { key, vout: value.vout }
    delivered++
    if (!rejecting) return route.fulfill({ response })
    // Exactly this test recipient/transaction sees malformed base64. The
    // normal receiver validation must originate its own real negative ACK.
    return route.fulfill({ status: response.status(), headers, json: { ...original, result: { ...value, consignment: '!' } } })
  }

  // For the normal scoped regressions no requests are intercepted. B waits to
  // use its Check button; entering an independently posted ACK invalidates the case.
  if (!scoped) await receiverCtx.route(matchRelay, receiveRelay)
  try {
    const receiverLocksBefore = blind ? new Set((await ui.view(to)).locks.map(row => row.outpoint)) : null
    const request = await measure('createInvoiceFlowMs', () => privateUI(() => ui.receive(to, asset, amount, mode, 'proxy', scoped),
      'the receiver could not generate the actual Proxy invoice'))
    assert.ok(request.receive_mode === mode && request.transport === 'proxy' &&
      request.status === 'waiting' && request.invoice && request.id && request.amount.asset === asset.asset &&
      request.amount.amount === amount, 'expected a new Proxy receive request on the issued contract')
    // The canonical v0.11 invoice has contract/schema/state/beneficiary.
    // Restrict the fault and the observations to this exact receiver ID.
    const invoiceParts = request.invoice.split('?', 1)[0].split('/')
    assert.ok(invoiceParts.length === 4 && (blind ? /^bcrt:utxob:[A-Za-z0-9_~-]+$/.test(invoiceParts[3]) : /^bcrt:wvout:[A-Za-z0-9_~-]+(?:\+[0-9a-f]{64})?$/.test(invoiceParts[3])),
      'the generated invoice did not expose the expected canonical beneficiary')
    beneficiary = invoiceParts[3]
    const primaryTarget = batch ? batchWitnessTarget(request.invoice) : null
    let secondRequest, secondKey, secondTarget, secondVout
    const sealUnspent = async (seal = receiverSeal, actor = fixture.rgbProxyWallets[0].receiver) => {
      const [id, vout] = seal.split(':')
      const tx = await esplora('tx/' + id)
      const out = await esplora('tx/' + id + '/outspend/' + vout)
      if (!tx.ok || !out.ok) return false
      const item = await tx.json()
      return item.txid === id && item.status?.confirmed === true &&
        item.vout?.[+vout]?.value > 0 && item.vout[+vout].scriptpubkey === actor.pk_script &&
        (await out.json()).spent === false
    }
    if (blind) {
      const seals = (await ui.view(to)).locks.filter(row => row.chain === 'btc' && row.scope === 'current' && row.reason === 'pending-rgb' &&
        !receiverLocksBefore.has(row.outpoint) && !row.damaged && !row.verification_pending)
      assert.ok(seals.length === 1 && outPoint.test(seals[0].outpoint))
      receiverSeal = seals[0].outpoint
      assert.ok(await sealUnspent())
    }
    if (batch) {
      secondRequest = await ui.receive(second, asset, secondAmount, 'witness', 'proxy', true)
      assert.ok(secondRequest.receive_mode === 'witness' && secondRequest.transport === 'proxy' &&
        secondRequest.status === 'waiting' && secondRequest.id !== request.id &&
        secondRequest.amount.asset === asset.asset && secondRequest.amount.amount === secondAmount)
      secondTarget = batchWitnessTarget(secondRequest.invoice)
      secondKey = secondTarget.key
      assert.ok(primaryTarget.key === beneficiary && secondKey !== beneficiary &&
        secondTarget.script !== primaryTarget.script, 'two different original Witness commitments are required')
    }
    const requests = batch ? [request, secondRequest] : [request]
    const recipientsMatch = value => value.recipients?.length === requests.length &&
      requests.every(req => value.recipients.some(row => row.destination === req.invoice &&
        row.amount.asset === asset.asset && row.amount.amount === req.amount.amount))
    let chainBefore = await chainSnapshot(urls.controller)
    await ui.button(ui.card(btc(from), asset), tr.invoiceMode).click()
    let review = ui.dialog(from, tr.sendTitle)
    await privateUI(() => review.getByRole('textbox', { name: tr.invoice, exact: true }).fill(requests.map(req => req.invoice).join('\n')),
      'could not fill the selected Proxy invoice')
    if (scoped) {
      // Settle issuance before Prepare and start observing the exact next
      // locally initiated operation; the two action receipts may not alias.
      await expect.poll(async () => backupReady(await ui.accountView(from)) && !!revision.latest() &&
        await revision.matches(revision.latest()), poll).toBe(true)
      revision.stage('prepare-transfer')
    }
    const preparation = await measure('prepareResponseMs', () =>
      ui.observe(from, 'prepareRGB11Transfer', () => ui.button(review, tr.prepare).click(), null))
    assert.equal(preparation.code, 0, 'the PWA must prepare the original invoice')
    prepared = preparation.data
    assert.ok(prepared?.id && txID.test(prepared.tx_id) && prepared.can_confirm === true &&
      prepared.needs_receipts === false && recipientsMatch(prepared),
    'the prepared transaction must bind the exact invoice and require no manual receipt')
    await privateUI(async () => {
      const row = review.getByRole('listitem')
      await expect(row).toHaveCount(requests.length)
      for (const req of requests) {
        const picked = row.filter({ hasText: req.invoice })
        await expect(picked).toHaveCount(1)
        await expect(picked.getByText(req.amount.amount, { exact: true })).toBeVisible()
        await expect(picked.getByText(asset.asset, { exact: true })).toBeVisible()
        await expect(picked.getByText(req.invoice, { exact: true })).toBeVisible()
      }
    }, 'the original invoice, asset and amount must be visible in the actual sender review')
    const locks = scoped ? exactLocks : reserved
    const preparedLocks = locks(await ui.view(from), prepared.id)
    const matchLocks = scoped ? locksMatch : sameSet
    const sourceFacts = async expected => {
      const found = []
      for (const lock of preparedLocks.filter(row => !row.outpoint.startsWith(prepared.tx_id + ':'))) {
        const [id, index] = lock.outpoint.split(':')
        const tx = await esplora('tx/' + id), spend = await esplora('tx/' + id + '/outspend/' + index)
        assert.ok(tx.ok && spend.ok && (await spend.json()).spent === false)
        const data = await tx.json(), output = data.vout?.[+index]
        assert.ok(data.txid === id && data.status?.confirmed === true &&
          output?.scriptpubkey === fixture.rgbProxyWallets[0].sender.pk_script &&
          Number.isSafeInteger(output.value) && output.value > 0 &&
          (lock.sats === null || lock.sats === output.value))
        found.push([lock.outpoint, output.value])
      }
      assert.ok(found.some(([point]) => point === originalCarrier.outpoint) &&
        preparedLocks.filter(row => row.outpoint.startsWith(prepared.tx_id + ':')).length === 1)
      if (expected) assert.ok(sameSet(found, expected))
      return found
    }
    const sourceBefore = scoped ? await sourceFacts() : null
    assert.ok(preparedLocks.some(row => row.outpoint === originalCarrier.outpoint) &&
      preparedLocks.every(row => outPoint.test(row.outpoint)), 'the original RGB carrier and selected inputs must actually be reserved')

    let verifyPrepared
    const proveAlternate = async expectedStatuses => {
      const value = async () => {
        const view = await ui.view(from)
        const primary = record(view, 'transfers', prepared.id)
        assert.ok(primary.tx_id === prepared.tx_id && expectedStatuses.includes(primary.status) &&
          recipientsMatch(primary) && matchLocks(locks(view, prepared.id), preparedLocks))
        if (blind) assert.ok(await sealUnspent())
        const tip = await chainSnapshot(urls.controller)
        assert.ok(!tip.pending_txids.includes(prepared.tx_id) && !tip.confirmed_txids.includes(prepared.tx_id) &&
          (await esplora('tx/' + prepared.tx_id)).status === 404 && traffic.postsFor(prepared.tx_id) === 0)
        return tip
      }
      const stable = await value()
      assert.ok(await readRelay(urls.relay, 'ack.get', beneficiary) === null)
      if (batch) assert.ok(await readRelay(urls.relay, 'ack.get', secondKey) === null)
      const [who, otherSide] = await Promise.all([identities(from), identities(alternate)])
      assert.ok(sameSet(who, originalSender) && otherSide[0] === 'regtest' && otherSide[2] === 0 &&
        otherSide[3] === fixture.rgbProxyWallets[0].alternateReceiver.address &&
        otherSide[3] !== who[3] && otherSide[3] !== originalReceiver[3] && otherSide[3] !== originalSecond?.[3])
      const otherAsset = other.asset
      const held = await ui.view(from)
      const otherLocks = localAssetLocks(held, otherAsset)
      const oldPrimaryPoints = new Set(preparedLocks.map(lock => lock.outpoint))
      const row = held.assets.filter(item => item.asset === otherAsset.asset && item.contract_id === otherAsset.contract_id)
      assert.ok(otherLocks.length === 1 && !otherLocks[0].damaged && !otherLocks[0].verification_pending &&
        !oldPrimaryPoints.has(otherLocks[0].outpoint) && row.length === 1)
      const otherCarrier = otherLocks[0].outpoint
      assert.equal(otherCarrier === otherCarrierFact.outpoint, true)
      const [carrierTx, carrierAt] = otherCarrier.split(':')
      const carrier = await esplora('tx/' + carrierTx)
      const spend = await esplora('tx/' + carrierTx + '/outspend/' + carrierAt)
      assert.ok(carrier.ok && spend.ok && (await spend.json()).spent === false)
      const carrierData = await carrier.json(), output = carrierData.vout?.[+carrierAt]
      assert.ok(carrierData.txid === carrierTx && carrierData.status?.confirmed &&
        output?.value === otherCarrierFact.sats && output.scriptpubkey === fixture.rgbProxyWallets[0].sender.pk_script)
      const account = await ui.accountView(from)
      assert.ok(backupReady(account) && account.account_id === rootID && sameSet(await identities(from), originalSender))
      const balance = safeHoldings(held, otherAsset)
      const expectedHeld = sameSet(balance, ['100', '0']) || sameSet(balance, ['0', '100'])
      if (row[0].can_send === false && expectedHeld) {
        const card = ui.card(btc(from), otherAsset)
        const invoice = ui.button(card, tr.invoiceMode)
        const disabled = async () => await card.count() === 1 && await card.isVisible() &&
          await invoice.count() === 1 && await invoice.isVisible() && await invoice.isDisabled()
        assert.ok(await disabled(), 'the original PWA Invoice control must be present and disabled')
        await value()
        await sourceFacts(sourceBefore)
        const fresh = await ui.view(from)
        const exact = fresh.assets.filter(item => item.asset === otherAsset.asset && item.contract_id === otherAsset.contract_id)
        const freshAccount = await ui.accountView(from)
        assert.ok(exact.length === 1 && exact[0].can_send === false && sameSet(safeHoldings(fresh, otherAsset), balance) &&
          backupReady(freshAccount) && freshAccount.account_id === rootID && sameSet(await identities(from), originalSender))
        assert.ok(await disabled(), 'the same real Invoice control must remain disabled')
        throw new Error('PROXY_OTHER_CONFIRMED_ASSET_READ_ONLY')
      }
      assert.ok(row[0].can_send === true && sameSet(balance, ['100', '0']))
      const qty = '9'
      const watch = watchTraffic(senderCtx, alternate.context(), urls, undefined, new Set([prepared.tx_id]))
      try {
        const request = await ui.receive(alternate, otherAsset, qty, 'witness', 'proxy', true)
        const key = request.invoice.split('?', 1)[0].split('/')[3]
        assert.ok(request.id && request.transport === 'proxy' && request.receive_mode === 'witness' &&
          request.amount?.asset === otherAsset.asset && request.amount?.amount === qty &&
          /^bcrt:wvout:[A-Za-z0-9_~-]+\+[0-9a-f]{64}$/.test(key))
        await ui.button(ui.card(btc(from), otherAsset), tr.invoiceMode).click()
        const form = ui.dialog(from, tr.sendTitle)
        await privateUI(() => form.getByRole('textbox', { name: tr.invoice, exact: true }).fill(request.invoice),
          'could not enter the independent transfer invoice')
        const preview = await ui.observe(from, 'prepareRGB11Transfer', () => ui.button(form, tr.prepare).click(), null)
        const transfer = preview.data
        assert.ok(preview.code === 0 && transfer?.id && transfer.id !== prepared.id && txID.test(transfer.tx_id) &&
          transfer.tx_id !== prepared.tx_id && transfer.status === 'prepared' && transfer.can_confirm && !transfer.needs_receipts &&
          Number.isSafeInteger(transfer.fee_sats) && transfer.fee_sats > 0 && transfer.recipients?.length === 1 &&
          transfer.recipients[0].destination === request.invoice && transfer.recipients[0].amount.asset === otherAsset.asset &&
          transfer.recipients[0].amount.amount === qty)
        related.add(transfer.tx_id)
        const snapshot = await ui.view(from)
        const alternativeLocks = exactLocks(snapshot, transfer.id)
        const inputs = alternativeLocks.filter(lock => !lock.outpoint.startsWith(transfer.tx_id + ':'))
        const changes = alternativeLocks.filter(lock => lock.outpoint.startsWith(transfer.tx_id + ':'))
        assert.ok(inputs.some(lock => lock.outpoint === otherCarrier) && changes.length === 1 &&
          alternativeLocks.every(lock => !oldPrimaryPoints.has(lock.outpoint)) &&
          watch.postsFor(transfer.tx_id) === 0 && (await esplora('tx/' + transfer.tx_id)).status === 404)
        const beforeInput = new Map()
        for (const lock of inputs) {
          const [id, index] = lock.outpoint.split(':')
          const tx = await esplora('tx/' + id), spend = await esplora('tx/' + id + '/outspend/' + index)
          assert.ok(tx.ok && spend.ok && (await spend.json()).spent === false)
          const source = await tx.json(), output = source.vout?.[+index]
          assert.ok(source.txid === id && source.status?.confirmed === true &&
            output?.scriptpubkey === fixture.rgbProxyWallets[0].sender.pk_script &&
            Number.isSafeInteger(output.value) && output.value > 0 &&
            (lock.sats === null || lock.sats === output.value))
          beforeInput.set(lock.outpoint, output.value)
        }
        assert.equal(beforeInput.get(otherCarrier) === otherCarrierFact.sats, true)
        await value()
        const reviewed = form.getByRole('listitem')
        await privateUI(async () => {
          await expect(reviewed).toHaveCount(1)
          await expect(reviewed.getByText(request.invoice, { exact: true })).toBeVisible()
          await expect(reviewed.getByText(qty, { exact: true })).toBeVisible()
        }, 'the independent transfer must retain its exact invoice and amount in review')
        const sent = await ui.observe(from, 'confirmRGB11Transfer', () =>
          ui.button(form, locale.common.confirm).click(), null)
        assert.ok(sent.code === 0 && sent.data?.id === transfer.id && sent.data.tx_id === transfer.tx_id &&
          sent.data.status === 'awaiting_ack')
        await ui.close(form)
        const uploaded = await readRelay(urls.relay, 'consignment.get', key)
        assert.ok(uploaded?.txid === transfer.tx_id && Number.isSafeInteger(uploaded.vout) && uploaded.vout >= 0 &&
          typeof uploaded.consignment === 'string' && uploaded.consignment.length > 0 &&
          await readRelay(urls.relay, 'ack.get', key) === null)
        await ui.button(ui.card(btc(alternate), otherAsset), locale.l1AssetsTabs.receive).click()
        const receive = ui.dialog(alternate, invoiceText.title)
        await privateUI(async () => {
          await receive.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
          assert.ok(await receive.getByRole('textbox', { name: invoiceText.invoice, exact: true }).inputValue() === request.invoice)
        }, 'the independent recipient must reopen its own saved invoice')
        assert.ok(await readRelay(urls.relay, 'ack.get', key) === null)
        const checked = await ui.observe(alternate, 'refreshRGB11State', () => ui.button(receive, tr.checkRequestState).click(), null)
        assert.equal(checked.code, 0)
        const incoming = record(checked.data, 'receives', request.id)
        assert.ok(incoming.tx_id === transfer.tx_id && incoming.invoice === request.invoice &&
          incoming.amount.asset === otherAsset.asset && incoming.amount.amount === qty)
        await expect.poll(() => watch.decisions().some(item => item.key === key && item.accepted), poll).toBe(true)
        await expect.poll(() => watch.observedDecision(key, true), poll).toBe(true)
        await expect.poll(async () => (await value()).pending_txids.includes(transfer.tx_id), poll).toBe(true)
        assert.equal(watch.postsFor(transfer.tx_id), 1)
        const mined = await chainSnapshot(urls.controller, '/confirm-l1')
        assert.ok(mined.height > stable.height && mined.confirmed_txids.includes(transfer.tx_id) &&
          !mined.pending_txids.includes(transfer.tx_id))
        await expect.poll(async () => {
          const response = await esplora('tx/' + transfer.tx_id + '/status')
          if (!response.ok) return false
          const status = await response.json()
          return status.confirmed === true && status.block_height === mined.height && status.block_hash === mined.hash
        }, poll).toBe(true)
        const hex = await esplora('tx/' + transfer.tx_id + '/hex')
        assert.ok(hex.ok)
        const raw = Transaction.fromHex((await hex.text()).trim())
        const points = raw.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index).sort()
        const changeAt = +changes[0].outpoint.split(':')[1]
        assert.ok(raw.getId() === transfer.tx_id && sameSet(points, [...beforeInput.keys()].sort()) &&
          raw.ins.every(input => input.witness.length > 0) && uploaded.vout !== changeAt &&
          raw.outs[uploaded.vout]?.value > 0 && raw.outs[changeAt]?.value > 0 &&
          raw.outs[changeAt].script.toString('hex') === fixture.rgbProxyWallets[0].sender.pk_script)
        const valueIn = [...beforeInput.values()].reduce((sum, sats) => sum + BigInt(sats), 0n)
        const valueOut = raw.outs.reduce((sum, output) => sum + BigInt(output.value), 0n)
        assert.ok(valueIn - valueOut === BigInt(transfer.fee_sats))
        await ui.close(receive)
        for (const actor of [from, alternate]) {
          const refreshed = await ui.observe(actor, 'refreshRGB11State', () =>
            ui.button(btc(actor), locale.common.refresh).click(), null)
          assert.equal(refreshed.code, 0)
        }
        await expect.poll(async () => {
          const own = await ui.view(from), otherState = await ui.view(alternate)
          const senderChange = localAssetLocks(own, otherAsset)
          const incomingLocks = localAssetLocks(otherState, otherAsset)
          return record(own, 'transfers', transfer.id).status === 'completed' &&
            record(otherState, 'receives', request.id).status === 'completed' &&
            sameSet(safeHoldings(own, otherAsset), ['91', '0']) &&
            sameSet(safeHoldings(otherState, otherAsset), [qty, '0']) &&
            senderChange.length === 1 && senderChange[0].outpoint === changes[0].outpoint &&
            incomingLocks.length === 1 && incomingLocks[0].outpoint === transfer.tx_id + ':' + uploaded.vout &&
            [...senderChange, ...incomingLocks].every(lock => !lock.damaged && !lock.verification_pending)
        }, poll).toBe(true)
        await value()
        await sourceFacts(sourceBefore)
        assert.ok(await readRelay(urls.relay, 'ack.get', beneficiary) === null)
        if (batch) assert.ok(await readRelay(urls.relay, 'ack.get', secondKey) === null)
        assert.equal(watch.postsFor(transfer.tx_id), 1)
        // This case deliberately advanced the shared chain only for the
        // independent asset. Later checks of the original use its new tip.
        chainBefore = mined
        proof.otherAssetSettledWhileOriginalHeld = true
      } finally { watch.stop() }
    }
    if (preparedCold) {
      phase = 'prepared-before-close'
      assert.ok(prepared.status === 'prepared' && prepared.can_confirm && !prepared.needs_receipts)
      verifyPrepared = async () => {
        const state = await ui.view(from)
        const current = record(state, 'transfers', prepared.id)
        assert.ok(current.status === 'prepared' && current.can_confirm && !current.needs_receipts &&
          current.tx_id === prepared.tx_id && current.recipients?.length === 1 &&
          current.recipients[0].destination === request.invoice &&
          current.recipients[0].amount.asset === asset.asset && current.recipients[0].amount.amount === amount &&
          matchLocks(locks(state, prepared.id), preparedLocks))
        const tip = await chainSnapshot(urls.controller)
        const electrsTip = await esplora('blocks/tip/hash')
        assert.ok(tip.height === chainBefore.height && tip.hash === chainBefore.hash &&
          !tip.pending_txids.includes(prepared.tx_id) && !tip.confirmed_txids.includes(prepared.tx_id) &&
          electrsTip.ok && (await electrsTip.text()).trim() === tip.hash &&
          (await esplora('tx/' + prepared.tx_id)).status === 404 && traffic.postsFor(prepared.tx_id) === 0)
        assert.equal(await readRelay(urls.relay, 'consignment.get', beneficiary), null)
        await actualAck(traffic, beneficiary)
      }
      await expect.poll(async () => {
        const signed = revision.prepared()
        return signed && backupReady(await ui.accountView(from)) && await revision.matches(signed)
      }, poll).toBe(true)
      const preparedRevision = revision.prepared()
      const preparedWrites = revision.generation()
      const checkpoint = await waitNaturalBlindCheckpoint(() => readBlindCheckpoint(from, scopeCatalog))
      if (checkpoint === null) throw miss()
      const preparedTip = await chainSnapshot(urls.controller)
      await assertCanonicalBlindCheckpoint(checkpoint, preparedTip, urls.esplora)
      await verifyPrepared()
      await ui.close(review)
      phase = 'prepared-cold-reopen'
      from = await reopened(from, sender, originalSender, () => revision.stage('cold'))
      const account = await ui.accountView(from)
      assert.ok(backupReady(account) && account.account_id === rootID && revision.noColdWrite() &&
        await revision.matches(preparedRevision) && revision.generation() === preparedWrites)
      const selection = await ui.walletCatalog(from)
      assert.ok(selection.current_wallet_id === scopeCatalog.current_wallet_id &&
        selection.current_account_index === scopeCatalog.current_account_index)
      const retained = await boundedBlindCheckpointRead(() => readBlindCheckpoint(from, selection), performance.now() + 5000)
      if (retained === null) throw miss()
      await assertCanonicalBlindCheckpoint(retained, preparedTip, urls.esplora)
      assert.ok(retained.tip.height >= checkpoint.tip.height)
      await verifyPrepared()
      if (alternate) {
        phase = 'alternate-while-prepared'
        revision.stage('independent-asset')
        await proveAlternate(['prepared'])
        await verifyPrepared()
        return { outcome: 'other-confirmed-original-held', otherAssetSettledWhileOriginalHeld: true, timings }
      }
      phase = 'resume-original-prepared-ui'
      const row = btc(from).locator('div.rounded.border.border-zinc-700')
        .filter({ has: from.getByText(prepared.id, { exact: true }) })
      try {
        await expect(row).toHaveCount(1)
        await expect(row.getByText(tr.taskResumeHint, { exact: true })).toBeVisible()
      } catch (error) {
        if (from.isClosed() || await row.count() !== 0 ||
            !(await btc(from).isVisible()) || !(await ui.card(btc(from), asset).isVisible())) throw error
        await verifyPrepared()
        const current = await ui.accountView(from)
        assert.ok(backupReady(current) && current.account_id === rootID &&
          sameSet(await identities(from), originalSender))
        throw new Error('PROXY_PREPARED_CONTINUE_UNAVAILABLE')
      }
      const resume = ui.button(row, tr.retryTask)
      if (await resume.count() === 1 && await resume.isVisible() && await resume.isDisabled()) {
        await verifyPrepared()
        throw new Error('PROXY_PREPARED_CONTINUE_UNAVAILABLE')
      }
      await resume.click()
      review = ui.dialog(from, tr.sendTitle)
      await privateUI(async () => {
        const recipient = review.getByRole('listitem')
        await expect(recipient).toHaveCount(1)
        await expect(recipient.getByText(request.invoice, { exact: true })).toBeVisible()
        await expect(recipient.getByText(amount, { exact: true })).toBeVisible()
      }, 'the pending task must reopen the exact original review')
      const confirm = ui.button(review, locale.common.confirm)
      if (await confirm.count() === 1 && await confirm.isVisible() && await confirm.isDisabled()) {
        await verifyPrepared()
        throw new Error('PROXY_PREPARED_CONFIRM_REFUSED')
      }
      await expect(confirm).toBeEnabled()
      await verifyPrepared()
      proof.uiResumedOriginalPrepared = true
    }
    phase = 'confirm-and-hold'
    if (scoped) {
      const local = await ui.view(from)
      const stable = record(local, 'transfers', prepared.id)
      assert.ok(stable.status === 'prepared' && stable.tx_id === prepared.tx_id && stable.can_confirm)
      await expect.poll(async () => {
        const signed = alternate && preparedCold ? revision.latest() : revision.prepared()
        return signed && backupReady(await ui.accountView(from)) && await revision.matches(signed)
      }, poll).toBe(true)
      preparedRev = alternate && preparedCold ? revision.latest() : revision.prepared()
      revision.stage('relay-confirm')
    }
    const sent = await measure('relayConfirmResponseMs', () =>
      ui.observe(from, 'confirmRGB11Transfer', () => ui.button(review, locale.common.confirm).click(), null))
    if (preparedCold && sent.code !== 0) {
      const alert = review.getByRole('alert')
      if (await alert.count() === 1 && await alert.isVisible()) {
        // The actual confirmation returned an error, while the first draft
        // remains demonstrably prepared and no delivery or broadcast occurred.
        await verifyPrepared()
        throw new Error('PROXY_PREPARED_CONFIRM_REFUSED')
      }
    }
    assert.ok(sent.code === 0 && sent.data?.id === prepared.id && sent.data.tx_id === prepared.tx_id &&
      sent.data.status === 'awaiting_ack' && sent.data.needs_receipts === false, 'real confirmation must upload but wait for the receiver ACK')
    await expect(review.getByRole('status').filter({ hasText: locale.walletComponents.states_awaiting_ack })).toBeVisible(poll)
    const unpublished = async () => {
      const chain = await chainSnapshot(urls.controller)
      assert.ok(!chain.pending_txids.includes(prepared.tx_id) && !chain.confirmed_txids.includes(prepared.tx_id),
        'Core must not know the original transaction without an accepted ACK')
      assert.equal((await esplora('tx/' + prepared.tx_id)).status, 404, 'Electrs must not know the unpublished transaction')
      assert.equal(traffic.postsFor(prepared.tx_id), 0, 'the sender must not attempt a broadcast without an accepted ACK')
    }
    if (scoped) await actualAck(traffic, beneficiary)
    await unpublished()
    if (!scoped) assert.equal(traffic.decisions().length, 0)
    if (scoped) {
      const object = await readRelay(urls.relay, 'consignment.get', beneficiary)
      assert.ok(object?.txid === prepared.tx_id &&
        (blind ? !Object.hasOwn(object, 'vout') : Number.isSafeInteger(object.vout) && object.vout >= 0) &&
        typeof object.consignment === 'string' && object.consignment.length > 0 &&
        object.consignment.length <= (6 << 20))
      delivery = { key: beneficiary, ...(batch ? { vout: object.vout } : {}) }
      await actualAck(traffic, beneficiary)
      if (batch) {
        const secondObject = await readRelay(urls.relay, 'consignment.get', secondKey)
        assert.ok(secondObject?.txid === prepared.tx_id && Number.isSafeInteger(secondObject.vout) &&
          secondObject.vout >= 0 && secondObject.vout !== delivery.vout &&
          typeof secondObject.consignment === 'string' && secondObject.consignment.length > 0 &&
          secondObject.consignment.length <= (6 << 20))
        secondVout = secondObject.vout
        await actualAck(traffic, secondKey)
      }
      const live = await ui.view(from)
      const relayed = record(live, 'transfers', prepared.id)
      assert.ok(relayed.status === 'awaiting_ack' && relayed.tx_id === prepared.tx_id &&
        matchLocks(locks(live, prepared.id), preparedLocks))
      await expect.poll(async () => {
        const signed = revision.relayed()
        return signed && signed.seq > preparedRev.seq && backupReady(await ui.accountView(from)) && await revision.matches(signed)
      }, poll).toBe(true)
      pinnedRevision = revision.relayed()
      pinnedWrites = revision.generation()
      revision.stage('parked')
      priorCheckpoint = await waitNaturalBlindCheckpoint(() => readBlindCheckpoint(from, scopeCatalog))
      if (priorCheckpoint === null) throw miss()
      const core = await chainSnapshot(urls.controller)
      assert.ok(core.height === chainBefore.height && core.hash === chainBefore.hash &&
        await revision.matches(pinnedRevision) && revision.generation() === pinnedWrites)
      await assertCanonicalBlindCheckpoint(priorCheckpoint, core, urls.esplora)
      proof.checkpointBeforeCanonical = true
    }
    await ui.close(review)
    if (!rejecting && !preparedCold) {
      let oldReads
      phase = 'sender-reopen-before-ack'
      from = await measure('reopenAndUnlockFlowMs', () =>
        reopened(from, sender, originalSender, () => {
          oldReads = traffic.reads()
          if (scoped) revision.stage('cold')
        }))
      await expect.poll(() => traffic.reads(), poll).toBeGreaterThan(oldReads)
      phase = 'sender-cold-input-locks'
      const cold = await ui.view(from)
      const original = record(cold, 'transfers', prepared.id)
      assert.ok(original.tx_id === prepared.tx_id && original.status === 'awaiting_ack' && recipientsMatch(original),
      'cold reopen must resume the exact original transfer while no ACK is available')
      assert.ok(matchLocks(locks(cold, prepared.id), preparedLocks), 'cold reopen must preserve every exact input reservation')
      if (scoped) {
        const account = await ui.accountView(from)
        assert.ok(backupReady(account) && account.account_id === rootID && await revision.matches(pinnedRevision) &&
          revision.generation() === pinnedWrites && revision.noColdWrite())
        const selected = await ui.walletCatalog(from)
        assert.ok(selected.current_wallet_id === scopeCatalog.current_wallet_id &&
          selected.current_account_index === scopeCatalog.current_account_index)
        const reopenedCheckpoint = await boundedBlindCheckpointRead(() => readBlindCheckpoint(from, selected), performance.now() + 5000)
        if (reopenedCheckpoint === null) throw miss()
        const core = await chainSnapshot(urls.controller)
        assert.ok(core.height === chainBefore.height && core.hash === chainBefore.hash &&
          reopenedCheckpoint.tip.height >= priorCheckpoint.tip.height)
        await assertCanonicalBlindCheckpoint(reopenedCheckpoint, core, urls.esplora)
        await actualAck(traffic, beneficiary)
        if (batch) await actualAck(traffic, secondKey)
        await sourceFacts(sourceBefore)
        proof.checkpointAfterCanonical = true
        proof.sameSignedRevision = true
        proof.sameOriginalLocks = true
      }
      await unpublished()
    }

    if (alternate && !preparedCold) {
      phase = batch ? 'alternate-while-batch-relayed' : 'alternate-while-single-relayed'
      revision.stage('independent-asset')
      await proveAlternate(['awaiting_ack', 'relayed'])
      return { outcome: 'other-confirmed-original-held', otherAssetSettledWhileOriginalHeld: true, timings }
    }
    phase = 'receiver-open-original-invoice'
    await ui.button(ui.card(btc(to), asset), locale.l1AssetsTabs.receive).click()
    const receive = ui.dialog(to, invoiceText.title)
    await privateUI(async () => {
      await receive.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
      assert.ok(await receive.getByRole('textbox', { name: invoiceText.invoice, exact: true }).inputValue() === request.invoice)
    }, 'the receiver could not reopen the original saved invoice')
    if (scoped) await actualAck(traffic, beneficiary)
    else assert.equal(traffic.decisions().length, 0, 'the relay must not issue an ACK before the page action')
    phase = 'receiver-validate-delivery'
    const checked = await measure('checkRequestResponseMs', () => ui.observe(to, 'refreshRGB11State', () => {
      release = true
      return ui.button(receive, tr.checkRequestState).click()
    }, null))
    if (rejecting) {
      assert.notEqual(checked.code, 0, 'the receiver’s original page action must reject the malformed consignment')
      await expect(receive.getByRole('alert')).toBeVisible()
    } else {
      assert.equal(checked.code, 0, 'the receiver’s original page action must validate the exact consignment')
      const received = record(checked.data, 'receives', request.id)
      assert.ok(received.tx_id === prepared.tx_id && received.transport === 'proxy' &&
        ['awaiting_confirmation', 'pending_chain'].includes(received.status), 'the original receive request must bind to the same transaction')
      if (scoped) assert.ok(received.invoice === request.invoice && received.receive_mode === mode &&
        received.amount?.asset === asset.asset && received.amount?.amount === amount &&
        received.amount?.precision === request.amount.precision, 'the real receive record and amount must be exact')
    }
    phase = 'observe-receiver-ack'
    assert.ok(delivery && (scoped || delivered > 0), 'the receiver UI must use the actual uploaded object')
    await expect.poll(() => traffic.decisions().some(item => item.key === delivery.key && item.accepted === !rejecting), poll).toBe(true)
    if (scoped) proof.realAckPost = true
    assert.ok(traffic.decisions().every(item => item.key === delivery.key && item.accepted === !rejecting),
      'all received ACK results must be for this delivery and be consistent')
    await expect.poll(() => traffic.reads(delivery.key), poll).toBeGreaterThan(0)

    if (rejecting) {
      await expect.poll(() => traffic.observedDecision(delivery.key, false), poll).toBe(true)
      await expect.poll(async () => {
        const view = await ui.view(from)
        const terminal = record(view, 'transfers', prepared.id)
        const preserved = localAssetLocks(view, asset)
        return terminal.status === 'rejected' && terminal.tx_id === prepared.tx_id &&
          terminal.error_code === 'recipient-rejected' && !terminal.can_confirm && reserved(view, prepared.id).length === 0 &&
          preserved.length === 1 && preserved[0].outpoint === originalCarrier.outpoint && preserved[0].reason === 'rgb' &&
          !preserved[0].damaged && !preserved[0].verification_pending
      }, poll).toBe(true)
      await expect.poll(async () => safeHoldings(await ui.view(from), asset), poll).toEqual([expectedChange, '0'])
      await expect.poll(async () => safeHoldings(await ui.view(to), asset), poll).toEqual(['0', '0'])
      await unpublished()
      const prior = await esplora('tx/' + originalCarrier.outpoint.split(':')[0] + '/outspend/' + originalCarrier.outpoint.split(':')[1])
      assert.ok(prior.ok && (await prior.json()).spent === false, 'the original protected carrier must remain unspent after NACK')
      await uiAmount(from, asset, expectedChange)
      return { outcome: 'rejected-no-broadcast', timings }
    }

    if (batch) {
      phase = 'batch-one-ack-no-broadcast'
      await expect.poll(() => traffic.hasPositiveAck(delivery.key), poll).toBe(true)
      proof.batchFirstAckRead = true
      assert.ok(await readRelay(urls.relay, 'ack.get', secondKey) === null && !traffic.hasPositiveAck(secondKey))
      await unpublished()
      const still = await ui.view(from)
      const group = record(still, 'transfers', prepared.id)
      assert.ok(group.tx_id === prepared.tx_id && recipientsMatch(group) && matchLocks(locks(still, prepared.id), preparedLocks))
      proof.batchOneAckNoBroadcast = true
      phase = 'batch-second-real-receiver'
      await ui.button(ui.card(btc(second), asset), locale.l1AssetsTabs.receive).click()
      const form = ui.dialog(second, invoiceText.title)
      await privateUI(async () => {
        await form.locator('select:has(option[value=' + JSON.stringify(secondRequest.id) + '])').selectOption(secondRequest.id)
        assert.ok(await form.getByRole('textbox', { name: invoiceText.invoice, exact: true }).inputValue() === secondRequest.invoice)
      }, 'the second receiver could not reopen its own saved invoice')
      assert.ok(await readRelay(urls.relay, 'ack.get', secondKey) === null)
      const secondChecked = await ui.observe(second, 'refreshRGB11State', () => ui.button(form, tr.checkRequestState).click(), null)
      assert.equal(secondChecked.code, 0)
      const secondRecord = record(secondChecked.data, 'receives', secondRequest.id)
      assert.ok(secondRecord.tx_id === prepared.tx_id && secondRecord.invoice === secondRequest.invoice &&
        secondRecord.receive_mode === 'witness' && secondRecord.transport === 'proxy' &&
        secondRecord.amount?.asset === asset.asset && secondRecord.amount?.amount === secondAmount &&
        secondRecord.amount?.precision === secondRequest.amount.precision &&
        ['awaiting_confirmation', 'pending_chain'].includes(secondRecord.status))
      await expect.poll(() => traffic.decisions().some(item => item.key === secondKey && item.accepted), poll).toBe(true)
      proof.batchSecondAckPost = true
      assert.ok(traffic.decisions().every(item => [delivery.key, secondKey].includes(item.key) && item.accepted))
      await expect.poll(() => traffic.hasPositiveAck(secondKey), poll).toBe(true)
      proof.batchSecondAckRead = true
      await ui.close(form)
    }
    phase = 'sender-post-ack-mempool'
    if (scoped) {
      await expect.poll(() => traffic.hasPositiveAck(delivery.key), poll).toBe(true)
      proof.realAckRead = true
      const start = performance.now()
      const deadline = start + 75_000
      let zeroWindowComplete = false
      for (;;) {
        const tip = await chainSnapshot(urls.controller)
        const posts = traffic.postsFor(prepared.tx_id)
        assert.ok(tip.height === chainBefore.height && tip.hash === chainBefore.hash &&
          !tip.confirmed_txids.includes(prepared.tx_id) && posts <= 1)
        if (tip.pending_txids.includes(prepared.tx_id)) {
          assert.equal(posts, 1)
          break
        }
        const observed = performance.now()
        // A POST may precede mempool visibility. It is never zero evidence.
        if (observed >= deadline) {
          if (posts !== 0) throw new Error('BLIND_COLD_OBSERVATION_UNVERIFIED')
          zeroWindowComplete = true
          break
        }
        await new Promise(resolve => setTimeout(resolve, Math.ceil(Math.min(1500, deadline - observed))))
      }
      timings.postACKMempoolWaitMs = Math.round(performance.now() - start)
      if (zeroWindowComplete) {
        const before = await chainSnapshot(urls.controller)
        const indexTip = async () => {
          const height = await esplora('blocks/tip/height'), hash = await esplora('blocks/tip/hash')
          if (!height.ok || !hash.ok) return null
          const encoded = (await height.text()).trim(), id = (await hash.text()).trim()
          assert.ok(/^\d+$/.test(encoded) && Number.isSafeInteger(Number(encoded)) && txID.test(id))
          return { height: Number(encoded), hash: id }
        }
        const electrsBefore = await indexTip()
        proof.noIndexTx = (await esplora('tx/' + prepared.tx_id)).status === 404
        if (blind) proof.receiverOriginalSealUnspent = await sealUnspent()
        const cold = await ui.view(from)
        const original = record(cold, 'transfers', prepared.id)
        const quiet = tip => tip.height === chainBefore.height && tip.hash === chainBefore.hash &&
          !tip.pending_txids.includes(prepared.tx_id) && !tip.confirmed_txids.includes(prepared.tx_id)
        proof.originalStillPending = ['awaiting_ack', 'relayed'].includes(original.status) && original.tx_id === prepared.tx_id &&
          recipientsMatch(original)
        proof.originalLocksAfterAck = matchLocks(locks(cold, prepared.id), preparedLocks)
        await sourceFacts(sourceBefore)
        const electrsAfter = await indexTip()
        // Anchor all reads between Core snapshots, then use the synchronously
        // observed POST count as the last fact. Nothing may await after it.
        const after = await chainSnapshot(urls.controller)
        proof.fullMonotonicWindow = true
        proof.sameTip = quiet(before) && quiet(after) && [electrsBefore, electrsAfter].every(tip =>
          tip?.hash === before.hash && tip.height === before.height)
        proof.noBroadcastPost = traffic.postsFor(prepared.tx_id) === 0
        const trueAck = proof.realAckPost && proof.realAckRead && (!batch ||
          proof.batchOneAckNoBroadcast && proof.batchFirstAckRead && proof.batchSecondAckPost && proof.batchSecondAckRead)
        if (trueAck && proof.sameTip && proof.noIndexTx && proof.noBroadcastPost && proof.originalStillPending &&
            proof.originalLocksAfterAck && (!blind || proof.receiverOriginalSealUnspent)) {
          throw new Error(batch ? 'PROXY_WITNESS_BATCH_ACK_ZERO_BROADCAST' :
            preparedCold ? 'PROXY_PREPARED_ACK_ZERO_BROADCAST' : 'BLIND_COLD_REAL_ACK_ZERO_BROADCAST')
        }
        throw new Error('BLIND_COLD_OBSERVATION_UNVERIFIED')
      }
    } else await measure('postACKMempoolWaitMs', () =>
      expect.poll(async () => (await chainSnapshot(urls.controller)).pending_txids.includes(prepared.tx_id), poll).toBe(true))
    phase = 'observe-single-broadcast'
    const broadcastCount = traffic.postsFor(prepared.tx_id)
    proof.broadcastCount = broadcastCount
    assert.equal(broadcastCount, 1, 'the original witness must reach the real Indexer exactly once')
    phase = 'sender-observed-ack-before-broadcast'
    await expect.poll(() => traffic.observedDecision(delivery.key, true), poll).toBe(true)
    if (batch) await expect.poll(() => traffic.observedDecision(secondKey, true), poll).toBe(true)
    phase = 'core-confirm-original'
    const confirmed = await measure('coreConfirmationMs', () => chainSnapshot(urls.controller, '/confirm-l1'))
    proof.coreTipAdvanced = confirmed.height > chainBefore.height
    proof.coreConfirmedOriginal = confirmed.confirmed_txids.includes(prepared.tx_id)
    proof.corePendingOriginal = confirmed.pending_txids.includes(prepared.tx_id)
    assert.ok(confirmed.height > chainBefore.height && confirmed.confirmed_txids.includes(prepared.tx_id) &&
      !confirmed.pending_txids.includes(prepared.tx_id), 'Core must mine the same transaction, not a resubmission')
    phase = 'electrs-confirmed-block'
    const id = prepared.tx_id
    await expect.poll(async () => {
      const response = await esplora('tx/' + id + '/status')
      if (!response.ok) return false
      const value = await response.json()
      proof.electrsConfirmed = value.confirmed === true
      proof.electrsHeightMatches = value.block_height === confirmed.height
      proof.electrsHashMatches = value.block_hash === confirmed.hash
      return value.confirmed === true && value.block_height === confirmed.height && value.block_hash === confirmed.hash
    }, poll).toBe(true)
    phase = 'electrs-read-original'
    const raw = await esplora('tx/' + id + '/hex')
    assert.ok(raw.ok, 'Electrs must return the original confirmed transaction')
    phase = 'verify-signed-witness'
    const signed = Transaction.fromHex((await raw.text()).trim())
    proof.signedTxMatches = signed.getId() === id
    proof.allInputsHaveWitness = signed.ins.every(input => input.witness.length > 0)
    proof.recipientOutputPresent = blind ? await sealUnspent() : signed.outs[delivery.vout]?.value > 0
    if (batch) {
      proof.twoExactRecipientOutputs = Number.isSafeInteger(secondVout) && secondVout !== delivery.vout &&
        proof.recipientOutputPresent && signed.outs[secondVout]?.value > 0 &&
        signed.outs[delivery.vout].script.toString('hex') === primaryTarget.script &&
        signed.outs[secondVout].script.toString('hex') === secondTarget.script
      assert.ok(proof.twoExactRecipientOutputs, 'one original witness must fund both independently requested outputs')
    }
    assert.ok(signed.getId() === id && signed.ins.every(input => input.witness.length > 0) &&
      proof.recipientOutputPresent, 'the original confirmation must preserve the expected receiving carrier and real signatures')
    phase = 'verify-reserved-inputs'
    const inputPoints = signed.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index).sort()
    // The prepared txid commits to every non-witness input and output. The
    // SDK reserves both actual prevouts AND its own future RGB change seal.
    // Identify the latter from the mined transaction and the independently
    // funded sender address, never by counting locks or assuming a vout.
    const senderFixture = fixture.rgbProxyWallets[0].sender
    assert.ok(originalSender[3] === senderFixture.address, 'sender must match the original funded actor')
    const owner = btcAddress.fromBech32(originalSender[3])
    assert.ok(owner.prefix === 'bcrt' && owner.version === 1 && owner.data.length === 32 &&
      senderFixture.pk_script === '5120' + owner.data.toString('hex'), 'the funded sender taproot script must match its address')
    const senderVouts = signed.outs.flatMap((out, vout) =>
      out.value > 0 && out.script.toString('hex') === senderFixture.pk_script ? [vout] : [])
    proof.senderOutputCount = senderVouts.length
    assert.ok(senderVouts.length === 1 && (blind || senderVouts[0] !== delivery.vout) &&
      (!batch || senderVouts[0] !== secondVout),
      'the mined witness must contain one distinct positive output belonging to the sender')
    const recipientPoint = blind ? receiverSeal : id + ':' + delivery.vout
    const changePoint = id + ':' + senderVouts[0]
    const changeLocks = preparedLocks.filter(row => row.outpoint === changePoint)
    const inputLocks = preparedLocks.filter(row => row.outpoint !== changePoint).map(row => row.outpoint).sort()
    proof.minedInputCount = inputPoints.length
    proof.reservedInputCount = inputLocks.length
    proof.reservedLockCount = preparedLocks.length
    proof.reservedChangeCount = changeLocks.length
    assert.ok(changeLocks.length === 1 && inputPoints.includes(originalCarrier.outpoint) &&
      JSON.stringify(inputPoints) === JSON.stringify(inputLocks),
      'all original pending locks must match exactly the real spent inputs and the one funded-sender change output')
    phase = 'close-receiver-dialog'
    await ui.close(receive)
    const refresh = async page => {
      const reply = await ui.observe(page, 'refreshRGB11State', () => ui.button(btc(page), locale.common.refresh).click(), null)
      assert.equal(reply.code, 0, 'the normal RGB tab refresh must read the wallet after settlement')
    }
    phase = 'refresh-sender-after-confirm'
    await refresh(from)
    phase = 'refresh-receiver-after-confirm'
    await refresh(to)
    if (batch) await refresh(second)

    const settled = async () => {
      // Publish a new observation before either read: if the read or one of
      // the original assertions throws, no previously sampled facts survive.
      const sample = { phase }
      proof.settlement = sample
      const senderState = await ui.view(from)
      const receiverState = await ui.view(to)
      sample.senderRecordCount = senderState.transfers.filter(row => row.id === prepared.id).length
      sample.receiverRecordCount = receiverState.receives.filter(row => row.id === request.id).length
      const out = record(senderState, 'transfers', prepared.id)
      const incoming = record(receiverState, 'receives', request.id)
      const receiverLocks = localAssetLocks(receiverState, asset)
      const senderLocks = localAssetLocks(senderState, asset).filter(lock => lock.outpoint.startsWith(id + ':') &&
        !lock.damaged && !lock.verification_pending)
      sample.senderCompleted = out.status === 'completed'
      sample.receiverCompleted = incoming.status === 'completed'
      sample.senderTxMatches = out.tx_id === id
      sample.receiverTxMatches = incoming.tx_id === id
      const holdings = state => state.assets.filter(row => row.asset === asset.asset && row.contract_id === asset.contract_id)
      const senderHoldings = holdings(senderState)
      const receiverHoldings = holdings(receiverState)
      sample.senderHoldingCount = senderHoldings.length
      sample.receiverHoldingCount = receiverHoldings.length
      if (senderHoldings.length === 1) sample.senderBalanceMatches = senderHoldings[0].available === expectedChange && senderHoldings[0].pending === '0'
      if (receiverHoldings.length === 1) sample.receiverBalanceMatches = receiverHoldings[0].available === amount && receiverHoldings[0].pending === '0'
      sample.senderChangeLockCount = senderLocks.length
      const change = senderLocks.find(lock => lock.outpoint === changePoint)
      const allocations = change?.assets?.filter(row => row.asset === asset.asset) ?? []
      const originalChangeSettled = change?.reason === 'rgb' && allocations.length === 1 && allocations[0].amount === expectedChange
      sample.originalChangeSettled = originalChangeSettled
      sample.receiverLockCount = receiverLocks.length
      sample.receiverCarrierMatches = receiverLocks.length === 1 && receiverLocks[0].outpoint === recipientPoint
      sample.receiverCarrierHealthy = receiverLocks.length === 1 && !receiverLocks[0].damaged && !receiverLocks[0].verification_pending
      const batchSettled = !batch || await (async () => {
        const state = await ui.view(second)
        const incomingSecond = record(state, 'receives', secondRequest.id)
        const locksSecond = localAssetLocks(state, asset)
        return incomingSecond.status === 'completed' && incomingSecond.tx_id === id &&
          sameSet(safeHoldings(state, asset), [secondAmount, '0']) && locksSecond.length === 1 &&
          locksSecond[0].outpoint === id + ':' + secondVout && !locksSecond[0].damaged && !locksSecond[0].verification_pending
      })()
      return batchSettled && recipientsMatch(out) && out.status === 'completed' && out.tx_id === id &&
        incoming.status === 'completed' && incoming.tx_id === id &&
        safeHoldings(senderState, asset).join(':') === expectedChange + ':0' &&
        safeHoldings(receiverState, asset).join(':') === amount + ':0' &&
        receiverLocks.length === 1 && receiverLocks[0].outpoint === recipientPoint &&
        !receiverLocks[0].damaged && !receiverLocks[0].verification_pending &&
        senderLocks.length === 1 && originalChangeSettled && senderLocks[0].outpoint !== receiverLocks[0].outpoint
    }
    phase = 'settlement-before-reopen'
    await expect.poll(settled, poll).toBe(true)
    phase = 'sender-balance-before-reopen'
    await uiAmount(from, asset, expectedChange)
    phase = 'receiver-balance-before-reopen'
    await uiAmount(to, asset, amount)
    phase = 'sender-reopen-after-confirm'
    from = await reopened(from, sender, originalSender)
    phase = 'receiver-reopen-after-confirm'
    to = await reopened(to, receiver, originalReceiver)
    if (batch) second = await reopened(second, secondReceiver, originalSecond)
    phase = 'refresh-reopened-sender'
    await refresh(from)
    phase = 'refresh-reopened-receiver'
    await refresh(to)
    if (batch) await refresh(second)
    phase = 'settlement-after-reopen'
    await expect.poll(settled, poll).toBe(true)
    phase = 'sender-balance-after-reopen'
    await uiAmount(from, asset, expectedChange)
    phase = 'receiver-balance-after-reopen'
    await uiAmount(to, asset, amount)
    phase = 'verify-no-rebroadcast'
    if (batch) await uiAmount(second, asset, secondAmount)
    const finalBroadcastCount = traffic.postsFor(id)
    proof.finalBroadcastCount = finalBroadcastCount
    assert.equal(finalBroadcastCount, 1, 'normal post-confirmation reopen must not rebroadcast the same payment')
    return { outcome: 'confirmed-original-once', ...(preparedCold ? { uiResumedOriginalPrepared: true } : {}),
      ...(batch ? { batchTwoRecipients: true, batchOneAckNoBroadcast: true } : {}),
      ...(alternate ? { otherAssetSettledWhileOriginalHeld: proof.otherAssetSettledWhileOriginalHeld === true } : {}), timings }
  } catch (error) {
    // Only explicit case preconditions throw the NOT_HIT sentinel. Any
    // exception or unknown state remains an unverified observation.
    report(error)
    throw error
  } finally {
    try {
      traffic.stop()
      if (!scoped) await receiverCtx.unroute(matchRelay, receiveRelay)
    } catch (error) {
      phase = 'release-observer'
      report(error)
      throw error
    }
  }
  } finally { revision?.stop() }
}

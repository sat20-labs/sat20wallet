import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { expect } from '@playwright/test'
import { Transaction } from 'bitcoinjs-lib'

const en = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = en.rgb11Transfer
const inv = en.rgb11Invoice
const am = en.accountManagement
const poll = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const hash = /^[0-9a-f]{64}$/
const point = /^[0-9a-f]{64}:(?:0|[1-9][0-9]*)$/
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const dialog = (page, name) => page.getByRole('dialog', { name, exact: true })

export const rgbFirstReceiveCase = 'RGB PWA: first Witness receive settles after a same-backup cold reopen without a prior checkpoint'
export const rgbCheckpointReceiveCase = 'RGB PWA: first Witness receive settles after a same-backup cold reopen with a canonical local checkpoint'

function ownedURL(raw) {
  const url = new URL(raw)
  assert.ok(url.protocol === 'http:' && ['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname) &&
    url.port && !url.username && !url.password && !url.search && !url.hash, 'expected an owned Regtest endpoint')
  return url
}

function apiURL(config, path) {
  const url = ownedURL(`${config.Scheme}://${config.Host}`)
  url.pathname = '/' + [String(config.Proxy ?? '').replace(/^\/+|\/+$/g, ''), path].filter(Boolean).join('/')
  return url
}

async function requestJSON(url, body, timeout = 10000) {
  const response = await fetch(url, {
    ...(body === undefined ? {} : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
    signal: AbortSignal.timeout(timeout), redirect: 'error',
  })
  assert.ok(response.ok, 'the owned Regtest oracle did not answer')
  return response.json()
}

// Observe only the original B-context CAS. Capture the exact opaque signed
// revision identity to compare against the live service; never retain payloads.
function observeBackup(context, configs, root) {
  const urls = new Set(configs.map(config => apiURL(config, 'v3/dkvs/records/batch-cas').href))
  const prefix = `/blob/${root}/`
  const scoped = key => typeof key === 'string' && key.startsWith(prefix) && hash.test(key.slice(prefix.length))
  const pending = new Map(), receipts = new Map()
  let phase, lockedKey, postOpenWrites = 0, broken = false
  const onRequest = request => {
    if (!phase || request.method() !== 'POST' || !urls.has(request.url())) return
    pending.set(request, phase)
    if (phase !== 'cold-open') return
    try {
      if (request.postDataJSON()?.mutations?.some(item => item?.record?.Key === lockedKey)) postOpenWrites++
    } catch { broken = true }
  }
  const onFailure = request => pending.delete(request)
  const onResponse = async response => {
    const request = response.request()
    const stage = pending.get(request)
    pending.delete(request)
    if (!stage || stage === 'cold-open' || !response.ok()) return
    try {
      const payload = await response.json()
      if (payload.code !== 0) return
      for (const [i, row] of (payload.data?.records ?? []).entries()) {
        if (!scoped(row?.Key)) continue
        const etag = payload.data.etags?.[i]
        assert.ok(Number.isSafeInteger(row.Seq) && row.Seq > 0 && hash.test(etag ?? '') &&
          typeof row.Signature === 'string' && row.Signature.length, 'expected a real signed checkpoint of the backup')
        const found = receipts.get(stage) ?? new Map()
        const last = found.get(row.Key)
        if (!last || last.seq <= row.Seq) found.set(row.Key, { key: row.Key, seq: row.Seq, etag })
        receipts.set(stage, found)
      }
    } catch { broken = true }
  }
  context.on('request', onRequest)
  context.on('requestfailed', onFailure)
  context.on('response', onResponse)
  const check = () => assert.ok(!broken, 'the real account backup could not be observed safely')
  return {
    stage(next, key) { phase = next; lockedKey = key },
    one(stage) {
      check()
      const rows = receipts.get(stage)
      assert.ok(!rows || rows.size === 1, 'the user action must write one selected RGB scope')
      return rows?.values().next().value
    },
    writesAfterOpen() { check(); return postOpenWrites },
    detach() {
      context.off('request', onRequest)
      context.off('requestfailed', onFailure)
      context.off('response', onResponse)
    },
  }
}

async function sameBackup(config, row) {
  const url = apiURL(config, 'v3/dkvs/key-state')
  url.searchParams.set('key', row.key)
  const result = await requestJSON(url)
  const data = result.data
  return result.code === 0 && data?.key === row.key && data.status === 'active' &&
    data.seq === row.seq && data.etag === row.etag
}

function observeBroadcast(context, configs, original) {
  const urls = new Set(configs.map(config => {
    assert.equal(String(config.Proxy ?? '').replace(/^\/+|\/+$/g, ''), 'btc/regtest')
    return apiURL(config, 'v3/bitcoin/tx/broadcast').href
  }))
  let exact = 0, other = 0, unreadable = 0
  const onRequest = request => {
    if (request.method() !== 'POST' || !urls.has(request.url())) return
    try {
      const body = request.postData()
      if (!body || body.length > (8 << 20)) throw new Error('invalid broadcast body')
      const raw = JSON.parse(body).raw_tx
      if (typeof raw !== 'string' || raw.length % 2 || !/^[0-9a-f]+$/i.test(raw)) throw new Error('invalid broadcast transaction')
      if (Transaction.fromHex(raw).getId() === original) exact++
      else other++
    } catch { unreadable++ }
  }
  context.on('request', onRequest)
  return {
    evidence() { return { exact, other, unreadable } },
    assertSingle() { assert.ok(exact === 1 && !other && !unreadable, 'expected one observed POST for the original Witness') },
    detach() { context.off('request', onRequest) },
  }
}

// The SDK stores this one versioned device-local projection key, not part of
// the exported backup. Read only the exact selected synthetic wallet/account.
async function readCheckpoint(page, catalog) {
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
    hash.test(item.hash ?? '')) && saved.blocks.at(-1).hash === mined.hash
}

// Only the owned test browser's exact local read. Race once and reject any
// result delivered after the deadline, even if the timer was delayed.
async function boundedCheckpointRead(read, deadline) {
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
async function waitNaturalCheckpoint(read, budget = 20000) {
  const deadline = performance.now() + budget
  for (;;) {
    const checkpoint = await boundedCheckpointRead(read, deadline)
    if (checkpoint !== null) return checkpoint
    const pause = Math.min(1000, deadline - performance.now())
    if (pause > 0) await new Promise(resolve => setTimeout(resolve, Math.ceil(pause)))
    if (performance.now() >= deadline) return null
  }
}

// Supplement the exact no-prior leaf, never reinterpret it. The checkpoint
// can be behind the parked Core tip, but every persisted reference must be on
// that canonical chain, as independently read from this owned Electrs.
async function assertCanonicalCheckpoint(saved, core, esplora) {
  assert.ok(Number.isSafeInteger(saved.tip?.height) && saved.tip.height >= 0 &&
    saved.tip.height <= core.height && hash.test(saved.tip.hash) &&
    checkpointMatches(saved, saved.tip) && saved.blocks[0].height >= 0,
  'expected a complete bounded local checkpoint')
  const blockAt = async height => {
    const url = new URL(esplora.pathname.replace(/\/$/, '') + '/block-height/' + height, esplora)
    const response = await fetch(url, { signal: AbortSignal.timeout(10000), redirect: 'error' })
    assert.ok(response.ok, 'owned Electrs did not supply the canonical block hash')
    const value = (await response.text()).trim()
    assert.match(value, hash)
    return value
  }
  assert.equal(await blockAt(core.height), core.hash, 'owned Electrs and Core disagree on the parked tip')
  for (const reference of saved.blocks) {
    if (reference.height === core.height) assert.equal(reference.hash, core.hash)
    else assert.equal(await blockAt(reference.height), reference.hash, 'checkpoint references a different chain')
  }
}

function witnessProof(result, invoice, asset, txid, amount) {
  assert.ok(result?.receipt && result.id === invoice.id && result.invoice === invoice.invoice &&
    result.status === 'awaiting_confirmation' && result.tx_id === txid &&
    result.receive_mode === 'witness' && result.transport === 'manual' && result.amount?.asset === asset.asset &&
    result.amount.amount === amount, 'recipient must persist the original unbroadcast Witness receipt')
  const signed = JSON.parse(result.receipt)
  assert.ok(signed?.version === 1 && signed.stage === 'validated-awaiting-broadcast' &&
    signed.invoice_hash === createHash('sha256').update(invoice.invoice).digest('hex') &&
    signed.contract_id === asset.contract_id && signed.witness_txid === txid &&
    hash.test(signed.consignment_hash ?? '') &&
    point.test(signed.recipient_outpoint ?? '') && signed.recipient_outpoint.startsWith(txid + ':') &&
    signed.precision === result.amount.precision &&
    signed.amount_raw === (BigInt(amount) * 10n ** BigInt(result.amount.precision)).toString(),
  'original receipt must bind this invoice, amount, asset and Witness output')
  return signed.recipient_outpoint
}

// Caller supplies the existing wallet-rgb UI helpers, and only this leaf's
// original funded pair from the real priority-backup Regtest fixture.
export async function runRgbFirstReceive({ t, fixture, issue, importContract, receive, prepare, observe, receivePackage, withCheckpoint = false }) {
  const { device, ready, walletCall, accountCall, rgbPriClick, rgbPriImport } = t
  const contexts = new Set()
  let watch, traffic, phase = 'fixture', verdict = 'invalid', risk = null
  let onchain = false, completed = false
  let checkpoint = false, carrier = false, available = false, write = false
  let oldCheckpoint = null, openCheckpoint = null, pendingReceipt = false, sameRevision = false
  let canonicalBefore = false, canonicalReopen = false, prior
  let coldAccountWrite = null, coldViewWrite = null, coldNoBalance = null
  let coldPendingBalance = null, coldCarrier = null, coldCanSend = null
  let coldReceiveExact = null, coldPendingZero = null, coldCarrierAbsent = null
  const coldPendingMetrics = () => withCheckpoint ? {
    pre_broadcast_receive_exact: coldReceiveExact,
    pre_broadcast_pending_zero: coldPendingZero,
    pre_broadcast_carrier_absent: coldCarrierAbsent,
  } : { pre_broadcast_pending_exact: coldPendingBalance }
  let ckState = null, stableSample = false, spendBlocked = null, uiSendDisabled = null
  const amount = '30'
  const view = page => walletCall(page, 'getRGB11View')
  const account = page => accountCall(page, 'getAccountView')
  const catalog = page => walletCall(page, 'getWalletCatalog')
  const gate = state => state.modules?.find(row => row.name === 'rgb11')?.can_write === true
  const backedUp = state => state.active && state.state === 'ready' && state.backup_state === 'backed_up' &&
    !state.backup_risk && !state.error_code
  const assetView = (state, asset) => {
    const rows = state.assets.filter(row => row.asset === asset.asset)
    assert.ok(rows.length <= 1 && (!rows.length || rows[0].contract_id === asset.contract_id))
    return rows[0]
  }
  const exactLocks = (state, outpoint) =>
    state.locks.filter(row => row.outpoint === outpoint && row.chain === 'btc' && row.scope === 'current')
  const rgb = async page => {
    await page.getByRole('tab', { name: 'Bitcoin', exact: true }).click()
    await button(page.getByRole('tabpanel', { name: 'Bitcoin', exact: true }), 'RGB').click()
  }
  const open = async (actor, stage) => {
    const page = await device()
    contexts.add(page.context())
    await rgbPriImport(page, actor, stage)
    assert.ok((await walletCall(page, 'getWalletAddress', 0)).address === actor.address, 'fixture role changed')
    return page
  }
  const requireMissing = value => {
    if (!value) return
    verdict = 'not-hit'
    throw new Error('an existing local checkpoint did not exercise the target branch')
  }
  const requireCheckpoint = value => {
    if (value !== null) return
    verdict = 'not-hit'
    throw new Error('no naturally created local checkpoint at the target boundary')
  }
  try {
    assert.equal(Boolean(fixture.rgbColdCheckpoint), withCheckpoint)
    assert.ok(process.env.SAT20_E2E_LOCAL_REAL === '1' && !process.env.SAT20_REAL_SATOSHINET_ATTACH,
      'select the runner-owned Regtest only')
    const pair = fixture.config?.Env === 'dev' && fixture.config.Chain === 'regtest' &&
      fixture.realBitcoinControl === true && fixture.rgbPriorityBackup
    assert.ok(pair?.owner && pair?.peer && [pair.owner.address, pair.peer.address].every(a => /^bcrt1[a-z0-9]+$/.test(a)) &&
      pair.owner.address !== pair.peer.address, 'expected distinct synthetic sender and first receiver')
    const l1 = fixture.config.IndexerL1
    const l2 = fixture.config.IndexerL2
    const readers = [l2, fixture.config.SlaveIndexerL2].filter(cfg => cfg?.Host)
    const writers = [l1, fixture.config.SlaveIndexerL1].filter(cfg => cfg?.Host)
    const control = ownedURL(fixture.control_url)
    const esplora = ownedURL(process.env.SAT20_REAL_ESPLORA)
    const chain = async (mine = false) => {
      const result = await requestJSON(new URL(mine ? '/confirm-l1' : '/snapshot', control),
        mine ? { wait_anchors: false, empty_blocks: 1 } : {}, 240000)
      const row = result.l1
      assert.ok(!result.error && Number.isSafeInteger(row?.height) && hash.test(row.hash) &&
        Array.isArray(row.pending_txids) && Array.isArray(row.confirmed_txids), 'expected the owned Bitcoin snapshot')
      return row
    }
    const readCoin = async outpoint => {
      const result = await requestJSON(apiURL(l1, 'v3/bitcoin/utxos/status'), { outpoints: [outpoint] })
      assert.ok(result.code === 0 && result.data?.length === 1 && result.data[0].outpoint === outpoint && !result.data[0].error)
      return result.data[0]
    }
    const absentTx = async txid => {
      const url = new URL(esplora.pathname.replace(/\/$/, '') + '/tx/' + txid, esplora)
      const response = await fetch(url, { signal: AbortSignal.timeout(10000), redirect: 'error' })
      assert.equal(response.status, 404, 'Electrs must not know the original transaction before broadcast')
    }
    phase = 'open-and-back-up-empty-receiver'
    const a = await open(pair.peer, 'first-witness-sender')
    let b = await open(pair.owner, 'first-witness-receiver')
    assert.notEqual(a.context(), b.context())
    const initial = await account(b)
    assert.ok(initial.state === 'local' && initial.backup_state === 'none')
    const selected = await catalog(b)
    const empty = await view(b)
    assert.ok(!empty.assets.length && !empty.receives.length && !empty.transfers.length &&
      !empty.locks.some(row => row.scope === 'current' && row.chain === 'btc' && row.reason.startsWith('rgb')),
    'the first receiver must start without prior RGB business or carriers')
    if (!withCheckpoint) {
      oldCheckpoint = await readCheckpoint(b, selected) !== null
      requireMissing(oldCheckpoint)
    }
    await rgbPriClick(b.locator('a[href="#/wallet/setting/account-management"]').filter({ visible: true }),
      'first-witness-backup-settings', () => expect(b.getByRole('heading', { name: am.ui.managementTitle, exact: true })).toBeVisible())
    const confirm = dialog(b, en.walletPasswordPrompt.title)
    await rgbPriClick(button(b, am.ui.startBackupSetup), 'first-witness-backup-setup', () => expect(confirm).toBeVisible())
    await confirm.locator('input[type=password]').fill(pair.owner.password)
    const enable = button(b, am.ui.enableBackup)
    await rgbPriClick(confirm.locator('button[type=submit]'), 'first-witness-backup-password', () => expect(enable).toBeEnabled(poll))
    await rgbPriClick(enable, 'first-witness-enable-backup', () =>
      expect(b.getByText(am.ui.backupStatusLabel, { exact: true }).locator('+ dd')).toHaveText(am.backupState.backed_up, poll))
    await expect.poll(async () => { const state = await account(b); return backedUp(state) && gate(state) }, poll).toBe(true)
    const root = (await account(b)).account_id
    assert.ok(hash.test(root) && (await account(a)).account_id !== root, 'sender and receiver cannot share the root account')
    await button(b, en.common.back).click()
    await rgb(a)
    await rgb(b)
    phase = 'prepare-and-publish-original-invoice'
    const issued = await issue(a, 'NIA', 'PWAFIRST')
    const { asset } = issued
    await importContract(b, issued)
    await expect.poll(async () => backedUp(await account(b)), poll).toBe(true)
    const bctx = b.context()
    watch = observeBackup(bctx, readers, root)
    watch.stage('invoice')
    const initialInvoice = await receive(b, asset, amount, 'witness', 'manual')
    async function awaitRecord(stage, before) {
      let row
      await expect.poll(async () => {
        row = watch.one(stage)
        return Boolean(row && (!before || row.key === before.key && row.seq > before.seq) &&
          await sameBackup(l2, row) && backedUp(await account(b)))
      }, poll).toBe(true)
      return row
    }
    const invoiceRevision = await awaitRecord('invoice')
    const prepared = await prepare(a, asset, [initialInvoice], false, issued.displayName)
    const txid = prepared.prepared.tx_id
    assert.ok(hash.test(txid) && prepared.prepared.recipients.length === 1 && prepared.prepared.recipients[0].destination === initialInvoice.invoice)
    const files = await observe(a, 'exportRGB11Transfer', () => button(prepared.form, tr.downloadConsignment).click())
    const original = files.find(row => row.recipient_index === 0 && row.file.name.endsWith('.asc'))
    assert.ok(original, 'the original sender must export the actual consignment')
    phase = 'persist-first-pending-witness'
    watch.stage('pending')
    const pending = await receivePackage(b, asset, initialInvoice, original.file.data, true)
    if (!pending?.receipt || pending.status !== 'awaiting_confirmation') {
      verdict = 'not-hit'
      throw new Error('the original pending receipt did not form')
    }
    const outpoint = witnessProof(pending, initialInvoice, asset, txid, amount)
    pendingReceipt = true
    await expect(dialog(b, inv.title).getByText(inv.autoReceiveHelp, { exact: true })).toBeVisible(poll)
    const revision = await awaitRecord('pending', invoiceRevision)
    const before = await chain()
    assert.ok(!before.pending_txids.length && !before.confirmed_txids.includes(txid))
    await absentTx(txid)
    phase = withCheckpoint ? 'close-with-canonical-checkpoint' : 'close-without-existing-checkpoint'
    const saved = withCheckpoint ? await waitNaturalCheckpoint(() => readCheckpoint(b, selected))
      : await readCheckpoint(b, selected)
    oldCheckpoint = saved !== null
    if (withCheckpoint) {
      requireCheckpoint(saved)
      await assertCanonicalCheckpoint(saved, before, esplora)
      canonicalBefore = true
      prior = saved
    } else requireMissing(oldCheckpoint)
    watch.stage('cold-open', revision.key)
    const old = b
    const origin = await old.evaluate(() => performance.timeOrigin)
    await old.close()
    assert.ok(old.isClosed() && bctx.pages().length === 0, 'the original B runtime must be closed')
    phase = 'reopen-same-backup-read-only'
    b = await device(bctx)
    assert.ok(b !== old && b.context() === bctx && await b.evaluate(time => performance.timeOrigin !== time, origin))
    await ready(b)
    const unlock = b.locator('form input[type=password]')
    await expect(unlock).toBeVisible(poll)
    await unlock.fill(pair.owner.password)
    await rgbPriClick(b.locator('form button[type=submit]'), 'first-witness-cold-unlock', () =>
      expect(b.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible(poll))
    await expect.poll(async () => {
      const state = await account(b)
      const current = await view(b)
      const same = current.receives.find(row => row.id === initialInvoice.id)
      return Boolean(backedUp(state) && state.account_id === root &&
        same?.status === 'awaiting_confirmation' && same.tx_id === txid && same.invoice === initialInvoice.invoice &&
        same.receipt === pending.receipt)
    }, poll).toBe(true)
    const afterOpen = await catalog(b)
    assert.ok(afterOpen.current_wallet_id === selected.current_wallet_id &&
      afterOpen.current_account_index === selected.current_account_index, 'the reopened wallet scope changed')
    if (withCheckpoint) phase = 'reopen-with-canonical-checkpoint'
    const reopened = withCheckpoint ?
      await boundedCheckpointRead(() => readCheckpoint(b, afterOpen), performance.now() + 5000) :
      await readCheckpoint(b, afterOpen)
    openCheckpoint = reopened !== null
    if (withCheckpoint) {
      requireCheckpoint(reopened)
      await assertCanonicalCheckpoint(reopened, before, esplora)
      assert.ok(reopened.tip.height >= prior.tip.height, 'cold open must not regress the canonical local checkpoint')
      canonicalReopen = true
    } else requireMissing(openCheckpoint)
    sameRevision = await sameBackup(l2, revision) && watch.writesAfterOpen() === 0
    assert.ok(sameRevision, 'cold-open must preserve the exact prior backed-up revision')
    await absentTx(txid)
    const parked = await chain()
    assert.ok(!parked.pending_txids.length)
    if (withCheckpoint) assert.equal(parked.height === before.height && parked.hash === before.hash &&
      !parked.confirmed_txids.includes(txid), true, 'both local checkpoints must use the same parked chain')
    phase = 'observe-before-broadcast'
    const coldView = await view(b)
    const coldAsset = assetView(coldView, asset)
    coldAccountWrite = gate(await account(b))
    coldViewWrite = coldView.can_write === true
    coldNoBalance = coldAsset?.available === '0'
    if (!withCheckpoint) coldPendingBalance = coldAsset?.pending === amount
    coldCarrier = exactLocks(coldView, outpoint).length > 0
    coldCanSend = coldAsset?.can_send === true
    if (withCheckpoint) {
      // The unbroadcast receipt is a receive record, not a projected holding.
      const rows = coldView.receives.filter(row => row.id === initialInvoice.id || row.tx_id === txid)
      const row = rows[0]
      coldReceiveExact = rows.length === 1 && row.id === initialInvoice.id && row.invoice === initialInvoice.invoice &&
        row.tx_id === txid && row.receipt === pending.receipt && row.status === 'awaiting_confirmation' &&
        row.receive_mode === 'witness' && row.transport === 'manual' && row.amount?.asset === asset.asset &&
        row.amount.amount === amount && row.amount.precision === pending.amount.precision
      coldPendingZero = coldAsset?.pending === '0'
      coldCarrierAbsent = !coldView.locks.some(lock => lock.chain === 'btc' && lock.outpoint === outpoint)
      assert.ok(coldReceiveExact && coldNoBalance && coldPendingZero && coldAsset?.can_send === false && coldCarrierAbsent,
        'the exact original manual Witness receipt is pending without a projected or spendable carrier before broadcast')
    }
    // Account write permission alone does not tell whether this unconfirmed
    // output is available to spend. Do not prevent the original sender action.
    assert.ok(await a.evaluate(() => !navigator.serviceWorker?.controller), 'cannot observe an intercepted sender')
    traffic = observeBroadcast(a.context(), writers, txid)

    phase = 'broadcast-original-witness'
    await prepared.form.getByPlaceholder(tr.pasteRecipientSummary, { exact: true }).fill(pending.receipt)
    const sent = await observe(a, 'confirmRGB11Transfer', () => rgbPriClick(button(prepared.form, inv.confirmAndBroadcast),
      'first-witness-broadcast', () => expect(prepared.form.getByRole('status')
        .filter({ hasText: en.walletComponents.states_pending_chain })).toBeVisible(poll)))
    assert.ok(sent.id === prepared.prepared.id && sent.tx_id === txid)
    phase = 'confirm-original-witness'
    await expect.poll(async () => (await chain()).pending_txids, poll).toEqual([txid])
    traffic.assertSingle()
    const mined = await chain(true)
    const started = performance.now()
    assert.deepEqual(mined.pending_txids, [])
    assert.deepEqual(mined.confirmed_txids.filter(id => !before.confirmed_txids.includes(id)), [txid])
    const raw = await requestJSON(apiURL(l1, 'btc/rawtx/' + txid))
    assert.ok(raw.code === 0)
    const transaction = Transaction.fromHex(raw.data)
    const coin = await readCoin(outpoint)
    const previous = transaction.outs[Number(outpoint.split(':')[1])]
    assert.ok(transaction.getId() === txid && transaction.ins.every(item => item.witness.length) &&
      previous && coin.exists && coin.unspent && coin.confirmations > 0 && coin.block_hash === mined.hash &&
      Number.isSafeInteger(coin.value) && coin.value > 0 && BigInt(previous.value) === BigInt(coin.value) &&
      previous.script.toString('hex') === coin.pk_script, 'the exact original Witness output must be confirmed')
    onchain = true

    phase = 'observe-normal-monitor-settlement'
    const card = b.locator(`[data-asset-key=${JSON.stringify(asset.asset)}]`)
    const sample = async () => {
      stableSample = false
      const result = await view(b)
      const rows = result.receives.filter(row => row.id === initialInvoice.id)
      completed = rows.length === 1 && rows[0].status === 'completed' && rows[0].tx_id === txid &&
        rows[0].invoice === initialInvoice.invoice && rows[0].amount.asset === asset.asset && rows[0].amount.amount === amount
      const locks = exactLocks(result, outpoint)
      carrier = locks.length === 1 && locks[0].reason === 'rgb' && locks[0].value === coin.value &&
        !locks[0].damaged && !locks[0].verification_pending &&
        locks[0].assets?.some(row => row.asset === asset.asset && row.amount === amount) === true
      const holding = assetView(result, asset)
      available = holding?.available === amount && holding?.pending === '0' && holding.can_send === true
      const saved = await readCheckpoint(b, selected)
      checkpoint = checkpointMatches(saved, mined)
      ckState = saved === null ? 'absent' : checkpoint ? 'canonical' : 'not-canonical'
      const module = (await account(b)).modules?.find(row => row.name === 'rgb11')
      const hasGate = typeof module?.can_write === 'boolean' && typeof result.can_write === 'boolean'
      write = hasGate && module.can_write && result.can_write
      const hasHolding = typeof holding?.can_send === 'boolean' && typeof holding.available === 'string'
      spendBlocked = hasHolding && holding.can_send === false && holding.available === '0'
      stableSample = hasGate && hasHolding
      return completed && carrier && available && checkpoint && write
    }
    try {
      await expect.poll(sample, poll).toBe(true)
    } catch (error) {
      traffic.assertSingle()
      if (onchain && completed && stableSample && (ckState === 'absent' || spendBlocked)) {
        // A render-only read of the real send control corroborates the asset
        // guard; no receiver send, preview or manual refresh is attempted.
        await rgb(b)
        const send = button(card, tr.invoiceMode)
        if (await send.count() === 1 && await send.isVisible()) uiSendDisabled = await send.isDisabled()
        await sample()
        if (completed && stableSample && (ckState === 'absent' || (carrier && spendBlocked && uiSendDisabled === true))) {
          verdict = 'fail'
          risk = ckState === 'absent' ? 'checkpoint-missing-after-completion' : 'confirmed-carrier-still-unspendable'
        }
      }
      throw error
    }
    const monitorMS = Math.round(performance.now() - started)
    phase = 'confirm-receiver-ui'
    await rgb(b)
    await expect(card.getByText(`${tr.availableAmount}: ${amount}`, { exact: true })).toBeVisible(poll)
    await expect(button(card, tr.invoiceMode)).toBeEnabled(poll)
    await button(card, en.l1AssetsTabs.receive).click()
    const form = dialog(b, inv.title)
    await form.locator('select:has(option[value=' + JSON.stringify(initialInvoice.id) + '])').selectOption(initialInvoice.id)
    await expect(form.locator('textarea[readonly]').first()).toHaveValue(initialInvoice.invoice)
    await expect(form.getByRole('status').filter({ hasText: en.walletComponents.states_completed })).toBeVisible(poll)
    traffic.assertSingle()
    return { metrics: { ...(withCheckpoint ?
      { prior_checkpoint_canonical: canonicalBefore, reopen_checkpoint_canonical: canonicalReopen } : { no_prior_checkpoint: true }),
      same_backup_at_reopen: true, original_confirmed: onchain,
      original_carrier: carrier, checkpoint, write, available, original_broadcast_posts: traffic.evidence().exact,
      pre_broadcast_account_write: coldAccountWrite, pre_broadcast_view_write: coldViewWrite,
      pre_broadcast_available_zero: coldNoBalance, ...coldPendingMetrics(),
      pre_broadcast_carrier: coldCarrier, pre_broadcast_can_send: coldCanSend, monitor_ms: monitorMS } }
  } catch {
    const posts = traffic?.evidence()
    console.log(JSON.stringify({ event: withCheckpoint ? 'rgb-first-receive-checkpoint-evidence' :
      'rgb-first-receive-evidence', result: verdict, risk,
      ...(withCheckpoint ? { prior_checkpoint_canonical: canonicalBefore, reopen_checkpoint_canonical: canonicalReopen } : {}),
      phase, pending_receipt: pendingReceipt, old_checkpoint: oldCheckpoint, reopen_checkpoint: openCheckpoint,
      same_backup_at_reopen: sameRevision, onchain, completed, checkpoint, carrier, available, write,
      pre_broadcast_account_write: coldAccountWrite, pre_broadcast_view_write: coldViewWrite,
      pre_broadcast_available_zero: coldNoBalance, ...coldPendingMetrics(),
      pre_broadcast_carrier: coldCarrier, pre_broadcast_can_send: coldCanSend, checkpoint_state: ckState,
      complete_sample: stableSample, spend_blocked: spendBlocked, ui_send_disabled: uiSendDisabled,
      original_broadcast_posts: posts?.exact ?? null, other_broadcast_posts: posts?.other ?? null,
      unreadable_broadcast_posts: posts?.unreadable ?? null }))
    const code = verdict === 'fail' ? 'FIRST_WITNESS_RECEIVE_FAILED' :
      verdict === 'not-hit' ? 'FIRST_WITNESS_RECEIVE_NOT_HIT' : 'FIRST_WITNESS_RECEIVE_INVALID'
    throw new Error(code)
  } finally {
    traffic?.detach()
    watch?.detach()
    await Promise.all([...contexts].map(context => context.close()))
  }
}

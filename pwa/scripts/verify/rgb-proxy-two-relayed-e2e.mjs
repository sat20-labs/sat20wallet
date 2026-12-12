import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { expect } from '@playwright/test'
import { address, Transaction } from 'bitcoinjs-lib'
import { rgbProxyEvidence } from './rgb-proxy-invoice-e2e.mjs'

export const rgbTwoRelayedCase = 'RGB PWA: two independently relayed Witness invoices survive one sender cold reopen and each broadcast once'
const { endpoints, ownedURL, chainSnapshot, localAssetLocks, record, reserved, safeHoldings } = rgbProxyEvidence
const en = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = en.rgb11Transfer
const poll = { timeout: 120_000, intervals: [300, 750, 1500] }
const hash = /^[0-9a-f]{64}$/
const point = /^[0-9a-f]{64}:(?:0|[1-9][0-9]*)$/
// The existing native real-Proxy cold-reopen acceptance allows 75s. The L1
// monitor runs every 10s (1s in SDK testing). Start this whole window AFTER
// both real decisions reached the new sender, not at the first button click.
const postAckWindowMs = 75_000

export class RgbTwoRelayedResult extends Error {
  constructor(status, reason) {
    super('Two relayed Proxy payments: ' + status + '/' + reason)
    this.name = 'RgbTwoRelayedResult'
    this.status = status
    this.reason = reason
  }
}

function exactReservations(view, id) {
  return view.locks.filter(row => row.chain === 'btc' && row.scope === 'current' && row.reason === 'pending-rgb' &&
    row.transfer_ids.includes(id)).map(row => ({
    outpoint: row.outpoint, reason: row.reason, transfer_ids: [...row.transfer_ids].sort(),
    value: row.value ?? null, damaged: !!row.damaged, verifying: !!row.verification_pending,
    assets: (row.assets ?? []).map(a => [a.asset, a.amount, a.precision]).sort((a, b) =>
      a[0].localeCompare(b[0]) || a[1].localeCompare(b[1]) || a[2] - b[2]),
  })).sort((a, b) => a.outpoint.localeCompare(b.outpoint))
}
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b)
const btc = page => page.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
const timed = () => ({ redirect: 'error', signal: AbortSignal.timeout(15000) })
const digest = value => createHash('sha256').update(value).digest()
const identity = page => page.evaluate(() => {
  const s = window.__SAT20_PWA_VERIFY__.useWalletStore()
  return [s.network, s.walletId, s.accountIndex, s.address]
})
const healthy = (row, asset, amount) => {
  const allocations = row?.assets?.filter(a => a.asset === asset.asset) ?? []
  return row?.reason === 'rgb' && !row.damaged && !row.verification_pending &&
    allocations.length === 1 && allocations[0].amount === amount
}
const ready = s => s.active && s.state === 'ready' && s.backup_state === 'backed_up' && !s.backup_risk
const canWrite = s => s.modules?.find(m => m.name === 'rgb11')?.can_write === true

// This is a read-only wire oracle; it never posts a decision or signs. Check
// exact originals in memory; only bounded per-slot counts/booleans may escape.
async function relayRead(url, method, key) {
  const res = await fetch(url, { ...timed(), method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ id: 'pwa-two-read', jsonrpc: '2.0', method, params: { recipient_id: key } }) })
  assert.ok(res.ok)
  const body = await res.json()
  assert.ok(!body.error && Object.hasOwn(body, 'result'))
  return body.result
}

function witnessTarget(invoice) {
  const parts = invoice.split('?', 1)[0].split('/')
  const m = /^bcrt:wvout:([A-Za-z0-9_~]{8}(?:-[A-Za-z0-9_~]{7}){6})\+[0-9a-f]{64}$/.exec(parts[3] ?? '')
  assert.ok(parts.length === 4 && parts[0].startsWith('rgb:') && m)
  const encoded = m[1].replaceAll('-', '').replaceAll('_', '+').replaceAll('~', '/')
  const raw = Buffer.from(encoded, 'base64')
  assert.ok(raw.length === 37 && raw[0] === 5 && raw.toString('base64').replace(/=+$/, '') === encoded)
  const tag = digest(Buffer.concat([digest('wvout'), raw.subarray(0, 33)]))
  assert.ok(raw.subarray(33).equals(Buffer.from([tag[0], tag[1], tag[1], tag[2]])))
  return { key: parts[3], script: '5120' + raw.subarray(1, 33).toString('hex') }
}

function traffic(sender, receiver, urls, slots) {
  let seq = 0, broken = false, cold = false
  const pending = new WeakMap()
  const unbind = []
  const on = (c, e, fn) => { c.on(e, fn); unbind.push(() => c.off(e, fn)) }
  for (const [ctx, isSender] of [[sender, true], [receiver, false]]) {
    on(ctx, 'serviceworker', () => { broken = true })
    on(ctx, 'request', r => {
      if (r.method() !== 'POST') return
      try {
        if (urls.broadcasts.has(r.url())) {
          const raw = r.postDataJSON()?.raw_tx
          assert.ok(isSender && typeof raw === 'string' && raw.length > 0 && raw.length <= (8 << 20) &&
            raw.length % 2 === 0 && /^[a-f\d]+$/i.test(raw))
          const id = Transaction.fromHex(raw).getId(), slot = slots.find(s => s.tx === id)
          assert.ok(slot)
          slot.posts++
          if (slot.posts === 1) slot.firstPost = ++seq
        }
        if (r.url() !== urls.relay || !r.headers()['content-type']?.startsWith('application/json')) return
        const rpc = r.postDataJSON()
        if (rpc.method !== (isSender ? 'ack.get' : 'ack.post')) return
        const slot = slots.find(s => s.key === rpc.params?.recipient_id)
        assert.ok(slot && (isSender || slot.released && rpc.params.ack === true))
        pending.set(r, { slot, cold, isSender })
      } catch { broken = true }
    })
    on(ctx, 'response', async response => {
      const item = pending.get(response.request())
      if (!item) return
      const step = ++seq
      try {
        assert.ok(response.ok())
        const { result, error } = await response.json()
        assert.ok(!error)
        if (item.isSender) {
          assert.ok(result === null || result === true)
          if (item.cold && result === true) item.slot.ackRead = Math.min(item.slot.ackRead ?? Infinity, step)
        } else {
          assert.ok(result === true)
          item.slot.ackPost = true
        }
      } catch { broken = true }
    })
  }
  return { check: () => assert.ok(!broken && !sender.serviceWorkers().length && !receiver.serviceWorkers().length), cold: () => { cold = true }, stop: () => unbind.forEach(f => f()) }
}

function scopeRevision(ctx, configs, rootID) {
  assert.ok(hash.test(rootID))
  const bases = configs.filter(c => c?.Host).map(c => {
    const base = ownedURL(c.Scheme + '://' + c.Host)
    base.pathname = '/' + [String(c.Proxy ?? '').replace(/^\/+|\/+$/g, ''), 'v3/dkvs/'].filter(Boolean).join('/')
    return base.href
  })
  assert.ok(bases.length)
  const cas = new Set(bases.map(base => base + 'records/batch-cas'))
  let key, rev, bad = false, writes = 0
  const response = async res => {
    if (!cas.has(res.url()) || res.request().method() !== 'POST' || !res.ok()) return
    try {
      const body = await res.json()
      if (body.code !== 0) return
      for (const [i, row] of (body.data?.records ?? []).entries()) {
        if (!row.Key?.startsWith('/blob/' + rootID + '/')) continue
        assert.ok(hash.test(row.Key.split('/').at(-1)) && Number.isSafeInteger(row.Seq) && row.Seq > 0)
        const etag = body.data.etags[i]
        assert.ok(hash.test(etag) && typeof row.Signature === 'string' && row.Signature.length > 0)
        // Only RGB on this one already backed-up root is written during the
        // isolated issuance. No ambiguous second blob may stand in for it.
        assert.ok(key === undefined || key === row.Key)
        key = row.Key
        if (rev && rev.seq === row.Seq) assert.ok(rev.etag === etag)
        if (!rev || rev.seq < row.Seq) rev = { seq: row.Seq, etag }
        writes++
      }
    } catch { bad = true }
  }
  ctx.on('response', response)
  return { stop: () => ctx.off('response', response), generation: () => { assert.ok(!bad); return writes },
    latest: () => { assert.ok(!bad); return rev },
    matches: async expected => {
      assert.ok(!bad && key && expected)
      const u = new URL('key-state', bases[0])
      u.searchParams.set('key', key)
      const res = await fetch(u, timed())
      assert.ok(res.ok)
      const result = await res.json()
      return result.code === 0 && result.data?.key === key && result.data.status === 'active' &&
        result.data.seq === expected.seq && result.data.etag === expected.etag && same(expected, rev)
    } }
}

async function issueSplit(page, ui) {
  await ui.button(page, tr.issue).click()
  const f = ui.dialog(page, tr.issueTitle)
  await f.locator('select').selectOption('NIA')
  await f.getByRole('textbox', { name: /^Asset symbol\b/ }).fill('WPTWO')
  await f.getByRole('textbox', { name: /^Display name\b/ }).fill('PWA two relayed')
  await f.locator('input[type=number]').fill('2')
  await f.getByRole('checkbox', { name: tr.advancedAllocations, exact: true }).click()
  await f.getByPlaceholder('1000, 2000', { exact: true }).fill('100, 100')
  const res = await ui.observe(page, 'issueRGB11Asset', () => ui.button(f, tr.issue).click(), null)
  assert.ok(res.code === 0 && res.data?.contract_id?.startsWith('rgb:'))
  await expect(f.getByText(res.data.contract_id, { exact: true })).toBeVisible()
  const download = page.waitForEvent('download')
  await ui.button(f, tr.downloadContract).click()
  const contract = readFileSync(await (await download).path())
  await ui.close(f)
  return { asset: res.data, contract }
}

// Same actor/helper contract as runRgbProxyInvoice. One extra helper is a
// READ ONLY ui.accountView(page) => accountCall(page, 'getAccountView').
export async function runRgbTwoRelayed(actors, fixture, ui) {
  try { return await observeTwoRelayed(actors, fixture, ui) }
  catch (error) {
    if (error instanceof RgbTwoRelayedResult) throw error
    throw new RgbTwoRelayedResult('INVALID', 'fixture-or-cleanup')
  }
}

async function observeTwoRelayed({ sender, receiver }, fixture, ui) {
  const slots = ['13', '17'].map((amount, i) => ({ amount, change: i ? '83' : '87', posts: 0, released: false }))
  const proof = { phase: 'fixture' }
  let trafficWatch, revision, receiveRoute, urls, initialTip, rootID, original, from = sender.page
  const to = receiver.page, sc = from.context(), rc = to.context()
  const match = url => url.href === urls.relay
  const sample = () => slots.map(s => ({ prepared: !!s.tx, relayed: !!s.relayed, coldLocks: !!s.coldLocks,
    receiverAction: !!s.action, receiverAck: !!s.ackPost, senderAck: s.ackRead !== undefined,
    broadcasts: trafficWatch ? Math.min(s.posts, 2) : null, ...(s.inPool !== undefined ? { inPool: s.inPool } : {}),
    ...(s.electrsKnown !== undefined ? { electrsKnown: s.electrsKnown } : {}),
    ...(s.inTip !== undefined ? { inTip: s.inTip } : {}), verified: !!s.verified }))
  let ackWindowStart, ackWindowExpired = false
  const acked = s => s.action && s.ackPost && s.ackRead !== undefined
  const bothAcks = () => slots.every(acked)
  const classify = () => {
    const result = (status, reason) => new RgbTwoRelayedResult(status, reason)
    if (!trafficWatch) return result('NOT_HIT', 'fixture-not-ready')
    try { trafficWatch.check() } catch { return result('INVALID', 'traffic-observer-unverified') }
    if (!slots.every(s => s.relayed && s.coldLocks) || !proof.sameRevision) return result('NOT_HIT', 'cold-cohort-not-established')
    if (!bothAcks()) return slots[1].released
      ? result('NOT_HIT', 'both-real-acks-not-proven') : result('INVALID', 'staggered-ack-proof-unverified')
    if (slots.some(s => s.posts > 1 || s.firstPost !== undefined && !(s.ackRead < s.firstPost)))
      return result('FAIL', 'broadcast-count-or-order')
    if (proof.phase === 'staggered-ack-result' && proof.firstAckWindowExpired)
      return result('FAIL', 'first-ack-did-not-broadcast-independently')
    if (proof.phase !== 'post-ack-broadcast-window' || !ackWindowExpired)
      return result('INVALID', proof.phase === 'post-ack-broadcast-window' ? 'post-ack-window-unverified' : 'settlement-unverified')
    if (!proof.originalTipUnchanged || !proof.bracketedTip || !proof.sameRootAtEnd || !proof.accountReadyAtEnd ||
      !proof.originalRecordsAfterWait ||
      slots.some(s => s.inPool === undefined || s.electrsKnown === undefined || s.inTip !== false) ||
      proof.originalLocksAfterWait?.length !== 2) return result('INVALID', 'chain-or-custody-unverified')
    if (slots.every(s => s.posts === 0 && !s.inPool && !s.electrsKnown)) {
      if (proof.electrsTipMatched !== true) return result('INVALID', 'chain-or-custody-unverified')
      return proof.originalLocksAfterWait.every(Boolean)
        ? result('FAIL', 'both-acks-zero-broadcast-locks-held') : result('FAIL', 'zero-broadcast-locks-changed')
    }
    if (slots.some(s => s.posts === 1 && s.inPool) && slots.some(s => s.posts === 0 && !s.inPool && !s.electrsKnown))
      return result('FAIL', 'one-of-two-broadcast')
    return result('INVALID', 'broadcast-chain-observations-disagree')
  }
  let outcome
  try {
    urls = endpoints(fixture)
    assert.ok(sc !== rc && typeof ui.accountView === 'function')
    const ctxIsClean = async page => assert.ok(!page.context().serviceWorkers().length &&
      await page.evaluate(() => !navigator.serviceWorker?.controller))
    await ctxIsClean(from); await ctxIsClean(to)
    original = await identity(from)
    const other = await identity(to)
    const owner = fixture.rgbProxyWallets[0].sender
    assert.ok(original[0] === 'regtest' && original[2] === 0 && other[0] === 'regtest' &&
      original[3] === owner.address && original[3] !== other[3] && other[3] === fixture.rgbProxyWallets[0].receiver.address)
    const decoded = address.fromBech32(owner.address)
    assert.ok(decoded.prefix === 'bcrt' && decoded.version === 1 && decoded.data.length === 32 &&
      owner.pk_script === '5120' + decoded.data.toString('hex'))
    const rgb = async page => { await ui.button(btc(page), 'RGB').click(); await expect(ui.button(btc(page), tr.issue)).toBeVisible(poll) }
    const expectBackup = page => expect.poll(async () => ready(await ui.accountView(page)), poll).toBe(true)
    await expectBackup(from)
    rootID = (await ui.accountView(from)).account_id
    revision = scopeRevision(sc, [fixture.config.IndexerL2, fixture.config.SlaveIndexerL2], rootID)
    await rgb(from); await rgb(to)
    proof.phase = 'issue-two-carriers'
    const issued = await issueSplit(from, ui), asset = issued.asset
    await ui.importContract(to, issued)
    const state = () => ui.view(from)
    const chain = () => chainSnapshot(urls.controller)
    const electrs = path => fetch(new URL(path, urls.esplora.href.replace(/\/+$/, '') + '/'), timed())
    const originals = localAssetLocks(await state(), asset)
    assert.ok(originals.length === 2 && new Set(originals.map(s => s.outpoint)).size === 2 &&
      originals.every(row => point.test(row.outpoint) && healthy(row, asset, '100')))
    for (const c of originals) {
      const [tid, vout] = c.outpoint.split(':')
      const resp = await electrs('tx/' + tid)
      assert.ok(resp.ok)
      const tx = await resp.json()
      const spend = await electrs('tx/' + tid + '/outspend/' + vout)
      assert.ok(tx.txid === tid && tx.status?.confirmed === true && tx.vout?.[+vout]?.scriptpubkey === owner.pk_script &&
        tx.vout[+vout].value > 0 && spend.ok && (await spend.json()).spent === false)
    }
    assert.ok(same(safeHoldings(await state(), asset), ['200', '0']))
    await expect.poll(async () => !!revision.latest() && await revision.matches(revision.latest()), poll).toBe(true)
    await expectBackup(from)
    proof.phase = 'two-real-invoices'
    for (const s of slots) {
      const req = await ui.receive(to, asset, s.amount, 'witness', 'proxy')
      assert.ok(req.id && req.status === 'waiting' && req.receive_mode === 'witness' && req.transport === 'proxy' &&
        req.amount.asset === asset.asset && req.amount.amount === s.amount)
      Object.assign(s, { req }, witnessTarget(req.invoice))
    }
    assert.ok(slots[0].key !== slots[1].key && slots[0].script !== slots[1].script && slots[0].req.id !== slots[1].req.id)
    initialTip = await chain()
    assert.ok(initialTip.pending_txids.length === 0)
    trafficWatch = traffic(sc, rc, urls, slots)
    receiveRoute = async route => {
      const r = route.request()
      if (r.method() !== 'POST' || !r.headers()['content-type']?.startsWith('application/json')) return route.fallback()
      const rpc = r.postDataJSON(), s = slots.find(row => row.key === rpc.params?.recipient_id)
      if (rpc.method !== 'consignment.get' || !s || s.released) return route.fallback()
      const origin = (await r.allHeaders()).origin
      if (origin !== new URL(to.url()).origin) return route.abort('blockedbyclient')
      return route.fulfill({ json: { result: null }, headers: { 'access-control-allow-origin': origin, 'cache-control': 'no-store' } })
    }
    await rc.route(match, receiveRoute)
    let beforeConfirm
    for (const [i, s] of slots.entries()) {
      proof.phase = i ? 'second-independent-relay' : 'first-independent-relay'
      await ui.button(ui.card(btc(from), asset), tr.invoiceMode).click()
      const f = ui.dialog(from, tr.sendTitle)
      await f.getByRole('textbox', { name: tr.invoice, exact: true }).fill(s.req.invoice)
      const prep = await ui.observe(from, 'prepareRGB11Transfer', () => ui.button(f, tr.prepare).click(), null)
      const p = prep.data
      assert.ok(prep.code === 0 && p.id && hash.test(p.tx_id) && p.can_confirm === true && p.needs_receipts === false &&
        p.recipients?.length === 1 && p.recipients[0].destination === s.req.invoice &&
        p.recipients[0].amount.asset === asset.asset && p.recipients[0].amount.amount === s.amount)
      s.id = p.id; s.tx = p.tx_id
      const review = f.getByRole('listitem')
      await expect(review).toHaveCount(1)
      await expect(review.getByText(s.req.invoice, { exact: true })).toBeVisible()
      await expect(review.getByText(s.amount, { exact: true })).toBeVisible()
      s.locks = exactReservations(await state(), s.id)
      const orig = originals.filter(c => s.locks.some(l => l.outpoint === c.outpoint))
      assert.ok(orig.length === 1 && new Set(s.locks.map(l => l.outpoint)).size === s.locks.length &&
        s.locks.every(l => point.test(l.outpoint) && !l.damaged && !l.verifying && l.transfer_ids.length === 1))
      s.carrier = orig[0].outpoint
      beforeConfirm = revision.latest().seq
      const conf = await ui.observe(from, 'confirmRGB11Transfer', () => ui.button(f, en.common.confirm).click(), null)
      assert.ok(conf.code === 0 && conf.data?.id === s.id && conf.data.tx_id === s.tx && conf.data.status === 'awaiting_ack')
      await expect(f.getByRole('status').filter({ hasText: en.walletComponents.states_awaiting_ack })).toBeVisible(poll)
      await ui.close(f)
      const raw = await relayRead(urls.relay, 'consignment.get', s.key)
      assert.ok(raw?.txid === s.tx && Number.isSafeInteger(raw.vout) && raw.vout >= 0 &&
        typeof raw.consignment === 'string' && raw.consignment.length > 0 && raw.consignment.length <= (6 << 20))
      s.vout = raw.vout
      assert.ok(await relayRead(urls.relay, 'ack.get', s.key) === null)
      s.relayed = true
    }
    assert.ok(slots[0].id !== slots[1].id && slots[0].tx !== slots[1].tx && slots[0].carrier !== slots[1].carrier &&
      !slots[0].locks.some(a => slots[1].locks.some(b => b.outpoint === a.outpoint)))
    const custody = async cold => {
      const current = await state(), tip = await chain()
      assert.ok(tip.height === initialTip.height && tip.hash === initialTip.hash)
      for (const s of slots) {
        const t = record(current, 'transfers', s.id)
        assert.ok(t.status === 'awaiting_ack' && t.tx_id === s.tx && t.recipients.length === 1 &&
          t.recipients[0].destination === s.req.invoice && same(exactReservations(current, s.id), s.locks) &&
          (await electrs('tx/' + s.tx)).status === 404 && !tip.pending_txids.includes(s.tx) && !tip.confirmed_txids.includes(s.tx) &&
          s.posts === 0 && !s.ackPost && await relayRead(urls.relay, 'ack.get', s.key) === null)
        if (cold) s.coldLocks = true
      }
      trafficWatch.check()
    }
    proof.phase = 'pin-backed-up-two'
    await expectBackup(from)
    await expect.poll(async () => revision.latest().seq > beforeConfirm && await revision.matches(revision.latest()), poll).toBe(true)
    const saved = revision.latest()
    const writes = revision.generation()
    await custody(false)
    proof.phase = 'sender-cold-same-revision'
    const oldTime = await from.evaluate(() => performance.timeOrigin)
    await from.close()
    assert.ok(sc.pages().length === 0)
    trafficWatch.cold()
    from = await ui.device(sc)
    await ctxIsClean(from)
    const form = from.locator('form')
    await form.locator('input[type=password]').fill(sender.password)
    const unlocked = await ui.observe(from, 'unlockWallet', () => form.locator('button[type=submit]').click(), null)
    assert.ok(unlocked.code === 0)
    await expect.poll(() => new URL(from.url()).hash, poll).toBe('#/wallet')
    await expectBackup(from)
    assert.ok(await from.evaluate(t => performance.timeOrigin !== t, oldTime) && same(await identity(from), original))
    await rgb(from)
    const a = await ui.accountView(from)
    assert.ok(a.account_id === rootID && await revision.matches(saved) && writes === revision.generation())
    proof.sameRevision = true
    proof.accountRgbWriteBefore = canWrite(a)
    proof.rgbViewWriteBefore = (await state()).can_write === true
    await custody(true)
    // Delay only the second receiver action, not its relay or sender poll.
    // Keep the original post-both-ACK assertions even if this extra check fails.
    for (const [i, s] of slots.entries()) {
      proof.phase = 'two-real-receiver-actions'
      let f
      try {
        await ui.button(ui.card(btc(to), asset), en.l1AssetsTabs.receive).click()
        f = ui.dialog(to, en.rgb11Invoice.title)
        await f.locator('select:has(option[value=' + JSON.stringify(s.req.id) + '])').selectOption(s.req.id)
        assert.ok(await f.getByRole('textbox', { name: en.rgb11Invoice.invoice, exact: true }).inputValue() === s.req.invoice)
        const reply = await ui.observe(to, 'refreshRGB11State', () => { s.released = true; return ui.button(f, tr.checkRequestState).click() }, null)
        const r = record(reply.data, 'receives', s.req.id)
        s.action = reply.code === 0 && r.tx_id === s.tx && r.transport === 'proxy' &&
          ['awaiting_confirmation', 'pending_chain', 'completed'].includes(r.status)
      } catch { s.action = false }
      finally { if (f) try { await ui.close(f) } catch { s.action = false } }
      if (i !== 0) continue
      proof.phase = 'first-real-ack'
      await expect.poll(() => { trafficWatch.check(); return !!acked(s) }, poll).toBe(true)
      proof.phase = 'first-ack-broadcast-window'
      const other = slots[1], start = performance.now()
      for (;;) {
        const tip = await chain()
        trafficWatch.check()
        assert.ok(tip.height === initialTip.height && tip.hash === initialTip.hash &&
          s.posts <= 1 && !tip.confirmed_txids.includes(s.tx) && !other.released &&
          !other.ackPost && other.ackRead === undefined && other.posts === 0 &&
          !tip.pending_txids.includes(other.tx) && !tip.confirmed_txids.includes(other.tx))
        if (s.posts === 1 && s.ackRead < s.firstPost && tip.pending_txids.includes(s.tx)) {
          const v = await state(), t = record(v, 'transfers', other.id)
          assert.ok(t.status === 'awaiting_ack' && t.tx_id === other.tx && t.recipients.length === 1 &&
            t.recipients[0].destination === other.req.invoice &&
            same(exactReservations(v, other.id), other.locks) && await relayRead(urls.relay, 'ack.get', other.key) === null)
          proof.firstBroadcastBeforeSecondAck = true
          break
        }
        const left = postAckWindowMs - (performance.now() - start)
        if (left <= 0) { proof.firstAckWindowExpired = true; break }
        await new Promise(resolve => setTimeout(resolve, Math.min(1500, left)))
      }
    }
    proof.phase = 'await-both-real-acks'
    await expect.poll(() => { trafficWatch.check(); return bothAcks() }, poll).toBe(true)
    ackWindowStart = performance.now()
    proof.phase = 'post-ack-broadcast-window'
    for (;;) {
      const tip = await chain()
      for (const s of slots) { s.inPool = tip.pending_txids.includes(s.tx); s.inTip = tip.confirmed_txids.includes(s.tx) }
      trafficWatch.check()
      if (slots.every(s => s.posts === 1 && s.ackRead < s.firstPost && s.inPool)) break
      const left = postAckWindowMs - (performance.now() - ackWindowStart)
      if (left <= 0) { ackWindowExpired = true; throw new Error('end of post-ACK observation window') }
      await new Promise(resolve => setTimeout(resolve, Math.min(1500, left)))
    }
    proof.phase = 'confirm-both-originals'
    const mined = await chainSnapshot(urls.controller, '/confirm-l1')
    for (const s of slots) {
      assert.ok(mined.confirmed_txids.includes(s.tx) && !mined.pending_txids.includes(s.tx))
      await expect.poll(async () => {
        const r = await electrs('tx/' + s.tx + '/status')
        if (!r.ok) return false
        const v = await r.json()
        return v.confirmed && v.block_height === mined.height && v.block_hash === mined.hash
      }, poll).toBe(true)
      const response = await electrs('tx/' + s.tx + '/hex')
      assert.ok(response.ok)
      const tx = Transaction.fromHex((await response.text()).trim())
      const ins = tx.ins.map(i => Buffer.from(i.hash).reverse().toString('hex') + ':' + i.index).sort()
      assert.ok(tx.getId() === s.tx && tx.ins.length > 0 && tx.ins.every(i => i.witness.length > 0) &&
        tx.outs[s.vout]?.value > 0 && tx.outs[s.vout].script.toString('hex') === s.script)
      const change = tx.outs.flatMap((o, i) => o.value > 0 && o.script.toString('hex') === owner.pk_script ? [i] : [])
      assert.ok(change.length === 1 && change[0] !== s.vout)
      s.output = s.tx + ':' + change[0]
      assert.ok(ins.includes(s.carrier) && s.locks.filter(l => l.outpoint === s.output).length === 1 &&
        same(ins, s.locks.filter(l => l.outpoint !== s.output).map(l => l.outpoint).sort()))
      s.verified = true
    }
    proof.phase = 'wallet-settlement'
    for (const page of [from, to]) {
      const r = await ui.observe(page, 'refreshRGB11State', () => ui.button(btc(page), en.common.refresh).click(), null)
      assert.ok(r.code === 0)
    }
    await expect.poll(async () => {
      const v = await state(), r = await ui.view(to)
      const left = localAssetLocks(v, asset), right = localAssetLocks(r, asset)
      const account = await ui.accountView(from)
      proof.accountRgbWriteAfter = canWrite(account); proof.rgbViewWriteAfter = v.can_write === true
      return ready(account) && proof.accountRgbWriteAfter && proof.rgbViewWriteAfter &&
        same(safeHoldings(v, asset), ['170', '0']) && same(safeHoldings(r, asset), ['30', '0']) &&
        left.length === 2 && right.length === 2 && slots.every(s => {
          const sent = record(v, 'transfers', s.id), got = record(r, 'receives', s.req.id)
          return sent.status === 'completed' && sent.tx_id === s.tx && got.status === 'completed' && got.tx_id === s.tx &&
            healthy(left.find(l => l.outpoint === s.output), asset, s.change) &&
            healthy(right.find(l => l.outpoint === s.tx + ':' + s.vout), asset, s.amount) && reserved(v, s.id).length === 0
        })
    }, poll).toBe(true)
    for (const [p, amount] of [[from, '170'], [to, '30']])
      await expect(ui.card(btc(p), asset).getByText(tr.availableAmount + ': ' + amount, { exact: true })).toBeVisible(poll)
    trafficWatch.check()
    assert.ok(slots.every(s => s.posts === 1))
    proof.phase = 'staggered-ack-result'
    assert.equal(proof.firstBroadcastBeforeSecondAck, true)
    outcome = { outcome: 'two-originals-confirmed-once', proof, slots: sample() }
  } catch {
    // A missing account grant, receipt, poll or broadcast is not itself proof
    // of a specific internal callback. Never log raw errors, IDs or payloads.
    if (from && !from.isClosed()) try {
      const a = await ui.accountView(from)
      proof.sameRootAtEnd = !!original && a.account_id === rootID && same(await identity(from), original)
      proof.accountReadyAtEnd = a.active === true && a.state === 'ready' && !a.error_code
      proof.accountRgbWriteAfter = canWrite(a)
      proof.rgbViewWriteAfter = (await ui.view(from)).can_write === true
    } catch { /* unavailable observation stays absent */ }
    if (trafficWatch && slots.every(s => s.tx) && slots.some(s => s.released)) {
      // Sample each original after the entire wait, even if its peer failed.
      // A source that cannot be read must not retain an earlier negative.
      const now = await chainSnapshot(urls.controller).catch(() => null)
      if (now) proof.originalTipUnchanged = initialTip?.height === now.height && initialTip.hash === now.hash
      // A stale Esplora can return 404 for a real transaction. Bracket both
      // original lookups with the actual Electrs tip as well as the Core tip.
      const electrsAtCore = async () => {
        if (!now) return false
        const base = urls.esplora.href.replace(/\/+$/, '') + '/'
        try {
          const [h, n] = await Promise.all(['blocks/tip/hash', 'blocks/tip/height'].map(
            path => fetch(new URL(path, base), timed())))
          return h.status === 200 && n.status === 200 &&
            (await h.text()).trim() === now.hash && (await n.text()).trim() === String(now.height)
        } catch { return false }
      }
      const electrsBefore = await electrsAtCore()
      for (const s of slots) {
        s.inPool = now?.pending_txids.includes(s.tx)
        s.inTip = now?.confirmed_txids.includes(s.tx)
        s.electrsKnown = undefined
        try {
          const r = await fetch(new URL('tx/' + s.tx, urls.esplora.href.replace(/\/+$/, '') + '/'), timed())
          if (r.ok || r.status === 404) s.electrsKnown = r.ok
        } catch { /* unavailable is not evidence of absence */ }
      }
      if (!from.isClosed()) try {
        const v = await ui.view(from)
        proof.originalRecordsAfterWait = slots.every(s => {
          const t = record(v, 'transfers', s.id)
          return t.tx_id === s.tx && t.recipients.length === 1 && t.recipients[0].destination === s.req.invoice
        })
        proof.originalLocksAfterWait = slots.map(s => same(exactReservations(v, s.id), s.locks))
      } catch { /* absent when unreadable */ }
      const electrsAfter = await electrsAtCore()
      proof.electrsTipMatched = electrsBefore && electrsAfter
      const end = await chainSnapshot(urls.controller).catch(() => null)
      proof.bracketedTip = !!(now && end && end.height === now.height && end.hash === now.hash &&
        slots.every(s => end.pending_txids.includes(s.tx) === s.inPool && end.confirmed_txids.includes(s.tx) === s.inTip))
    }
    if (ackWindowStart !== undefined) proof.postAckObservedMs = Math.round(performance.now() - ackWindowStart)
    const failure = classify()
    console.error(JSON.stringify({ event: 'rgb-two-relayed-failure', ...proof, status: failure.status,
      reason: failure.reason, slots: sample() }))
    throw failure
  } finally {
    trafficWatch?.stop(); revision?.stop()
    if (receiveRoute) await rc.unroute(match, receiveRoute).catch(() => { throw new Error('two-relay observer cleanup failed') })
  }
  return outcome
}

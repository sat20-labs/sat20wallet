import assert from 'node:assert/strict'
import { readFileSync, statSync } from 'node:fs'
import { createHash } from 'node:crypto'
import { expect } from '@playwright/test'
import { Transaction } from 'bitcoinjs-lib'
import { setupAccount } from './account-fixture-e2e.mjs'
import { rgbProxyEvidence as e, rgbColdEvidence as cold } from './rgb-proxy-invoice-e2e.mjs'

const locale = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = locale.rgb11Transfer
const inv = locale.rgb11Invoice
const txid = /^[a-f0-9]{64}$/
const outpoint = /^[a-f0-9]{64}:(0|[1-9][0-9]*)$/
const wait = { timeout: 85000, intervals: [250, 500, 1000, 2000] }
export const rgbManualColdCases = Object.freeze([
  'RGB PWA: manual Invoice survives a same-revision cold reopen',
  'RGB PWA: relayed Proxy and manual Invoice survive one same-account cold reopen',
])
export const rgbManualFullColdCase = 'RGB PWA: full manual Witness Invoice without RGB change survives a same-revision cold reopen'

export const rgbManualOfficialCase = 'RGB PWA: official no-expiry manual Witness Invoice survives a same-revision cold reopen'
export const rgbManualColdBlindCase = 'RGB PWA: manual Blinded Invoice on an existing seal survives a same-revision cold reopen'

const result = code => Object.assign(new Error('Manual/Proxy RGB cold reopen did not pass'), { manualColdCode: code })
const notHit = () => result('RGB_MANUAL_COLD_PREIMAGE_NOT_HIT')
const exact = (a, b) => assert.ok(JSON.stringify(a) === JSON.stringify(b), 'exact existing RGB evidence changed')
async function checked(skill, ms = wait) { await expect.poll(skill, ms).toBe(true) }

export async function runRgbManualCold(name, t, fixture, ui) {
  const full = name === rgbManualFullColdCase
  const officialCase = name === rgbManualOfficialCase
  const blindCase = name === rgbManualColdBlindCase
  const shallowFork = fixture.rgbManualShallowFork === true
  assert.ok(!shallowFork || blindCase)
  const which = full || officialCase || blindCase ? 0 : rgbManualColdCases.indexOf(name)
  assert.ok(which === 0 || which === 1)
  assert.equal(fixture.rgbManualCold, true)
  const pair = fixture.rgbManualColdWallets?.[which]
  assert.ok(pair?.sender?.address && pair?.receiver?.address && pair.sender.address !== pair.receiver.address)
  assert.match(pair.sender.pk_script, /^5120[0-9a-f]{64}$/)
  const urls = e.endpoints(fixture), owned = []
  const { button, card, dialog, close, issue, importContract, prepare, receive, receivePackage, observe, view } = ui
  let from, to, revision, traffic, phase = 'prepare-wallets', step = 'wallets'
  const proof = {}
  const btc = page => page.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
  const chooseRGB = async page => {
    await button(btc(page), 'RGB').click()
    await expect(button(btc(page), tr.issue)).toBeVisible()
  }
  const identity = page => page.evaluate(() => {
    const s = window.__SAT20_PWA_VERIFY__.useWalletStore()
    return [s.network, String(s.walletId), Number(s.accountIndex), s.address]
  })
  const noServiceWorker = async page => assert.ok(await page.evaluate(() => !navigator.serviceWorker?.controller))
  const account = page => t.accountCall(page, 'getAccountView')
  const catalog = page => t.walletCall(page, 'getWalletCatalog')
  const chain = () => e.chainSnapshot(urls.controller)
  const esplora = path => fetch(urls.esplora.href.replace(/\/$/, '') + '/' + path,
    { redirect: 'error', signal: AbortSignal.timeout(15000) })
  const quiet = async () => {
    const tip = await chain()
    const index = await esplora('blocks/tip/hash')
    assert.ok(index.ok && (await index.text()).trim() === tip.hash && tip.pending_txids.length === 0)
    return tip
  }
  const open = async actor => {
    const page = await t.device()
    owned.push(page.context())
    await t.rgbPriImport(page, actor, 'manual-invoice-cold')
    await setupAccount(t, page, actor.password)
    await checked(async () => cold.backupReady(await account(page)))
    await noServiceWorker(page)
    await chooseRGB(page)
    const id = await identity(page)
    assert.ok(id[0] === 'regtest' && id[2] === 0 && id[3] === actor.address)
    return page
  }
  const realCarrier = async (asset, requireHealthy = true) => {
    const rows = e.localAssetLocks(await view(from), asset)
    assert.ok(rows.length === 1 && outpoint.test(rows[0].outpoint) && !rows[0].damaged)
    if (requireHealthy) assert.ok(rows[0].reason === 'rgb' && !rows[0].verification_pending)
    return rows[0].outpoint
  }
  const inputFact = async (point, ancestor) => {
    assert.match(point, outpoint)
    const [id, index] = point.split(':')
    const tx = await esplora('tx/' + id), spend = await esplora('tx/' + id + '/outspend/' + index)
    assert.ok(tx.ok && spend.ok && (await spend.json()).spent === false)
    const parsed = await tx.json(), output = parsed.vout[+index]
    assert.ok(parsed.txid === id && parsed.status?.confirmed === true &&
      output?.scriptpubkey === pair.sender.pk_script && Number.isSafeInteger(output.value) && output.value > 0)
    if (ancestor !== undefined) assert.ok(Number.isSafeInteger(parsed.status.block_height) &&
      parsed.status.block_height <= ancestor, 'original input must precede the replaced block')
    return output.value
  }
  const blindSealSats = async (seal, ancestor) => {
    assert.match(seal, outpoint)
    const [id, index] = seal.split(':')
    assert.ok(id === pair.receiver.plain_funding_txid, 'seal must come from the original verified plain funding')
    const tx = await esplora('tx/' + id), spend = await esplora('tx/' + id + '/outspend/' + index)
    assert.ok(tx.ok && spend.ok && (await spend.json()).spent === false)
    const parsed = await tx.json(), output = parsed.vout[+index]
    assert.ok(parsed.txid === id && parsed.status?.confirmed === true && output?.scriptpubkey === pair.receiver.pk_script &&
      Number.isSafeInteger(output.value) && output.value > 0)
    if (ancestor !== undefined) assert.ok(Number.isSafeInteger(parsed.status.block_height) &&
      parsed.status.block_height <= ancestor, 'original Blind seal must precede the replaced block')
    return output.value
  }
  const belongs = (row, draft) => row.tx_id === draft.tx_id && row.id === draft.id && row.recipients?.length === 1 &&
    row.recipients[0].destination === draft.recipients[0].destination &&
    row.recipients[0].amount.asset === draft.recipients[0].amount.asset &&
    row.recipients[0].amount.amount === draft.recipients[0].amount.amount
  const issuePair = async (role, ticker, amount, transport) => {
    // Fixed test labels only. The original SDK results and PWA state stay private.
    assert.ok(['manual', 'proxy', 'independent'].includes(role))
    step = role + '-issue'
    const issued = await issue(from, 'NIA', ticker)
    step = role + '-import-contract'
    const usesOfficial = officialCase && role === 'manual'
    if (!usesOfficial) await importContract(to, issued, true)
    const asset = issued.asset
    step = role + '-sender-balance'
    await checked(async () => {
      const [a, p] = e.safeHoldings(await view(from), asset)
      return a === '100' && p === '0'
    })
    step = role + '-receiver-balance'
    if (!usesOfficial) exact(e.safeHoldings(await view(to), asset), ['0', '0'])
    step = role + '-carrier-lock'
    const primary = await realCarrier(asset)
    step = role + '-create-invoice'
    if (usesOfficial) {
      const { openOfficialColdRecipient } = await import('./rgb-official-invoice-out-e2e.mjs')
      const official = await openOfficialColdRecipient(fixture, issued)
      proof.cliBaseline = official.cliIdentity.cliBaseline
      proof.cliSHA256 = official.cliIdentity.cliSHA256
      proof.officialInvoiceHasNoExpiry = true
      return { role, issued, asset, primary, request: { invoice: official.invoice }, amount, transport,
        target: { script: official.script }, sendsAll: false, official }
    }
    const blind = blindCase && role === 'manual'
    const mode = blind ? 'blind' : 'witness'
    const oldLocks = blind ? new Set((await view(to)).locks.map(row => row.outpoint)) : null
    const request = await receive(to, asset, amount, mode, transport, true)
    step = role + '-invoice-metadata'
    assert.ok(request?.id && request.receive_mode === mode && request.transport === transport &&
      request.status === 'waiting' && request.amount.asset === asset.asset && request.amount.amount === amount)
    if (blind) {
      step = role + '-invoice-existing-blind-seal'
      const parts = request.invoice.split('?', 1)[0].split('/')
      const params = new URL(request.invoice).searchParams, expiry = params.getAll('expiry')
      assert.ok(transport === 'manual' && !params.has('endpoints') && expiry.length === 1 &&
        /^[1-9][0-9]*$/.test(expiry[0]) && Number(expiry[0]) > Math.floor(Date.now() / 1000) &&
        parts.length === 4 && /^bcrt:utxob:[A-Za-z0-9_~-]+$/.test(parts[3]))
      proof.manualBlindInvoiceWithoutEndpoints = true
      const seals = (await view(to)).locks.filter(row => row.chain === 'btc' && row.scope === 'current' &&
        row.reason === 'pending-rgb' && !oldLocks.has(row.outpoint) && !row.damaged && !row.verification_pending)
      assert.equal(seals.length, 1)
      const receiverSeal = seals[0].outpoint
      const sealSats = await blindSealSats(receiverSeal)
      proof.confirmedOriginalBlindSeal = true
      return { role, issued, asset, primary, request, amount, transport, target: { script: pair.receiver.pk_script },
        sendsAll: false, receiverSeal, sealSats }
    }
    step = role + '-invoice-witness'
    const target = cold.batchWitnessTarget(request.invoice)
    const sendsAll = full && role === 'manual'
    if (sendsAll) {
      const expiry = new URL(request.invoice).searchParams.getAll('expiry')
      assert.ok(expiry.length === 1 && /^[1-9][0-9]*$/.test(expiry[0]) &&
        Number(expiry[0]) > Math.floor(Date.now() / 1000), 'full-send case must use the original, unexpired PWA invoice')
      proof.originalInvoiceHasExpiry = true
    }
    return { role, issued, asset, primary, request, amount, transport, target, sendsAll }
  }
  const prepareOne = async item => {
    let form, draft
    const { role, asset, request, issued, transport } = item
    step = role + '-prepare-ui'
    if (transport === 'manual') {
      const prepared = await prepare(from, asset, [request], false, issued.displayName)
      form = prepared.form
      draft = prepared.prepared
      assert.ok(draft.needs_receipts && draft.status === 'awaiting_receipts')
    } else {
      await button(card(btc(from), asset), tr.invoiceMode).click()
      form = dialog(from, tr.sendTitle)
      await form.getByRole('textbox', { name: tr.invoice, exact: true }).fill(request.invoice)
      const reply = await observe(from, 'prepareRGB11Transfer', () => button(form, tr.prepare).click(), null)
      assert.equal(reply.code, 0, 'real Proxy preparation rejected')
      draft = reply.data
      assert.ok(draft.needs_receipts === false && draft.status === 'prepared')
    }
    step = role + '-prepare-metadata'
    assert.ok(draft?.id && txid.test(draft.tx_id) && draft.can_confirm && draft.recipients.length === 1 &&
      draft.recipients[0].destination === request.invoice && draft.recipients[0].amount.asset === asset.asset &&
      draft.recipients[0].amount.amount === item.amount && Number.isSafeInteger(draft.fee_sats) && draft.fee_sats > 0)
    if (item.official) {
      const submitted = await from.evaluate(() => JSON.parse(window.__rgbPageArgs[0]).invoices)
      assert.ok(submitted?.length === 1 && submitted[0] === request.invoice && draft.recipients[0].amount.precision === 2)
    }
    known.add(draft.tx_id)
    step = role + '-saved-local-transfer'
    const saved = await view(from)
    assert.ok(belongs(e.record(saved, 'transfers', draft.id), draft))
    step = role + '-reserved-carriers'
    const locks = cold.exactLocks(saved, draft.id)
    const future = locks.filter(lock => lock.outpoint.startsWith(draft.tx_id + ':'))
    const inputs = locks.filter(lock => !lock.outpoint.startsWith(draft.tx_id + ':'))
    assert.ok(inputs.some(lock => lock.outpoint === item.primary) && future.length === (item.sendsAll ? 0 : 1))
    if (item.sendsAll) proof.noFutureRGBChangeReservation = true
    if (item.official) proof.originalReservedRGBChange = true
    step = role + '-confirmed-original-inputs'
    const facts = new Map()
    for (const lock of inputs) {
      const sats = await inputFact(lock.outpoint)
      assert.ok(lock.sats === null || lock.sats === sats)
      facts.set(lock.outpoint, sats)
    }
    if (item.receiverSeal) assert.ok(!item.receiverSeal.startsWith(draft.tx_id + ':') && !facts.has(item.receiverSeal))
    Object.assign(item, { draft, locks, facts, change: future[0]?.outpoint })
    return form
  }
  const noPublished = async (items, wantedTip) => {
    const tip = await quiet()
    if (wantedTip) assert.ok(tip.hash === wantedTip.hash && tip.height === wantedTip.height)
    for (const { draft } of items) {
      assert.ok(!tip.confirmed_txids.includes(draft.tx_id) && (await esplora('tx/' + draft.tx_id)).status === 404)
      assert.equal(traffic.postsFor(draft.tx_id), 0)
    }
  }
  const assertHeld = async (items, expectedTip) => {
    const snapshot = await view(from)
    for (const item of items) {
      const row = e.record(snapshot, 'transfers', item.draft.id)
      assert.ok(belongs(row, item.draft) && row.status === (item.transport === 'proxy' ? 'awaiting_ack' : 'awaiting_receipts'))
      exact(cold.exactLocks(snapshot, item.draft.id), item.locks)
      for (const [point, sat] of item.facts) assert.equal(await inputFact(point), sat)
      if (item.transport === 'proxy') assert.equal(await cold.readRelay(urls.relay, 'ack.get', item.target.key), null)
    }
    await noPublished(items, expectedTip)
  }
  const manualDownload = async (form, transferID, extension = '.asc') => {
    step = 'manual-export-list'
    const files = await observe(from, 'exportRGB11Transfer', () => button(form, tr.downloadConsignment).click())
    assert.ok(Array.isArray(files))
    const armored = files.filter(file => file?.recipient_index === 0 && file.file?.name?.endsWith(extension))
    assert.equal(armored.length, 1)
    const item = armored[0]
    step = 'manual-export-identity'
    assert.ok(item?.recipient_index === 0 && item.file?.name === 'rgb-' + transferID + extension &&
      typeof item.file.data === 'string' && item.file.data.length > 0 && item.file.data.length < (6 << 20))
    const expected = Buffer.from(item.file.data, 'base64')
    step = 'manual-export-download'
    const awaitFile = from.waitForEvent('download')
    await button(form, tr.downloadRecipientFile.replace('{number}', '1').replace('{extension}', extension)).click()
    const download = await awaitFile
    let actual
    try {
      // The original consignment ID contains ':'. The real download link
      // deliberately normalizes unsafe filename characters, not file bytes.
      step = 'manual-export-filename'
      const fileName = item.file.name.replace(/[<>:"/\\|?*\u0000-\u001f]/g, '-')
      assert.ok(download.suggestedFilename() === fileName)
      step = 'manual-export-file-size'
      const path = await download.path()
      const file = statSync(path)
      assert.ok(file.isFile() && file.size > 0 && file.size < (6 << 20) && file.size === expected.length)
      step = 'manual-export-byte-equality'
      actual = readFileSync(path)
      assert.ok(actual.equals(expected))
    } catch (error) {
      await download.delete().catch(() => {})
      throw error
    }
    step = 'manual-export-cleanup'
    await download.delete()
    return actual.toString('base64')
  }
  const relayed = async (item, form) => {
    const reply = await observe(from, 'confirmRGB11Transfer', () => button(form, locale.common.confirm).click(), null)
    assert.ok(reply.code === 0 && belongs(reply.data, item.draft) && reply.data.status === 'awaiting_ack')
    await expect(form.getByRole('status').filter({ hasText: locale.walletComponents.states_awaiting_ack })).toBeVisible()
    await close(form)
    const payload = await cold.readRelay(urls.relay, 'consignment.get', item.target.key)
    assert.ok(payload?.txid === item.draft.tx_id && Number.isSafeInteger(payload.vout) && payload.vout >= 0 &&
      typeof payload.consignment === 'string' && payload.consignment.length > 0 && payload.consignment.length <= (6 << 20))
    item.vout = payload.vout
    assert.equal(await cold.readRelay(urls.relay, 'ack.get', item.target.key), null)
  }
  const manualReceipt = async item => {
    if (item.official) {
      const { receipt, outpoint: credited } = await item.official.receipt(item.file, item.draft.tx_id)
      item.vout = +credited.split(':')[1]
      return receipt
    }
    const received = await receivePackage(to, item.asset, item.request, item.file)
    assert.ok(received.id === item.request.id && received.invoice === item.request.invoice && received.tx_id === item.draft.tx_id &&
      received.amount?.asset === item.asset.asset && received.amount.amount === item.amount &&
      ['awaiting_confirmation', 'pending_chain'].includes(received.status) && received.receipt)
    const receipt = JSON.parse(received.receipt)
    assert.ok(receipt?.version === 1 && receipt.stage === 'validated-awaiting-broadcast' &&
      receipt.invoice_hash === createHash('sha256').update(item.request.invoice).digest('hex') &&
      receipt.contract_id === item.asset.contract_id && receipt.witness_txid === item.draft.tx_id &&
      outpoint.test(receipt.recipient_outpoint) && receipt.precision === received.amount.precision &&
      receipt.amount_raw === (BigInt(item.amount) * 10n ** BigInt(received.amount.precision)).toString())
    if (item.receiverSeal) {
      assert.ok(receipt.recipient_outpoint === item.receiverSeal &&
        !item.receiverSeal.startsWith(item.draft.tx_id + ':') && await blindSealSats(item.receiverSeal) === item.sealSats &&
        e.safeHoldings(await view(to), item.asset)[0] === '0')
      proof.originalBlindReceiptBound = true
    } else {
      assert.ok(receipt.recipient_outpoint.startsWith(item.draft.tx_id + ':'))
      item.vout = +receipt.recipient_outpoint.split(':')[1]
    }
    return received.receipt
  }
  const originalTask = item => btc(from).locator('div.rounded.border.border-zinc-700')
    .filter({ has: from.getByText(item.draft.id, { exact: true }) })
  const resumeManual = async item => {
    const row = originalTask(item)
    await expect(row).toHaveCount(1)
    await expect(row.getByText(tr.taskReceiptHint, { exact: true })).toBeVisible()
    await button(row, tr.retryTask).click()
    const form = dialog(from, tr.sendTitle)
    await form.getByText(tr.transferDetails, { exact: true }).click()
    await expect(form.getByText(item.draft.id, { exact: true })).toBeVisible()
    await expect(form.getByText(item.draft.tx_id, { exact: true })).toBeVisible()
    await expect(form.getByRole('listitem').getByText(item.request.invoice, { exact: true })).toBeVisible()
    return form
  }
  const confirmManual = async (item, form, receipt) => {
    const commit = button(form, inv.confirmAndBroadcast)
    await expect(commit).toBeDisabled()
    await form.getByPlaceholder(tr.pasteRecipientSummary, { exact: true }).fill(receipt)
    await expect(commit).toBeEnabled()
    assert.ok(traffic.postsFor(item.draft.tx_id) === 0)
    return observe(from, 'confirmRGB11Transfer', () => commit.click(), null)
  }
  const settle = async (item, stable) => {
    const { draft, asset, request, change, facts, target } = item
    await checked(async () => {
      const now = await chain()
      assert.ok(now.height === stable.height && now.hash === stable.hash && traffic.postsFor(draft.tx_id) <= 1)
      return now.pending_txids.includes(draft.tx_id) && traffic.postsFor(draft.tx_id) === 1
    })
    if (item.transport === 'proxy') assert.ok(traffic.sawAckBefore(target.key, draft.tx_id))
    const pending = await chain()
    exact(pending.pending_txids, [draft.tx_id])
    const mined = await e.chainSnapshot(urls.controller, '/confirm-l1')
    assert.ok(mined.height > stable.height && mined.confirmed_txids.includes(draft.tx_id) && !mined.pending_txids.includes(draft.tx_id))
    await checked(async () => {
      const response = await esplora('tx/' + draft.tx_id + '/status')
      if (!response.ok) return false
      const chain = await response.json()
      return chain.confirmed === true && chain.block_hash === mined.hash && chain.block_height === mined.height
    })
    const hex = await esplora('tx/' + draft.tx_id + '/hex')
    assert.ok(hex.ok)
    const tx = Transaction.fromHex((await hex.text()).trim())
    const inputs = tx.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index).sort()
    const sum = [...facts.values()].reduce((n, sats) => n + BigInt(sats), 0n)
    assert.ok(tx.getId() === draft.tx_id && tx.ins.every(input => input.witness.length > 0) &&
      sum - tx.outs.reduce((n, out) => n + BigInt(out.value), 0n) === BigInt(draft.fee_sats))
    exact(inputs, [...facts.keys()].sort())
    const vouts = tx.outs.flatMap((out, i) => out.script.toString('hex') === target.script && out.value > 0 ? [i] : [])
    if (item.receiverSeal) {
      // A Blinded Invoice credits the receiver's original UTXO, not an output
      // of this witness. Preserve the original seal while proving sender spend.
      assert.ok(vouts.length === 0 && !inputs.includes(item.receiverSeal) &&
        !item.receiverSeal.startsWith(draft.tx_id + ':') && await blindSealSats(item.receiverSeal) === item.sealSats)
      proof.originalBlindSealNotSpent = true
    } else assert.ok(vouts.length === 1 && (item.vout === undefined || vouts[0] === item.vout))
    if (item.sendsAll) {
      const bitcoinChange = tx.outs.filter(out => out.script.toString('hex') === pair.sender.pk_script)
      assert.ok(bitcoinChange.length === 1 && bitcoinChange[0].value > 0)
      proof.bitcoinChangeSats = Number(bitcoinChange[0].value)
      assert.ok(Number.isSafeInteger(proof.bitcoinChangeSats))
    } else assert.equal(tx.outs[+change.split(':')[1]]?.script.toString('hex'), pair.sender.pk_script)
    const credited = item.receiverSeal ?? draft.tx_id + ':' + vouts[0]
    assert.ok(credited !== change)
    if (item.official) {
      await item.official.accept(draft.tx_id, credited)
      proof.officialCliAcceptedOriginal = true
    }
    await checked(async () => {
      const a = await view(from), b = await view(to)
      const aa = e.localAssetLocks(a, asset), bb = item.official ? [] : e.localAssetLocks(b, asset)
      const senderHolding = item.sendsAll && !a.assets.some(row => row.asset === asset.asset && row.contract_id === asset.contract_id)
        ? ['0', '0'] : e.safeHoldings(a, asset)
      return e.record(a, 'transfers', draft.id).status === 'completed' &&
        (item.official || e.record(b, 'receives', request.id).status === 'completed') &&
        (item.sendsAll ? aa.length === 0 : aa.length === 1 && aa[0].outpoint === change) &&
        (item.official || bb.length === 1 && bb[0].outpoint === credited) &&
        [...aa, ...bb].every(lock => !lock.damaged && !lock.verification_pending) &&
        JSON.stringify(senderHolding) === JSON.stringify([String(100 - Number(item.amount)), '0']) &&
        (Boolean(item.official) || JSON.stringify(e.safeHoldings(b, asset)) === JSON.stringify([item.amount, '0']))
    })
  }
  const traces = { rows: [], bad: false }
  const traceClean = () => {
    if (traces.bad || traces.rows.some(r => r.imported)) throw result('RGB_MANUAL_COLD_UNVERIFIED')
  }
  const readTrace = message => {
    const line = message.text()
    if (!line.startsWith('SAT20_PWA_MANUAL_COLD')) return
    const notice = /^SAT20_PWA_MANUAL_COLD (aligned|applied|no-backup|other) (true|false) (true|false) (true|false)$/.exec(line)
    const projected = /^SAT20_PWA_MANUAL_COLD view (true|false) (true|false) (true|false)$/.exec(line)
    if (traces.rows.length >= 512 || (!notice && !projected)) { traces.bad = true; return }
    if (notice) traces.rows.push({ event: notice[1], await: notice[2] === 'true', exact: notice[3] === 'true', imported: notice[4] === 'true' })
    else traces.rows.push({ event: 'view', await: projected[1] === 'true', imported: projected[2] === 'true',
      forkHeld: projected[3] === 'true' })
  }
  const reopen = async (page, firstId, pin, afterClose) => {
    const ctx = page.context(), old = await page.evaluate(() => performance.timeOrigin)
    await page.close()
    assert.equal(ctx.pages().length, 0, 'cold open requires no old document')
    if (afterClose) await afterClose()
    let listen
    if (pin) {
      listen = reported => reported.on('console', readTrace)
      ctx.on('page', listen)
    }
    try {
      const next = await t.device(ctx, true, pin ? { content:
        `if (location.origin === ${JSON.stringify(firstId.origin)}) Object.defineProperty(window, "__SAT20_E2E_MANUAL_COLD_PIN__", { value: Object.freeze(${JSON.stringify(pin)}) })`
      } : undefined)
      assert.ok(page.isClosed() && next !== page && next.context() === ctx &&
        await next.evaluate(old => performance.timeOrigin !== old, old))
      await noServiceWorker(next)
      const password = next.locator('form input[type=password]')
      const submit = next.locator('form button[type=submit]')
      await expect(password).toBeVisible()
      await password.fill(pair.sender.password)
      await expect(submit).toBeEnabled()
      const answer = await observe(next, 'unlockWallet', () => submit.click(), null)
      assert.equal(answer.code, 0, 'true unlock must reopen the original wallet')
      await expect.poll(() => new URL(next.url()).hash, wait).toBe('#/wallet')
      exact(await identity(next), firstId.wallet)
      await chooseRGB(next)
      return next
    } finally { if (listen) ctx.off('page', listen) }
  }
  const known = new Set()
  try {
    from = await open(pair.sender); to = await open(pair.receiver)
    assert.notEqual(from.context(), to.context())
    const firstId = { wallet: await identity(from), origin: new URL(from.url()).origin }
    const initialAccount = await account(from)
    const selected = await catalog(from)
    assert.ok(cold.backupReady(initialAccount) && initialAccount.account_id && selected.current_wallet_id === firstId.wallet[1] &&
      selected.current_account_index === 0)
    revision = cold.blindScopeRevision(from.context(), [fixture.config.IndexerL2, fixture.config.SlaveIndexerL2], initialAccount.account_id)
    const save = async (previous = 0, observed = revision.latest) => {
      let pinned
      await checked(async () => {
        const candidate = observed()
        if (!candidate || candidate.seq <= previous || !cold.backupReady(await account(from)) ||
            !await revision.matches(candidate)) return false
        pinned = candidate
        return true
      })
      assert.ok(Number.isSafeInteger(pinned.seq) && pinned.seq > previous && txid.test(pinned.etag))
      return pinned
    }
    phase = 'prepare-originals'
    const manual = await issuePair('manual', 'MCOLD', full ? '100' : officialCase ? '3' : '17', 'manual')
    const proxy = which ? await issuePair('proxy', 'MCMIX', '13', 'proxy') : null
    const extra = await issuePair('independent', 'MCFREE', '9', 'manual')
    step = 'separate-confirmed-carriers'
    const cohort = proxy ? [manual, proxy] : [manual]
    assert.equal(new Set([...cohort, extra].map(item => item.asset.contract_id)).size, cohort.length + 1)
    assert.equal(new Set([...cohort, extra].map(item => item.primary)).size, cohort.length + 1)
    const extraSats = await inputFact(extra.primary)
    step = 'baseline-confirmed-signed-revision'
    let prior = await save()
    // Issuance already mined and checked; only the selected intents may publish now.
    traffic = cold.watchTraffic(from.context(), to.context(), urls, undefined, known)
    revision.stage('prepare-transfer')
    const manualForm = await prepareOne(manual)
    manual.file = await manualDownload(manualForm, manual.draft.id, manual.official ? '.rgb' : '.asc')
    step = 'manual-close-before-backup'
    await close(manualForm)
    step = 'manual-confirmed-signed-revision'
    let pinned = await save(prior.seq, revision.prepared)
    if (proxy) {
      const proxyForm = await prepareOne(proxy)
      step = 'proxy-prepared-signed-revision'
      prior = await save(pinned.seq)
      revision.stage('relay-confirm')
      step = 'proxy-original-relay'
      await relayed(proxy, proxyForm)
      step = 'proxy-relayed-signed-revision'
      pinned = await save(prior.seq, revision.relayed)
    }
    step = 'no-overlap-original-inputs'
    assert.ok(cohort.every(item => !item.facts.has(extra.primary)) &&
      (!proxy || [...proxy.facts.keys()].every(point => !manual.facts.has(point))))
    const writes = revision.generation()
    step = 'canonical-existing-checkpoint'
    let forkTip
    if (shallowFork) {
      await quiet()
      forkTip = await e.chainSnapshot(urls.controller, '/confirm-l1')
      assert.ok(forkTip.pending_txids.length === 0)
    }
    const checkpoint = await cold.waitNaturalBlindCheckpoint(async () => {
      const saved = await cold.readBlindCheckpoint(from, selected)
      if (!forkTip || saved?.tip.height === forkTip.height && saved.tip.hash === forkTip.hash) return saved
      return null
    }, shallowFork ? 45_000 : undefined)
    if (checkpoint === null) throw notHit()
    step = 'quiet-chain-original-locks'
    let before = await quiet()
    await cold.assertCanonicalBlindCheckpoint(checkpoint, before, urls.esplora)
    await assertHeld(cohort, before)
    assert.ok(await revision.matches(pinned) && revision.generation() === writes)
    if (shallowFork) {
      assert.equal(before.hash, forkTip.hash)
      for (const point of [extra.primary, ...manual.facts.keys()]) await inputFact(point, before.height - 1)
      assert.equal(await blindSealSats(manual.receiverSeal, before.height - 1), manual.sealSats)
      proof.ownedOldCheckpoint = true
    }
    phase = 'same-signed-aligned'
    revision.stage('cold')
    from = await reopen(from, firstId, { account: initialAccount.account_id, wallet: firstId.wallet[1],
      seq: String(pinned.seq), etag: pinned.etag }, shallowFork ? async () => {
      const old = before
      step = 'request-owned-empty-block-replacement'
      const reply = await fetch(new URL('/manual-cold-shallow-fork', urls.controller), {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, redirect: 'error',
        body: JSON.stringify({ height: old.height, hash: old.hash }), signal: AbortSignal.timeout(30_000),
      })
      assert.ok(reply.ok, 'owned Core must replace exactly one empty block')
      const next = await reply.json()
      assert.ok(next.height === old.height && txid.test(next.hash) && old.hash !== next.hash &&
        next.parent === checkpoint.blocks.at(-2)?.hash)
      proof.coreReplacedOneBlock = true
      step = 'wait-indexers-at-replacement'
      const row = fixture.config.IndexerL1
      assert.equal(String(row.Proxy).replace(/^\/+|\/+$/g, ''), 'btc/regtest')
      const indexer = e.ownedURL(row.Scheme + '://' + row.Host)
      const get = async path => {
        const response = await fetch(new URL('/btc/regtest' + path, indexer),
          { redirect: 'error', signal: AbortSignal.timeout(5000) })
        return response.ok ? response.json() : null
      }
      await checked(async () => {
        const tip = await chain()
        const electrs = await esplora('blocks/tip/hash')
        const [height, hash] = await Promise.all([get('/bestheight'), get('/btc/block/blockhash/' + next.height)])
        if (!(tip.height === next.height && tip.hash === next.hash && tip.pending_txids.length === 0 &&
              electrs.ok && (await electrs.text()).trim() === next.hash &&
              height?.code === 0 && height.data?.height === next.height &&
              hash?.code === 0 && hash.data === next.hash)) return false
        before = tip
        return true
      })
      for (const point of [extra.primary, ...manual.facts.keys()]) await inputFact(point, next.height - 1)
      assert.equal(await blindSealSats(manual.receiverSeal, next.height - 1), manual.sealSats)
      proof.realShallowForkBeforeReopen = true
      step = 'reopen-original-same-revision'
    } : undefined)
    const notices = () => traces.rows.filter(r => r.event !== 'view')
    await checked(async () => {
      traceClean()
      return notices().length > 0 && cold.backupReady(await account(from))
    })
    traceClean()
    const first = notices()[0]
    if (first.event !== 'aligned' || !first.await || !first.exact) throw notHit()
    const sameNoImport = async () => {
      traceClean()
      assert.ok(notices().every(row => row.event === 'aligned' && row.exact) &&
        (await account(from)).account_id === initialAccount.account_id &&
        await revision.matches(pinned) && revision.generation() === writes && revision.noColdWrite())
    }
    await sameNoImport()
    const persisted = await cold.boundedBlindCheckpointRead(() => cold.readBlindCheckpoint(from, selected), performance.now() + 5000)
    if (persisted === null) throw notHit()
    assert.ok(persisted.tip.height >= checkpoint.tip.height)
    if (!shallowFork) await cold.assertCanonicalBlindCheckpoint(persisted, before, urls.esplora)
    if (!shallowFork && (full || officialCase || blindCase)) proof.canonicalCheckpointAcrossReopen = true
    await assertHeld(cohort, before)
    assert.ok(await realCarrier(extra.asset, false) === extra.primary && await inputFact(extra.primary) === extraSats)
    proof.sameSignedAligned = true
    proof.firstColdOpenNoImport = true
    proof.originalVisibleLocks = true

    phase = 'independent-confirmed-asset'
    const eligibility = async () => {
      const start = traces.rows.length
      const v = await view(from)
      await checked(() => traces.rows.slice(start).some(r => r.event === 'view'),
        { timeout: 5000, intervals: [100, 300, 800] })
      traceClean()
      const measured = traces.rows.slice(start).filter(r => r.event === 'view')
      const row = v.assets.filter(a => a.asset === extra.asset.asset && a.contract_id === extra.asset.contract_id)
      assert.ok(row.length === 1 && [row[0].available, row[0].pending].every(n => /^(0|[1-9][0-9]*)$/.test(n)) &&
        BigInt(row[0].available) + BigInt(row[0].pending) === 100n)
      const control = button(card(btc(from), extra.asset), tr.invoiceMode)
      assert.ok(await control.count() === 1 && await control.isVisible())
      return { writable: v.can_write === true && row[0].can_send === true && row[0].available === '100' &&
            row[0].pending === '0' && await control.isEnabled(),
        held: v.can_write === true && (shallowFork ? measured.every(r => r.forkHeld) :
          measured.every(r => r.await)) && row[0].can_send === false &&
            row[0].available === '0' && row[0].pending === '100' && await control.isDisabled() }
    }
    try { await checked(async () => (await eligibility()).writable, { ...wait, timeout: 35000 }) }
    catch {
      if (!(await eligibility()).held) throw result('RGB_MANUAL_COLD_UNVERIFIED')
      await sameNoImport()
      await assertHeld(cohort, before)
      proof.independentControlReadOnly = true
      if (shallowFork) {
        const stuck = await cold.readBlindCheckpoint(from, selected)
        assert.ok(stuck?.tip.height === checkpoint.tip.height && stuck.tip.hash === checkpoint.tip.hash)
        proof.oldCheckpointRetainedOnReplacement = true
        throw result('RGB_MANUAL_COLD_REPRODUCED')
      }
      phase = 'original-valid-receipt'
      step = 'original-real-receipt'
      const receipt = await manualReceipt(manual)
      proof.validReceiptCreated = true
      const task = originalTask(manual)
      const continueButton = button(task, tr.retryTask)
      const count = await task.count()
      assert.ok(count <= 1)
      if (count === 1 && await continueButton.count() === 1 && await continueButton.isVisible() && await continueButton.isEnabled()) {
        step = 'original-ui-receipt-refusal'
        const form = await resumeManual(manual)
        const refusal = await confirmManual(manual, form, receipt)
        const alert = form.getByRole('alert')
        await expect(alert).toBeVisible()
        if (refusal.code === 0 || !['RGB carrier verification must finish after the Bitcoin reorganization',
          'RGB carriers have not passed startup verification'].includes(refusal.msg)) throw result('RGB_MANUAL_COLD_UNVERIFIED')
        proof.validReceiptRefusedByStartupGuard = true
        // The modal hides the wallet behind it. Close this saved transfer
        // through its normal footer, never through the cancel action.
        step = 'post-refusal-close-dialog'
        const footerClose = button(form.locator('div.sticky.bottom-0'), tr.close)
        await expect(footerClose).toHaveCount(1)
        await footerClose.click()
        await expect(form).not.toBeVisible()
        await expect(btc(from)).toBeVisible()
      } else {
        // The scoped Blinded regression requires an actual submission and
        // explicit startup refusal; a missing Continue never qualifies.
        if (blindCase) throw result('RGB_MANUAL_COLD_UNVERIFIED')
        // Missing Continue alone is not evidence. Require again the independently
        // observable exact 100 units unavailable at the actual AwaitAccount SDK gate.
        proof.originalContinuationNotAttempted = true
      }
      step = 'post-refusal-eligibility'
      assert.ok((await eligibility()).held)
      // A true receipt may have been recorded locally, but not sent or unlocked.
      step = 'post-refusal-reservations'
      await assertHeld(cohort, before)
      proof.noImportAtFailure = true
      step = 'post-refusal-proved'
      throw result('RGB_MANUAL_COLD_REPRODUCED')
    }

    await sameNoImport()
    if (shallowFork) {
      const recovered = await cold.readBlindCheckpoint(from, selected)
      assert.ok(recovered?.tip.height === before.height && recovered.tip.hash === before.hash)
      await cold.assertCanonicalBlindCheckpoint(recovered, before, urls.esplora)
      proof.replacementCheckpointVerified = true
      proof.canonicalCheckpointAcrossReopen = true
    }
    phase = 'independent-original-send'
    const extraForm = await prepareOne(extra)
    assert.ok(!cohort.some(item => item.draft.tx_id === extra.draft.tx_id ||
      [...extra.facts.keys()].some(point => item.facts.has(point))))
    extra.file = await manualDownload(extraForm, extra.draft.id)
    step = 'independent-valid-receipt'
    const extraReceipt = await manualReceipt(extra)
    await assertHeld(cohort, before)
    const extraTx = await confirmManual(extra, extraForm, extraReceipt)
    assert.ok(extraTx.code === 0 && belongs(extraTx.data, extra.draft))
    step = 'independent-close-after-submit'
    await close(extraForm)
    await settle(extra, before)
    await assertHeld(cohort)
    proof.independentSent = true

    if (proxy) {
      phase = 'original-proxy-ack'
      const stable = await quiet()
      await button(card(btc(to), proxy.asset), locale.l1AssetsTabs.receive).click()
      const receiveForm = dialog(to, inv.title)
      await receiveForm.locator('select:has(option[value=' + JSON.stringify(proxy.request.id) + '])').selectOption(proxy.request.id)
      assert.ok(await receiveForm.getByRole('textbox', { name: inv.invoice, exact: true }).inputValue() === proxy.request.invoice)
      assert.equal(await cold.readRelay(urls.relay, 'ack.get', proxy.target.key), null)
      const checked = await observe(to, 'refreshRGB11State', () => button(receiveForm, tr.checkRequestState).click(), null)
      assert.equal(checked.code, 0, 'real Proxy recipient check refused the original delivery')
      const incoming = e.record(checked.data, 'receives', proxy.request.id)
      assert.ok(incoming.tx_id === proxy.draft.tx_id && incoming.invoice === proxy.request.invoice && incoming.amount.amount === proxy.amount)
      await expect.poll(() => traffic.decisions().some(row => row.key === proxy.target.key && row.accepted), wait).toBe(true)
      await close(receiveForm)
      await settle(proxy, stable)
      await assertHeld([manual])
      proof.proxyConfirmedOnce = true
    }
    phase = 'original-manual-receipt'
    const stable = await quiet()
    const receipt = await manualReceipt(manual)
    const form = await resumeManual(manual)
    const done = await confirmManual(manual, form, receipt)
    assert.ok(done.code === 0 && belongs(done.data, manual.draft))
    await close(form)
    await settle(manual, stable)
    if (blindCase) proof.originalBlindSealCredited = true
    proof.manualConfirmedOnce = true

    phase = 'no-replay-after-reopen'
    from = await reopen(from, firstId)
    await checked(async () => {
      const final = await view(from)
      const balance = (item) => item.sendsAll &&
        !final.assets.some(row => row.asset === item.asset.asset && row.contract_id === item.asset.contract_id)
        ? ['0', '0'] : e.safeHoldings(final, item.asset)
      return cold.backupReady(await account(from)) &&
        [...cohort, extra].every(item => {
          const [a, p] = balance(item)
          return a === String(100 - Number(item.amount)) && p === '0' &&
            e.record(final, 'transfers', item.draft.id).status === 'completed' &&
            cold.exactLocks(final, item.draft.id).length === 0 && traffic.postsFor(item.draft.tx_id) === 1
        })
    })
    await quiet()
    proof.noReplayedBroadcast = true
    return { metrics: proof }
  } catch (error) {
    const kind = error?.manualColdCode ? 'typed' : error?.code === 'ERR_ASSERTION' ? 'assertion' :
      error?.name === 'TimeoutError' ? 'timeout' : error?.matcherResult ? 'expectation' : 'other'
    console.error(JSON.stringify({ event: 'rgb-manual-cold-observation', phase,
      ...(shallowFork || ['prepare-originals', 'original-valid-receipt', 'independent-original-send'].includes(phase) ? { step, kind } : {}), proof }))
    // Never forward Playwright errors, console, raw IDs, receipts or chain payloads.
    throw result(error?.manualColdCode ?? 'RGB_MANUAL_COLD_UNVERIFIED')
  } finally {
    traffic?.stop()
    revision?.stop()
    await Promise.all(owned.map(context => context.close()))
  }
}

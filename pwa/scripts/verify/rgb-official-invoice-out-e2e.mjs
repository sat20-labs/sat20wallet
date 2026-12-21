import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { closeSync, lstatSync, mkdtempSync, openSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs'
import { basename, dirname, isAbsolute, join } from 'node:path'
import { promisify } from 'node:util'
import { Transaction } from 'bitcoinjs-lib'
import { expect } from '@playwright/test'

const run = promisify(execFile)
const releasePin = 'e613f5e67aa85b733dd40d7b2da85395250606f13bf9d95e410533e6ec2cf4ba'
const originalBaseline = 'rgb-cli-0.11.2-rc.2-original-linux'
const cleanBaseline = 'rgb-cli-0.11.2-rc.2-clean-linux'
const cleanReleasePin = 'a0a7a85894a0a6a9f9caba57615fc14b623ec27a75566a0560c13ed16922e0aa'
const officialOutStage = 'pwa-rgb-official-invoice-out'
const officialOutAcceptStage = 'pwa-rgb-official-invoice-out-accept'
const officialRoundTripStage = 'pwa-rgb-official-round-trip'
const officialBlindStage = 'pwa-rgb-official-blind-prepare'
const rgbManualOfficialStage = 'pwa-rgb-manual-cold-official'
const acceptsOfficialOut = stage => [officialOutAcceptStage, rgbManualOfficialStage, officialRoundTripStage].includes(stage)
const receiptPin = '84636ad81bdd509fc0d327cd63ed988bc708da05c2fc741f2d5ad3bc3bd485c7'
const niaPin = 'bd2c21d76ba225095b8f3e1ee8785a540a6d9cace77977439c7fbef00dee21e4'
const configFile = 'official-invoice-out.json'
const walletName = 'invoice_out'
const acceptPhases = new Set([
  'check-expired-invoice', 'prepare-original-invoice', 'prepare-reply', 'prepare-shape',
  'export', 'download', 'download-name', 'download-bytes', 'download-header',
  'cold-reopen-and-download', 'verify-original-package', 'reject-wrong-receipt',
  'sign-and-broadcast', 'confirm-on-core-and-esplora', 'accept-in-original-cli',
  'archive-summary', 'archive-row', 'archive-open', 'redownload-and-reimport',
  'return-invoice', 'return-prepare', 'return-validate', 'return-sign-and-publish', 'return-confirm', 'return-balances',
])
const digest = data => createHash('sha256').update(data).digest('hex')

function privateJSON(path) {
  const info = lstatSync(path)
  assert.ok(info.isFile() && (info.mode & 0o777) === 0o600, 'requires a mode-0600 fixture file')
  return JSON.parse(readFileSync(path, 'utf8'))
}

function pinnedInputs({ cli, schema, cliBaseline }, stage) {
  const clean = cliBaseline !== undefined
  if (stage === officialBlindStage) assert.ok(clean, 'Blind prepare requires the clean official CLI baseline')
  if (clean) {
    assert.equal(cliBaseline, cleanBaseline, 'unknown official RGB CLI baseline')
    assert.ok(acceptsOfficialOut(stage) || stage === officialBlindStage, 'clean official RGB CLI baseline is not allowed for this stage')
  }
  assert.ok(typeof cli === 'string' && isAbsolute(cli) && typeof schema === 'string' && isAbsolute(schema))
  const binary = lstatSync(cli)
  const cliSHA256 = binary.isFile() && (binary.mode & 0o111) !== 0 ? digest(readFileSync(cli)) : ''
  const pin = clean ? cleanReleasePin : releasePin
  assert.equal(cliSHA256, pin,
    clean ? 'requires the pinned clean Linux build of RGB CLI 0.11.2-rc.2'
      : 'requires the pinned original Linux release of RGB CLI 0.11.2-rc.2')
  assert.ok(lstatSync(schema).isFile() && digest(readFileSync(schema)) === niaPin, 'requires the pinned official NIA schema')
  return { inputs: clean ? { cli, schema, cliBaseline: cleanBaseline } : { cli, schema },
    cliIdentity: { cliBaseline: clean ? cleanBaseline : originalBaseline, cliSHA256 } }
}

function pinnedReceipt(path) {
  assert.ok(typeof path === 'string' && isAbsolute(path), 'requires the independent verifier absolute path')
  const binary = lstatSync(path)
  assert.ok(binary.isFile() && (binary.mode & 0o111) !== 0 && digest(readFileSync(path)) === receiptPin,
    'requires the pinned Regtest-only receipt verifier')
  return path
}

export function readOfficialOutConfig(path, stage = officialOutStage) {
  assert.ok(path, 'official CLI invoice-out requires --rgb-interop-config PRIVATE_JSON')
  const config = privateJSON(path)
  const { inputs } = pinnedInputs(config, stage)
  return acceptsOfficialOut(stage) ? { ...inputs, receiptTool: pinnedReceipt(config.receiptTool) } : inputs
}

function loopback(value) {
  const url = new URL(value)
  assert.ok(url.protocol === 'http:' && url.hostname === '127.0.0.1' && url.port && !url.username && !url.password &&
    !url.search && !url.hash, 'requires an owned loopback HTTP endpoint')
  return url
}

export function writeOfficialOutFixture(manifest, config, stage) {
  assert.ok(manifest.mode === 'local-real-regtest' && manifest.network === 'regtest' && manifest.remoteServices === false &&
    manifest.fakeL1 === false, 'requires fresh real Regtest')
  const runtime = realpathSync(manifest.paths.runtime)
  assert.equal(lstatSync(runtime).mode & 0o777, 0o700, 'requires a private runtime')
  const esplora = loopback(manifest.endpoints.esplora).href.replace(/\/$/, '')
  const inputs = config.receiptTool ? { receiptTool: pinnedReceipt(config.receiptTool) } : {}
  writeFileSync(join(runtime, configFile), JSON.stringify({ ...pinnedInputs(config, stage).inputs, ...inputs, esplora }), { mode: 0o600, flag: 'wx' })
}

async function snapshot(controller) {
  const reply = await fetch(new URL('/snapshot', controller), {
    method: 'POST', redirect: 'error', headers: { 'Content-Type': 'application/json' },
    body: '{}', signal: AbortSignal.timeout(10_000),
  })
  assert.ok(reply.ok, 'owned Core snapshot failed')
  const result = await reply.json()
  const l1 = result.l1
  assert.ok(!result.error && Number.isInteger(l1?.height) && l1.height > 0 && /^[0-9a-f]{64}$/.test(l1.hash) &&
    Array.isArray(l1.pending_txids) && Array.isArray(l1.confirmed_txids), 'requires real Core tip and transaction sets')
  return l1
}

async function fillPrivate(locator, value, message) {
  try { await locator.fill(value) }
  catch { throw new Error(message) }
}

async function openOfficialOut(fixture, issued, stage) {
  assert.ok(fixture.config.Chain === 'regtest' && fixture.realBitcoinControl, 'requires the real Regtest browser')
  const runtime = realpathSync(process.env.SAT20_REAL_REGTEST_RUNTIME)
  const configPath = fixture.officialInvoiceOutPath
  assert.ok(basename(configPath) === configFile && dirname(configPath) === runtime, 'requires the current stage fixture')
  const config = privateJSON(configPath)
  const { inputs: { cli, schema }, cliIdentity } = pinnedInputs(config, stage)
  const { esplora, receiptTool } = config
  const base = loopback(esplora).href.replace(/\/$/, '')
  const controller = loopback(fixture.control_url)
  const coreTip = await snapshot(controller)
  await expect.poll(async () => {
    const reply = await fetch(base + '/block-height/' + coreTip.height, {
      redirect: 'error', signal: AbortSignal.timeout(10_000),
    })
    return reply.ok ? (await reply.text()).trim() : ''
  }, { timeout: 120_000, message: 'Esplora and Core must observe the same non-genesis block' }).toBe(coreTip.hash)

  const blind = stage === officialBlindStage
  const returnSigner = blind || stage === officialRoundTripStage
    ? (await import('./rgb-official-invoice-return-e2e.mjs')).openReturnSigner(runtime, base) : null
  const { descriptor, script } = returnSigner ?? privateJSON(join(runtime, 'official-invoice-out-wallet.json'))
  assert.ok(/^\[[0-9a-f]{8}\/84h\/1h\/0h\]tpub[1-9A-HJ-NP-Za-km-z]+\/<0;1>\/\*$/.test(descriptor),
    'requires the new test receiver public descriptor')
  const directory = returnSigner?.directory ?? mkdtempSync(join(runtime, 'official-out-cli-'))
  const contract = join(directory, 'contract.rgb')
  const contractID = issued.asset.contract_id
  assert.match(contractID, /^rgb:[!-~]+$/)
  writeFileSync(contract, issued.contract, { mode: 0o600, flag: 'wx' })
  const opts = ['--network', 'regtest', '--no-network-prefix', '--data-dir', directory, '--esplora=' + base]
  const owner = process.env.SAT20_WORKSPACE_E2E_STAGE
  const command = async (args, useWallet = true) => {
    const argv = useWallet ? [...opts, '--wallet', returnSigner?.walletName ?? walletName, ...args] : [...opts, ...args]
    const result = await run(cli, argv, {
      cwd: directory, env: owner ? { SAT20_WORKSPACE_E2E_STAGE: owner } : {},
      timeout: 120_000, killSignal: 'SIGKILL', maxBuffer: 1024 * 1024,
    }).catch(() => null)
    assert.ok(result, 'original RGB CLI command failed')
    return result.stdout
  }
  if (!returnSigner) await command(['--wpkh', descriptor, 'create', walletName], false)
  await command(['import', schema])
  await command(['import', contract])
  const invoiceArgs = ['--assignment-name', 'assetOwner', '--amount', '300', contractID]
  if (blind) {
    const { signerRPC, fundAddress } = returnSigner
    const coins = await signerRPC('listunspent', [1, 9999999, [fundAddress]])
    assert.ok(coins.length === 1 && coins[0].confirmations > 0 && coins[0].spendable && coins[0].solvable &&
      Math.round(coins[0].amount * 100_000_000) === 100_000, 'Blind invoice requires one confirmed, funded CLI output')
  }
  const stdout = await command(blind ? ['--sync', 'invoice', ...invoiceArgs] : ['invoice', '--address-based', ...invoiceArgs])
  const line = /^(rgb:[!-~]+)\n\n(?![\s\S])/.exec(stdout)
  assert.ok(line, 'expected exactly one ASCII RGB invoice followed by two line feeds')
  const invoice = line[1]
  const evidencePath = join(runtime, 'official-invoice-out-evidence.json')
  return { base, controller, command, contractID, descriptor, directory, invoice, receiptTool, evidencePath, script, returnSigner, cliIdentity }
}

async function readOfficialWallet(ui, sender, asset, contractID) {
  const state = await ui.view(sender)
  const holding = state.assets.find(item => item.asset === asset.asset && item.contract_id === contractID)
  return {
    holding: [holding?.available, holding?.pending],
    transfers: (state.transfers || []).map(row => JSON.stringify([row.id, row.status, row.tx_id])).sort(),
    locks: (state.locks || []).map(row => JSON.stringify([row.outpoint, row.scope, row.chain, row.verification_pending])).sort(),
  }
}

export async function runOfficialBlindPrepare(fixture, sender, issued, ui) {
  const cli = await openOfficialOut(fixture, issued, officialBlindStage)
  const { base, controller, contractID, directory, invoice, evidencePath } = cli
  const hasExpiry = new URL(invoice).searchParams.has('expiry')
  assert.equal(hasExpiry, false, 'the original CLI invoice must have no expiry')
  const readWallet = () => readOfficialWallet(ui, sender, issued.asset, contractID)
  const before = await readWallet()
  assert.deepEqual(before.holding, ['100', '0'], 'start with the issued, spendable NIA balance')
  const chainBefore = await snapshot(controller)
  await ui.button(ui.card(sender, issued.asset), ui.labels.invoiceMode).click()
  let form = ui.dialog(sender, ui.labels.sendTitle)
  const exportBinary = async () => {
    const files = await ui.observe(sender, 'exportRGB11Transfer', () => ui.button(form, ui.labels.downloadConsignment).click())
    const binary = files.filter(item => item.recipient_index === 0 && item.file.name.endsWith('.rgb'))
    assert.equal(binary.length, 1, 'the Blind send must export one native recipient proof')
    return Buffer.from(binary[0].file.data, 'base64')
  }
  await fillPrivate(form.locator('textarea'), invoice, 'could not fill the original Blind invoice')
  const { code, data: prepared } = await ui.observe(sender, 'prepareRGB11Transfer', () => ui.button(form, ui.labels.prepare).click(), null)
  const submitted = await sender.evaluate(() => JSON.parse(window.__rgbPageArgs[0]).invoices)
  assert.ok(submitted?.length === 1 && submitted[0] === invoice, 'the browser must submit the exact CLI invoice unchanged')
  assert.equal(code, 0, 'the original no-expiry Blind invoice must prepare normally')
  assert.ok(prepared?.id && /^[0-9a-f]{64}$/.test(prepared.tx_id) && prepared.status === 'awaiting_receipts' &&
    prepared.can_export && prepared.needs_receipts && prepared.recipients.length === 1 &&
    prepared.recipients[0].destination === invoice && prepared.recipients[0].amount.asset === issued.asset.asset &&
    prepared.recipients[0].amount.amount === '3' && prepared.recipients[0].amount.precision === 2,
  'must persist the exact CLI invoice and its 3 NIA transfer')
  const proof = await exportBinary()
  const proofPath = join(directory, 'recipient-transfer.rgb')
  writeFileSync(proofPath, proof, { mode: 0o600, flag: 'wx' })
  writeFileSync(evidencePath, JSON.stringify({ contractID, invoice, proofPath, proofHash: digest(proof) }), { mode: 0o600, flag: 'wx' })
  const after = await readWallet()
  const task = JSON.stringify([prepared.id, 'awaiting_receipts', prepared.tx_id])
  assert.ok(JSON.stringify(after.transfers) === JSON.stringify([...before.transfers, task].sort()),
    'prepare must add exactly one pending task')
  await ui.close(form)
  await ui.coldReopen(sender)
  const saved = (await ui.view(sender)).transfers.find(row => row.id === prepared.id)
  assert.ok(saved?.tx_id === prepared.tx_id && saved.status === 'awaiting_receipts' && saved.needs_receipts &&
    saved.recipients.length === 1 && saved.recipients[0].destination === invoice,
  'the fresh runtime must restore the same Blind transfer and unmodified invoice')
  const pending = sender.locator('div.rounded.border.border-zinc-700').filter({ has: sender.getByText(prepared.id, { exact: true }) })
  await ui.button(pending, ui.labels.retryTask).click()
  form = ui.dialog(sender, ui.labels.sendTitle)
  await form.getByText(ui.labels.transferDetails, { exact: true }).click()
  assert.ok((await exportBinary()).equals(proof), 'cold reopen must export the same binary proof')
  await expect(ui.button(form, ui.invoiceLabels.confirmAndBroadcast)).toBeDisabled()
  await ui.close(form)
  const chainAfter = await snapshot(controller)
  assert.ok(JSON.stringify(chainAfter) === JSON.stringify(chainBefore), 'prepare and cold reopen must leave Bitcoin unchanged')
  const chainLookup = await fetch(base + '/tx/' + prepared.tx_id, { redirect: 'error', signal: AbortSignal.timeout(10_000) })
  assert.equal(chainLookup.status, 404, 'Esplora must not have the unpublished Blind transaction')
  const metrics = { ...cli.cliIdentity, hasExpiry, preparedCode: code,
    savedTransferBefore: before.transfers.length, savedTransferAfter: after.transfers.length,
    sameProfileColdReopen: true, sameOriginalProof: true, receiptRequired: true,
    bitcoinUnchanged: true, interoperabilityPassed: false }
  console.log(JSON.stringify({ event: 'official-blind-prepare-observed', ...metrics }))
  return { metrics }
}

export async function runOfficialOut(fixture, sender, issued, ui, accept, roundTrip) {
  const stage = roundTrip ? officialRoundTripStage : accept ? officialOutAcceptStage : officialOutStage
  const cli = await openOfficialOut(fixture, issued, stage)
  const { controller, contractID, invoice, evidencePath } = cli
  const readWallet = () => readOfficialWallet(ui, sender, issued.asset, contractID)
  const before = await readWallet()
  assert.deepEqual(before.holding, ['100', '0'], 'must start with an issued spendable NIA balance')
  if (accept) {
    let latest = 'check-expired-invoice'
    const phase = name => {
      if (!acceptPhases.has(name)) throw new Error('unknown official invoice-out phase')
      latest = name
      console.log(JSON.stringify({ event: 'official-invoice-out-phase', phase: latest }))
    }
    try {
      return await acceptOfficialOut(sender, issued.asset, ui,
        { ...cli, readWallet }, phase)
    } catch {
      console.error(JSON.stringify({ event: 'official-invoice-out-failure', phase: latest,
        error_code: 'OFFICIAL_INVOICE_OUT_CASE_FAILED' }))
      throw new Error('official CLI invoice-out acceptance failed')
    }
  }
  writeFileSync(evidencePath, JSON.stringify({ contractID, invoice }), { mode: 0o600, flag: 'wx' })
  const chainBefore = await snapshot(controller)
  await ui.button(ui.card(sender, issued.asset), ui.labels.invoiceMode).click()
  const form = ui.dialog(sender, ui.labels.sendTitle)
  await fillPrivate(form.locator('textarea'), invoice, 'could not fill the invoice textarea')
  const result = await ui.observe(sender, 'prepareRGB11Transfer', () => ui.button(form, ui.labels.prepare).click(), null)
  const submitted = await sender.evaluate(() => JSON.parse(window.__rgbPageArgs[0]).invoices)
  assert.ok(submitted?.length === 1 && submitted[0] === invoice, 'browser must submit the exact official invoice')
  assert.ok(result.code === -1 && result.msg === 'invalid RGB11 invoice', 'Prepare must report the present SDK invoice rejection')
  await expect(form.getByRole('alert')).toBeVisible()
  await ui.close(form)
  assert.ok(JSON.stringify(await readWallet()) === JSON.stringify(before), 'rejecting the invoice must not persist a transfer or change locks')
  const chainAfter = await snapshot(controller)
  assert.ok(JSON.stringify(chainAfter) === JSON.stringify(chainBefore), 'rejecting the invoice must not add a pending or confirmed Bitcoin transaction')
  return { metrics: { ...cli.cliIdentity, officialNoExpiryRejected: true, pendingTransferCreated: false,
    bitcoinBroadcast: false, interoperabilityPassed: false } }
}

async function originalOfficialReceipt(cli, proof, txid, chainBefore, evidencePath) {
  const { base, contractID, descriptor, directory, invoice, receiptTool } = cli
  const invoicePath = join(directory, 'recipient-invoice.txt')
  const descriptorPath = join(directory, 'recipient-descriptor.txt')
  const proofPath = join(directory, 'recipient-transfer.rgb')
  writeFileSync(descriptorPath, 'wpkh(' + descriptor + ')', { mode: 0o600, flag: 'wx' })
  writeFileSync(proofPath, proof, { mode: 0o600, flag: 'wx' })
  if (evidencePath) writeFileSync(evidencePath, JSON.stringify({ contractID, proofPath, proofHash: digest(proof) }),
    { mode: 0o600, flag: 'wx' })
  const owner = process.env.SAT20_WORKSPACE_E2E_STAGE
  const invoiceFD = openSync(invoicePath, 'wx', 0o600)
  let verified
  try {
    try { writeFileSync(invoiceFD, invoice) }
    finally { closeSync(invoiceFD) }
    verified = await run(pinnedReceipt(receiptTool), ['regtest-receipt', '--network', 'regtest', '--esplora', base,
      '--anchor', chainBefore.height + ':' + chainBefore.hash, '--invoice', invoicePath,
      '--descriptor', descriptorPath, proofPath], {
      cwd: directory, env: owner ? { SAT20_WORKSPACE_E2E_STAGE: owner } : {},
      timeout: 120_000, killSignal: 'SIGKILL', maxBuffer: 1024 * 1024,
    }).catch(() => null)
  } finally {
    rmSync(invoicePath, { force: true })
  }
  assert.ok(verified, 'the pinned independent verifier must validate the original unpublished consignment')
  const receipt = JSON.parse(verified.stdout)
  const outpoint = receipt.recipient_outpoint
  assert.ok(receipt.version === 1 && receipt.stage === 'validated-awaiting-broadcast' &&
    receipt.witness_txid === txid && typeof outpoint === 'string' && outpoint.startsWith(txid + ':') &&
    /^(0|[1-9][0-9]*)$/.test(outpoint.slice(65)) && receipt.contract_id === contractID &&
    receipt.schema_id === 'rgb:sch:RWhwUfTMpuP2Zfx1~j4nswCANGeJrYOqDcKelaMV4zU#remote-digital-pegasus' &&
    /^rgb:csg:/.test(receipt.transfer_id) && receipt.consignment_hash === digest(proof) && receipt.invoice_hash === digest(invoice) &&
    receipt.amount_raw === '300' && receipt.precision === 2, 'receipt must bind the exact official invoice, proof and Bitcoin witness')
  return { text: verified.stdout, receipt, outpoint, proofPath }
}

async function assertOfficialHolding(command, contractID, txid, outpoint) {
    const state = await command(['--sync', 'state', contractID])
    const parts = state.split('\nOwned:\n')
    const rows = parts.length === 2 ? [...parts[1].matchAll(/^\s*(\d+)\t([0-9a-f]{64}:\d+)\t/gm)] : []
    assert.ok(rows.length === 1 && rows[0][1] === '300' && rows[0][2] === outpoint, 'official CLI must own exactly 3 on the exact output')
    const history = await command(['history', contractID])
    const received = history.split('\n').map(row => row.split('\t').map(cell => cell.trim())).filter(row => row[0] === 'received')
    assert.ok(received.length === 1 && received[0][1] === '300' && received[0][2] === outpoint &&
      received[0][3].startsWith(txid + ' ('), 'official CLI history must show one receipt of 3 at the exact witness')
}

export async function openOfficialColdRecipient(fixture, issued) {
  const cli = await openOfficialOut(fixture, issued, rgbManualOfficialStage)
  assert.ok(/^0014[0-9a-f]{40}$/.test(cli.script) && cli.invoice.endsWith('?assignment_name=assetOwner') &&
    !new URL(cli.invoice).searchParams.has('expiry'), 'requires the exact original no-expiry Witness invoice')
  let verified
  return {
    invoice: cli.invoice,
    script: cli.script,
    cliIdentity: cli.cliIdentity,
    async receipt(raw, txid) {
      assert.equal(verified, undefined, 'one original pre-broadcast receipt only')
      const proof = Buffer.from(raw, 'base64')
      assert.ok(proof.length > 7 && proof.subarray(0, 7).equals(Buffer.from('52474200544652', 'hex')))
      const chainBefore = await snapshot(cli.controller)
      assert.ok(chainBefore.pending_txids.length === 0 && !chainBefore.confirmed_txids.includes(txid))
      verified = { txid, ...await originalOfficialReceipt(cli, proof, txid, chainBefore) }
      return { receipt: verified.text, outpoint: verified.outpoint }
    },
    async accept(txid, outpoint) {
      assert.ok(verified?.txid === txid && verified.outpoint === outpoint)
      const chain = await snapshot(cli.controller)
      assert.ok(chain.confirmed_txids.includes(txid) && !chain.pending_txids.includes(txid))
      await cli.command(['accept', verified.proofPath])
      await assertOfficialHolding(cli.command, cli.contractID, txid, outpoint)
    },
  }
}

async function confirmOfficialTx(cli, txid, chainBefore, outpoint) {
  const { base, controller } = cli
  const http = path => fetch(base + '/' + path, { redirect: 'error', signal: AbortSignal.timeout(10_000) })
  const pendingCore = await snapshot(controller)
  assert.ok(!pendingCore.confirmed_txids.includes(txid) &&
    pendingCore.pending_txids.filter(id => !chainBefore.pending_txids.includes(id)).join() === txid,
  'the real Core must have exactly the intended new pending transaction')
  const result = await fetch(new URL('/confirm-l1', controller), {
    method: 'POST', redirect: 'error', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ wait_anchors: false, empty_blocks: 1 }), signal: AbortSignal.timeout(240_000),
  })
  assert.ok(result.ok, 'the original Bitcoin controller must confirm the exact transaction')
  const mined = await result.json()
  assert.ok(!mined.error && mined.l1.height === pendingCore.height + 1 && !mined.l1.pending_txids.includes(txid) &&
    mined.l1.confirmed_txids.filter(id => !chainBefore.confirmed_txids.includes(id)).join() === txid,
  'Core must confirm exactly the intended transaction in the new block')
  await expect.poll(async () => {
    const response = await http('tx/' + txid + '/status')
    if (!response.ok) return null
    const status = await response.json()
    return [status.confirmed, status.block_height, status.block_hash]
  }, { timeout: 120_000 }).toEqual([true, mined.l1.height, mined.l1.hash])
  assert.equal((await (await http('block-height/' + mined.l1.height)).text()).trim(), mined.l1.hash)
  const raw = await http('tx/' + txid + '/hex')
  assert.ok(raw.ok, 'Esplora must return the signed transaction')
  const signed = Transaction.fromHex((await raw.text()).trim())
  assert.ok(signed.getId() === txid && signed.ins.every(input => input.witness.length > 0) &&
    signed.outs[Number(outpoint.slice(65))]?.value > 0, 'the confirmed transaction must have complete input witnesses and the recipient output')
  return { chain: mined.l1, signed }
}

async function acceptOfficialOut(sender, asset, ui, cli, phase) {
  const { base, controller, command, contractID, directory, invoice, readWallet, evidencePath } = cli
  const http = path => fetch(base + '/' + path, { redirect: 'error', signal: AbortSignal.timeout(10_000) })
  phase('check-expired-invoice')
  let form
  const open = async () => {
    await ui.button(ui.card(sender, asset), ui.labels.invoiceMode).click()
    form = ui.dialog(sender, ui.labels.sendTitle)
  }
  const prepare = async text => {
    await fillPrivate(form.locator('textarea'), text, 'could not fill the invoice textarea')
    const result = await ui.observe(sender, 'prepareRGB11Transfer', () => ui.button(form, ui.labels.prepare).click(), null)
    const submitted = await sender.evaluate(() => JSON.parse(window.__rgbPageArgs[0]).invoices)
    assert.ok(submitted?.length === 1 && submitted[0] === text, 'must submit the selected invoice text unchanged')
    return result
  }
  const exportBinary = async () => {
    phase('export')
    const files = await ui.observe(sender, 'exportRGB11Transfer', () => ui.button(form, ui.labels.downloadConsignment).click())
    const binary = files.filter(item => item.recipient_index === 0 && item.file.name.endsWith('.rgb'))
    assert.equal(binary.length, 1, 'a single recipient needs one native binary proof')
    const downloadLabel = ui.labels.downloadRecipientFile.replace('{number}', '1').replace('{extension}', '.rgb')
    phase('download')
    const [download] = await Promise.all([
      sender.waitForEvent('download'),
      ui.button(form, downloadLabel).click(),
    ])
    let raw
    try {
      phase('download-name')
      // Match the filename assigned to the download link by utils/fileSave.ts.
      const expectedName = binary[0].file.name.replace(/[<>:"/\\|?*\u0000-\u001f]/g, '-')
      assert.ok(download.suggestedFilename() === expectedName, 'the browser must download the selected binary proof')
      phase('download-bytes')
      raw = readFileSync(await download.path())
    } finally { await download.delete() }
    assert.ok(raw.equals(Buffer.from(binary[0].file.data, 'base64')), 'the downloaded proof must match the wallet export')
    phase('download-header')
    assert.ok(raw.length > 7 && raw.subarray(0, 7).equals(Buffer.from('52474200544652', 'hex')), 'requires the original RGB transfer container')
    return raw
  }
  const chainBefore = await snapshot(controller)
  const assetBefore = await readWallet()
  // A distinct negative control. The original official invoice stays untouched.
  assert.ok(invoice.endsWith('?assignment_name=assetOwner'), 'requires the official plain assetOwner invoice')
  await open()
  const expired = await prepare(invoice + '&expiry=1')
  assert.ok(expired.code === -1 && expired.msg === 'RGB11 invoice expired', 'a supplied expired timestamp must still be rejected')
  await expect.poll(async () => (await form.getByRole('alert').textContent()) === 'RGB11 invoice expired').toBe(true)
  await ui.close(form)
  assert.ok(JSON.stringify(await readWallet()) === JSON.stringify(assetBefore), 'expired invoice must not write a transfer')
  assert.ok(JSON.stringify(await snapshot(controller)) === JSON.stringify(chainBefore), 'expired invoice must not reach Bitcoin')

  phase('prepare-original-invoice')
  await open()
  phase('prepare-reply')
  const { code, data: prepared } = await prepare(invoice)
  assert.equal(code, 0, 'the supported official no-expiry invoice must prepare normally')
  phase('prepare-shape')
  assert.ok(prepared?.id && /^[0-9a-f]{64}$/.test(prepared.tx_id) && prepared.status === 'awaiting_receipts' &&
    prepared.can_confirm && prepared.can_export && prepared.needs_receipts &&
    prepared.recipients.length === 1 && prepared.recipients[0].destination === invoice &&
    prepared.recipients[0].amount.asset === asset.asset && prepared.recipients[0].amount.amount === '3' &&
    prepared.recipients[0].amount.precision === 2, 'must save one exact unsigned pending transfer')
  const txid = prepared.tx_id
  const proof = await exportBinary()
  phase('cold-reopen-and-download')
  await ui.close(form)
  await ui.coldReopen(sender)
  const saved = (await ui.view(sender)).transfers.find(item => item.id === prepared.id)
  assert.ok(saved?.tx_id === txid && saved.status === 'awaiting_receipts' && saved.needs_receipts,
    'a fresh runtime must restore the same pending transfer')
  const pending = sender.locator('div.rounded.border.border-zinc-700').filter({ has: sender.getByText(prepared.id, { exact: true }) })
  await expect(pending.getByText(ui.labels.taskReceiptHint, { exact: true })).toBeVisible()
  await ui.button(pending, ui.labels.retryTask).click()
  form = ui.dialog(sender, ui.labels.sendTitle)
  await form.getByText(ui.labels.transferDetails, { exact: true }).click()
  await expect(form.getByText(prepared.id, { exact: true })).toBeVisible()
  assert.ok((await exportBinary()).equals(proof), 'reopening must export the same binary consignment')
  assert.ok(JSON.stringify(await snapshot(controller)) === JSON.stringify(chainBefore), 'Prepare and reopen must leave Bitcoin untouched')
  assert.equal((await http('tx/' + txid)).status, 404, 'Esplora must not have the unpublished transaction')

  phase('verify-original-package')
  const { text: verifiedText, receipt, outpoint, proofPath } = await originalOfficialReceipt(cli, proof, txid, chainBefore, evidencePath)
  phase('reject-wrong-receipt')
  const broadcast = ui.button(form, ui.invoiceLabels.confirmAndBroadcast)
  await expect(broadcast).toBeDisabled()
  const receiptInput = form.locator('textarea')
  await expect(receiptInput).toHaveCount(1)
  const wrong = { ...receipt, invoice_hash: (receipt.invoice_hash[0] === '0' ? '1' : '0') + receipt.invoice_hash.slice(1) }
  await fillPrivate(receiptInput, JSON.stringify(wrong), 'could not fill the wrong-receipt textarea')
  await ui.observe(sender, 'confirmRGB11Transfer', () => broadcast.click(), false)
  await expect.poll(async () => (await form.getByRole('alert').textContent()) === ui.labels.summaryMismatch).toBe(true)
  const retry = (await ui.view(sender)).transfers.find(item => item.id === prepared.id)
  assert.ok(retry?.tx_id === txid && retry.status === 'awaiting_receipts' && retry.needs_receipts,
    'the wrong receipt must leave the same pending task')
  assert.ok((await exportBinary()).equals(proof), 'the wrong receipt must not change the exported prepared witness')
  assert.ok(JSON.stringify(await snapshot(controller)) === JSON.stringify(chainBefore), 'wrong receipt must not reach Core')
  assert.equal((await http('tx/' + txid)).status, 404, 'wrong receipt must not reach Esplora')
  phase('sign-and-broadcast')
  await fillPrivate(receiptInput, verifiedText, 'could not fill the verified-receipt textarea')
  const sent = await ui.observe(sender, 'confirmRGB11Transfer', () => broadcast.click())
  assert.ok(sent.id === prepared.id && sent.tx_id === txid && sent.status === 'pending_chain',
    'the PWA must sign and broadcast the existing exact transaction')
  await ui.close(form)
  phase('confirm-on-core-and-esplora')
  const { chain } = await confirmOfficialTx(cli, txid, chainBefore, outpoint)

  phase('accept-in-original-cli')
  await command(['accept', proofPath])
  const officialHolding = () => assertOfficialHolding(command, contractID, txid, outpoint)
  await officialHolding()

  const assets = sender.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
  await ui.observe(sender, 'refreshRGB11State', () => ui.button(assets, ui.refresh).click())
  await expect.poll(async () => {
    const state = await ui.view(sender)
    const settled = state.transfers.find(item => item.id === prepared.id)
    const holding = state.assets.find(item => item.asset === asset.asset && item.contract_id === contractID)
    return [settled?.status, settled?.tx_id, holding?.available, holding?.pending]
  }, { timeout: 120_000 }).toEqual(['completed', txid, '97', '0'])

  phase('operation-log')
  await sender.evaluate(() => { location.hash = '#/wallet/setting/operation-logs' })
  const settled = sender.locator(`details[data-transfer-id=${JSON.stringify(prepared.id)}]`)
  await expect(settled).toHaveCount(1)
  if (await settled.getAttribute('open') === null) await settled.locator('summary').click()
  await expect(settled.getByText(txid, { exact: true })).toBeVisible()
  phase('archive-open')
  await ui.button(settled, ui.labels.viewTransfer).click()
  form = ui.dialog(sender, ui.labels.sendTitle)
  await expect(form).toBeVisible()
  const reexported = await exportBinary()
  assert.ok(reexported.equals(proof), 'completed transfer must export the original recipient package')
  const settledPath = join(directory, 'settled-transfer.rgb')
  writeFileSync(settledPath, reexported, { mode: 0o600, flag: 'wx' })
  await ui.close(form)
  await sender.evaluate(() => { location.hash = '#/wallet' })
  await ui.button(sender, 'RGB').click()
  phase('redownload-and-reimport')
  await command(['accept', settledPath])
  await officialHolding()
  assert.deepEqual((await readWallet()).holding, ['97', '0'])
  assert.deepEqual(await snapshot(controller), chain, 'same proof re-import must not broadcast or confirm anything else')

  const metrics = { ...cli.cliIdentity, issued: '100', pwaChange: '97', officialReceived: '3', expiredInvoiceRejected: true,
    sameProfileColdReopen: true, wrongReceiptDidNotBroadcast: true, sameProofReimported: true, interoperabilityPassed: true,
    bitcoinBlockHeight: chain.height, bitcoinBlockHash: chain.hash, vout: Number(outpoint.slice(65)) }
  if (!cli.returnSigner) return { metrics }
  const { runOfficialReturn } = await import('./rgb-official-invoice-return-e2e.mjs')
  const returned = await runOfficialReturn(cli, { txid, outpoint, schema: receipt.schema_id }, sender, asset, ui, phase,
    () => snapshot(controller), (returnID, before, point) => confirmOfficialTx(cli, returnID, before, point))
  return { metrics: { ...metrics, ...returned } }
}

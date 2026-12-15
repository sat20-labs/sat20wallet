import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { lstatSync, readFileSync, realpathSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { address, networks } from 'bitcoinjs-lib'
import { expect } from '@playwright/test'
import { assertOwnedState, coreRPC, inputPoint, officialReturnFixture, parsePSBT, satoshis,
  scriptAt, signOfficialPSBT, transferHeaders } from './rgb-official-invoice-e2e.mjs'

const carrier = 2000
const fee = 400
const digest = data => createHash('sha256').update(data).digest('hex')

export function openReturnSigner(runtime, base) {
  const handoff = join(runtime, officialReturnFixture)
  const info = lstatSync(handoff)
  assert.ok(info.isFile() && (info.mode & 0o777) === 0o600, 'requires the private CLI signer handoff')
  const { manifest, directory, signer, descriptor, walletName, fundAddress } = JSON.parse(readFileSync(handoff, 'utf8'))
  assert.ok(realpathSync(manifest.paths.runtime) === runtime && dirname(realpathSync(directory)) === dirname(realpathSync(signer)) &&
    dirname(dirname(signer)) === runtime && manifest.endpoints.esplora.replace(/\/$/, '') === base && walletName === 'invoice',
  'the return signer, CLI wallet and Esplora must belong to this Regtest')
  return { directory, descriptor, walletName, fundAddress, rpc: coreRPC(manifest), signerRPC: coreRPC(manifest, signer) }
}

export async function runOfficialReturn(cli, outbound, sender, asset, ui, phase, observeChain, confirm) {
  const { command, contractID, directory, returnSigner, base } = cli
  const { rpc, signerRPC, fundAddress } = returnSigner
  phase('return-invoice')
  const request = await ui.receive(sender, asset, '2')
  const chainBefore = await observeChain()
  assert.ok(chainBefore.confirmed_txids.includes(outbound.txid), 'the original CLI receipt must still be confirmed')
  const script = scriptAt(fundAddress)
  const coins = await signerRPC('listunspent', [1, 9999999, [fundAddress]])
  assert.ok(coins.length === 2 && coins.every(coin => coin.spendable && coin.solvable && coin.confirmations > 0 &&
    coin.scriptPubKey === script.toString('hex')), 'the signer must own only the confirmed RGB receipt and its dedicated fee coin')
  const funding = new Map(coins.map(coin => [`${coin.txid}:${coin.vout}`, coin]))
  assert.ok(funding.has(outbound.outpoint) && coins.some(coin => `${coin.txid}:${coin.vout}` !== outbound.outpoint &&
    satoshis(coin.amount) === 100_000), 'the exact received outpoint and its independent fee coin are required')

  phase('return-prepare')
  const proofPath = join(directory, 'return.rgb')
  const unsignedPath = join(directory, 'return-unsigned.psbt')
  await command(['--sync', 'transfer', '--sats', String(carrier), '--fee', String(fee), request.invoice, proofPath, unsignedPath])
  const official = transferHeaders(await command(['armor', proofPath]))
  assert.ok(official.contract === contractID && official.schema === outbound.schema, 'the CLI must transfer the same NIA contract')
  const proof = readFileSync(proofPath)
  const original = readFileSync(unsignedPath)
  const before = parsePSBT(original)
  const txid = before.tx.getId()
  const points = before.tx.ins.map(inputPoint)
  assert.ok(txid !== outbound.txid && new Set(points).size === points.length && points.includes(outbound.outpoint) &&
    points.every(point => funding.has(point)) && before.inputs.every(fields => [...fields.keys()].every(key => !/^(02|07|08)/.test(key))),
  'the distinct, unsigned CLI transaction must consume the exact received output and only signer-owned coins')
  const inputValue = points.reduce((sum, point) => sum + satoshis(funding.get(point).amount), 0)
  assert.equal(inputValue - before.tx.outs.reduce((sum, output) => sum + output.value, 0), fee, 'the CLI must use the requested Bitcoin fee')

  phase('return-validate')
  const prepared = await ui.receiveFile(sender, asset, request, {
    name: 'official-return.rgb', mimeType: 'application/octet-stream', buffer: proof,
  }, true)
  const receipt = JSON.parse(prepared.receipt)
  const vout = Number(receipt.recipient_outpoint?.split(':')[1])
  const output = before.tx.outs[vout]
  assert.ok(prepared.id === request.id && prepared.tx_id === txid && prepared.status === 'awaiting_confirmation' &&
    prepared.amount.asset === asset.asset && prepared.amount.amount === '2' && receipt.version === 1 &&
    receipt.stage === 'validated-awaiting-broadcast' && receipt.contract_id === contractID && receipt.schema_id === official.schema &&
    receipt.consignment_hash === digest(proof) && receipt.transfer_id === official.id && receipt.witness_txid === txid &&
    receipt.invoice_hash === digest(request.invoice) && receipt.amount_raw === '200' && receipt.precision === 2 &&
    receipt.recipient_outpoint === `${txid}:${vout}` && output?.value === carrier && output.script.length === 34 &&
    output.script[0] === 0x51 && output.script[1] === 32, 'the genuine PWA receipt must bind the exact return output and CLI proof')
  const form = ui.dialog(sender, ui.invoiceLabels.title)
  assert.deepEqual((await cli.readWallet()).holding[0], '97', 'unbroadcast return must leave the PWA spendable balance unchanged')
  assert.deepEqual(await observeChain(), chainBefore, 'the return must stay private through receipt validation')
  const found = await fetch(`${base}/tx/${txid}`, { redirect: 'error', signal: AbortSignal.timeout(10_000) })
  assert.equal(found.status, 404, 'Esplora must not see the return before signing')

  phase('return-sign-and-publish')
  const { signedBytes, witness } = await signOfficialPSBT(rpc, signerRPC, original, before, funding, script)
  assert.deepEqual(await observeChain(), chainBefore, 'only CLI publication may reach Core')
  const signedPath = join(directory, 'return-signed.psbt')
  const witnessPath = join(directory, 'return-published.tx')
  writeFileSync(signedPath, signedBytes, { mode: 0o600, flag: 'wx' })
  await command(['finalize', '--publish', signedPath, witnessPath])
  assert.ok(readFileSync(witnessPath).equals(witness.toBuffer()), 'the CLI must publish the exact independently signed transaction')

  phase('return-confirm')
  const { chain, signed } = await confirm(txid, chainBefore, receipt.recipient_outpoint)
  assert.ok(signed.toBuffer().equals(witness.toBuffer()) && signed.ins.map(inputPoint).includes(outbound.outpoint),
    'the confirmed CLI return must spend the original received output')
  const [oldID, oldVout] = outbound.outpoint.split(':')
  assert.equal(await rpc('gettxout', [oldID, Number(oldVout), true]), null, 'the original receive outpoint must be spent')

  phase('return-balances')
  const change = signed.outs.map((out, index) => ({ out, index })).filter(({ out, index }) => out.value > 0 && index !== vout)
  assert.equal(change.length, 1, 'the confirmed return must have one CLI change output')
  const [{ out, index }] = change
  const owned = await signerRPC('getaddressinfo', [address.fromOutputScript(out.script, networks.regtest)])
  assert.ok(owned.ismine && owned.ischange && owned.solvable, 'the RGB change output must belong to the same CLI signer')
  const changePoint = `${txid}:${index}`
  assertOwnedState(await command(['--sync', 'state', contractID]), '100', changePoint)

  await expect(form.getByRole('status').filter({ hasText: ui.completedLabel })).toBeVisible({ timeout: 120_000 })
  await expect.poll(async () => {
    const state = await ui.view(sender)
    const received = state.receives.find(item => item.id === request.id)
    const holding = state.assets.find(item => item.asset === asset.asset && item.contract_id === contractID)
    const lock = state.locks.find(item => item.outpoint === receipt.recipient_outpoint && item.scope === 'current' && item.chain === 'btc')
    return [received?.status, received?.tx_id, received?.invoice === request.invoice, holding?.available, holding?.pending,
      Boolean(lock && !lock.damaged && !lock.verification_pending && lock.assets?.some(item =>
        item.asset === asset.asset && item.amount === '2' && item.precision === 2))]
  }, { timeout: 120_000, message: 'the original PWA account must settle the same return invoice and protect its exact carrier' })
    .toEqual(['completed', txid, true, '99', '0', true])
  await ui.close(form)
  return { contractID, outboundTxid: outbound.txid, cliReceivedOutpoint: outbound.outpoint,
    returnTxid: txid, pwaReceivedOutpoint: receipt.recipient_outpoint, cliChangeOutpoint: changePoint,
    returnBlockHeight: chain.height, returnBlockHash: chain.hash, returned: '2', pwaFinal: '99', cliFinal: '1' }
}

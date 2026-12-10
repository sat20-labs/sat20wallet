import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

export const pwaFaucetEnv = 'SAT20_REAL_PWA_FAUCET'
export const pwaFaucetCase = 'Tools PWA: Faucet cancels without broadcast and settles one confirmed Regtest GAS payout'

const hash = /^[0-9a-f]{64}$/
const address = /^bcrt1[qp][0-9a-z]+$/
const poll = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const asset = 'brc20:f:sgas'
const payment = 1000
const seeded = 1000000n
const settled = 990000n
const integer = value => {
  assert.match(String(value), /^\d+$/)
  return BigInt(String(value))
}
const outputGas = output => (output.Assets ?? [])
  .filter(({ Name }) => `${Name.Protocol}:${Name.Type}:${Name.Ticker}` === asset)
  .reduce((amount, item) => amount + integer(item.Amount), 0n)

function loopback(value, path = '/') {
  const endpoint = new URL(value)
  assert.ok(endpoint.protocol === 'http:' && ['127.0.0.1', '[::1]'].includes(endpoint.hostname) &&
    endpoint.port && endpoint.pathname === path && !endpoint.username && !endpoint.password &&
    !endpoint.search && !endpoint.hash)
  return endpoint
}

async function secretFill(locator, secret) {
  try { await locator.fill(secret) }
  catch { throw new Error('owned Faucet wallet credential input failed') }
}

export async function runPwaFaucet(t, fixture) {
  const { check, device, catalog, walletCall, accountCall } = t
  const f = fixture.faucetRegtest
  const actor = fixture.faucetBuyer
  assert.equal(process.env[pwaFaucetEnv], '1', 'requires the original Faucet test stage')
  assert.equal(process.platform, 'linux', 'requires the owned Linux Regtest runner')
  assert.equal(fixture.config.Chain, 'regtest')
  assert.equal(fixture.activation_height, 1)
  assert.equal(fixture.node_count, 2)
  assert.equal(fixture.pos_v2_active, true)
  assert.equal(fixture.realBitcoinControl, true)
  assert.ok(!fixture.existingPwaURL && !fixture.marketRoot)
  assert.ok(f && address.test(f.channel) && f.channel.startsWith('bcrt1q') &&
    address.test(f.receiver) && f.receiver.startsWith('bcrt1p'))
  assert.notEqual(f.receiver, f.channel)
  assert.equal(f.route, `${f.channel}_${asset}_faucet.tc`)
  assert.ok(actor?.mnemonic && actor?.password && actor.address === f.receiver)
  assert.match(f.receiverScript, /^5120[0-9a-f]{64}$/)
  const prereqs = [f.deployTx, f.enableTx, f.inventoryTx]
  assert.ok(prereqs.every(id => hash.test(id)) && new Set(prereqs).size === prereqs.length)
  const core = loopback(f.coreSTP, '/regtest')
  const bootstrap = loopback(f.bootstrapSTP, '/regtest')
  assert.notEqual(core.origin, bootstrap.origin)
  for (const [role, peer] of [['s', core], ['b', bootstrap]]) {
    assert.equal(fixture.config.Peers.filter(entry => entry.startsWith(`${role}@`) &&
      entry.endsWith(`@${peer.href}`)).length, 1, 'the PWA must use the same independently verified test peers')
  }
  const control = loopback(fixture.control_url)
  const l2 = fixture.config.IndexerL2
  const l2Indexer = loopback(`${l2.Scheme}://${l2.Host}/${l2.Proxy}`, '/regtest')
  const request = async (path, body = {}) => {
    const result = await fetch(new URL(path, control), {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
      redirect: 'error', signal: AbortSignal.timeout(30000),
    })
    if (path === '/transaction' && result.status === 404) return null
    assert.ok(result.ok, `owned Faucet controller returned HTTP ${result.status}`)
    const value = await result.json()
    assert.equal(value.error, undefined)
    return value
  }
  const snapshot = async () => {
    const state = await request('/snapshot')
    assert.ok(hash.test(state.hash) && Number.isSafeInteger(state.height) &&
      hash.test(state.l1?.hash) && Number.isSafeInteger(state.l1.height))
    assert.deepEqual(state.nodes.map(node => node.role).sort(), ['bootstrap', 'core'])
    assert.ok(state.nodes.every(node => node.height === state.height &&
      node.api_height === state.height && node.hash === state.hash))
    assert.ok(Array.isArray(state.mempool_txids) && Array.isArray(state.l1.pending_txids))
    return [state.height, state.hash, state.l1.height, state.l1.hash,
      state.mempool_txids.slice().sort(), state.l1.pending_txids.slice().sort()]
  }
  const confirmed = async id => {
    assert.match(id, hash)
    let tx
    await expect.poll(async () => {
      tx = await request('/transaction', { txid: id })
      return tx?.txid === id && tx.confirmations > 0 && hash.test(tx.blockhash)
    }, poll).toBe(true)
    return tx
  }

  await check(pwaFaucetCase, async () => {
    const page = await device()
    let phase = 'wallet'
    let watch, primary
    try {
      assert.equal((await catalog(page)).length, 0, 'Faucet begins in an empty owned test context')
      await page.evaluate(() => { location.hash = '#/import' })
      await secretFill(page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }), actor.mnemonic)
      await secretFill(page.getByLabel('New Wallet Password', { exact: true }), actor.password)
      await secretFill(page.getByLabel('Confirm Password', { exact: true }), actor.password)
      await page.getByRole('button', { name: 'Import Wallet', exact: true }).click()
      await expect.poll(() => page.evaluate(() => Boolean(window.__observedRootRecovery)), { timeout: 120000 }).toBe(true)
      assert.equal(await page.evaluate(() => window.__observedRootRecovery?.success === true &&
        !window.__observedRootRecovery?.error), true, 'Faucet root import must succeed')
      await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
      assert.equal((await walletCall(page, 'getWalletAddress', 0)).address, f.receiver)
      const identity = await page.evaluate(() => {
        const state = window.__SAT20_PWA_VERIFY__.useWalletStore()
        return { network: state.network, address: state.address, index: state.accountIndex }
      })
      assert.deepEqual(identity, { network: 'regtest', address: f.receiver, index: 0 })
      await waitForAccountWrite(page, accountCall)

      phase = 'funding'
      // The Go fixture and the browser confirm the same actual setup txs.
      for (const id of prereqs) await confirmed(id)
      const balance = async who => {
        const value = await walletCall(page, 'getAssetAmount_SatsNet', who, asset)
        return integer(value.availableAmt) + integer(value.lockedAmt)
      }
      const readHistory = async () => {
        const result = await walletCall(page, 'getContractInvokeHistoryByAddressInServer',
          f.route, f.receiver, 0, 100)
        const data = JSON.parse(result.history)?.data
        assert.ok(data === null || Array.isArray(data), 'expected the real Faucet buyer history envelope')
        return data ?? []
      }
      await expect.poll(() => balance(f.channel), poll).toBe(seeded)
      await expect.poll(() => balance(f.receiver), poll).toBe(0n)

      phase = 'cancellation'
      await page.evaluate(() => { location.hash = '#/wallet/tools' })
      const tab = page.getByRole('tab', { name: 'Faucet', exact: true })
      await tab.click()
      await expect(tab).toHaveAttribute('aria-selected', 'true')
      const panel = page.locator('[role="tabpanel"][data-state="active"]')
      const route = panel.getByRole('list').getByRole('button').filter({ hasText: f.channel })
      await expect(route).toHaveCount(1)
      await expect(route).toContainText(asset)
      await route.click()
      await expect(route).toHaveAttribute('aria-pressed', 'true')
      await expect(panel.getByLabel('Contract address', { exact: true })).toHaveValue(f.channel)
      await panel.getByLabel('Sats amount', { exact: true }).fill(String(payment))
      const walletHistory = await readHistory()
      assert.deepEqual(walletHistory, [], 'buyer may not inherit any previous Faucet invocation')
      const before = await snapshot()
      assert.deepEqual(before.slice(4), [[], []], 'owned invocation must start from a quiet chain')
      let broadcasts = 0
      watch = req => {
        if (req.method() !== 'POST') return
        const destination = new URL(req.url())
        if (destination.origin === l2Indexer.origin && destination.pathname === '/regtest/btc/tx') broadcasts++
      }
      page.context().on('request', watch)
      const send = panel.getByRole('button', { name: 'Send sats', exact: true })
      const dialog = page.getByRole('dialog')
      const review = async () => {
        await send.click()
        for (const text of ['Confirm Transaction', 'Request assets from a faucet', f.channel,
          asset, '1000', 'SatoshiNet regtest']) await expect(dialog).toContainText(text)
      }
      await review()
      await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(dialog).toBeHidden()
      await expect(send).toBeEnabled()
      assert.equal(broadcasts, 0, 'Cancel must not call the real SatoshiNet broadcast endpoint')
      assert.deepEqual(await snapshot(), before, 'Cancel may not alter either chain or its mempool')
      assert.deepEqual(await readHistory(), walletHistory)
      assert.equal(await balance(f.receiver), 0n)
      assert.equal(await balance(f.channel), seeded)

      phase = 'settlement'
      await review()
      await dialog.getByRole('button', { name: 'Confirm', exact: true }).click()
      await expect(dialog).toBeHidden()
      const receipt = panel.locator('details').filter({ has: page.locator('summary').filter({ hasText: /^Transaction ID:$/ }) })
      const receiptID = receipt.locator('p').filter({ hasText: hash })
      await expect(receiptID).toHaveCount(1, { timeout: 120000 })
      await receipt.locator('summary').click()
      await expect(receiptID).toBeVisible()
      const paymentId = (await receiptID.textContent()).trim()
      assert.ok(!prereqs.includes(paymentId))
      const work = await confirmed(paymentId)
      let row
      await expect.poll(async () => {
        const history = await readHistory()
        if (history.length === 0) return false
        assert.equal(history.length, 1, 'only the one browser payment may reach the Faucet')
        row = history[0]
        return row.Address === f.receiver && row.FromL1 === false && row.ToL1 === false &&
          row.InUtxo?.startsWith(`${paymentId}:`) && row.Done === 1 && hash.test(row.OutTxId)
      }, poll).toBe(true)
      const index = Number(row.InUtxo.split(':')[1])
      assert.ok(Number.isSafeInteger(index) && index >= 0)
      assert.equal(work.output_sats[index], payment)
      assert.ok(work.vout.some(output => output.n === index && outputGas(output) === 0n))
      assert.notEqual(row.OutTxId, paymentId)
      const result = await confirmed(row.OutTxId)
      const out = result.vout.filter(output => output.scriptPubKey?.hex === f.receiverScript)
      assert.equal(out.reduce((amount, output) => amount + outputGas(output), 0n), settled,
        'the canonical transaction must pay the exact buyer script, less the original ten-sat swap fee')
      await expect.poll(() => balance(f.receiver), poll).toBe(settled)
      await expect.poll(() => balance(f.channel), poll).toBe(seeded - settled)
      assert.equal(broadcasts, 1, 'the original confirm must submit exactly once')
      const after = await snapshot()
      assert.deepEqual(after.slice(2, 4), before.slice(2, 4), 'SatoshiNet-only Faucet may not change Bitcoin')
      assert.equal((await readHistory()).length, 1)
      console.log(JSON.stringify({ event: 'faucet-regtest-settlement', payment: paymentId,
        payout: row.OutTxId, input: row.InUtxo }))
    } catch {
      primary = new Error(`owned Faucet case failed at ${phase}`)
      throw primary
    } finally {
      let failures = 0
      try { if (watch) page.context().off('request', watch) } catch { failures++ }
      try { await page.context().close() } catch { failures++ }
      if (failures) {
        console.error(JSON.stringify({ event: 'runner-cleanup-errors', count: failures,
          primary_preserved: Boolean(primary), scope: 'owned-faucet-context' }))
        if (!primary) throw new Error('owned Faucet case failed at cleanup')
      }
    }
  })
}

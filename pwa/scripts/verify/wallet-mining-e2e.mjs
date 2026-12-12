import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { address, payments, script, opcodes, networks, Transaction } from 'bitcoinjs-lib'

export const requiredPwaMiningCases = [
  'Mining PWA: real WASM hashes a valid Testnet4 template, stops, and reloads configuration',
]

export const requiredPwaRegtestMiningCases = [
  'Mining PWA: real WASM worker submits independently verified L1 proof of work',
  'Mining PWA: stopping halts the worker and reload preserves its configuration',
]

export async function runPwaMiningCases(t, fixture) {
  const { check, device, ready, walletCall } = t
  const actor = fixture.basicWallet
  const page = await device()
  const context = page.context()
  const poll = { timeout: 120000, intervals: [250, 500, 1000] }
  const l1 = fixture.config.IndexerL1
  const proxy = String(l1.Proxy || 'testnet').replace(/^\/+|\/+$/g, '')
  const realBitcoin = fixture.config.Chain === 'regtest'
  const bitcoinNetwork = realBitcoin ? networks.regtest : networks.testnet
  const evidenceURL = `${l1.Scheme}://${l1.Host}/${proxy}/btc/lucky/info`
  const templateURL = `${l1.Scheme}://${l1.Host}/${proxy}/btc/lucky/template`
  const miningCases = realBitcoin ? requiredPwaRegtestMiningCases : requiredPwaMiningCases
  let rewardAddress
  let committedPayout
  let found
  let activeTemplate
  let stopped = false
  const evidence = async () => {
    const response = await fetch(evidenceURL)
    assert.equal(response.ok, true)
    const result = await response.json()
    assert.equal(result.code, 0, result.msg)
    return result.data
  }
  const bitcoinEvidence = async (path, body) => {
    const response = await fetch(`${l1.Scheme}://${l1.Host}/${proxy}${path}`, body ? { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) } : {})
    assert.equal(response.ok, true)
    const result = await response.json()
    assert.equal(result.code, 0, result.msg)
    return result.data
  }
  const verifyStoppedReload = async afterStop => {
    await expect(page.getByRole('button', { name: 'Start', exact: true })).toBeEnabled()
    await expect(page.getByRole('button', { name: 'Stop', exact: true })).toBeDisabled()
    // A real API round trip and page reload must not start another worker.
    await page.reload()
    await ready(page)
    await expect.poll(() => new URL(page.url()).hash.startsWith('#/unlock'), poll).toBe(true)
    const unlockURL = new URL(new URL(page.url()).hash.slice(1), new URL(page.url()).origin)
    const destination = unlockURL.searchParams.get('redirect') || '/wallet'
    await page.locator('form input[type="password"]').fill(actor.password)
    await page.locator('form button[type="submit"]').click()
    await expect.poll(() => new URL(page.url()).hash, poll).toBe('#' + destination)
    await page.evaluate(() => { location.hash = '#/wallet/btc-lucky-mining' })
    await expect(page.locator('input[type="number"]')).toHaveValue('100')
    await expect(page.getByRole('checkbox')).toBeChecked()
    await expect(page.getByRole('combobox')).toContainText('1')
    const persisted = await page.evaluate(() => JSON.parse(localStorage.getItem('btcLuckyMiningConfig')))
    assert.deepEqual(persisted, { jobs: '1', lowPriority: true, lowPrioritySleepMs: 100 })
    const status = await walletCall(page, 'getBTCLuckyMiningStatus')
    assert.equal(status.running, false)
    assert.equal(status.rewardAddress, rewardAddress)
    const afterReload = await evidence()
    if (realBitcoin) {
      assert.equal(afterReload.service.lastSubmitTime, afterStop.service.lastSubmitTime)
      assert.deepEqual((afterReload.foundBlocks || []).map(item => item.blockHash), (afterStop.foundBlocks || []).map(item => item.blockHash))
    } else assert.equal(afterReload.templateCount, afterStop.templateCount)
    assert.equal((await walletCall(page, 'getWalletAddress', 0)).address, actor.address)
  }
  try {
    await check(miningCases[0], async () => {
      await page.evaluate(() => { location.hash = '#/import' })
      await page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }).fill(actor.mnemonic)
      await page.getByLabel('New Wallet Password', { exact: true }).fill(actor.password)
      await page.getByLabel('Confirm Password', { exact: true }).fill(actor.password)
      await page.getByRole('button', { name: 'Import Wallet', exact: true }).click()
      await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible({ timeout: 90000 })
      await page.evaluate(() => { location.hash = '#/wallet/btc-lucky-mining' })
      await expect(page.getByText('BTC Lucky Mining', { exact: true })).toBeVisible()
      const initial = await walletCall(page, 'getBTCLuckyMiningStatus')
      assert.equal(initial.running, false)
      rewardAddress = initial.rewardAddress
      assert.match(rewardAddress, realBitcoin ? /^bcrt1p[0-9a-z]+$/ : /^tb1p[0-9a-z]+$/)
      assert.equal(rewardAddress, actor.address, 'the default is the selected wallet SatoshiNet address')
      assert.equal(initial.walletRewardAddress, rewardAddress)
      const decoded = address.fromBech32(rewardAddress)
      assert.equal(decoded.version, 1)
      committedPayout = Buffer.from(script.compile([opcodes.OP_1, decoded.data]))
      await expect(page.getByTestId('mining-receiving-address')).toHaveAttribute('placeholder', rewardAddress)
      await expect(page.getByText(rewardAddress, { exact: true })).toBeVisible()
      if (!realBitcoin) {
        const probe = await page.evaluate(async url => {
          const response = await fetch(url, { cache: 'no-store' })
          if (!response.ok) throw new Error(`template request failed: ${response.status}`)
          const etag = response.headers.get('ETag')
          if (!etag) throw new Error('template ETag is not exposed to the browser')
          const payload = await response.json()
          const cached = await fetch(url, { cache: 'no-store', headers: { 'If-None-Match': etag } })
          return { payload, etag, cachedStatus: cached.status, cachedETag: cached.headers.get('ETag') }
        }, templateURL)
        assert.equal(probe.payload.code, 0, probe.payload.msg)
        assert.equal(probe.cachedStatus, 304, 'matching If-None-Match must return an empty cached-template response')
        assert.equal(probe.cachedETag, probe.etag)
        activeTemplate = probe.payload.data
        assert.equal(activeTemplate.network, 'testnet4')
        assert.ok(payments.p2wsh({ address: activeTemplate.public_channel_address, network: bitcoinNetwork }).output)
        assert.equal(activeTemplate.bits, '1d00ffff')
        assert.equal(activeTemplate.target, '00000000ffff0000000000000000000000000000000000000000000000000000')
      }
      await page.getByRole('combobox').click()
      await page.getByRole('option', { name: '1', exact: true }).click()
      await page.locator('input[type="number"]').fill('100')
      await page.getByRole('checkbox').check()
      await page.getByRole('button', { name: 'Start', exact: true }).click()
      await expect(page.getByRole('button', { name: 'Start', exact: true })).toBeDisabled()
      await expect(page.getByRole('button', { name: 'Stop', exact: true })).toBeEnabled()
      await expect.poll(async () => {
        const status = await walletCall(page, 'getBTCLuckyMiningStatus')
        if (realBitcoin && /Wrong type passed|Position 2 \(dummy\)/.test(status.lastSubmitResult || '')) {
          throw new Error(`Core rejected submitblock arguments: ${status.lastSubmitResult}`)
        }
        if (realBitcoin) return status.foundBlocks?.some(record => record.submitted && Buffer.from(record.rewardScript || "", "base64").equals(committedPayout))
        return status.running && status.templateId && /^[0-9a-f]{64}$/.test(status.bestShare || '') && status.hashesPerSecond > 0
      }, poll).toBe(true)
      const running = await walletCall(page, 'getBTCLuckyMiningStatus')
      assert.equal(running.running, true)
      assert.equal(running.jobs, 1)
      assert.equal(running.lowPriority, true)
      assert.equal(running.lowPrioritySleep, '100ms')
      assert.equal(running.rewardAddress, rewardAddress)
      assert.ok(running.templateId)
      assert.match(running.bestShare, /^[0-9a-f]{64}$/)
      if (!realBitcoin) {
        assert.ok(running.hashesPerSecond > 0, 'the WASM worker must report hashes from the active template')
        assert.notEqual(running.bestShare, initial.bestShare || '', 'the worker must produce a fresh bestShare')
        assert.equal(running.currentTarget, activeTemplate.target, 'the worker must hash the active Testnet4 target')
      }
      // Stop through the UI before checking the stable worker state.
      await page.getByRole('button', { name: 'Stop', exact: true }).click()
      await expect(page.getByRole('button', { name: 'Start', exact: true })).toBeEnabled()
      await expect.poll(async () => (await walletCall(page, 'getBTCLuckyMiningStatus')).running, poll).toBe(false)
      stopped = true
      const finalStatus = await walletCall(page, 'getBTCLuckyMiningStatus')
      const l1Evidence = await evidence()
      if (realBitcoin) {
        found = finalStatus.foundBlocks.find(record => record.submitted && Buffer.from(record.rewardScript || "", "base64").equals(committedPayout))
        assert.ok(found)
        assert.equal(found.submitResult, 'accepted')
        assert.equal(l1Evidence.service.backend, 'bitcoin-core')
        assert.equal(l1Evidence.service.btcNetwork, 'regtest')
        assert.equal(l1Evidence.service.btcRpcConnected, true)
        const header = await bitcoinEvidence(`/v3/bitcoin/block-header/${found.blockHeight}`)
        assert.equal(header.hash, found.blockHash)
        assert.ok(header.confirmations >= 1)
        const [coinbaseStatus] = await bitcoinEvidence('/v3/bitcoin/tx/status/batch', { txids: [found.coinbaseTxid] })
        assert.equal(coinbaseStatus.exists, true)
        assert.equal(coinbaseStatus.confirmed, true)
        assert.equal(coinbaseStatus.block_hash, found.blockHash)
        assert.equal(coinbaseStatus.block_height, found.blockHeight)
        const coinbase = Transaction.fromHex(await bitcoinEvidence(`/btc/rawtx/${found.coinbaseTxid}`))
        assert.equal(coinbase.getId(), found.coinbaseTxid)
        assert.equal(coinbase.ins.length, 1)
        assert.equal(Buffer.from(coinbase.ins[0].hash).toString('hex'), '00'.repeat(32))
        assert.equal(coinbase.ins[0].index, 0xffffffff)
        const reward = coinbase.outs[found.vout]
        assert.ok(reward)
        const publicChannel = l1Evidence.service.publicChannelAddress
        assert.ok(publicChannel, 'the primary template service must publish its public channel')
        assert.equal(found.publicChannelAddress, publicChannel)
        const expected = payments.p2wsh({ address: publicChannel, network: bitcoinNetwork }).output
        assert.deepEqual(Buffer.from(reward.script), Buffer.from(expected))
        const commitment = script.decompile(coinbase.ins[0].script)
        assert.equal(commitment.length, 4)
        assert.equal(Buffer.from(commitment[1]).toString(), 'satoshinet')
        assert.equal(Buffer.from(commitment[2]).length, 8)
        assert.deepEqual(Buffer.from(commitment[3]), committedPayout, 'coinbase commits to the selected SatoshiNet payout')
        assert.equal(BigInt(reward.value), BigInt(found.amount))
        assert.ok(BigInt(found.amount) > 0n)
      } else {
        assert.equal(finalStatus.running, false)
        assert.ok(l1Evidence.templateCount > 0)
      }
      if (realBitcoin) {
        assert.ok(l1Evidence.foundBlocks.some(record => record.blockHash === found.blockHash &&
          record.coinbaseTxid === found.coinbaseTxid && record.publicChannelAddress === found.publicChannelAddress &&
          Buffer.from(record.rewardScript || "", "base64").equals(committedPayout) && record.submitted),
        'WASM success lacks independently checked L1 proof-of-work evidence')
        const foundBlocks = page.getByRole('heading', { name: 'Found blocks', exact: true }).locator('../..')
        const blockHash = foundBlocks.getByText(found.blockHash, { exact: true })
        await expect(blockHash).toBeVisible()
        const record = blockHash.locator('..')
        await expect(record.getByText('Submitted', { exact: true })).toBeVisible()
        await expect(record.getByText('accepted', { exact: true })).toBeVisible()
      } else {
        await verifyStoppedReload(l1Evidence)
      }
    })

    if (realBitcoin) {
      await check(requiredPwaRegtestMiningCases[1], async () => {
        await verifyStoppedReload(await evidence())
      })
    }
  } finally {
    if (!stopped && !page.isClosed()) {
      const stop = page.getByRole('button', { name: 'Stop', exact: true })
      if (await stop.isEnabled().catch(() => false)) await stop.click().catch(() => {})
    }
    await context.close()
  }
}

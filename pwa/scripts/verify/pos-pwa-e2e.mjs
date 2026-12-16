import { setupAccount, waitAccountBackup } from './account-fixture-e2e.mjs'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'
import { assertSnapshotTransactionDelta } from './l1-snapshot-assertions.mjs'
import { runRgbMarketLimit } from './rgb-market-limit-e2e.mjs'
import { rgbOfflineCloseCase, runRgbOfflineClose } from './rgb-offline-recovery-e2e.mjs'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { randomBytes } from 'node:crypto'
import { expect } from '@playwright/test'
import { address as bitcoinAddress, networks, Transaction, initEccLib } from 'bitcoinjs-lib'
import * as secp256k1 from '@bitcoin-js/tiny-secp256k1-asmjs'
initEccLib(secp256k1)

// Launched by the existing PWA runner and SDK virtual network. Only the L1
// indexer is a test ledger. Every wallet operation below starts with a UI click;
// SDK reads and the loopback Go controller supply independent chain evidence.
export const requiredPwaPosCases = [
  'POS PWA: opening confirms the signed Anchor after pending reload',
  'POS PWA: BTC splicing-in survives closing and reopening the page',
  'POS PWA: a drained activation preserves the existing private channel',
  'POS PWA: v2 asset splicing-in preserves quantities and signed outpoints',
  'POS PWA: v2 asset deposit reaches the wallet through the public channel',
  'POS PWA: v2 BTC deposit reaches the wallet through the public channel',
  'POS PWA: scheduled producer rotation preserves wallet state',
  'POS PWA: offline Miner substitution confirms a PWA deposit',
  'POS PWA: a restored Miner and normal Core restart preserve wallet state',
  'Funds PWA: Bitcoin Send confirms the requested BTC at the recipient',
  'Funds PWA: Bitcoin Send confirms the requested ORDX at the recipient',
  'Funds PWA: Bitcoin advanced Send creates two reviewed BTC outputs',
  'Funds PWA: SatoshiNet Send confirms the requested BTC at the recipient',
  'Funds PWA: SatoshiNet Send confirms the requested ORDX at the recipient',
  'Funds PWA: private BTC unlock and lock restore the channel balance',
  'Funds PWA: private ORDX unlock and lock restore the channel balance',
  'Funds PWA: private BTC splicing-out returns confirmed Bitcoin funds',
  'Funds PWA: private ORDX splicing-out returns confirmed Bitcoin assets',
  'Funds PWA: public BTC withdrawal returns confirmed Bitcoin funds',
  'Funds PWA: public ORDX withdrawal returns confirmed Bitcoin assets',
  'Escape PWA: current commitment inputs and outputs match the SDK safety snapshot',
  'Escape PWA: cancelling cooperative close preserves the channel and funds',
  'Escape PWA: force-close safety confirmation displays evidence and cancels safely',
  'Escape PWA: cooperative close returns confirmed BTC and ORDX to Bitcoin',
  'Funds PWA: Bitcoin advanced ORDX Send creates two reviewed asset outputs',
  'POS PWA: existing READY channel survives page reload without a new funding',
]
export const mainWalletORDXSendCase = 'Funds PWA: ordinary SatoshiNet ORDX Send confirms the payout and survives reload'
// Only the exact main-wallet stage certifies these lanes together. Their
// browsers may be reopened, but all settlement uses the same owned chains.
export const mainWalletLanes = Object.freeze([
  Object.freeze([3, 15, 17].map(index => requiredPwaPosCases[index])),
  Object.freeze([5, 18].map(index => requiredPwaPosCases[index])),
  Object.freeze([requiredPwaPosCases[4], requiredPwaPosCases[19], mainWalletORDXSendCase]),
])
export const mainWalletCases = Object.freeze(mainWalletLanes.flat())

// Destructive channel closure uses the same fixture in a separate selected
// run, since cooperative-close and force-close cannot share one channel.
export const optionalPwaEscapeCases = [
  'Escape PWA: confirmed force close waits for CSV and returns exact wallet funds after reload',
]

export const requiredPwaRgbCrossLayerCases = [
  'RGB PWA: first Deposit registers and deploys Transcend after fee approval, then round trips',
  'RGB PWA: splice the fungible RGB asset into and out of the READY private channel',
]

export const optionalPwaRgbMarketCases = [
  'RGB PWA: Match two Limit orders through Market and verify confirmed settlement',
]
export const rgbMarketLimitPartialCase = 'RGB PWA: Partial Limit fill and seller cancellation release the confirmed remainder'

export const optionalRgbLaunchCase = 'RGB PWA: Join the Market Launchpool and verify automatic distribution and AMM'

export const optionalRgbAmmCase = 'RGB PWA: Buy and sell the same RGB through Market AMM and verify both confirmed payouts'
export const rgbMarketAmmLiquidityCase = 'RGB PWA: Add and remove Market AMM liquidity and verify the confirmed LP payout'
export const rgbPriL2Case = 'RGB PWA: ordinary SatoshiNet Send settles the exact RGB with no Bitcoin transfer'

const pollOptions = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const privateChannelTab = 'Private Channel'
const txidPattern = /^[0-9a-f]{64}$/
const rgbNamePattern = /^rgb11:f:[a-z0-9]+(?:-[a-z0-9]+)*@[0-9a-f]{4}$/
const asInteger = value => {
  assert.ok(typeof value === 'string' || typeof value === 'number', 'expected an exact integer amount')
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value), 'unsafe numeric amount')
  assert.match(String(value), /^\d+$/, 'invalid integer amount')
  return BigInt(value)
}
const assetKey = name => `${name.Protocol}:${name.Type}:${name.Ticker}`
const channelAmount = (channel, key) => (channel.localbalanceL1 || [])
  .filter(asset => assetKey(asset.Name) === key)
  .reduce((sum, asset) => sum + asInteger(asset.Amount), 0n)
const channelBalances = channel => (channel.localbalanceL1 || [])
  .map(asset => ({ key: assetKey(asset.Name), amount: String(asset.Amount), binding: asset.BindingSat }))
  .sort((a, b) => `${a.key}:${a.binding}`.localeCompare(`${b.key}:${b.binding}`))
const deanchorInputs = channel => Object.fromEntries(['localDeAnchorTx', 'remoteDeAnchorTx'].map(side => {
  const inputs = channel[side]?.TxIn
  assert.ok(inputs?.length, `${side} must exist before the L1 funding confirms`)
  return [side, inputs.map(input => `${input.PreviousOutPoint.Hash}:${input.PreviousOutPoint.Index}`).sort()]
}))

export async function runPwaPosCases(t, fixture) {
  const { check, device, ready, walletCall, accountCall } = t
  const crossBusinessEqual = (channel, actual, expected, message) => {
    try { assert.equal(actual, expected, message) }
    catch (error) {
      if (error instanceof assert.AssertionError) t.crossAssertion?.(error, channel)
      throw error
    }
  }
  const rgbPriority = t.selectedCases?.includes(rgbPriL2Case) === true
  if (rgbPriority) {
    assert.deepEqual(t.selectedCases, [rgbPriL2Case])
    assert.ok(fixture.rgbPriority === true && fixture.config.Chain === 'regtest' &&
      fixture.realSatoshiNetFunds && fixture.realBitcoinControl && fixture.node_count === 2)
  }
  const rgbCrossLayer = fixture.rgbCrossLayer === true || rgbPriority
  const offlineClose = t.selectedCases?.includes(rgbOfflineCloseCase) === true
  if (offlineClose || fixture.rgbOfflineClose) {
    assert.deepEqual(t.selectedCases, [rgbOfflineCloseCase])
    assert.ok(offlineClose && fixture.rgbOfflineClose && rgbCrossLayer && fixture.config.Chain === 'regtest' &&
      fixture.node_count === 2 && fixture.realBitcoinControl && fixture.realSatoshiNetFunds && fixture.rgbPrivateCoreReady)
  }
  const marketCase = optionalPwaRgbMarketCases[0]
  const marketSelected = t.selectedCases?.includes(marketCase) === true
  const marketPartial = t.selectedCases?.includes(rgbMarketLimitPartialCase) === true
  const launchSelected = t.selectedCases?.includes(optionalRgbLaunchCase) === true
  const ammSelected = t.selectedCases?.includes(optionalRgbAmmCase) === true
  const ammLiquidity = t.selectedCases?.includes(rgbMarketAmmLiquidityCase) === true
  const marketOnly = (marketSelected || marketPartial || launchSelected || ammSelected) &&
    !requiredPwaRgbCrossLayerCases.some(name => t.selectedCases.includes(name))
  assert.ok(['testnet', 'regtest'].includes(fixture.config.Chain))
  const network = fixture.config.Chain
  const crossCoreReady = fixture.rgbCrossCoreReady === true
  if (crossCoreReady) {
    assert.deepEqual(t.selectedCases, requiredPwaRgbCrossLayerCases)
    assert.ok(rgbCrossLayer && !rgbPriority && !offlineClose && !fixture.rgbSharedJourney &&
      !fixture.rgbSharedSpliceRecheck && network === 'regtest' && fixture.node_count === 2 &&
      fixture.realBitcoinControl === true && fixture.realSatoshiNetFunds === true &&
      fixture.realChannel === true && fixture.resumePrivateChannel === true &&
      fixture.rgbPrivateCoreReady === true && fixture.crossExpand?.probe === false &&
      /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(fixture.crossExpand.token),
    'CrossLayer Core readiness needs its exact owned non-probe observer scope')
  }
  if (marketPartial || ammLiquidity) {
    assert.equal(fixture.rgbMarketShared, true, 'Market follow-up leaves require the runner-owned shared Market')
    assert.ok(!ammLiquidity || ammSelected, 'AMM LP must use the original funded trader after both swaps')
  }
  if (marketSelected || marketPartial) {
    assert.ok(network === 'regtest' && rgbCrossLayer && fixture.realSatoshiNetFunds === true && fixture.rgbMarketLimit,
      'the selected Market case requires its funded, local RGB Regtest fixture')
  }
  if (launchSelected) {
    assert.ok(network === 'regtest' && rgbCrossLayer && fixture.realSatoshiNetFunds === true && fixture.rgbMarketLaunchpool,
      'the selected Launchpool case requires its funded, local RGB Regtest fixture')
  }
  if (ammSelected) {
    assert.ok(network === 'regtest' && rgbCrossLayer && fixture.realSatoshiNetFunds === true && fixture.rgbMarketAmm,
      'the selected AMM case requires its funded, local RGB Regtest fixture')
  }
  const bitcoinNetwork = network === 'regtest' ? networks.regtest : networks.testnet
  const btcText = sats => `${(Number(sats) / 1e8).toFixed(8)} ${network === 'regtest' ? 'rBTC' : 'tBTC'}`
  const controller = new URL(fixture.control_url)
  assert.equal(controller.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost'].includes(controller.hostname), 'controller must be loopback')
  if (rgbCrossLayer) {
    assert.equal(fixture.asset.type, 'RGB')
    if (fixture.asset.key) assert.match(fixture.asset.key, rgbNamePattern)
  } else {
    assert.equal(fixture.asset.key, `ordx:f:${fixture.asset.ticker}`)
    assert.equal(fixture.asset.type, 'ORDX')
  }
  const amounts = fixture.amounts
  for (const name of rgbPriority ? [] : rgbCrossLayer
    ? ['splicing_asset', 'deposit_asset', 'withdraw_asset', 'splicing_out_asset']
    : ['opening', 'splicing_btc', 'splicing_asset', 'deposit_btc', 'deposit_asset']) {
    assert.ok(asInteger(amounts[name]) > 0n, `${name} must be positive`)
  }
  const walletScript = bitcoinAddress.toOutputScript(fixture.address, bitcoinNetwork).toString('hex')
  assert.notEqual(fixture.recipient.address, fixture.address, 'transfers require an independent recipient')
  const recipientScript = bitcoinAddress.toOutputScript(fixture.recipient.address, bitcoinNetwork).toString('hex')
  assert.equal(recipientScript, fixture.recipient.pk_script)
  let page = await device()
  const context = page.context()
  let buyerMarketContext
  let buyerMarketPage
  let ammMarketContext
  let ammMarketPage
  let channelId
  const closeAfterSplice = network === 'regtest' && fixture.pos_v2_active === true && t.selectedCases?.length === 2 &&
    t.selectedCases.includes(requiredPwaPosCases[3]) && t.selectedCases.includes(requiredPwaPosCases[23])
  let spliceCloseHandoff
  let publicRGBContractURL
  let publicRGBKey
  let latestDeposit = fixture.resumeDeposit ? {
    funding: { txid: fixture.resumeDeposit.funding_txid },
    anchor: { txid: fixture.resumeDeposit.anchor_txid },
    key: '::',
    amount: asInteger(fixture.resumeDeposit.amount),
  } : undefined

  const control = async (action, body = {}) => {
    const response = await fetch(new URL(`/${action}`, controller), {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body), signal: AbortSignal.timeout(240000),
    })
    const text = await response.text()
    // A freshly submitted real L2 transaction may not have propagated yet.
    // Only this read endpoint permits 404; failed controller actions still fail.
    if (action === 'transaction' && response.status === 404) return null
    assert.ok(response.ok, `${action}: HTTP ${response.status}: ${text}`)
    const result = JSON.parse(text)
    assert.ok(!result.error, `${action}: ${result.error}`)
    return result
  }
  const stpRead = async (method, ...args) => {
    assert.ok(['getCurrentChannel', 'getChannelStatus', 'previewOpenChannel',
      'safetySnapshot', 'getCommitTxAssetInfo', 'commitmentExport', 'forceClosePlan', 'sweepBuild', 'punishStatus'].includes(method), 'test may only read STP state')
    const read = page.evaluate(async ({ method, args }) => {
      const stp = (await import('/utils/stp.ts')).default
      const [error, result] = await stp[method](...args)
      if (error) throw new Error(`${method}: ${error.message}`)
      return result
    }, { method, args })
    // Bound even a blocked WASM callback; browser-side timers cannot run when
    // its event loop is stuck. A timeout remains a failure of this case.
    let timeout
    try {
      return await Promise.race([read, new Promise((_, reject) => {
        timeout = setTimeout(() => reject(new Error(`${method}: browser SDK read timed out after 30s`)), 30000)
      })])
    } finally {
      clearTimeout(timeout)
    }
  }
  const readChannel = async () => JSON.parse((await stpRead('getCurrentChannel')).json)
  const readL2Amount = async key => {
    const result = await walletCall(page, 'getAssetAmount_SatsNet', fixture.address, key)
    return asInteger(result.availableAmt) + asInteger(result.lockedAmt)
  }
  const readL2Total = async () => {
    const summary = await page.evaluate(async ({ address, network }) => {
      const api = (await import('/apis/satnet.ts')).default
      return api.getAddressSummary({ address, network })
    }, { address: fixture.address, network })
    assert.equal(summary.code, 0, summary.msg)
    assert.ok(Array.isArray(summary.data))
    const totals = summary.data.filter(asset => asset.Name.Protocol === '' && asset.Name.Type === '*')
    assert.ok(totals.length <= 1, 'duplicate native total row')
    return totals.length ? asInteger(totals[0].Amount) : 0n
  }
  const activePanel = () => page.locator('[role="tabpanel"][data-state="active"]')
  const balancePanel = () => page.getByText(/^(TOTAL BALANCE|Your share \/ Channel total)$/)
    .filter({ visible: true }).first().locator('..')
  const showTab = async name => {
    const tab = page.getByRole('tab', { name, exact: true })
    await tab.click()
    await expect(tab).toHaveAttribute('aria-selected', 'true')
    await expect(activePanel()).toHaveCount(1)
  }
  const assetRow = async () => {
    const rows = activePanel().locator('div.bg-muted.border')
    if (!rgbCrossLayer) return {
      row: rows.filter({ has: page.getByText(fixture.asset.ticker.toUpperCase(), { exact: true }) }),
      label: fixture.asset.ticker,
    }
    const tab = (await page.getByRole('tab', { selected: true }).innerText()).trim()
    assert.ok(['Bitcoin', 'SatoshiNet', privateChannelTab].includes(tab), 'RGB asset selection requires a known source layer')
    const expectedKey = tab === 'Bitcoin' ? fixture.asset.key : (publicRGBKey || fixture.asset.chainKey)
    const expectedTicker = expectedKey.split(':').at(-1)
    if (tab === privateChannelTab) {
      const ticker = JSON.parse((await walletCall(page, 'getTickerInfo', expectedKey)).ticker)
      assert.equal(assetKey(ticker.name), expectedKey)
      assert.equal(ticker.displayname, expectedTicker)
      await expect.poll(() => page.evaluate(async key => {
        const store = (await import('/store/channel.ts')).useChannelStore()
        return store.rgb11List.filter(asset => asset.key === key).map(asset => asset.label)
      }, expectedKey), pollOptions).toEqual([expectedTicker])
    }
    const matches = await page.evaluate(async ({ key, tab }) => {
      const store = tab === 'Bitcoin' ? (await import('/store/l1.ts')).useL1Store()
        : tab === 'SatoshiNet' ? (await import('/store/l2.ts')).useL2Store()
          : (await import('/store/channel.ts')).useChannelStore()
      return store.rgb11List.filter(asset => asset.key === key)
        .map(({ key, ticker, label }) => ({ key, ticker, label }))
    }, { key: expectedKey, tab })
    assert.equal(matches.length, 1, 'the source layer must contain exactly the issued RGB asset key')
    const asset = matches[0]
    assert.equal(asset.key, expectedKey)
    assert.equal(asset.ticker, expectedTicker)
    const label = tab === 'SatoshiNet' ? expectedKey : expectedTicker
    if (tab === 'Bitcoin') {
      const state = await rgbState()
      const owned = state.assets.filter(item =>
        item.asset === expectedKey && item.contract_id === fixture.asset.contractId)
      assert.equal(owned.length, 1, 'wallet RGB view must identify the exact issued contract and asset key')
      assert.equal(owned[0].display_ticker, expectedTicker)
    }
    assert.equal(asset.label, label, 'asset row must present its source layer display label')
    assert.ok(typeof label === 'string' && label.trim(), 'the selected RGB asset must have a display label')
    const visibleLabel = expectedTicker
    const row = tab === 'Bitcoin'
      ? rows.and(page.locator(`[data-asset-key=${JSON.stringify(asset.key)}]`))
      : rows.filter({ has: page.getByText(visibleLabel, { exact: true }) })
    await expect(row).toHaveCount(1)
    await expect(row.locator('div.font-medium.text-zinc-400').first()).toHaveText(visibleLabel)
    return { row, label }
  }
  const assertAssetVisible = async (amount, markLock, lockDisplay) => {
    markLock?.('wallet-asset-tab')
    const tabButton = activePanel().getByRole('button', { name: fixture.asset.type, exact: true })
    await tabButton.click()
    markLock?.('wallet-asset-row-count')
    const { row } = await assetRow()
    const absentORDX = lockDisplay?.absentORDX
    if (absentORDX !== undefined) {
      // Prove the actual ORDX category before accepting an absent target.
      markLock?.('wallet-ordx-category')
      await expect(tabButton).toHaveClass(/(?:^|\s)text-foreground\/90(?:\s|$)/)
      markLock?.('wallet-ordx-population')
      if (absentORDX.length === 0) {
        await expect(activePanel().getByTestId('asset-empty-state').filter({ visible: true })).toHaveText(
          `No ORDX assets for this wallet account on SatoshiNet (${network}).`)
      } else {
        const { Name } = absentORDX[0]
        const label = (Name.Type === 'e' ? `${Name.Ticker}（raresats）` : Name.Ticker).toLocaleUpperCase()
        const otherRow = activePanel().locator('div.font-medium.text-zinc-400')
          .and(page.getByText(label, { exact: true })).filter({ visible: true })
        await expect(otherRow).not.toHaveCount(0)
      }
      markLock?.('wallet-asset-row-count')
      await expect(row).toHaveCount(0)
      markLock?.('wallet-asset-absence-verified', { asset_row_absence_verified: true })
      return
    }
    await expect(row).toHaveCount(1)
    if (lockDisplay?.explicitZero) await expect(row).toBeVisible()
    markLock?.('wallet-asset-row-amount', { asset_row_count_verified: true })
    // Fixture quantities stay below 1000 so this is an exact visible amount,
    // rather than only a rounded K/M suffix. SDK and chain amounts are exact.
    if (amount < 1000n) {
      let shown = String(amount)
      const tab = (await page.getByRole('tab', { selected: true }).innerText()).trim()
      if (tab === privateChannelTab) {
        const channel = await readChannel()
        const local = channelAmount(channel, fixture.asset.key)
        const remote = (channel.remotebalanceL1 || [])
          .filter(asset => assetKey(asset.Name) === fixture.asset.key)
          .reduce((sum, asset) => sum + asInteger(asset.Amount), 0n)
        assert.equal(local, amount, 'channel asset row must show the exact local share')
        shown = `${local} / ${local + remote}`
      }
      await expect(row.locator('div.text-sm.font-semibold').first()).toHaveText(shown)
    }
  }
  const assertNodes = (snapshot, expected = fixture.node_count ?? 3) => {
    assert.match(snapshot.hash, txidPattern)
    assert.equal(snapshot.nodes.length, expected, 'unexpected count of live fixture nodes')
    assert.equal(new Set(snapshot.nodes.map(node => node.role)).size, expected)
    for (const node of snapshot.nodes) {
      assert.equal(node.height, snapshot.height, `${node.role} canonical height differs`)
      assert.equal(node.hash, snapshot.hash, `${node.role} canonical hash differs`)
      assert.equal(node.api_height, snapshot.height, `${node.role} index API has not caught up`)
    }
  }
  const readPublicRGBTranscendStatus = async url => {
    const response = await walletCall(page, 'getDeployedContractStatus', url)
    assert.equal(typeof response.contractStatus, 'string', 'deployed Transcend status must be JSON')
    const runtime = JSON.parse(response.contractStatus)
    assert.equal(runtime?.Contract?.contractType, 'transcend.tc',
      'status must identify the exact Transcend contract template')
    assert.deepEqual(runtime?.Contract?.assetName, {
      Protocol: 'rgb11', Type: 'f', Ticker: publicRGBKey.split(':').at(-1),
    }, 'status must identify the exact complete RGB11 asset')
    assert.equal(url, `${runtime.channelAddr}_${publicRGBKey}_transcend.tc`,
      'status URL must identify the exact channel, RGB11 asset, and contract template')
    assert.ok(Number.isSafeInteger(runtime.status), 'contract status must be an integer')
    assert.ok(Number.isSafeInteger(runtime.deployTime) && runtime.deployTime > 0,
      'deployed contract must report its real deployment time')
    return runtime
  }
  const waitForPublicRGBTranscendActivation = async (url, requireL2) => {
    let runtime
    await expect.poll(async () => {
      runtime = await readPublicRGBTranscendStatus(url)
      const hasEnableHeights = Number.isSafeInteger(runtime.enableBlockL1) && runtime.enableBlockL1 > 0 &&
        Number.isSafeInteger(runtime.currentBlockL1) && runtime.currentBlockL1 >= 0 &&
        Number.isSafeInteger(runtime.enableBlock) && runtime.enableBlock > 0 &&
        Number.isSafeInteger(runtime.currentBlock) && runtime.currentBlock >= 0
      if (!hasEnableHeights || !txidPattern.test(runtime.enableTxId || '')) return false
      const l1Active = runtime.currentBlockL1 >= runtime.enableBlockL1
      const ready = runtime.status >= 100 && runtime.status < 200
      const l2Active = !requireL2 || runtime.currentBlock >= runtime.enableBlock
      return ready && l1Active && l2Active
    }, pollOptions).toBe(true)
    runtime = await readPublicRGBTranscendStatus(url)
    assert.ok(runtime.status >= 100 && runtime.status < 200,
      'Transcend must be READY before the next public-pool operation')
    assert.ok(runtime.currentBlockL1 >= runtime.enableBlockL1,
      'Transcend must reach its exact L1 enable height before Deposit')
    if (requireL2) assert.ok(runtime.currentBlock >= runtime.enableBlock,
      'Transcend must reach its exact SatoshiNet enable height before Withdraw')
    assert.match(runtime.enableTxId, txidPattern,
      'enabled Transcend must expose its real enable transaction ID')
    return runtime
  }
  const assertIdentity = async (target = page, address = fixture.address) => {
    const identity = await target.evaluate(() => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return { address: wallet.address, network: wallet.network, locked: wallet.locked }
    })
    assert.deepEqual(identity, { address, network, locked: false })
  }
  const unlockThroughUI = async () => {
    await expect.poll(() => new URL(page.url()).hash.startsWith('#/unlock'), pollOptions).toBe(true)
    await page.locator('form input[type="password"]').fill(fixture.password)
    await page.locator('form button[type="submit"]').click()
    await expect.poll(() => page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().locked), pollOptions).toBe(false)
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
    await assertIdentity()
  }
  const reopen = async closePage => {
    if (closePage || page.isClosed()) {
      if (!page.isClosed()) await page.close()
      page = await device(context)
    } else {
      await page.reload()
      await ready(page)
    }
    await unlockThroughUI()
  }
  const readyChannelUI = async () => {
    // A cold reload restores the authenticated channel asynchronously. Only
    // the known absent-channel result may wait; other SDK errors still fail.
    await expect.poll(async () => {
      try { return (await readChannel()).status } catch (error) {
        const firstLine = error.message.split(/\r?\n/, 1)[0]
        if (/getCurrentChannel: (not found|channel is nil|channel not found)$/.test(firstLine)) return null
        throw error
      }
    }, pollOptions).toBe(16)
    const channel = await readChannel()
    assert.equal(channel.channelId, channelId)
    await showTab(privateChannelTab)
    await expect.poll(() => page.evaluate(async () => {
      const store = (await import('/store/channel.ts')).useChannelStore()
      return store.channel?.status
    }), pollOptions).toBe(16)
    await expect.poll(() => page.evaluate(async () => {
      const store = (await import('/store/channel.ts')).useChannelStore()
      return store.channel?.pendingSplicing
    }), pollOptions).toBeUndefined()
    await expect(activePanel().getByText('Channel is opening', { exact: true })).toBeHidden()
    await expect(activePanel().getByText('Splicing in', { exact: true })).toBeHidden()
    await expect(balancePanel().getByRole('heading', { level: 2 })).toHaveText(new RegExp('^' + btcText(channelAmount(channel, '::')).split(' ')[0].replace('.', '\\.') + ' / '))
    return channel
  }
  const observeAssetCall = (method, stp = false, expected = null) => page.evaluateHandle(async ({ method, stp, expected }) => {
    const manager = (stp ? await import('/utils/stp.ts') : await import('/utils/sat20.ts')).default
    const original = manager[method]
    const state = { called: false, calls: 0, settled: false, error: '', txid: null, exactArgs: false,
      restore: () => { manager[method] = original } }
    const record = error => {
      const message = String(error?.message ?? error)
      if (stp && method === 'closeChannel') {
        // Allow only known diagnostics; never transfer arbitrary SDK/Core text out of the page.
        const known = ['wallet is not created/unlocked', 'not ready', 'peer is offline', 'peer rpc is not initialized',
          'channel open is already in progress', 'channel close is already in progress', 'channel payment is already in progress',
          'channel splicing is already in progress', 'closed-channel recovery is already in progress',
          'channel lock-with-expand is already in progress', "can't close core channel rightnow"].find(text => text === message)
        if (known) state.error = known
        else if (/^channel is busy(?: bcrt1[0-9a-z]{1,85})?$/.test(message)) state.error = 'channel is busy'
        else if (/^commit height different\. local \d+, remote \d+$/.test(message)) state.error = 'commit height different'
        else state.error = 'unrecognized rejection (details redacted)'
        return
      }
      state.error = message
        .replace(/\b(?:[a-z]{2,}\s+){11,23}[a-z]{2,}\b/gi, '[redacted mnemonic]')
        .replace(/\b(mnemonic|seed|password|passphrase|private\s*key|raw\s*tx|signed\s*tx)\b\s*[:=]\s*[^,;\n]+/gi, '$1=[redacted]')
        .replace(/\b(?:0x)?[0-9a-f]{128,}\b/gi, '[redacted hex]')
        .slice(0, 1200)
    }
    manager[method] = async function (...args) {
      state.called = true
      state.calls += 1
      if (expected) state.exactArgs = args[0] === expected.address && args[1] === expected.asset &&
        String(args[2]) === expected.amount && String(args[5]) === expected.feeRate
      try {
        const result = await original.apply(this, args)
        if (result?.[0]) record(result[0])
        else state.txid = result?.[1]?.txId ?? result?.[1]?.unlockTxId ?? result?.[1]?.lockTxId ?? null
        return result
      } catch (error) {
        record(error)
        throw error
      } finally {
        state.settled = true
      }
    }
    return state
  }, { method, stp, expected })

  const pendingFunding = async (before, submissionError) => {
    let snapshot
    await expect.poll(async () => {
      const rejected = await submissionError?.()
      if (rejected) throw new Error(`PWA operation rejected before funding: ${rejected}`)
      const failure = await page.evaluate(() => window.__SAT20_SPLICE_DIAGNOSTIC__?.error)
      if (failure) throw new Error(`PWA splicing-in rejected before pending funding: ${failure}`)
      snapshot = await control('snapshot')
      return snapshot.l1.pending_txids.length
    }, pollOptions).toBe(1)
    const txid = snapshot.l1.pending_txids[0]
    assert.match(txid, txidPattern)
    assert.ok(!before.l1.confirmed_txids.includes(txid), 'new UI operation reused already confirmed funding')
    assert.deepEqual([...snapshot.l1.confirmed_txids].sort(), [...before.l1.confirmed_txids].sort(), 'L1 confirmed without the test confirmation boundary')
    return { txid, confirmed: [...before.l1.confirmed_txids].sort() }
  }
  const assertSamePending = async funding => {
    const snapshot = await control('snapshot')
    assert.deepEqual([...snapshot.l1.pending_txids].sort(), [funding.txid], 'page recovery changed or duplicated funding')
    assert.deepEqual([...snapshot.l1.confirmed_txids].sort(), funding.confirmed)
  }
  const confirmFunding = async (funding, expectedNodes = fixture.node_count ?? 3, v2 = fixture.pos_v2_active === true,
    rgbContract, privateRGBSplice = false) => {
    const request = rgbContract ? { rgb_contract: rgbContract, funding: funding.txid }
      : privateRGBSplice ? { private_splice_funding: funding.txid } : {}
    const snapshot = await control('confirm-l1', request)
    assertNodes(snapshot, expectedNodes)
    assert.deepEqual(snapshot.l1.pending_txids, [])
    const added = snapshot.l1.confirmed_txids.filter(txid => !funding.confirmed.includes(txid))
    assert.deepEqual(added, [funding.txid], 'confirmation must consume only the operation just submitted')
    const anchors = snapshot.anchors.filter(anchor => anchor.funding_outpoint.startsWith(`${funding.txid}:`))
    assert.equal(anchors.length, 1, 'funding must have exactly one actual confirmed Anchor')
    const anchor = anchors[0]
    assert.match(anchor.txid, txidPattern)
    assert.ok(anchor.height > 0 && anchor.height <= snapshot.height)
    assert.ok(!snapshot.mempool_txids.includes(anchor.txid), 'Anchor remains unconfirmed in the mempool')
    if (v2) {
      assert.ok(anchor.height >= fixture.activation_height, 'v2 case ran before activation')
      assert.equal(anchor.version, 1)
      assert.equal(anchor.lock_time, 0)
      assert.equal(anchor.sequence, 0xfffffffe)
    } else if (fixture.activation_height === 0) {
      assert.equal(fixture.config.Chain, 'regtest')
      assert.equal(fixture.pos_activation_scheduled, false, 'zero activation height must mean an unscheduled upgrade')
    } else assert.ok(anchor.height < fixture.activation_height, 'legacy case accidentally crossed activation')
    console.log(JSON.stringify({ posFunding: funding.txid, anchor: anchor.txid, height: anchor.height }))
    return { snapshot, anchor }
  }
  const assertSignedAnchor = (signed, anchor, current) => {
    const outpoint = `${anchor.txid}:0`
    for (const side of ['localDeAnchorTx', 'remoteDeAnchorTx']) {
      assert.ok(signed[side].includes(outpoint), `${side} was signed for a different Anchor txid`)
      assert.ok(deanchorInputs(current)[side].includes(outpoint), `${side} lost the confirmed Anchor reference`)
    }
  }
  const openAssetOperation = async (operation, token, tab = 'Bitcoin') => {
    await showTab(tab)
    if (operation === 'Splicing in' && !token && tab === 'Bitcoin') {
      // A focused channel case starts with the L1 query disabled. Switching
      // tabs shows its action buttons before the native asset query completes.
      await expect.poll(() => page.evaluate(async minSats => {
        const store = (await import('/store/l1.ts')).useL1Store()
        const native = store.plainList.find(row => row.protocol === '' && row.id === '::' && row.key === '::')
        const available = String(native?.available_amount ?? native?.amount ?? '')
        return /^\d+$/.test(available) && BigInt(available) >= BigInt(minSats)
      }, String(amounts.splicing_btc)), {
        ...pollOptions, message: 'Bitcoin balance must cover the splice-in amount before opening the dialog',
      }).toBe(true)
    }
    let displayLabel
    if (token) {
      await activePanel().getByRole('button', { name: fixture.asset.type, exact: true }).click()
      const { row, label } = await assetRow()
      await expect(row).toHaveCount(1)
      displayLabel = label.toUpperCase()
      await row.getByRole('button', { name: operation, exact: true }).click()
    } else {
      // ChannelActionLabel appends the channel caption to channel action names.
      await balancePanel().getByRole('button', { name: new RegExp(`^${operation}(?:\\s|$)`) }).click()
    }
    const dialog = page.getByRole('dialog')
    const titles = {
      Deposit: 'Deposit Asset', Withdraw: 'Withdraw Asset', Send: 'Send Asset',
      Lock: 'Lock Asset', Unlock: 'Unlock Asset', 'Splicing in': 'Splicing In', 'Splicing out': 'Splicing Out',
    }
    await expect(dialog.getByRole('heading', { name: titles[operation], exact: true })).toBeVisible()
    return { dialog, displayLabel }
  }
  const observeSplicingIn = async () => {
    await page.evaluate(async () => {
      const stp = (await import('/utils/stp.ts')).default
      const original = stp.splicingIn
      const small = value => String(value ?? '').slice(0, 128)
      const sanitize = value => String(value ?? '')
        .replace(/\b(?:[a-z]{2,}\s+){11,23}[a-z]{2,}\b/gi, '[redacted mnemonic]')
        .replace(/\b(mnemonic|seed|password|passphrase|private\s*key|raw\s*tx|signed\s*tx)\b\s*[:=]\s*[^,;\n]+/gi, '$1=[redacted]')
        .replace(/\b(?:0x)?[0-9a-f]{128,}\b/gi, '[redacted hex]')
        .slice(0, 1200)
      const fields = { channelId: '', assetName: '', amount: '', error: '', txId: '', resvId: '' }
      window.__SAT20_SPLICE_DIAGNOSTIC__ = fields
      window.__SAT20_SPLICE_DIAGNOSTIC_CALLS__ = 0
      window.__SAT20_SPLICE_DIAGNOSTIC_SETTLED__ = false
      stp.splicingIn = async function (...args) {
        window.__SAT20_SPLICE_DIAGNOSTIC_CALLS__ += 1
        fields.channelId = small(args[0])
        fields.assetName = small(args[1])
        fields.amount = small(args[5])
        try {
          const result = await original.apply(this, args)
          const error = Array.isArray(result) ? result[0] : undefined
          const value = Array.isArray(result) ? result[1] : undefined
          fields.error = error ? sanitize(error.message ?? error) : ''
          const txId = value?.txId ?? value?.txid ?? value?.TxID
          const resvId = value?.resvId ?? value?.reservationId ?? value?.reservation_id
          fields.txId = small(txId)
          fields.resvId = small(resvId)
          window.__SAT20_SPLICE_DIAGNOSTIC_SETTLED__ = true
          return result
        } catch (error) {
          fields.error = sanitize(error?.message ?? error)
          window.__SAT20_SPLICE_DIAGNOSTIC_SETTLED__ = true
          throw error
        }
      }
    })
  }
  const clickAssetOperation = async (operation, amount, token, tab = 'Bitcoin', markLock) => {
    markLock?.('lock-dialog')
    const { dialog, displayLabel } = await openAssetOperation(operation, token, tab)
    markLock?.('lock-review')
    if (operation === 'Send') await dialog.getByRole('button', { name: 'Normal', exact: true }).click()
    await dialog.getByPlaceholder('Enter amount', { exact: true }).fill(String(amount))
    await expect(dialog.getByPlaceholder('Enter amount', { exact: true })).toHaveValue(String(amount))
    if (token) await expect(dialog.getByText(displayLabel, { exact: true })).toBeVisible()
    if (operation === 'Send') await dialog.getByPlaceholder('Enter address', { exact: true }).fill(fixture.recipient.address)
    await dialog.getByRole('button', { name: 'Confirm', exact: true }).click()
    await expect(dialog.getByRole('heading', { name: 'Please Confirm', exact: true })).toBeVisible()
    if (operation === 'Send') {
      const review = dialog.locator('dl')
      await expect(review.getByText(String(amount) + ' ' + (token ? displayLabel : 'sats'), { exact: true })).toBeVisible()
      await expect(review.getByText(fixture.recipient.address, { exact: true })).toBeVisible()
      await expect(review.getByText(tab, { exact: true })).toBeVisible()
      await expect(review.getByText(network, { exact: true })).toBeVisible()
    }
    markLock?.('lock-final-submit')
    if (fixture.mainWalletFunds === true) t.markMainWalletSubmit()
    await dialog.getByRole('button', { name: 'Confirm', exact: true }).click()
    markLock?.('lock-dialog-close')
    await expect(dialog).toBeHidden()
  }
  const readMainWalletReceipt = async (observation, expectedTx) => {
    await expect.poll(() => observation.evaluate(state => state.settled), pollOptions).toBe(true)
    const seen = await observation.evaluate(({ calls, error, txid, exactArgs }) =>
      ({ calls, rejected: error !== '', txid, exactArgs }))
    assert.equal(seen.calls, 1, 'the approved wallet action must call the native method once')
    assert.equal(seen.rejected, false, 'the original wallet action must succeed without SDK error')
    assert.equal(seen.exactArgs, true, 'the original PWA call must use the exact wallet, asset, amount and fee rate')
    assert.match(seen.txid, txidPattern, 'the original PWA call must return a transaction ID')
    if (expectedTx !== undefined) assert.equal(seen.txid, expectedTx, 'Deposit must return the exact original Bitcoin funding')
    return seen.txid
  }
  const wholeBridgeAmount = data => {
    if (typeof data !== 'object' || data === null) return asInteger(data)
    assert.ok(Number.isInteger(data.Precision) && data.Precision >= 0 && data.Precision <= 18)
    const factor = 10n ** BigInt(data.Precision)
    const exact = asInteger(data.Value)
    assert.equal(exact % factor, 0n, 'bridge amount must represent exact whole units')
    return exact / factor
  }
  const assertMainWalletPayout = async ({ route, asset, amount, quote, feeRate, invoke, payout, token }) => {
    const peers = fixture.config.Peers
    assert.equal(peers.length, 2)
    const bases = new Map(peers.map(item => {
      const [role, key, raw, ...extra] = item.split('@')
      assert.ok(['b', 's'].includes(role) && /^[0-9a-f]{66}$/.test(key) && extra.length === 0)
      const base = new URL(raw)
      assert.ok(base.protocol === 'http:' && base.hostname === '127.0.0.1' && base.port &&
        base.pathname === '/regtest' && !base.username && !base.password && !base.search && !base.hash)
      return [role, base]
    }))
    assert.equal(bases.size, 2, 'read the original same-round STP histories independently')
    assert.notEqual(bases.get('b').origin, bases.get('s').origin)
    let matching
    await expect.poll(async () => {
      matching = await Promise.all([...bases.values()].map(async base => {
        const url = new URL('/regtest/info/contract/history/' + encodeURIComponent(route), base)
        url.search = 'start=0&limit=32'
        const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
        assert.ok(response.ok, 'original public bridge history is unavailable')
        const body = await response.json()
        assert.equal(body.code, 0, 'original public bridge history returned an error')
        const status = typeof body.status === 'string' ? JSON.parse(body.status) : body.status
        if (status?.total === 0 && (status.data === null || status.data?.length === 0)) return null
        assert.ok(Array.isArray(status?.data) && status.data.length <= 32, 'invalid bounded history')
        const exact = status.data.filter(row => typeof row.InUtxo === 'string' &&
          row.InUtxo.startsWith(invoke.txid + ':'))
        assert.ok(exact.length <= 1, 'the original invoke must create exactly one matching bridge order')
        const [item] = exact
        if (!item || item.Done === 0) return null
        const [, indexText, ...rest] = item.InUtxo.split(':')
        assert.ok(rest.length === 0 && /^\d+$/.test(indexText) && Number.isSafeInteger(Number(indexText)) &&
          invoke.vout.some(output => output.n === Number(indexText)), 'bridge history must name the original real invoke output')
        assert.equal(item.Done, 1, 'the original public withdrawal did not settle normally')
        assert.equal(item.Reason, '', 'the original withdrawal must not be rejected or refunded')
        assert.equal(item.OrderType, 7)
        assert.equal(item.Address, fixture.address)
        assert.equal(item.AssetName, asset)
        assert.equal(item.FromL1, false)
        assert.equal(item.ToL1, true)
        assert.equal(wholeBridgeAmount(item.ExpectedAmt), amount)
        assert.equal(wholeBridgeAmount(item.UnitPrice), feeRate)
        assert.equal(asInteger(item.ServiceFee), quote)
        assert.equal(asInteger(item.InValue), quote + (token ? 0n : amount))
        if (token) assert.equal(wholeBridgeAmount(item.OutAmt), amount)
        else assert.equal(asInteger(item.OutValue), amount)
        assert.equal(item.OutTxId, payout, 'bridge history must bind the original L2 invoke to this exact confirmed BTC payment')
        return item.InUtxo
      }))
      return matching.every(Boolean)
    }, pollOptions).toBe(true)
    assert.equal(matching[0], matching[1], 'both real public bridge peers must attest the same invoke output')
  }
  const requireMainWalletRoute = async key => {
    if (fixture.mainWalletFunds !== true) return
    const expected = fixture.publicContracts[key]
    const { url } = await walletCall(page, 'getCrossLayerContractURL', key)
    assert.equal(url, expected, 'the real browser must select the exact native-owned public bridge route')
    return url
  }
  const deposit = async (token, expectedNodes = 3) => {
    const key = token ? (publicRGBKey || fixture.asset.key) : '::'
    await requireMainWalletRoute(key)
    const beforeAmount = publicRGBKey && token
      ? await addressAmount('SatoshiNet', fixture.address, key)
      : await readL2Amount(key)
    const beforeTotal = await readL2Total()
    const before = await control('snapshot')
    assert.deepEqual(before.l1.pending_txids, [])
    // Observe the real call without changing its arguments, result, or errors.
    // A rejected deposit must fail immediately instead of waiting for funding
    // that was correctly never broadcast after a failed durable ACK.
    const mainFeeRate = fixture.mainWalletFunds === true
      ? await page.evaluate(() => String(window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate)) : null
    const observation = await observeAssetCall('deposit', false, mainFeeRate === null ? null : {
      address: fixture.address, asset: key, amount: String(token ? amounts.deposit_asset : amounts.deposit_btc),
      feeRate: mainFeeRate,
    })
    let funding
    try {
      await clickAssetOperation('Deposit', token ? amounts.deposit_asset : amounts.deposit_btc, token)
      funding = await pendingFunding(before, () => observation.evaluate(state => state.error))
      if (fixture.mainWalletFunds === true) await readMainWalletReceipt(observation, funding.txid)
    } finally {
      await observation.evaluate(state => state.restore())
      await observation.dispose()
    }
    const confirmed = await confirmFunding(funding,
      rgbCrossLayer ? fixture.node_count : expectedNodes,
      rgbCrossLayer ? fixture.pos_v2_active === true : true,
      token && fixture.pacePublicRGB ? publicRGBContractURL : undefined)
    if (rgbCrossLayer && token) assert.equal(confirmed.anchor.native_proof, true, 'confirmed public RGB Anchor must carry its committed proof')
    const outputs = confirmed.anchor.outputs.filter(output => output.pk_script.toLowerCase() === walletScript)
    assert.ok(outputs.length, 'public-channel Anchor has no output to the PWA wallet')
    const credited = token
      ? outputs.flatMap(output => output.assets || []).filter(asset => assetKey(asset.Name) === key)
        .reduce((sum, asset) => {
          assert.equal(asset.Amount?.Precision, 0, 'fixture Anchor asset precision must be zero')
          assert.equal(typeof asset.Amount.Value, 'string', 'Anchor asset value must be an exact string')
          return sum + asInteger(asset.Amount.Value)
        }, 0n)
      : outputs.filter(output => !(output.assets || []).length).reduce((sum, output) => sum + asInteger(output.value), 0n)
    const expectedCredit = asInteger(token ? amounts.deposit_asset : amounts.deposit_btc)
    assert.equal(credited, expectedCredit, 'deposit credit must equal the user-confirmed amount; deposit service fee is zero')
    const creditedSats = outputs.reduce((sum, output) => sum + asInteger(output.value), 0n)
    if (rgbCrossLayer && token) {
      assert.equal(asInteger(confirmed.anchor.value), 0n, 'the public RGB Anchor invoice must carry zero sats')
      assert.equal(creditedSats, 0n, 'the public RGB Anchor must credit zero SatoshiNet sats')
      const fundingTx = await readL1Transaction(funding.txid)
      const carrierVout = Number(confirmed.anchor.funding_outpoint.split(':')[1])
      assert.equal(asInteger(fundingTx.outs[carrierVout].value), 330n, 'the BTC RGB carrier must retain its 330 sats')
      console.log(JSON.stringify({ rgbDepositValue: { anchor: confirmed.anchor.txid, bitcoin: '330', satsnet: '0' } }))
    }
    await expect.poll(() => readL2Amount(key), pollOptions).toBe(beforeAmount + credited)
    await expect.poll(readL2Total, pollOptions).toBe(beforeTotal + creditedSats)
    await showTab('SatoshiNet')
    await expect.poll(() => page.evaluate(async () => {
      const store = (await import('/store/l2.ts')).useL2Store()
      return String(store.totalSats)
    }), pollOptions).toBe(String(beforeTotal + creditedSats))
    await expect(balancePanel().getByRole('heading', { level: 2 })).toHaveText(btcText(beforeTotal + creditedSats))
    if (token) {
      await expect.poll(() => page.evaluate(async ({ key, rgb }) => {
        const store = (await import('/store/l2.ts')).useL2Store()
        const assets = rgb ? store.rgb11List : store.sat20List
        return assets.filter(asset => asset.key === key)
          .reduce((sum, asset) => sum + BigInt(String(asset.amount)), 0n).toString()
      }, { key, rgb: rgbCrossLayer }), pollOptions).toBe(String(beforeAmount + credited))
      await assertAssetVisible(beforeAmount + credited)
    }
    latestDeposit = { funding, anchor: confirmed.anchor, key, amount: beforeAmount + credited }
    return confirmed
  }

  const readSummary = async (chain, address, firstOfflineL2 = false) => {
    const response = await page.evaluate(async ({ chain, address, network, firstOfflineL2 }) => {
      const api = chain === 'Bitcoin'
        ? (await import('/apis/ordx.ts')).default : (await import('/apis/satnet.ts')).default
      if (firstOfflineL2) {
        // Same SatoshiNet address summary as getAddressSummary, but a failing
        // HTTP status must never certify that the newly issued asset is absent.
        const url = api.generatePath(`v3/address/summary/${encodeURIComponent(address)}`, network)
        const reply = await fetch(url, { redirect: 'error' })
        if (!reply.ok) throw new Error('initial SatoshiNet address summary HTTP failure')
        return reply.json()
      }
      return api.getAddressSummary({ address, network })
    }, { chain, address, network, firstOfflineL2 })
    assert.equal(response.code, 0, response.msg)
    assert.ok(Array.isArray(response.data))
    return response.data
  }
  const summaryAmount = (summary, key) => summary
    .filter(asset => key === '::'
      ? asset.Name.Protocol === '' && asset.Name.Type === '*' : assetKey(asset.Name) === key)
    .reduce((sum, asset) => sum + asInteger(asset.Amount), 0n)
  const rgbState = () => walletCall(page, 'getRGB11View')
  const rgbStateAmount = (state, key) => state.assets
    .filter(asset => asset.asset === key)
    .reduce((sum, asset) => {
      assert.equal(asset.precision, 0)
      return sum + asInteger(asset.available)
    }, 0n)
  const rgbCarriers = (key, state) => state.locks.flatMap(lock => {
    if (lock.chain !== 'btc' || lock.scope !== 'current' || lock.reason !== 'rgb') return []
    const asset = lock.assets?.find(item => item.asset === key)
    if (!asset) return []
    assert.equal(asset.precision, 0)
    return [{ outpoint: lock.outpoint, amount: asInteger(asset.amount) }]
  })
  const addressAmount = async (chain, address, key, firstOfflineL2 = false) => {
    if (rgbCrossLayer && chain === 'Bitcoin' && address === fixture.address && key === fixture.asset.key) {
      return rgbStateAmount(await rgbState(), key)
    }
    const rows = await readSummary(chain, address, firstOfflineL2)
    if (firstOfflineL2) {
      // GetAssetSummaryInAddressV3 always emits one all-sats row, even if
      // the address has no UTXOs. An empty or partial-shaped reply is not zero.
      const seen = new Set()
      let nativeTotal = false
      for (const row of rows) {
        const name = row?.Name
        assert.ok(name && [name.Protocol, name.Type, name.Ticker].every(v => typeof v === 'string'),
          'initial SatoshiNet summary has an unidentified asset')
        const id = JSON.stringify([name.Protocol, name.Type, name.Ticker])
        assert.ok(!seen.has(id), 'initial SatoshiNet summary has duplicate asset rows')
        seen.add(id)
        assert.ok(typeof row.Amount === 'string' && /^\d+(?:\.\d+)?$/.test(row.Amount) &&
          Number.isSafeInteger(row.Precision) && row.Precision >= 0 &&
          (row.Amount.split('.')[1]?.length ?? 0) <= row.Precision &&
          Number.isSafeInteger(row.BindingSat),
        'initial SatoshiNet summary has a malformed asset row')
        if (name.Protocol === '' && name.Type === '*' && name.Ticker === '') {
          assert.equal(row.Precision, 0, 'the SatoshiNet all-sats total must have integer precision')
          asInteger(row.Amount)
          nativeTotal = true
        }
      }
      assert.ok(nativeTotal, 'initial SatoshiNet summary lacks the all-sats total')
    }
    return summaryAmount(rows, key)
  }
  const assertWalletBalanceUI = async (chain, token = false, markLock, lockExpected) => {
    markLock?.('wallet-summary')
    const summary = await readSummary(chain, fixture.address)
    const total = summaryAmount(summary, '::')
    if (lockExpected !== undefined) {
      assert.ok(chain === 'SatoshiNet' && token && fixture.asset.key === 'ordx:f:pwapos',
        'expected a main-wallet private ORDX Lock readback')
      const nativeRows = summary.filter(({ Name }) => Name.Protocol === '' && Name.Type === '*')
      // The existing UI heading must show this funded, settled total, not a
      // zero placeholder while the wallet's ORDX list has yet to populate.
      assert.ok(nativeRows.length === 1 && lockExpected.native > 0n && total === lockExpected.native,
        'indexed native total must equal the independently verified funded Lock balance')
    }
    // Switching tabs triggers the same refresh as a returning wallet user.
    markLock?.('wallet-navigation')
    await showTab(chain === 'Bitcoin' ? 'SatoshiNet' : 'Bitcoin')
    await showTab(chain)
    markLock?.('wallet-native-heading')
    await expect(balancePanel().getByRole('heading', { level: 2 })).toHaveText(btcText(total), { timeout: 90000 })
    if (token) {
      if (rgbCrossLayer && chain === 'Bitcoin') {
        await assertAssetVisible(rgbStateAmount(await rgbState(), fixture.asset.key))
      } else if (rgbCrossLayer && chain === 'SatoshiNet') {
        const amount = await readL2Amount(publicRGBKey || fixture.asset.chainKey)
        if (amount > 0n) await assertAssetVisible(amount)
      } else {
        markLock?.('wallet-indexed-asset', { native_heading_verified: true })
        const amount = summaryAmount(summary, fixture.asset.key)
        let absentORDX
        if (lockExpected !== undefined) {
          const exact = summary.filter(asset => assetKey(asset.Name) === fixture.asset.key)
          assert.ok(exact.length <= 1, 'duplicate exact ORDX entry in the indexed summary')
          assert.ok(amount === lockExpected.asset && (exact.length === 1 || lockExpected.asset === 0n),
            'indexed ORDX must match the independently verified Lock balance')
          if (exact.length === 0) absentORDX = summary.filter(({ Name }) => Name.Protocol === 'ordx' && Name.Type !== 'n')
          markLock?.('wallet-indexed-asset-verified', { indexed_token_present: exact.length === 1 })
        }
        markLock?.('wallet-asset-display', { indexed_token_zero: amount === 0n })
        await assertAssetVisible(amount, markLock, lockExpected === undefined ? undefined :
          { absentORDX, explicitZero: amount === 0n && absentORDX === undefined })
      }
    }
  }
  const operationLogs = async () => {
    const response = await page.evaluate(() => window.sat20wallet_operation_log.getOperationLogs())
    assert.equal(response.code, 0, response.msg)
    const logs = response.data
    assert.ok(Array.isArray(logs))
    return logs
  }
  const newOperationTx = async (action, beforeLogs) => {
    const oldIDs = new Set(beforeLogs.map(log => log.id))
    let receipt
    await expect.poll(async () => {
      const added = (await operationLogs()).filter(log => log.kind === action && !oldIDs.has(log.id))
      assert.ok(added.length <= 1, 'one UI confirmation created multiple operation receipts')
      receipt = added[0]
      if (receipt?.status === 'failed') throw new Error(JSON.stringify(receipt))
      return receipt?.status === 'succeeded' && txidPattern.test(receipt.tx_ids[0] || '')
    }, pollOptions).toBe(true)
    return receipt.tx_ids[0]
  }
  const readL1Transaction = async txid => {
    const response = await page.evaluate(async ({ txid, network }) => {
      const api = (await import('/apis/ordx.ts')).default
      return api.getTxRaw({ txid, network })
    }, { txid, network })
    assert.equal(response.code, 0, response.msg)
    assert.match(response.data, /^[0-9a-f]+$/i)
    const tx = Transaction.fromHex(response.data)
    assert.equal(tx.getId(), txid)
    assert.ok(tx.ins.length > 0 && tx.ins.every(input => input.witness.length > 0), 'L1 transfer lacks signed inputs')
    return tx
  }
  const confirmL1Payment = async funding => {
    const snapshot = await control('confirm-l1', { wait_anchors: false })
    assert.ok(snapshot.l1.confirmed_txids.includes(funding.txid))
    assert.deepEqual(snapshot.l1.pending_txids, [])
    assert.deepEqual(snapshot.l1.confirmed_txids.filter(txid => !funding.confirmed.includes(txid)), [funding.txid])
    return readL1Transaction(funding.txid)
  }
  const confirmedL2Transaction = async (txid, requireBoth = false) => {
    assert.match(txid, txidPattern)
    const request = requireBoth ? { txid, require_both: true } : { txid }
    let tx
    await expect.poll(async () => {
      tx = await control('transaction', request)
      return tx !== null
    }, pollOptions).toBe(true)
    if (!tx.confirmations && !fixture.realSatoshiNetFunds) await control('mine')
    await expect.poll(async () => {
      tx = await control('transaction', request)
      return (tx?.confirmations || 0) >= 1
    }, pollOptions).toBe(true)
    assert.equal(tx.txid, txid)
    assert.match(tx.blockhash, txidPattern)
    assert.ok(Array.isArray(tx.vout) && tx.vout.length > 0)
    return tx
  }
  const rpcOutputs = tx => tx.vout.map(output => {
    assert.equal(typeof output.value, 'number')
    const sats = Math.round(output.value * 1e8)
    assert.ok(Math.abs(output.value * 1e8 - sats) < 0.000001, 'RPC BTC value contains fractional sats')
    return { value: asInteger(sats), script: output.scriptPubKey.hex, assets: output.Assets || [] }
  })
  const splitThroughUI = async (token, amount) => {
    const { dialog } = await openAssetOperation('Send', token)
    const walletUrl = page.url()
    const advanced = dialog.getByRole('button', { name: 'Advanced', exact: true })
    // This is a normal availability requirement, including ORDX. A disabled
    // control is a failure; the test never enables it or bypasses the UI.
    await expect(advanced).toBeEnabled()
    await advanced.click()
    await dialog.getByPlaceholder('Enter amount', { exact: true }).fill(String(amount))
    await dialog.getByPlaceholder('Enter repeat times', { exact: true }).fill('2')
    await dialog.getByPlaceholder('Enter address', { exact: true }).fill(fixture.recipient.address)
    await dialog.getByRole('button', { name: 'Review split', exact: true }).click()
    const review = dialog.locator('section[aria-live="polite"]')
    await expect(review.getByRole('heading', { name: 'Confirm Asset Split', exact: true })).toBeVisible()
    await expect(review.getByText(fixture.recipient.address, { exact: true })).toBeVisible()
    await expect(review.getByText(`Bitcoin / ${network}`, { exact: true })).toBeVisible()
    await expect(review.getByText(token ? fixture.asset.key : 'BTC (sats)', { exact: true })).toBeVisible()
    await expect(review.locator('dd').filter({ hasText: new RegExp('^' + String(amount) + (token ? '' : ' sats') + '$') })).toHaveCount(1)
    await expect(review.locator('dd').filter({ hasText: new RegExp('^' + String(amount * 2n) + (token ? '' : ' sats') + '$') })).toHaveCount(1)
    const pageLife = await page.evaluateHandle(() => {
      const state = { hidden: false }
      window.addEventListener('pagehide', () => { state.hidden = true }, { once: true })
      return state
    })
    try {
      await review.getByRole('button', { name: 'Confirm', exact: true }).click()
      await expect(dialog).toBeHidden()
      // The old handler navigated back after 300 ms. A new document cannot
      // reuse this handle; a round trip through the page cache records pagehide.
      await page.waitForTimeout(600)
      assert.ok(await page.evaluate(state => !state.hidden, pageLife), 'split left the wallet document')
      await expect(page).toHaveURL(walletUrl)
      await expect(dialog).toBeHidden()
      const { dialog: reopened } = await openAssetOperation('Send', token)
      await reopened.getByRole('button', { name: 'Close', exact: true }).click()
      await expect(reopened).toBeHidden()
    } finally {
      await pageLife.dispose()
    }
  }
  const sendL1 = async (token, split = false) => {
    await waitForAccountWrite(page, accountCall)
    const key = token ? fixture.asset.key : '::'
    const amount = token ? 400n : (split ? 1000n : 2000n)
    const count = split ? 2n : 1n
    const before = await control('snapshot')
    assert.deepEqual(before.l1.pending_txids, [])
    const sourceBefore = await addressAmount('Bitcoin', fixture.address, key)
    const recipientBefore = await addressAmount('Bitcoin', fixture.recipient.address, key)
    const recipientSatsBefore = await addressAmount('Bitcoin', fixture.recipient.address, '::')
    const logs = await operationLogs()
    if (split) await splitThroughUI(token, amount)
    else await clickAssetOperation('Send', amount, token)
    const txid = await newOperationTx(split ? 'split_send_l1' : 'send_asset_l1', logs)
    const funding = await pendingFunding(before)
    assert.equal(txid, funding.txid)
    const tx = await confirmL1Payment(funding)
    const paid = tx.outs.filter(output => output.script.toString('hex') === recipientScript)
    assert.equal(paid.length, Number(count), 'recipient output count differs from the UI review')
    // PWAPOS has binding ratio 1, and these amounts exceed L1 dust.
    for (const output of paid) assert.equal(asInteger(output.value), amount)
    const creditSats = paid.reduce((sum, output) => sum + asInteger(output.value), 0n)
    await expect.poll(() => addressAmount('Bitcoin', fixture.recipient.address, key), pollOptions).toBe(recipientBefore + amount * count)
    assert.equal(await addressAmount('Bitcoin', fixture.recipient.address, '::'), recipientSatsBefore + creditSats)
    const sourceAfter = await addressAmount('Bitcoin', fixture.address, key)
    if (token) assert.equal(sourceAfter, sourceBefore - amount * count)
    else assert.ok(sourceAfter < sourceBefore - amount * count, 'sender did not pay the requested amount and a network fee')
    console.log(JSON.stringify({ pwaTransfer: txid, chain: 'Bitcoin', asset: key, amount: String(amount), outputs: Number(count) }))
    if (split) await reopen(false)
    await assertWalletBalanceUI('Bitcoin', token)
  }
  const sendL2 = async (token, verifyReload = false) => {
    const key = token ? fixture.asset.key : '::'
    const amount = token ? 50n : 2000n
    if (!token) {
      await showTab('SatoshiNet')
      await expect.poll(async () => page.evaluate(async ({ address, network }) => {
        try {
          const wallet = window.__SAT20_PWA_VERIFY__?.useWalletStore()
          const { useL2Store } = await import('/store/l2.ts')
          const l2 = useL2Store()
          const selected = [...document.querySelectorAll('[role="tab"][aria-selected="true"]')]
            .some(node => String(node.textContent || '').replace(/\s+/g, ' ').trim() === 'SatoshiNet')
          const plain = Array.isArray(l2.plainList) ? l2.plainList.filter(item =>
            item.id === '::' && item.key === '::' && item.protocol === '' && item.type === '*') : []
          if (!selected || wallet?.address !== address || wallet?.network !== network || plain.length !== 1) return false
          const amount = String(plain[0].amount ?? '')
          const total = String(l2.totalSats ?? '')
          return /^\d+$/.test(amount) && /^\d+$/.test(total) &&
            BigInt(amount) > 0n && BigInt(amount) === BigInt(total)
        } catch {
          return false
        }
      }, { address: fixture.address, network }), pollOptions).toBe(true)
    }
    const sourceBefore = await addressAmount('SatoshiNet', fixture.address, key)
    const sourceSatsBefore = await readL2Total()
    const recipientBefore = await addressAmount('SatoshiNet', fixture.recipient.address, key)
    const recipientSatsBefore = await addressAmount('SatoshiNet', fixture.recipient.address, '::')
    let before
    if (verifyReload) {
      assert.ok(token && network === 'regtest' && fixture.mainWalletFunds === true &&
        fixture.realSatoshiNetFunds === true && fixture.node_count === 2 && key === 'ordx:f:pwapos',
        'the reload leaf uses the original funded main-wallet private test network')
      assert.ok(latestDeposit?.key === key && sourceBefore === latestDeposit.amount - 400n && sourceBefore > amount,
        'the exact ordinary wallet asset must remain after the original public deposit and withdrawal')
      before = await control('snapshot')
      assert.deepEqual(before.l1.pending_txids, [])
      assert.deepEqual(before.mempool_txids, [])
    }
    const logs = await operationLogs()
    await clickAssetOperation('Send', amount, token, 'SatoshiNet')
    const txid = await newOperationTx('send_asset_l2', logs)
    const tx = await confirmedL2Transaction(txid, verifyReload)
    const paid = rpcOutputs(tx).filter(output => output.script === recipientScript)
    assert.equal(paid.length, 1)
    const credit = token ? paid[0].assets.filter(asset => assetKey(asset.Name) === key)
      .reduce((sum, asset) => sum + asInteger(asset.Amount), 0n) : paid[0].value
    assert.equal(credit, amount)
    await expect.poll(() => addressAmount('SatoshiNet', fixture.recipient.address, key), pollOptions).toBe(recipientBefore + amount)
    await expect.poll(() => addressAmount('SatoshiNet', fixture.recipient.address, '::'), pollOptions).toBe(recipientSatsBefore + paid[0].value)
    await expect.poll(readL2Total, pollOptions).toBe(sourceSatsBefore - paid[0].value - 10n)
    if (token) assert.equal(await addressAmount('SatoshiNet', fixture.address, key), sourceBefore - amount)
    if (!verifyReload) console.log(JSON.stringify({ pwaTransfer: txid, chain: 'SatoshiNet', asset: key, amount: String(amount) }))
    await assertWalletBalanceUI('SatoshiNet', token)
    if (verifyReload) {
      const after = await control('snapshot')
      assert.deepEqual(after.l1, before.l1, 'the ordinary L2 transfer must not change Bitcoin')
      assert.deepEqual(after.mempool_txids, [])
      const oldIDs = new Set(logs.map(log => log.id))
      const sent = async () => (await operationLogs()).filter(log => log.kind === 'send_asset_l2' && !oldIDs.has(log.id))
      const records = await sent()
      assert.equal(records.length, 1, 'the single UI confirmation must leave one ordinary transfer receipt')
      assert.equal(records[0].status, 'succeeded')
      assert.deepEqual(records[0].tx_ids, [txid])
      await reopen(false)
      await showTab('SatoshiNet')
      await expect.poll(() => readL2Amount(key), pollOptions).toBe(sourceBefore - amount)
      await expect.poll(readL2Total, pollOptions).toBe(sourceSatsBefore - paid[0].value - 10n)
      await expect.poll(() => addressAmount('SatoshiNet', fixture.recipient.address, key), pollOptions).toBe(recipientBefore + amount)
      await expect.poll(() => addressAmount('SatoshiNet', fixture.recipient.address, '::'), pollOptions).toBe(recipientSatsBefore + paid[0].value)
      await assertWalletBalanceUI('SatoshiNet', true)
      const reloaded = await sent()
      assert.deepEqual(reloaded.map(log => [log.id, log.status, log.tx_ids]),
        [[records[0].id, 'succeeded', [txid]]], 'reload must retain the original receipt without a second send')
      assert.deepEqual(await control('snapshot'), after, 'reloading the confirmed transfer must not change either test chain')
      console.log(JSON.stringify({ event: 'main-wallet-ordinary-ordx', confirmation: 'same-on-both-nodes', reload: 'same-receipt' }))
    }
  }
  const rgbPrioritySend = async () => {
    const { rgbPriClick, rgbPriImport } = t
    const key = fixture.asset.key, amount = 5n
    const messages = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
    assert.match(key, rgbNamePattern)
    assert.equal(fixture.asset.chainKey, key)
    const label = key.split(':').at(-1)
    const peers = fixture.rgbPriorityL2Indexers.map(value => new URL(value))
    assert.equal(peers.length, 2)
    assert.notEqual(peers[0].origin, peers[1].origin)
    for (const peer of peers) assert.ok(peer.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(peer.hostname) &&
      peer.port && !peer.username && !peer.password && peer.pathname === '/regtest')
    const readPeer = async (peer, path) => {
      const response = await fetch(new URL(peer.pathname + path, peer), { redirect: 'error', signal: AbortSignal.timeout(10000) })
      assert.ok(response.ok)
      const body = await response.json()
      assert.equal(body.code, 0)
      return body.data
    }
    const byPeer = () => Promise.all(peers.map(async peer => {
      const [src, dest] = await Promise.all([
        readPeer(peer, '/v3/address/summary/' + fixture.address),
        readPeer(peer, '/v3/address/summary/' + fixture.recipient.address),
      ])
      assert.ok(Array.isArray(src) && Array.isArray(dest))
      return [summaryAmount(src, key), summaryAmount(dest, key), summaryAmount(src, '::'), summaryAmount(dest, '::')]
    }))
    const balance = async (target, address) => {
      const value = await walletCall(target, 'getAssetAmount_SatsNet', address, key)
      return [asInteger(value.availableAmt), asInteger(value.lockedAmt)]
    }
    const selectRGB = async target => {
      const tab = target.getByRole('tab', { name: 'SatoshiNet', exact: true })
      const panel = target.getByRole('tabpanel', { name: 'SatoshiNet', exact: true })
      await rgbPriClick(tab, 'l2-open-satoshinet', () => expect(panel).toBeVisible())
      await panel.getByRole('button', { name: 'RGB', exact: true }).click()
      return panel
    }
    const pickRow = (panel, target) => panel.locator('div.bg-muted.border').filter({ has: target.getByText(label, { exact: true }) })
    const shown = (row, qty) => expect(row.locator('div.text-sm.font-semibold.text-zinc-300')).toHaveText(String(qty), { timeout: 30000 })
    const receiver = await device()
    try {
      await rgbPriImport(receiver, fixture.recipient, 'l2-import-recipient')
      const recipientPanel = await selectRGB(receiver)
      const panel = await selectRGB(page)
      const sourceRow = pickRow(panel, page)
      await expect(sourceRow).toHaveCount(1, { timeout: 30000 })
      const { row } = await assetRow()
      await shown(row, 40n)
      await expect(pickRow(recipientPanel, receiver)).toHaveCount(0)
      const ticker = JSON.parse((await walletCall(page, 'getTickerInfo', key)).ticker)
      assert.equal(assetKey(ticker.name), key, 'confirmed input uses a different canonical RGB asset')
      await expect.poll(() => balance(page, fixture.address), pollOptions).toEqual([40n, 0n])
      await expect.poll(() => balance(receiver, fixture.recipient.address), pollOptions).toEqual([0n, 0n])
      const baseline = await byPeer()
      assert.deepEqual(baseline[1], baseline[0])
      assert.deepEqual(baseline[0].slice(0, 2), [40n, 0n])
      const before = await control('snapshot')
      assert.deepEqual(before.l1.pending_txids, [])
      assert.deepEqual(before.mempool_txids, [])
      const l1Broadcasts = []
      const l2BroadcastWatch = request => {
        if (request.method() !== 'POST') return
        const url = new URL(request.url())
        const endpoint = fixture.config.IndexerL1
        if (url.host === endpoint.Host && /\/(?:btc\/txs?|bitcoin\/tx\/broadcast)$/.test(url.pathname)) {
          l1Broadcasts.push('bitcoin')
        }
      }
      page.context().on('request', l2BroadcastWatch)
      try {
        const logs = await operationLogs()
        const form = page.getByRole('dialog')
        await rgbPriClick(row.getByRole('button', { name: 'Send', exact: true }), 'l2-open-send', () =>
          expect(form.getByRole('heading', { name: 'Send Asset', exact: true })).toBeVisible({ timeout: 30000 }))
        await form.getByRole('button', { name: 'Normal', exact: true }).click()
        await expect(form.getByRole('button', { name: 'Advanced', exact: true })).toBeDisabled()
        await form.getByPlaceholder('Enter amount', { exact: true }).fill(String(amount))
        await form.getByPlaceholder('Enter address', { exact: true }).fill(fixture.recipient.address)
        await rgbPriClick(form.getByRole('button', { name: 'Confirm', exact: true }), 'l2-preview-send', () =>
          expect(form.getByRole('heading', { name: 'Please Confirm', exact: true })).toBeVisible({ timeout: 30000 }))
        const review = form.locator('dl')
        for (const field of [String(amount) + ' ' + key.toUpperCase(), fixture.recipient.address, 'SatoshiNet', 'regtest']) {
          await expect(review.getByText(field, { exact: true })).toBeVisible()
        }
        const originalIDs = new Set(logs.map(log => log.id))
        assert.ok((await operationLogs()).every(log => log.kind !== 'send_asset_l2' || originalIDs.has(log.id)),
          'a preview must not submit the SatoshiNet transfer')
        await rgbPriClick(form.getByRole('button', { name: 'Confirm', exact: true }), 'l2-submit-send', async () => {
          await expect(form).toBeHidden()
          await expect(page.getByText(messages.walletComponents.sendSuccess, { exact: true })).toBeVisible({ timeout: 30000 })
        })
        const txid = await newOperationTx('send_asset_l2', logs)
        const submitted = performance.now()
        const tx = await confirmedL2Transaction(txid)
        let sameTx
        await expect.poll(async () => {
          try {
            sameTx = await Promise.all(peers.map(async peer => {
              const info = await readPeer(peer, '/btc/tx/simpleinfo/' + txid)
              assert.equal(info.txid, txid)
              assert.ok(info.block_height > before.height && info.confirmations >= 1)
              const hash = await readPeer(peer, '/btc/block/blockhash/' + info.block_height)
              assert.equal(hash, tx.blockhash)
              const raw = await readPeer(peer, '/btc/rawtx/' + txid)
              assert.match(raw, /^(?:[0-9a-f]{2})+$/i)
              return { height: info.block_height, raw }
            }))
            assert.deepEqual(sameTx[0], sameTx[1], 'both live peers must index the identical actual signed transaction')
            return sameTx[0].raw.toLowerCase() === tx.hex.toLowerCase()
          } catch { return false }
        }, { ...pollOptions, message: 'both live peers must confirm the exact signed L2 transaction in the same actual block' }).toBe(true)
        const confirmationMs = Math.round(performance.now() - submitted)
        const rgbAmount = output => output.assets.filter(asset => assetKey(asset.Name) === key)
          .reduce((sum, asset) => sum + asInteger(asset.Amount), 0n)
        const outputs = rpcOutputs(tx)
        const paid = outputs.filter(output => output.script === recipientScript)
        const returned = outputs.filter(output => output.script === walletScript).reduce((v, output) => v + rgbAmount(output), 0n)
        assert.equal(paid.length, 1)
        assert.equal(rgbAmount(paid[0]), amount)
        assert.equal(returned, baseline[0][0] - amount, 'the rest of this exact RGB belongs to the sender change')
        assert.equal(outputs.reduce((v, output) => v + rgbAmount(output), 0n), baseline[0][0])
        const expected = [40n - amount, amount, baseline[0][2] - paid[0].value - 10n, baseline[0][3] + paid[0].value]
        await expect.poll(byPeer, pollOptions).toEqual([expected, expected])
        await expect.poll(() => balance(page, fixture.address), pollOptions).toEqual([35n, 0n])
        await expect.poll(() => balance(receiver, fixture.recipient.address), pollOptions).toEqual([5n, 0n])
        await showTab('Bitcoin')
        await selectRGB(page)
        await receiver.getByRole('tab', { name: 'Bitcoin', exact: true }).click()
        await selectRGB(receiver)
        await shown(pickRow(panel, page), 35n)
        await shown(pickRow(recipientPanel, receiver), 5n)
        const after = await control('snapshot')
        assert.deepEqual(l1Broadcasts, [], 'ordinary SatoshiNet Send must not request Bitcoin broadcast')
        assert.deepEqual(after.l1, before.l1, 'ordinary SatoshiNet Send must not change Bitcoin')
        return { metrics: { asset: key, amount: String(amount), txid, confirmation_ms: confirmationMs,
          l2_height: sameTx[0].height, sender: '35', recipient: '5', fee_sats: '10', l1_untouched: true } }
      } finally { page.context().off('request', l2BroadcastWatch) }
    } finally { await receiver.context().close() }
  }

  const privateRoundTrip = async token => {
    const rgb = token && rgbCrossLayer
    const key = token ? (rgb ? fixture.asset.chainKey : fixture.asset.key) : '::'
    const amount = rgb ? 1n : token ? 100n : 4000n
    const beforeBitcoin = rgb ? (await control('snapshot')).l1 : null
    if (!token && fixture.privateBTCRoundTripResume) {
      const original = fixture.privateBTCRoundTripResume
      const snapshot = await control('snapshot')
      const unlockedTx = await confirmedL2Transaction(original.unlock_txid)
      const lockedTx = await confirmedL2Transaction(original.lock_txid)
      const sourceTx = await confirmedL2Transaction(original.source_txid)
      const sourceOutputs = rpcOutputs(sourceTx).filter(output => output.script === walletScript)
      assert.equal(sourceOutputs.length, 1)
      const beforeAmount = sourceOutputs[0].value
      const channelScript = bitcoinAddress.toOutputScript(channelId, bitcoinNetwork).toString('hex')
      const inputs = async tx => Promise.all(tx.vin.map(async input => {
        const parent = await confirmedL2Transaction(input.txid)
        const output = rpcOutputs(parent)[input.vout]
        assert.ok(output)
        return { ...output, point: `${input.txid}:${input.vout}` }
      }))
      const unlockInputs = await inputs(unlockedTx)
      const unlockOutputs = rpcOutputs(unlockedTx)
      const lockInputs = await inputs(lockedTx)
      const lockOutputs = rpcOutputs(lockedTx)
      const total = outputs => outputs.reduce((sum, output) => sum + output.value, 0n)
      const owned = outputs => outputs.filter(output => output.script === walletScript)
      const collateral = outputs => outputs.filter(output => output.script === channelScript)
      assert.ok([...unlockInputs, ...unlockOutputs, ...lockInputs, ...lockOutputs].every(output => !output.assets.length),
        'this BTC continuation must not consume or move token assets')
      assert.equal(total(unlockInputs) - total(unlockOutputs), 10n)
      assert.equal(total(lockInputs) - total(lockOutputs), 10n)
      assert.equal(owned(unlockInputs).length, 1)
      assert.equal(owned(unlockInputs)[0].point, `${original.source_txid}:0`)
      assert.equal(total(owned(unlockInputs)), beforeAmount)
      assert.equal(total(owned(unlockOutputs)), beforeAmount + amount - 10n)
      assert.equal(total(collateral(unlockInputs)) - total(collateral(unlockOutputs)), amount)
      assert.deepEqual(lockInputs.map(input => input.point).sort(), unlockedTx.vout
        .filter(output => output.scriptPubKey.hex === walletScript)
        .map(output => `${unlockedTx.txid}:${output.n}`).sort())
      assert.equal(total(collateral(lockOutputs)) - total(collateral(lockInputs)), amount)
      assert.equal(total(owned(lockOutputs)), beforeAmount - 20n)
      let beforeChannelAmount = 0n
      for (const id of original.anchor_txids) {
        beforeChannelAmount += total(collateral(rpcOutputs(await confirmedL2Transaction(id))))
      }
      const channel = await readyChannelUI()
      assert.equal(channel.lastPaymentId, original.lock_txid)
      assert.equal(channelAmount(channel, '::'), beforeChannelAmount)
      assert.deepEqual(channelBalances(channel), [{ key: '::', amount: String(beforeChannelAmount), binding: 1 }])
      await expect.poll(() => readL2Amount('::'), pollOptions).toBe(beforeAmount - 20n)
      await expect.poll(readL2Total, pollOptions).toBe(beforeAmount - 20n)
      await reopen(false)
      assert.equal((await readyChannelUI()).lastPaymentId, original.lock_txid)
      await assertWalletBalanceUI('SatoshiNet')
      assert.deepEqual(await control('snapshot'), snapshot, 'original private payments readback must not broadcast or mine')
      console.log(JSON.stringify({ privateBTCReadback: original, beforeAmount: String(beforeAmount),
        channelAmount: String(beforeChannelAmount), finalAmount: String(beforeAmount - 20n) }))
      return
    }
    const before = await readChannel()
    const sourceBefore = await readL2Amount(key)
    const satsBefore = await readL2Total()
    const submit = async (action, tab) => {
      const observation = await observeAssetCall(action === 'Unlock' ? 'unlockFromChannel' : 'lockToChannel', true)
      let call
      try {
        await clickAssetOperation(action, amount, token, tab)
        await expect.poll(() => observation.evaluate(value => value.settled), {
          ...pollOptions, message: `${action} did not finish in the wallet SDK`,
        }).toBe(true)
        call = await observation.evaluate(value => ({ error: value.error, txid: value.txid }))
      } finally {
        await observation.evaluate(value => value.restore())
        await observation.dispose()
      }
      assert.equal(call.error, '', `${action} was rejected by the wallet SDK: ${call.error}`)
      assert.match(call.txid ?? '', txidPattern, `${action} did not return a SatoshiNet transaction ID`)
      return call.txid
    }
    // Unlock first gives the peer an equivalent balance, so locking it back
    // exercises the ordinary funded channel without an unrelated expansion.
    let unlockTxID
    if (rgb) {
      assert.ok(await readL2Amount('::') >= asInteger(fixture.rgbCrossLayerFunding.channel_fee_budget),
        'ordinary-2 must keep enough plain sats to pay the two private SatoshiNet transaction fees')
      unlockTxID = await submit('Unlock', privateChannelTab)
    } else await clickAssetOperation('Unlock', amount, token, privateChannelTab)
    await expect.poll(async () => channelAmount(await readChannel(), key), pollOptions).toBe(channelAmount(before, key) - amount)
    const unlocked = await readyChannelUI()
    assert.notEqual(unlocked.lastPaymentId, before.lastPaymentId)
    if (rgb) assert.equal(unlocked.lastPaymentId, unlockTxID)
    await confirmedL2Transaction(unlocked.lastPaymentId)
    await expect.poll(() => readL2Amount(key), pollOptions).toBe(sourceBefore + amount - (token ? 0n : 10n))
    if (!rgb) await expect.poll(readL2Total, pollOptions).toBe(satsBefore + amount - 10n)
    await assertWalletBalanceUI('SatoshiNet', token)
    // Only the original main-wallet ORDX return leg emits these checkpoints.
    const mainORDXLock = fixture.mainWalletFunds === true && token && !rgb
    const markLock = mainORDXLock ? t.markMainWalletLock : undefined
    markLock?.('lock-submit', { token_before_zero: sourceBefore === 0n })
    let lockTxID
    if (rgb) lockTxID = await submit('Lock', 'SatoshiNet')
    else await clickAssetOperation('Lock', amount, token, 'SatoshiNet', markLock)
    markLock?.('channel-amount')
    await expect.poll(async () => channelAmount(await readChannel(), key), pollOptions).toBe(channelAmount(before, key))
    markLock?.('channel-ready', { channel_amount_verified: true })
    const locked = await readyChannelUI()
    markLock?.('lock-payment', { channel_ready_verified: true })
    assert.notEqual(locked.lastPaymentId, unlocked.lastPaymentId)
    if (rgb) assert.equal(locked.lastPaymentId, lockTxID)
    markLock?.('lock-confirmation')
    await confirmedL2Transaction(locked.lastPaymentId)
    markLock?.('channel-balances', { lock_confirmation_verified: true })
    assert.deepEqual(channelBalances(locked), channelBalances(before))
    markLock?.('wallet-token-balance', { channel_balances_verified: true })
    await expect.poll(() => readL2Amount(key), pollOptions).toBe(sourceBefore - (token ? 0n : 20n))
    if (rgb) {
      const afterBitcoin = (await control('snapshot')).l1
      assert.deepEqual(afterBitcoin.pending_txids, beforeBitcoin.pending_txids)
      assert.deepEqual(afterBitcoin.confirmed_txids, beforeBitcoin.confirmed_txids)
      console.log(JSON.stringify({ rgbLockUnlock: { asset: key, amount: String(amount),
        unlock_txid: unlocked.lastPaymentId, lock_txid: locked.lastPaymentId } }))
    } else {
      markLock?.('wallet-native-balance', { wallet_token_balance_verified: true })
      await expect.poll(readL2Total, pollOptions).toBe(satsBefore - 20n)
    }
    markLock?.('wallet-display', { wallet_native_balance_verified: true })
    await assertWalletBalanceUI('SatoshiNet', token, markLock,
      mainORDXLock ? { asset: sourceBefore, native: satsBefore - 20n } : undefined)
    markLock?.('after-wallet-display', { wallet_display_verified: true })
    if (!token && fixture.realBitcoinControl) {
      console.log(JSON.stringify({ privateBTCBeforeReload: {
        payment: locked.lastPaymentId, commitHeight: locked.commitHeight,
      } }))
      await reopen(false)
      const reloaded = await readyChannelUI()
      assert.equal(reloaded.lastPaymentId, locked.lastPaymentId)
      assert.equal(reloaded.commitHeight, locked.commitHeight)
      assert.deepEqual(channelBalances(reloaded), channelBalances(locked))
      await expect.poll(readL2Total, pollOptions).toBe(satsBefore - 20n)
      await assertWalletBalanceUI('SatoshiNet')
      // Verify public channel and balance state survives a second reopen.
      // Internal reservation cleanup belongs to SDK recovery tests.
      await reopen(false)
      const completed = await readyChannelUI()
      assert.equal(completed.lastPaymentId, locked.lastPaymentId)
      assert.equal(completed.commitHeight, locked.commitHeight)
      assert.deepEqual(channelBalances(completed), channelBalances(locked))
      await expect.poll(readL2Total, pollOptions).toBe(satsBefore - 20n)
      await assertWalletBalanceUI('SatoshiNet')
      console.log(JSON.stringify({ privateBTCAfterRecovery: {
        payment: completed.lastPaymentId, commitHeight: completed.commitHeight,
        reloads: 2,
      } }))
    }
  }
  const splicingOut = async token => {
    const key = token ? fixture.asset.key : '::'
    const channelKey = token && rgbCrossLayer ? fixture.asset.chainKey : key
    const amount = token ? (rgbCrossLayer ? asInteger(amounts.splicing_out_asset) : 400n) : 10000n
    const prior = await readChannel()
    const before = await control('snapshot')
    const l1Before = await addressAmount('Bitcoin', fixture.address, key)
    await clickAssetOperation('Splicing out', amount, token, privateChannelTab)
    const funding = await pendingFunding(before)
    const tx = await confirmL1Payment(funding)
    if (!(token && rgbCrossLayer)) {
      assert.ok(tx.outs.some(output => output.script.toString('hex') === walletScript && asInteger(output.value) === amount),
        'splicing-out has no exact requested output to the wallet')
    }
    const current = await readyChannelUI()
    assert.equal(channelAmount(current, channelKey), channelAmount(prior, channelKey) - amount)
    if (token) await expect.poll(() => addressAmount('Bitcoin', fixture.address, key), pollOptions).toBe(l1Before + amount)
    else {
      const received = (await addressAmount('Bitcoin', fixture.address, key)) - l1Before
      assert.ok(received > 0n && received < amount, 'splicing-out net credit must account for the separate L1 fee')
    }
    if (token && rgbCrossLayer) {
      const state = await rgbState()
      assert.equal(state.error_code, '')
      const carriers = rgbCarriers(key, state).filter(row => row.outpoint.startsWith(`${funding.txid}:`))
      assert.equal(carriers.length, 1, 'RGB splicing-out must credit one wallet RGB carrier from this exact transaction')
      const [{ outpoint: carrier, amount: received }] = carriers
      assert.equal(received, amount)
      const vout = Number(carrier.split(':')[1])
      assert.ok(Number.isSafeInteger(vout) && vout >= 0 && vout < tx.outs.length)
      assert.equal(tx.outs[vout].script.toString('hex'), walletScript)
      assert.equal(asInteger(tx.outs[vout].value), 330n, 'RGB splicing-out uses a 330-satoshi carrier')
      const [status] = await crossLayerEvidence('/v3/bitcoin/utxos/status', { outpoints: [carrier] })
      assert.ok(status.exists && status.unspent && status.confirmations >= 1,
        'the returned RGB carrier must be independently confirmed and unspent')
      assert.equal(status.pk_script, walletScript)
    }
    await assertWalletBalanceUI('Bitcoin', token)
  }
  const withdraw = async token => {
    const key = token ? fixture.asset.key : '::'
    const l2Key = token ? (publicRGBKey || key) : key
    const mainRoute = await requireMainWalletRoute(key)
    const amount = token ? (rgbCrossLayer ? asInteger(amounts.withdraw_asset) : 400n) : 4000n
    const before = await control('snapshot')
    const l1Before = await addressAmount('Bitcoin', fixture.address, key)
    const l1SatsBefore = await addressAmount('Bitcoin', fixture.address, '::')
    const l2Before = await readL2Amount(l2Key)
    const feeRate = asInteger(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate))
    let mainQuote, mainPlainBefore
    if (mainRoute) {
      const invoke = JSON.stringify({
        action: 'withdraw',
        param: JSON.stringify({ orderType: 7, assetName: l2Key, amt: String(amount),
          feeRate: Number(feeRate), destAddr: fixture.address }),
      })
      mainQuote = asInteger((await walletCall(page, 'getFeeForInvokeContract', mainRoute, invoke)).fee)
      assert.ok(mainQuote > 0n, 'the live route must quote a positive withdrawal fee')
      mainPlainBefore = await readL2Amount('::')
      assert.ok(mainPlainBefore >= mainQuote + 10n + (token ? 0n : amount),
        'the same real PWA actor must hold the full quoted fee before approval')
    }
    let rgbPlainBeforeWithdraw
    let rgbWithdrawFee
    if (rgbCrossLayer && token) {
      assert.ok(publicRGBContractURL, 'RGB withdrawal quote must use the exact deployed Transcend URL')
      const funding = fixture.rgbCrossLayerFunding
      assert.ok(funding, 'RGB public route must have a real fee-budget fixture')
      assert.equal(String(feeRate), funding.withdraw_fee_rate,
        'browser fee rate must match the live SDK fee rate used to prepare the real budget')
      const invoke = JSON.stringify({
        action: 'withdraw',
        param: JSON.stringify({ orderType: 7, assetName: l2Key, amt: String(amount),
          feeRate: Number(feeRate), destAddr: fixture.address }),
      })
      const quote = await walletCall(page, 'getFeeForInvokeContract', publicRGBContractURL, invoke)
      rgbWithdrawFee = asInteger(quote.fee)
      assert.equal(rgbWithdrawFee, asInteger(funding.withdraw_fee_quote),
        'actual deployed-contract withdrawal quote must equal the SDK-calculated funding budget')
      assert.equal(funding.withdraw_amount, String(amount),
        'fee budget must use the exact confirmed RGB withdrawal amount')
      rgbPlainBeforeWithdraw = await readL2Amount('::')
      assert.ok(rgbPlainBeforeWithdraw >= rgbWithdrawFee + 10n,
        'ordinary-2 must retain the complete quoted withdrawal fee plus its L2 network fee')
    }
    // Closing the confirmation dialog precedes the asynchronous contract
    // check. Observe dispatch until funding arrives or the SDK returns an error.
    const observation = await observeAssetCall('withdraw', false, mainRoute ? {
      address: fixture.address, asset: l2Key, amount: String(amount), feeRate: String(feeRate),
    } : null)
    let funding, confirmedInvoke
    try {
      await clickAssetOperation('Withdraw', amount, token, 'SatoshiNet')
      funding = await pendingFunding(before, () => observation.evaluate(state => state.error))
      if (mainRoute) confirmedInvoke = await confirmedL2Transaction(await readMainWalletReceipt(observation), true)
    } finally {
      const call = await observation.evaluate(state => {
        state.restore()
        return { called: state.called, error: state.error, txid: state.txid }
      })
      console.log(JSON.stringify({ withdrawSubmission: { token,
        call: fixture.mainWalletFunds === true ? { called: call.called, rejected: Boolean(call.error) } : call,
      } }))
      await observation.dispose()
    }
    const tx = await confirmL1Payment(funding)
    const paid = tx.outs.filter(output => output.script.toString('hex') === walletScript)
    assert.ok(paid.length, 'withdrawal never produced a Bitcoin payment to the wallet')
    const creditSats = paid.reduce((sum, output) => sum + asInteger(output.value), 0n)
    assert.ok(creditSats > 0n)
    await expect.poll(() => addressAmount('Bitcoin', fixture.address, '::'), pollOptions).toBe(l1SatsBefore + creditSats)
    if (token) {
      const receivedAmount = rgbCrossLayer ? async () => {
        // Refresh through the same SDK call as the Bitcoin RGB page. It reads
        // the incoming consignment and confirms the receipt against Bitcoin.
        const state = await walletCall(page, 'refreshRGB11State')
        assert.equal(state.error_code, '')
        return rgbStateAmount(state, key)
      } : () => addressAmount('Bitcoin', fixture.address, key)
      await expect.poll(receivedAmount, pollOptions).toBe(l1Before + amount)
      await expect.poll(() => readL2Amount(l2Key), pollOptions).toBe(l2Before - amount)
      if (rgbCrossLayer) {
        const returned = rgbCarriers(key, await rgbState()).filter(row => row.outpoint.startsWith(`${funding.txid}:`))
        assert.equal(returned.reduce((total, carrier) => total + carrier.amount, 0n), amount,
          'the confirmed Bitcoin withdrawal must credit the exact RGB amount')
        const expectedPlainAfterWithdraw = rgbPlainBeforeWithdraw - rgbWithdrawFee - 10n
        await expect.poll(() => readL2Amount('::'), pollOptions).toBe(expectedPlainAfterWithdraw)
      }
    } else {
      assert.equal(creditSats, amount, 'public BTC withdrawal must pay the complete requested amount; fees are charged separately')
      // The published withdrawal quote reserves a 3-input/5-output 2-of-2
      // transaction: ceil((4*(10+3*41+5*43)+2+3*222)/4) = 515 vbytes.
      // It is charged in addition to 2000 service sats and 10 L2 network sats.
      const expectedDebit = amount + (mainQuote ?? (2000n + 515n * feeRate)) + 10n
      await expect.poll(() => readL2Amount(key), pollOptions).toBe(l2Before - expectedDebit)
    }
    if (mainRoute && token) {
      await expect.poll(() => readL2Amount('::'), pollOptions).toBe(mainPlainBefore - mainQuote - 10n)
    }
    if (mainRoute) {
      await assertMainWalletPayout({ route: mainRoute, asset: l2Key, amount, quote: mainQuote, feeRate,
        invoke: confirmedInvoke, payout: funding.txid, token })
      console.log(JSON.stringify({ event: 'main-wallet-withdrawal-settled',
        asset: token ? 'ordx' : 'btc', quote: 'matched-real-plain-debit', bridge: 'original-l2-to-confirmed-btc' }))
    }
    await assertWalletBalanceUI('Bitcoin', token)
    await assertWalletBalanceUI('SatoshiNet', token)
    return { txid: funding.txid, tx }
  }
  const openEscape = async () => {
    await page.evaluate(() => { location.hash = '#/wallet' })
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
    await page.evaluate(() => { location.hash = '#/wallet/setting' })
    const heading = page.getByRole('heading', { name: 'Unilateral Withdrawal', exact: true })
    await expect(heading).toBeVisible()
    await heading.click()
    await expect(page.getByRole('heading', { name: 'Current Commitment Transaction', exact: true })).toBeVisible()
  }
  const safetySnapshot = async () => {
    const result = await stpRead('safetySnapshot', channelId)
    const snapshot = typeof result.json === 'string' ? JSON.parse(result.json) : result
    assert.equal(snapshot.channel_id, channelId)
    assert.equal(snapshot.raw_status, 16)
    assert.equal(snapshot.local_commitment_present, true)
    assert.equal(snapshot.remote_commitment_present, true)
    assert.match(snapshot.local_commitment_txid, txidPattern)
    assert.match(snapshot.remote_commitment_txid, txidPattern)
    return snapshot
  }
  const requestCooperativeClose = async current => {
    await page.getByRole('button', { name: 'Cooperative Close', exact: true }).click()
    const dialog = page.getByRole('alertdialog')
    await expect(dialog.getByRole('heading', { name: 'Confirm Cooperative Close', exact: true })).toBeVisible()
    await expect(dialog.getByText(channelId, { exact: true })).toBeVisible()
    await expect(dialog.getByText(network === 'regtest' ? 'Bitcoin regtest / SatoshiNet regtest' : 'Bitcoin testnet4 / SatoshiNet testnet', { exact: true })).toBeVisible()
    const capacity = dialog.getByText('Current capacity', { exact: true }).locator('..')
    await expect(capacity.getByText(String(current.capacity) + ' sats', { exact: true })).toBeVisible()
    await expect(dialog.getByText('Cooperative (force = false)', { exact: true })).toBeVisible()
    for (const balance of current.localbalanceL1) {
      const unit = assetKey(balance.Name) === '::' ? 'sats' : balance.Name.Ticker
      await expect(dialog).toContainText(String(balance.Amount) + ' ' + unit)
    }
    return dialog
  }
  const assertCloseCancelled = async (before, current) => {
    assert.equal(await stpRead('getChannelStatus', channelId), 16)
    const after = await readChannel()
    assert.equal(after.commitHeight, current.commitHeight)
    assert.deepEqual(channelBalances(after), channelBalances(current))
    assert.deepEqual(deanchorInputs(after), deanchorInputs(current))
    const snapshot = await control('snapshot')
    assert.deepEqual(snapshot.l1.broadcast_count, before.l1.broadcast_count)
    assert.deepEqual(snapshot.l1.pending_txids, before.l1.pending_txids)
    assert.deepEqual(snapshot.l1.confirmed_txids, before.l1.confirmed_txids)
  }
  const l1TransactionSet = snapshot => new Set([
    ...(snapshot.l1.pending_txids ?? []), ...(snapshot.l1.confirmed_txids ?? []),
  ])
  const assertL1TransactionDelta = (...args) => assertSnapshotTransactionDelta(
    args[0], args[1], args[2], args[3], args[4], fixture.realBitcoinControl === true)

  const ensureRGBRecovery = async () => {
    assert.equal(typeof accountCall, 'function', 'RGB cross-layer fixture requires the real account-management API')
    const current = await accountCall(page, 'getAccountView')
    if (!current.active) {
      await setupAccount({ ...t, catalog: async target => (await walletCall(target, 'getWalletCatalog')).wallets }, page, fixture.password)
    }
    await waitAccountBackup(page, accountCall)
  }

  const crossLayerEvidence = async (path, body) => {
    const endpoint = fixture.config.IndexerL1
    const base = `${endpoint.Scheme}://${endpoint.Host}/${String(endpoint.Proxy || 'regtest').replace(/^\/+|\/+$/g, '')}`
    const response = await fetch(`${base}${path}`, body === undefined ? { signal: AbortSignal.timeout(30000) } : {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body), signal: AbortSignal.timeout(30000),
    })
    assert.ok(response.ok, `${path}: HTTP ${response.status}`)
    const result = await response.json()
    assert.equal(result.code, 0, `${path}: ${result.msg}`)
    return result.data
  }

  const assertRGBProofs = async (key, expectedAmount, observed) => {
    const current = observed === undefined ? await rgbState() : observed
    assert.equal(current.error_code, '')
    assert.equal(rgbStateAmount(current, key), expectedAmount)
    const carriers = rgbCarriers(key, current)
    assert.ok(carriers.length, 'the wallet RGB view must include the asset carriers')
    assert.equal(carriers.reduce((total, carrier) => total + carrier.amount, 0n), expectedAmount)
    for (const { outpoint: point } of carriers) {
      assert.match(point, /^[0-9a-f]{64}:\d+$/)
      const [txid, voutText] = point.split(':')
      const [status] = await crossLayerEvidence('/v3/bitcoin/utxos/status', { outpoints: [point] })
      assert.ok(status.exists && status.unspent && status.confirmations >= 1)
      const raw = Transaction.fromHex(await crossLayerEvidence(`/btc/rawtx/${txid}`))
      assert.equal(raw.getId(), txid)
      assert.equal(raw.outs[Number(voutText)].script.toString('hex'), status.pk_script)
      assert.equal(status.pk_script, walletScript)
    }
    return current
  }

  const issueCrossLayerRGB = async () => {
    if (fixture.asset.key) return fixture.asset.key
    await ensureRGBRecovery()
    const before = await rgbState()
    assert.equal(before.error_code, '', 'RGB issue requires a consistent wallet state')
    assert.deepEqual(before.transfers.filter(item => !['completed', 'cancelled', 'rejected', 'failed', 'conflicted'].includes(item.status)), [],
      'RGB issue must not overlap unresolved transfers')
    assert.deepEqual(before.receives.filter(item => !['completed', 'rejected', 'failed', 'conflicted', 'expired', 'cancelled'].includes(item.status)), [],
      'RGB issue must not overlap active receive requests')
    await showTab('Bitcoin')
    await page.getByRole('button', { name: 'RGB', exact: true }).click()
    await expect(page.getByRole('button', { name: 'Issue RGB Asset', exact: true })).toBeVisible()
    const ticker = `X${randomBytes(3).toString('hex').toUpperCase()}`
    await page.getByRole('button', { name: 'Issue RGB Asset', exact: true }).click()
    const form = page.getByRole('dialog').filter({ has: page.getByRole('heading', { name: 'Issue RGB Asset', exact: true }) })
    await form.locator('select').selectOption('NIA')
    await form.getByRole('textbox', { name: /^Asset symbol\b/ }).fill(ticker)
    await form.getByRole('textbox', { name: /^Display name\b/ }).fill('PWA RGB cross-layer test')
    await form.locator('input[type="number"]').fill('0')
    await form.getByPlaceholder('1000', { exact: true }).fill('1000')
    await form.getByRole('button', { name: 'Issue RGB Asset', exact: true }).click()
    await expect(form.getByText('Asset issued. The contract consignment is shown for other wallets to import.', { exact: true }))
      .toBeVisible({ timeout: 180000 })
    const contractId = (await form.getByText('RGB Contract ID', { exact: true }).locator('..').locator('p').last().textContent()).trim()
    const displayedName = (await form.getByText('Full asset name', { exact: true }).locator('..').locator('p').last().textContent()).trim()
    assert.match(contractId, /^rgb:/)
    const issued = await rgbState()
    const key = issued.assets.find(asset => asset.contract_id === contractId)?.asset
    assert.match(key, rgbNamePattern)
    assert.equal(displayedName, key)
    const exported = JSON.parse((await walletCall(page, 'exportPublicRGB11Contract', contractId)).result)
    assert.match(exported.contract_id, txidPattern)
    assert.equal(key, `rgb11:f:${ticker.toLowerCase()}@${exported.contract_id.slice(-4)}`)
    assert.equal(issued.error_code, '')
    assert.equal(rgbStateAmount(issued, key), 1000n)
    await assertRGBProofs(key, 1000n)
    fixture.asset = { key, chainKey: key, type: 'RGB', ticker: key.split(':').at(-1), contractId, contractHex: exported.contract_id }
    await form.getByRole('button', { name: 'Close', exact: true }).first().click()
    await expect(form).toBeHidden()
    return key
  }

  const deployPublicRGBTranscend = async key => {
    assert.equal(key, fixture.asset.key)
    const publicContract = JSON.parse((await walletCall(page, 'exportPublicRGB11Contract', fixture.asset.contractId)).result)
    assert.equal(publicContract.contract_id, fixture.asset.contractHex)
    let initialRegistration
    try {
      initialRegistration = JSON.parse((await walletCall(page, 'verifyRGB11PublicContract',
        fixture.asset.contractId, publicContract.contract_consignment_base64)).result)
    } catch (error) {
      assert.match(String(error), /registration required|record not found/i)
    }
    // Account backup can publish the technical record after issuance. It
    // cannot activate the short name needed to move assets into SatoshiNet.
    assert.ok(!initialRegistration?.asset_name, 'fixture must start without a registered SatoshiNet name')
    const deployment = await observeAssetCall('deployAssetMarket')
    const feeQuery = await observeAssetCall('quoteAssetMarket')
    try {
      await showTab('Bitcoin')
      await page.getByRole('button', { name: 'RGB', exact: true }).click()
      const { row } = await assetRow()
      const open = () => row.getByRole('button', { name: 'Deposit', exact: true }).click()
      const deployDialog = page.getByRole('dialog').filter({
        has: page.getByRole('heading', { name: 'Deploy a Transcend contract', exact: true }),
      })
      const review = deployDialog.getByRole('button', { name: 'Review fee', exact: true })
      const confirm = deployDialog.getByRole('button', { name: 'Confirm deployment', exact: true })
      const cancel = deployDialog.getByRole('button', { name: 'Cancel', exact: true })
      await open()
      await expect(review).toBeVisible()
      assert.equal(await feeQuery.evaluate(state => state.called), false)
      await cancel.click()
      await expect(deployDialog).toBeHidden()
      assert.equal(await deployment.evaluate(state => state.called), false)

      const feeRate = String(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate))
      const quote = await walletCall(page, 'quoteAssetMarket', publicRGBKey, feeRate)
      const total = asInteger(quote.totalFee)
      const showQuote = async () => {
        await open()
        await review.click()
        await expect(confirm).toBeVisible()
        await expect(deployDialog.getByText(
          `Estimated deployment cost for ${publicRGBKey}: ${total} sats on SatoshiNet`,
          { exact: false }
        )).toBeVisible()
        assert.equal(await deployment.evaluate(state => state.called), false)
      }
      await showQuote()
      await cancel.click()
      await expect(deployDialog).toBeHidden()
      assert.equal(await deployment.evaluate(state => state.called), false)

      await showQuote()
      await confirm.click()
      await expect.poll(() => deployment.evaluate(state => state.settled), pollOptions).toBe(true)
      const payment = await deployment.evaluate(({ error, txid }) => ({ error, txid }))
      assert.equal(payment.error, '')
      const serviceFeeTxid = payment.txid
      await expect(deployDialog).toBeHidden({ timeout: 180000 })

      const findDeployed = async () => {
        const list = await walletCall(page, 'getDeployedContractsInServer')
        const urls = list.contractURLs || []
        for (const url of urls) {
          if (!String(url).includes('transcend.tc')) continue
          const status = await walletCall(page, 'getDeployedContractStatus', url)
          if (typeof status.contractStatus !== 'string') continue
          let parsed
          try { parsed = JSON.parse(status.contractStatus) } catch { continue }
          const contract = parsed?.Contract
          const assetName = contract?.assetName
          if (contract?.contractType === 'transcend.tc' &&
            assetName?.Protocol === 'rgb11' &&
            assetName?.Type === 'f' &&
            assetKey(assetName) === publicRGBKey) return { url, parsed }
        }
        return null
      }
      await expect.poll(async () => Boolean(await findDeployed()), pollOptions).toBe(true)
      const deployed = await findDeployed()
      assert.ok(deployed?.url)
      const registration = JSON.parse((await walletCall(page, 'verifyRGB11PublicContract',
        fixture.asset.contractId, publicContract.contract_consignment_base64)).result)
      assert.equal(registration.contract_id, publicContract.contract_id)
      assert.equal(registration.asset_name, publicRGBKey)
      assert.equal(deployed.parsed.Contract.contractType, 'transcend.tc',
        'deployed contract status must identify the exact Transcend template')
      assert.deepEqual(deployed.parsed.Contract.assetName, {
        Protocol: 'rgb11', Type: 'f', Ticker: publicRGBKey.split(':').at(-1),
      }, 'deployed Transcend status must identify the exact complete RGB11 asset')
      const deployedRuntime = await readPublicRGBTranscendStatus(deployed.url)
      assert.match(serviceFeeTxid, txidPattern)
      await page.evaluate(() => { location.hash = '#/wallet' })
      await showTab('Bitcoin')
      await page.getByRole('button', { name: 'RGB', exact: true }).click()
      await expect((await assetRow()).row).toHaveCount(1)
      await expect.poll(async () => {
        try {
          const runtime = await readPublicRGBTranscendStatus(deployed.url)
          return runtime.enableBlockL1 > 0 && txidPattern.test(runtime.enableTxId || '')
        } catch (error) {
          if (/getDeployedContractStatus: contract .* not found/i.test(String(error))) return false
          throw error
        }
      }, {
        ...pollOptions,
        message: 'Transcend enable height must be set before mining its L1 activation block',
      }).toBe(true)
      const beforeActivationBlock = await control('snapshot')
      assert.deepEqual(beforeActivationBlock.l1.pending_txids, [],
        'L1 activation block must not confirm unrelated or pending transactions')
      assert.ok(Number.isSafeInteger(beforeActivationBlock.l1.height))
      assert.match(beforeActivationBlock.l1.hash, txidPattern)
      const confirmedBeforeActivationBlock = [...beforeActivationBlock.l1.confirmed_txids].sort()
      const activationBlock = await control('confirm-l1', { wait_anchors: false, empty_blocks: 1 })
      assert.equal(activationBlock.l1.height, beforeActivationBlock.l1.height + 1,
        'activation must advance Bitcoin by exactly one real block')
      assert.notEqual(activationBlock.l1.hash, beforeActivationBlock.l1.hash)
      assert.deepEqual(activationBlock.l1.pending_txids, [],
        'activation block must leave the L1 mempool empty')
      assert.deepEqual([...activationBlock.l1.confirmed_txids].sort(), confirmedBeforeActivationBlock,
        'activation block must not confirm a transaction')
      const activatedRuntime = await waitForPublicRGBTranscendActivation(deployed.url, false)
      // Wait for the actual second signing node, not just the PWA's serving core.
      await expect.poll(async () => {
        const peers = await control('rgb-contract-readiness', { contract: deployed.url })
        return Object.fromEntries(Object.entries(peers).map(([role, state]) => [
          role, [state.active, state.enable_l1, state.enable_txid],
        ]))
      }, { ...pollOptions, message: 'both RGB deposit owners must observe the same active L1 contract' }).toEqual({
        core: [true, activatedRuntime.enableBlockL1, activatedRuntime.enableTxId],
        bootstrap: [true, activatedRuntime.enableBlockL1, activatedRuntime.enableTxId],
      })
      await expect((await assetRow()).row.getByRole('button', { name: 'Deposit', exact: true })).toBeEnabled({ timeout: 90000 })
      console.log(JSON.stringify({ rgbPublicTranscend: {
        contract_url: deployed.url,
        service_fee_txid: serviceFeeTxid,
        deployment_evidence: {
          contract_type: activatedRuntime.Contract.contractType,
          asset_name: activatedRuntime.Contract.assetName,
          deploy_time: activatedRuntime.deployTime,
          status: activatedRuntime.status,
        },
        enable_evidence: {
          txid: activatedRuntime.enableTxId,
          enable_block_l1: activatedRuntime.enableBlockL1,
          current_block_l1: activatedRuntime.currentBlockL1,
          enable_block_l2: activatedRuntime.enableBlock,
          current_block_l2: activatedRuntime.currentBlock,
        },
        pre_block_runtime_status: deployedRuntime.status,
        activation_block: { height: activationBlock.l1.height, hash: activationBlock.l1.hash },
        registration,
      } }))
      return deployed.url
    } finally {
      await deployment.evaluate(state => state.restore())
      await feeQuery.evaluate(state => state.restore())
    }
  }

  const assertReadyChannel = async () => {
    const channel = await readyChannelUI()
    assert.equal(channel.channelId, fixture.privateChannelID)
    assert.equal(channel.status, 16)
    return channel
  }

  const waitPrivateRGBAnchor = async (anchor, chainKey, amount, original, afterIn, confirmedAt) => {
    const point = anchor.txid + ':0'
    const configuredCore = fixture.config.Peers.filter(entry => entry.startsWith('s@'))
    assert.equal(configuredCore.length, 1, 'requires the runner’s one configured Core peer')
    const coreKey = configuredCore[0].split('@')[1]
    assert.ok(/^0[23][0-9a-f]{64}$/.test(coreKey) && original.peer === coreKey && original.initiator === true,
      'the original private channel must be the local initiator to the configured Core')
    const readState = async () => {
      const channel = await readChannel()
      assert.ok(channel?.channelId === fixture.privateChannelID && channel.channelId === original.channelId &&
        channel.address === original.address && channel.peer === coreKey && channel.initiator === true,
      'unexpected private channel identity while observing the confirmed Anchor')
      assert.ok(Array.isArray(channel.UtxosL2) && Array.isArray(channel.pendingUtxosL2),
        'invalid private channel output lists')
      assert.equal(typeof channel.assetActionsReady, 'boolean', 'missing local channel action readiness')
      const exact = rows => rows.filter(output => output?.OutPointStr === point)
      const active = exact(channel.UtxosL2)
      const pending = exact(channel.pendingUtxosL2)
      assert.ok(active.length + pending.length <= 1, 'the exact Anchor has ambiguous channel ownership')
      const observed = active[0] ?? pending[0]
      if (observed) {
        const output = observed.OutValue
        assert.ok(output && Array.isArray(output.Assets) && output.Assets.length === 1,
          'the exact private RGB Anchor must expose its single asset')
        const [asset] = output.Assets
        assert.ok(assetKey(asset.Name) === chainKey && asset.BindingSat === 0 &&
          asset.Amount?.Precision === 0 && asInteger(asset.Amount.Value) === amount && asInteger(output.Value) === 0n,
        'the exact private RGB Anchor asset, amount, or carrier value is different')
      }
      return { channel, pending: pending.length === 1,
        promoted: active.length === 1 && channel.status === 16 && channel.assetActionsReady === true }
    }

    const trace = { pendingObserved: false, pendingUnlock: 'not-observed',
      pendingUnlockMs: null, pendingBracketMs: null, anchorPromotedMs: null }
    let sampled = false
    const samplePendingUI = async before => {
      trace.pendingObserved ||= before.pending
      if (!before.pending || sampled) return before
      sampled = true
      const start = performance.now()
      // The existing journey has already opened the managed channel/asset
      // view. Do not navigate, select filters, or wait for a diagnostic row.
      const row = page.locator('section[aria-labelledby="channel-managed"]')
        .locator('[data-asset-key=' + JSON.stringify(chainKey) + ']').filter({ visible: true })
      const unlock = row.getByRole('button', { name: 'Unlock', exact: true }).filter({ visible: true })
      let ui = 'inconclusive'
      try {
        if (await row.count() === 1 && await unlock.count() === 1) {
          ui = await unlock.isEnabled({ timeout: 200 }) ? 'enabled-actionability-unverified' : 'disabled'
          if (ui === 'enabled-actionability-unverified') {
            // Trial assesses the actual control; it does not dispatch a click.
            await unlock.click({ trial: true, timeout: 450 })
            ui = 'actionable'
          }
        }
      } catch {
        // Optional UI evidence is inconclusive if the control never settles.
        // The integrity and promotion checks remain strict below.
      }
      const observed = performance.now()
      const after = await readState()
      if (after.pending) {
        trace.pendingUnlock = ui
        trace.pendingUnlockMs = Math.round(observed - confirmedAt)
        trace.pendingBracketMs = Math.round(performance.now() - start)
      } else {
        trace.pendingUnlock = 'promotion-overlapped-probe'
      }
      return after
    }

    try {
      let view = await samplePendingUI(await readState())
      if (!view.promoted) {
        // This is the local selector/read model, not a remote peer or locker
        // certification. Only the existing real UI Unlock proves the path.
        await expect.poll(async () => {
          view = await samplePendingUI(await readState())
          return view.promoted
        }, { ...pollOptions, message: 'confirmed private RGB Anchor must reach the exact local active input list' }).toBe(true)
      }
      trace.anchorPromotedMs = Math.round(performance.now() - confirmedAt)
      if (fixture.rgbPrivateCoreReady === true) {
        const { commitHeight, chanPoint } = afterIn
        assert.ok(Number.isSafeInteger(commitHeight) && commitHeight > 0 && /^[0-9a-f]{64}:\d+$/.test(chanPoint) &&
          view.channel.commitHeight === commitHeight && view.channel.chanPoint === chanPoint,
          'the active local channel must retain the previously verified splice generation')
        const localReadyAt = performance.now()
        const reply = await control('private-rgb-core-ready', { channel: original.channelId, anchor: point })
        const coreObservedMs = Math.round(performance.now() - localReadyAt)
        assert.equal(reply.ready, true, 'the exact splice must finish on Core before Unlock')
        const current = await readState()
        assert.ok(current.promoted && !current.pending && current.channel.commitHeight === commitHeight &&
          current.channel.chanPoint === chanPoint, 'local channel generation changed while Core became ready')
        console.log(JSON.stringify({ event: 'private-rgb-core-readiness', ready: true, localToCoreObservedMs: coreObservedMs }))
      }
    } finally {
      console.log(JSON.stringify({ event: 'private-rgb-anchor-readiness', ...trace }))
    }
  }

  const privateRGBRoundTrip = async key => {
    const chainKey = fixture.asset.chainKey
    const amount = asInteger(amounts.splicing_asset)
    const initial = await assertReadyChannel()
    const l1Before = await addressAmount('Bitcoin', fixture.address, key)
    const channelBefore = channelAmount(initial, chainKey)
    // A freshly issued L1 asset has not entered L2. Read the owner's
    // holdings, not ticker-based spending eligibility before the first splice.
    const l2Before = offlineClose
      ? await addressAmount('SatoshiNet', fixture.address, chainKey, true)
      : await readL2Amount(chainKey)
    if (offlineClose) assert.equal(l2Before, 0n, 'no other allocation of the newly issued asset may exist')
    const before = await control('snapshot')
    assert.deepEqual(before.l1.pending_txids, [], 'private RGB splicing requires a clean L1 mempool')
    assert.equal(l1Before + channelBefore + l2Before, 1000n,
      'the issued cross-layer fixture must account for its complete RGB supply before splicing')
    deanchorInputs(initial)
    const waitCore = fixture.rgbPrivateCoreReady === true
    if (waitCore) {
      assert.ok((fixture.rgbSharedJourney === true || offlineClose || crossCoreReady) &&
        fixture.rgbSharedSpliceRecheck !== true && network === 'regtest',
        'Core readiness observation needs its exact owned private RGB Regtest')
      const reply = await control('private-rgb-core-arm', { channel: initial.channelId })
      assert.equal(reply.armed, true)
    }
    await clickAssetOperation('Splicing in', amount, true, 'Bitcoin')
    const funding = await pendingFunding(before)
    const signed = deanchorInputs(await readChannel())
    const { anchor } = await confirmFunding(funding, fixture.node_count, fixture.pos_v2_active === true, undefined, waitCore)
    const confirmedAt = performance.now()
    assert.equal(anchor.native_proof, true, 'confirmed private RGB Anchor must carry its committed proof')
    const mapped = anchor.outputs[0].assets
    assert.equal(mapped.length, 1)
    assert.equal(assetKey(mapped[0].Name), chainKey)
    assert.equal(mapped[0].BindingSat, 0)
    assert.equal(asInteger(anchor.value), 0n)
    assert.equal(asInteger(anchor.outputs[0].value), 0n)
    assert.equal(asInteger(mapped[0].Amount.Value), amount)
    assert.equal(mapped[0].Amount.Precision, 0)
    const afterIn = await readyChannelUI()
    assert.equal(channelAmount(afterIn, chainKey), channelBefore + amount)
    assert.equal(await addressAmount('Bitcoin', fixture.address, key), l1Before - amount)
    assert.equal(channelAmount(afterIn, chainKey) + await addressAmount('Bitcoin', fixture.address, key) + await readL2Amount(chainKey), 1000n)
    assertSignedAnchor(signed, anchor, afterIn)
    await assertAssetVisible(channelBefore + amount)
    if (fixture.rgbSharedJourney || offlineClose || crossCoreReady) {
      await waitPrivateRGBAnchor(anchor, chainKey, amount, initial, afterIn, confirmedAt)
    }
    if (offlineClose) {
      assert.equal(channelBefore, 0n, 'offline recovery must start on the newly issued asset')
      assert.equal(l2Before, 0n, 'no other allocation of the newly issued asset may exist')
      const settled = await readChannel()
      assert.equal(settled.chanPoint, afterIn.chanPoint)
      assert.equal(settled.commitHeight, afterIn.commitHeight)
      assert.equal(channelAmount(settled, chainKey), amount)
      page = await runRgbOfflineClose({
        fixture, page, channel: settled, anchor, key, amount, baselineAvailable: l1Before - amount, walletScript,
        safety: await safetySnapshot(), control, reopenPage: async () => { await reopen(true); return page },
        showPrivate: () => showTab(privateChannelTab), assertRGBProofs, rgbState,
      })
      return
    }
    await privateRoundTrip(true)

    await splicingOut(true)
    const finalChannel = await readyChannelUI()
    crossBusinessEqual(finalChannel, channelAmount(finalChannel, chainKey), channelBefore)
    crossBusinessEqual(finalChannel, await addressAmount('Bitcoin', fixture.address, key), l1Before)
    crossBusinessEqual(finalChannel, await readL2Amount(chainKey), l2Before)
    assert.equal(channelAmount(finalChannel, chainKey) + await addressAmount('Bitcoin', fixture.address, key) + await readL2Amount(chainKey), 1000n)
    await assertRGBProofs(key, l1Before)
    await assertWalletBalanceUI('Bitcoin', true)
    if (fixture.crossExpand?.probe) {
      crossBusinessEqual(finalChannel, l1Before, -1n, 'intentional CrossLayer assertion after confirmed private splicing out')
    }
    console.log(JSON.stringify({ rgbPrivateRoundTrip: { key, chain_key: chainKey, anchor: anchor.txid, amount: String(amount),
      l1_before: String(l1Before), channel_before: String(channelBefore), l2_before: String(l2Before),
      l1_final: String(await addressAmount('Bitcoin', fixture.address, key)),
      channel_final: String(channelAmount(finalChannel, chainKey)), l2_final: String(await readL2Amount(chainKey)) } }))
  }

  const publicRGBRoundTrip = async () => {
    const key = await issueCrossLayerRGB()
    publicRGBKey = fixture.asset.chainKey
    const initial = await assertRGBProofs(key, 1000n)
    const l1Before = rgbStateAmount(initial, key)
    const l2Before = await addressAmount('SatoshiNet', fixture.address, publicRGBKey)
    const channelBefore = channelAmount(await assertReadyChannel(), publicRGBKey)
    assert.equal(l1Before + l2Before + channelBefore, 1000n,
      'the issued cross-layer fixture must account for its complete RGB supply before public deposit')
    publicRGBContractURL = await deployPublicRGBTranscend(key)
    const funding = fixture.rgbCrossLayerFunding
    assert.ok(funding, 'RGB public round-trip must start with verified real L2 fee funding')
    assert.equal(funding.deployer_address, fixture.address)
    assert.ok(asInteger(funding.deployer_after) >= asInteger(funding.deployer_minimum))
    const feeRate = asInteger(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate))
    assert.equal(String(feeRate), funding.withdraw_fee_rate,
      'browser fee rate must match the rate used to prepare the real withdrawal budget')
    const quoteInvoke = JSON.stringify({
      action: 'withdraw',
      param: JSON.stringify({ orderType: 7, assetName: publicRGBKey, amt: amounts.withdraw_asset,
        feeRate: Number(feeRate), destAddr: fixture.address }),
    })
    const feeQuote = await walletCall(page, 'getFeeForInvokeContract', publicRGBContractURL, quoteInvoke)
    assert.equal(asInteger(feeQuote.fee), asInteger(funding.withdraw_fee_quote),
      'deployed Transcend must return the exact SDK fee quote used for prefunding')
    assert.ok(await readL2Amount('::') >= asInteger(feeQuote.fee) + 10n,
      'ordinary-2 must already hold the entire withdrawal budget before Deposit; do not rely on returned white sats')
    const depositAmount = asInteger(amounts.deposit_asset)
    const before = await control('snapshot')
    const deposited = await deposit(true)
    const fundingID = deposited.anchor.funding_outpoint.split(':')[0]
    // This single-Witness Deposit funds the Anchor at vout 1 and puts the
    // RGB change at vout 2, before any plain BTC change.
    const changePoint = `${fundingID}:2`
    const expectedChange = l1Before - depositAmount
    let firstChange, lastChange
    try {
      await expect.poll(async () => {
        const state = await rgbState()
        const sameScope = ['network', 'wallet_id', 'account_index']
          .every(field => state.lock_scope[field] === initial.lock_scope[field])
        const transfer = state.transfers.find(row => row.tx_id === fundingID)
        const carrier = state.locks.find(row => row.chain === 'btc' && row.outpoint === changePoint)
        const asset = carrier?.assets?.find(row => row.asset === key)
        const available = rgbStateAmount(state, key)
        const pending = state.assets.find(row => row.asset === key)?.pending ?? null
        // The ordinary RGB carrier lock remains after the transaction settles.
        const linked = Boolean(transfer && carrier?.transfer_ids?.includes(transfer.id))
        lastChange = { sameScope, status: transfer?.status ?? null, scope: carrier?.scope ?? null,
          reason: carrier?.reason ?? null, verifying: Boolean(carrier?.verification_pending),
          damaged: Boolean(carrier?.damaged), linked, carrierAmount: asset?.amount ?? null,
          available: String(available), pending }
        firstChange ??= lastChange
        return sameScope && transfer?.status === 'completed' && carrier?.scope === 'current' &&
          carrier.reason === 'rgb' && !carrier.verification_pending && !carrier.damaged &&
          linked && asset?.precision === 0 && asInteger(asset.amount) === expectedChange &&
          available === expectedChange
      }, { ...pollOptions, message: 'confirmed BTC Deposit RGB change must become available in the original account' }).toBe(true)
    } catch (err) {
      console.log(JSON.stringify({ rgbDepositChangeWait: { first: firstChange, last: lastChange } }))
      throw err
    }
    assert.equal(await addressAmount('Bitcoin', fixture.address, key), expectedChange)
    assert.equal(await readL2Amount(publicRGBKey), l2Before + depositAmount)
    const tickerInfo = JSON.parse((await walletCall(page, 'getTickerInfo', publicRGBKey)).ticker)
    assert.equal(assetKey(tickerInfo.name), publicRGBKey)
    assert.equal(tickerInfo.displayname, tickerInfo.name.Ticker)
    assert.equal(tickerInfo.contract_id, fixture.asset.contractHex)
    assert.equal(channelAmount(await readChannel(), publicRGBKey), channelBefore)
    assert.equal(await addressAmount('Bitcoin', fixture.address, key) + await readL2Amount(publicRGBKey) + channelAmount(await readChannel(), publicRGBKey), 1000n)
    const afterDeposit = await control('snapshot')
    assert.notDeepEqual(afterDeposit.l1.confirmed_txids, before.l1.confirmed_txids,
      'public Deposit must confirm its own real Bitcoin funding transaction')
    const activatedAfterDeposit = await waitForPublicRGBTranscendActivation(publicRGBContractURL, true)
    assert.ok(deposited.anchor.height >= activatedAfterDeposit.enableBlock,
      'the confirmed public Deposit Anchor must advance SatoshiNet through the Transcend enable height')
    console.log(JSON.stringify({ rgbPublicActivation: {
      contract_url: publicRGBContractURL,
      enable_txid: activatedAfterDeposit.enableTxId,
      enable_block_l1: activatedAfterDeposit.enableBlockL1,
      current_block_l1: activatedAfterDeposit.currentBlockL1,
      enable_block_l2: activatedAfterDeposit.enableBlock,
      current_block_l2: activatedAfterDeposit.currentBlock,
      deposit_anchor: { txid: deposited.anchor.txid, height: deposited.anchor.height },
    } }))

    // Simulate the SDK's no-bridge result for the current core channel while
    // keeping an actual L2 RGB balance. Withdrawal must not offer deployment.
    await showTab('SatoshiNet')
    await activePanel().getByRole('button', { name: fixture.asset.type, exact: true }).click()
    const withdrawal = await observeAssetCall('withdraw')
    const hideBridge = await page.evaluateHandle(async asset => {
      const manager = (await import('/utils/sat20.ts')).default
      const original = manager.prepareAssetOperation
      manager.prepareAssetOperation = async function (operation, network, requestedAsset, channelID) {
        if (operation === 'withdraw' && requestedAsset === asset) return [new Error('no cross-layer market for this asset')]
        return original.call(this, operation, network, requestedAsset, channelID)
      }
      return { restore: () => { manager.prepareAssetOperation = original } }
    }, publicRGBKey)
    try {
      await (await assetRow()).row.getByRole('button', { name: 'Withdraw', exact: true }).click()
      await expect(page.getByText('no cross-layer market for this asset',
        { exact: true })).toBeVisible()
      await expect(page.getByRole('heading', { name: 'Deploy a Transcend contract', exact: true })).toBeHidden()
      assert.equal(await withdrawal.evaluate(state => state.called), false)
    } finally {
      await hideBridge.evaluate(state => state.restore())
      await withdrawal.evaluate(state => state.restore())
    }

    await withdraw(true)
    assert.equal(await addressAmount('Bitcoin', fixture.address, key), l1Before)
    assert.equal(await readL2Amount(publicRGBKey), l2Before)
    assert.equal(channelAmount(await readChannel(), publicRGBKey), channelBefore)
    assert.equal(await addressAmount('Bitcoin', fixture.address, key) + await readL2Amount(publicRGBKey) + channelAmount(await readChannel(), publicRGBKey), 1000n)
    await assertRGBProofs(key, l1Before)
    await assertWalletBalanceUI('Bitcoin', true)
    console.log(JSON.stringify({ rgbPublicRoundTrip: { key, chain_key: publicRGBKey, amount: String(depositAmount),
      l1_before: String(l1Before), l2_before: String(l2Before),
      l1_final: String(await addressAmount('Bitcoin', fixture.address, key)),
      l2_final: String(await readL2Amount(publicRGBKey)) } }))
    publicRGBKey = undefined
  }

  const rgbLimitTrade = async (partial = false) => {
    const limit = fixture.rgbMarketLimit
    const peer = fixture.config.Peers.find(entry => entry.startsWith('s@'))
    assert.ok(peer, 'the Market must use the existing SatoshiNet Core')
    assert.equal(new URL(limit.stpURL).href, new URL(peer.split('@').at(-1)).href)
    assert.equal(limit.sellerAddress, fixture.address)
    assert.equal(limit.buyerAddress, fixture.recipient.address)
    await assertIdentity(page, limit.sellerAddress)
    if (!buyerMarketPage) {
      buyerMarketPage = await device()
      buyerMarketContext = buyerMarketPage.context()
      assert.notEqual(buyerMarketContext, context)
      assert.equal(new URL(buyerMarketPage.url()).origin, new URL(page.url()).origin)
      // The actual Market interaction and every order signature remain UI actions.
      await buyerMarketPage.evaluate(async ({ mnemonic, password }) => {
        const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().importWallet(mnemonic, password)
        if (error) throw error
        location.hash = '#/wallet'
      }, { mnemonic: fixture.recipient.mnemonic, password: fixture.recipient.password })
      await expect(buyerMarketPage.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
      await assertIdentity(buyerMarketPage, limit.buyerAddress)
      await waitForAccountWrite(buyerMarketPage, accountCall)
    }
    const buyer = buyerMarketPage
    await assertIdentity(buyer, limit.buyerAddress)
    const result = await runRgbMarketLimit({
      ...limit,
      partial,
      marketURL: fixture.marketURL,
      seller: { page, address: limit.sellerAddress },
      buyer: { page: buyer, address: limit.buyerAddress },
      walletCall: (target, method, address, asset) => {
        assert.equal(method, 'getAssetAmount_SatsNet')
        assert.ok(target === page || target === buyer)
        assert.equal(address, target === page ? limit.sellerAddress : limit.buyerAddress)
        assert.ok(asset === limit.asset || asset === '::')
        return walletCall(target, method, address, asset)
      },
      confirmL2: confirmedL2Transaction,
    })
    return { metrics: result }
  }

  const rgbLaunchTrade = async () => {
    const launch = fixture.rgbMarketLaunchpool
    const peer = fixture.config.Peers.find(entry => entry.startsWith('s@'))
    assert.ok(peer, 'the Launchpool must use the existing SatoshiNet Core')
    assert.equal(new URL(launch.stpURL).href, new URL(peer.split('@').at(-1)).href)
    assert.equal(launch.address, fixture.address)
    assert.equal(launch.pkScript, fixture.pk_script)
    assert.notEqual(launch.address, fixture.recipient.address, 'the native clock wallet is not a participant')
    await assertIdentity(page, launch.address)
    const { runRgbMarketLaunchpool } = await import('./rgb-market-launchpool-e2e.mjs')
    const result = await runRgbMarketLaunchpool({
      ...launch,
      page,
      marketURL: fixture.marketURL,
      walletCall: (target, method, address, asset) => {
        assert.equal(target, page)
        assert.equal(method, 'getAssetAmount_SatsNet')
        assert.equal(address, launch.address)
        assert.ok(asset === launch.asset || asset === '::')
        return walletCall(target, method, address, asset)
      },
      confirmL2: confirmedL2Transaction,
    })
    return { metrics: result }
  }

  const rgbAmmTrade = async (liquidity = false) => {
    const amm = fixture.rgbMarketAmm
    const peer = fixture.config.Peers.find(entry => entry.startsWith('s@'))
    assert.ok(peer, 'the AMM must use the existing SatoshiNet Core')
    assert.equal(new URL(amm.stpURL).href, new URL(peer.split('@').at(-1)).href)
    assert.equal(amm.address, fixture.recipient.address)
    assert.equal(amm.pkScript, fixture.recipient.pk_script)
    assert.notEqual(amm.address, fixture.address, 'the trader must not be the liquidity provider')
    if (!ammMarketPage) {
      assert.equal(liquidity, false, 'LP provision must reuse the non-seed trader after both swaps')
      ammMarketPage = await device()
      ammMarketContext = ammMarketPage.context()
      assert.notEqual(ammMarketContext, context)
      assert.equal(new URL(ammMarketPage.url()).origin, new URL(page.url()).origin)
      // The funded, independent A0 import is setup, not a Market operation.
      await ammMarketPage.evaluate(async ({ mnemonic, password }) => {
        const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().importWallet(mnemonic, password)
        if (error) throw error
        location.hash = '#/wallet'
      }, { mnemonic: fixture.recipient.mnemonic, password: fixture.recipient.password })
      await expect(ammMarketPage.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
      await assertIdentity(ammMarketPage, amm.address)
      await waitForAccountWrite(ammMarketPage, accountCall)
    }
    const trader = ammMarketPage
    await assertIdentity(trader, amm.address)
    const { runRgbMarketAmm, runRgbMarketAmmLiquidity } = await import('./rgb-market-amm-e2e.mjs')
    const result = await (liquidity ? runRgbMarketAmmLiquidity : runRgbMarketAmm)({
      ...amm,
      page: trader,
      marketURL: fixture.marketURL,
      walletCall: (target, method, address, asset) => {
        assert.equal(target, trader)
        assert.equal(method, 'getAssetAmount_SatsNet')
        assert.equal(address, amm.address)
        assert.ok(asset === amm.asset || asset === '::')
        return walletCall(target, method, address, asset)
      },
      confirmL2: confirmedL2Transaction,
    })
    return { metrics: result }
  }

  try {
    if (rgbPriority) {
      await check(rgbPriL2Case, async () => {
        await t.rgbPriImport(page, fixture, 'l2-import-sender')
        await assertIdentity()
        return rgbPrioritySend()
      })
      return
    }
    // Test wallet import is fixture setup. Every movement of its funds below
    // goes through the same controls a PWA user operates.
    await page.evaluate(async ({ mnemonic, password }) => {
      const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().importWallet(mnemonic, password)
      if (error) throw error
      location.hash = '#/wallet'
    }, { mnemonic: fixture.mnemonic, password: fixture.password })
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
    await assertIdentity()
    await waitForAccountWrite(page, accountCall)

    if (fixture.resumePrivateChannel && !marketOnly) {
      assert.ok(fixture.realChannel && fixture.privateChannelID, 'continuation must identify the existing real private channel')
      let restored
      await expect.poll(async () => {
        try { restored = await readChannel() }
        catch (error) {
          if (/getCurrentChannel: (not found|channel is nil|channel not found)$/.test(error.message.split(/\r?\n/, 1)[0])) return null
          throw error
        }
        assert.equal(restored.channelId, fixture.privateChannelID, 'continuation restored a different channel')
        return restored.status
      }, pollOptions).toBe(16)
      channelId = restored.channelId
      await readyChannelUI()
    }

    if (offlineClose) {
      await check(rgbOfflineCloseCase, async () => privateRGBRoundTrip(await issueCrossLayerRGB()))
      return
    }
    if (rgbCrossLayer) {
      try {
        await check(requiredPwaRgbCrossLayerCases[0], publicRGBRoundTrip)
        await check(requiredPwaRgbCrossLayerCases[1], () => privateRGBRoundTrip(fixture.asset.key))
        if (marketSelected) await check(marketCase, () => rgbLimitTrade())
        if (marketPartial) await check(rgbMarketLimitPartialCase, () => rgbLimitTrade(true))
        if (launchSelected) await check(optionalRgbLaunchCase, rgbLaunchTrade)
        if (ammSelected) await check(optionalRgbAmmCase, () => rgbAmmTrade())
        if (ammLiquidity) await check(rgbMarketAmmLiquidityCase, () => rgbAmmTrade(true))
      } catch (error) {
        await t.preserveBrowserFailureState?.()
        throw error
      }
      return
    }

    await check(requiredPwaPosCases[0], async () => {
      const before = await control('snapshot')
      assert.deepEqual(before.l1.pending_txids, [])
      await showTab(privateChannelTab)
      const current = await stpRead('getCurrentChannel').then(result => JSON.parse(result.json), error => {
        const firstLine = error.message.split(/\r?\n/, 1)[0]
        if (/getCurrentChannel: (not found|channel is nil|channel not found)$/.test(firstLine)) return null
        throw error
      })
      assert.equal(current, null, 'first channel opening requires a wallet without an existing private channel; preserve existing channels')
      await activePanel().getByRole('button', { name: 'Open Channel', exact: true }).click()
      await activePanel().locator('input').fill(String(amounts.opening))
      await activePanel().getByRole('button', { name: 'Confirm', exact: true }).click()
      const dialog = page.getByRole('dialog')
      await expect(dialog.getByRole('heading', { name: 'Confirm Channel Opening', exact: true })).toBeVisible()
      const feeRate = await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate)
      const preview = await stpRead('previewOpenChannel', String(feeRate), String(amounts.opening))
      assert.equal(preview.valid, true, `channel opening preview rejected: ${JSON.stringify(preview)}`)
      await expect(dialog).toContainText(`${amounts.opening} sats`)
      await expect(dialog).toContainText(`${preview.channelCapacity} sats`)
      await expect(dialog.getByRole('button', { name: 'Open Channel', exact: true })).toBeEnabled()
      await dialog.getByRole('button', { name: 'Open Channel', exact: true }).click()
      const funding = await pendingFunding(before)
      await expect(activePanel().getByText('Channel is opening', { exact: true })).toBeVisible()
      const pending = await readChannel()
      channelId = pending.channelId
      assert.ok(channelId)
      const signed = deanchorInputs(pending)
      await reopen(false)
      await showTab(privateChannelTab)
      await expect(activePanel().getByText('Channel is opening', { exact: true })).toBeVisible()
      assert.equal((await readChannel()).channelId, channelId)
      assert.deepEqual(deanchorInputs(await readChannel()), signed)
      await assertSamePending(funding)
      const { anchor } = await confirmFunding(funding)
      const channel = await readyChannelUI()
      assert.equal(channel.capacity, preview.channelCapacity)
      assertSignedAnchor(signed, anchor, channel)
      const firstV2Opening = network === 'regtest' && fixture.pos_v2_active === true &&
        fixture.activation_height === 1 && fixture.resumePrivateChannel === false
      if (process.env.SAT20_PWA_CLOSE_AFTER_SPLICE === '1' || (fixture.realChannel === true && firstV2Opening)) {
        // Local READY can precede Core READY. Let Core finish opening before the runner restarts it.
        assert.ok(firstV2Opening, 'POS v2 opening handoff requires the owned first-opening fixture')
        assert.equal(channel.channelId, fixture.privateChannelID, 'opening must use the original B0 channel')
        assert.equal(channel.chanPoint, anchor.funding_outpoint, 'local READY must refer to the confirmed funding outpoint')
        const peers = fixture.config.Peers.filter(peer => peer.startsWith('s@'))
        assert.equal(peers.length, 1, 'opening handoff requires the original Core STP peer')
        const [, pubkey, endpoint] = peers[0].split('@')
        assert.equal(channel.peer, pubkey, 'opening must use the configured Core peer')
        const base = new URL(endpoint)
        assert.ok(base.protocol === 'http:' && base.hostname === '127.0.0.1' && base.port &&
          base.pathname === '/regtest' && !base.username && !base.password && !base.search && !base.hash,
        'Core readiness read must stay in the isolated Regtest')
        const url = new URL('/regtest/info/channel/' + encodeURIComponent(channel.channelId), base)
        let observed
        await expect.poll(async () => {
          const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(5000) })
          if (!response.ok) return { httpStatus: response.status }
          const result = await response.json()
          observed = { code: result.code, status: result.channel?.status,
            sameChannel: result.channel?.channelId === channel.channelId,
            sameFunding: result.channel?.chanPoint === channel.chanPoint }
          return observed
        }, { ...pollOptions, timeout: 30000, message: 'Core must reach READY for the exact original funding before teardown' })
          .toEqual({ code: 0, status: 16, sameChannel: true, sameFunding: true })
        console.log(JSON.stringify({ posV2OpeningCoreReady: observed }))
      }
    })

    await check(requiredPwaPosCases[25], async () => {
      const prior = await readyChannelUI()
      const signed = deanchorInputs(prior)
      const before = await control('snapshot')
      assert.deepEqual(before.l1.pending_txids, [])
      await reopen(false)
      const current = await readyChannelUI()
      assert.equal(current.channelId, prior.channelId)
      assert.equal(current.capacity, prior.capacity)
      assert.equal(current.commitHeight, prior.commitHeight)
      assert.deepEqual(channelBalances(current), channelBalances(prior))
      assert.deepEqual(deanchorInputs(current), signed)
      const after = await control('snapshot')
      assert.deepEqual(after.l1.pending_txids, [])
      assert.deepEqual(after.l1.confirmed_txids, before.l1.confirmed_txids)
      assert.equal(after.l1.height, before.l1.height)
      if (before.l1.broadcast_count !== undefined) {
        assert.deepEqual(after.l1.broadcast_count, before.l1.broadcast_count)
      }
    })

    await check(requiredPwaPosCases[1], async () => {
      let stage = 'peer-ready'
      const setStage = value => {
        stage = value
        console.log(JSON.stringify({ splicingInStage: stage }))
      }
      setStage(stage)
      try {
        const prior = await readChannel()
        // The controlled Anchor confirmation waits for chain/indexer state;
        // Core's STP monitor can finish opening on its next tick. Establish
        // that independent prerequisite before testing pending-page recovery.
        const corePeer = fixture.config.Peers.find(peer => peer.startsWith('s@'))
        assert.ok(corePeer, 'fixture must identify its Core STP peer')
        const coreURL = new URL(corePeer.slice(corePeer.lastIndexOf('@') + 1) + '/')
        assert.equal(coreURL.protocol, 'http:')
        assert.equal(coreURL.hostname, '127.0.0.1', 'Core read must stay in the isolated network')
        await expect.poll(async () => {
          const response = await fetch(new URL(`info/channel/${encodeURIComponent(channelId)}`, coreURL), {
            signal: AbortSignal.timeout(10000),
          })
          assert.ok(response.ok, `Core channel read: HTTP ${response.status}`)
          const result = await response.json()
          if (result.code !== 0) return false
          assert.equal(result.channel?.channelId, channelId)
          return result.channel.status === 16
        }, pollOptions).toBe(true)
        setStage('submit')
        const before = await control('snapshot')
        await observeSplicingIn()
        await clickAssetOperation('Splicing in', amounts.splicing_btc, false)
        setStage('submitted')
        const funding = await pendingFunding(before)
        setStage('funding-pending')
        await showTab(privateChannelTab)
        await expect(activePanel().getByText('Splicing in', { exact: true })).toBeVisible()
        setStage('pending-visible')
        const signed = deanchorInputs(await readChannel())
        setStage('reopen')
        await reopen(true)
        setStage('reopened')
        await showTab(privateChannelTab)
        await expect(activePanel().getByText('Splicing in', { exact: true })).toBeVisible()
        assert.equal((await readChannel()).channelId, channelId)
        assert.deepEqual(deanchorInputs(await readChannel()), signed)
        await assertSamePending(funding)
        const { anchor } = await confirmFunding(funding)
        const channel = await readyChannelUI()
        assert.equal(channelAmount(channel, '::') - channelAmount(prior, '::'), asInteger(amounts.splicing_btc))
        assertSignedAnchor(signed, anchor, channel)
      } catch (error) {
        console.error(JSON.stringify({ splicingInFailureStarted: { stage, message: error.message } }))
        let sdkReadError
        const sdkChannel = await readChannel().catch(error => {
          sdkReadError = error.message
          return null
        })
        const progress = sdkChannel?.pendingSplicing
        let displayTimeout
        const displayRead = page.evaluate(async () => {
          const store = (await import('/store/channel.ts')).useChannelStore()
          const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
          const l1 = (await import('/store/l1.ts')).useL1Store()
          return { status: store.channel?.status, channelId: store.channel?.channelId,
            nativeAssets: l1.plainList.map(asset => ({ id: asset.id, key: asset.key, protocol: asset.protocol, type: asset.type, amount: asset.amount })),
            stpCalls: window.__SAT20_SPLICE_DIAGNOSTIC_CALLS__,
            pendingSplicing: store.channel?.pendingSplicing, locked: wallet.locked,
            walletId: String(wallet.walletId), accountIndex: wallet.accountIndex, address: wallet.address,
            activeTab: document.querySelector('[role="tab"][aria-selected="true"]')?.textContent,
            panel: document.querySelector('[role="tabpanel"][data-state="active"]')?.textContent }
        })
        let display
        try {
          display = await Promise.race([displayRead, new Promise((_, reject) => {
            displayTimeout = setTimeout(() => reject(new Error('display read timed out after 10s')), 10000)
          })]).catch(error => ({ error: error.message }))
        } finally {
          clearTimeout(displayTimeout)
        }
        const invocation = await page.evaluate(() => window.__SAT20_SPLICE_DIAGNOSTIC__).catch(() => undefined)
        console.error(JSON.stringify({ splicingInFailure: { stage, invocation, sdkReadError,
          sdkStatus: sdkChannel?.status, progress, display } }))
        throw error
      }
    })

    await check(requiredPwaPosCases[2], async () => {
      const before = await readChannel()
      if (network === 'regtest') assert.equal(before.channelId, fixture.privateChannelID)
      const pending = await control('snapshot')
      assert.deepEqual(pending.l1.pending_txids, [])
      assert.deepEqual(pending.mempool_txids, [])
      const activated = await control('activate')
      assertNodes(activated)
      if (network === 'regtest') {
        assert.equal(fixture.activation_height, 32)
        assert.equal(fixture.pos_activation_scheduled, true)
        assert.deepEqual(activated.l1.pending_txids, [])
        assert.deepEqual(activated.mempool_txids, [])
        const evidence = activated.pos_activation
        assert.ok(evidence, 'controller must return observed H-1/H/H+1 activation evidence')
        assert.equal(evidence.start_height, pending.height)
        assert.equal(evidence.start_hash, pending.hash)
        assert.equal(evidence.activation_height, fixture.activation_height)
        assert.deepEqual(evidence.steps.map(step => step.height),
          Array.from({ length: fixture.activation_height + 1 - pending.height }, (_, i) => pending.height + i + 1))
        assert.equal(new Set(evidence.steps.map(step => step.txid)).size, evidence.steps.length,
          'each activation height must be driven by a distinct real SDK transaction')
        for (const step of evidence.steps) {
          assert.match(step.txid, txidPattern)
          assert.match(step.hash, txidPattern)
          assert.equal(step.l1_pending, 0)
          assert.equal(step.snet_mempool, 0)
        }
        assert.equal(evidence.h_minus_1.height, fixture.activation_height - 1)
        assert.equal(evidence.h_minus_1.pos_v2_active, false)
        assert.equal(evidence.h_minus_1.sdk_anchor_outputs_active, true,
          'at H-1 the SDK must select the H invoice format for the next block')
        assert.equal(evidence.restart.before_height, fixture.activation_height - 1)
        assert.equal(evidence.restart.after_height, fixture.activation_height - 1)
        assert.equal(evidence.restart.before_hash, evidence.restart.after_hash,
          'normal same-DB Core restart must preserve the immediate pre-activation tip')
        assert.equal(evidence.restart.generate, true,
          'the configured scheduled miner must resume after restart without a manual Generate call')
        assert.equal(evidence.h.height, fixture.activation_height)
        assert.equal(evidence.h.pos_v2_active, true)
        assert.equal(evidence.h.sdk_anchor_outputs_active, true)
        assert.equal(evidence.h_plus_1.height, fixture.activation_height + 1)
        assert.equal(evidence.h_plus_1.pos_v2_active, true)
        assert.equal(evidence.h_plus_1.sdk_anchor_outputs_active, true)
        assert.equal(activated.height, fixture.activation_height + 1)
      } else {
        assert.ok(activated.height >= fixture.activation_height + 1)
      }
      await reopen(false)
      const channel = await readyChannelUI()
      if (network === 'regtest') assert.equal(channel.channelId, before.channelId)
      assert.equal(channel.capacity, before.capacity)
      assert.deepEqual(channelBalances(channel), channelBalances(before))
      assert.deepEqual(deanchorInputs(channel), deanchorInputs(before))
    })

    await check(requiredPwaPosCases[3], async () => {
      const prior = await readyChannelUI()
      deanchorInputs(prior)
      const before = await control('snapshot')
      if (fixture.splicingInDiagnostic) {
        assert.deepEqual(before.l1.pending_txids, [], 'diagnostic preflight must not inherit pending Bitcoin transactions')
        assert.deepEqual(before.mempool_txids, [], 'diagnostic preflight must not inherit pending SatoshiNet transactions')
        assert.equal(prior.pendingSplicing, undefined, 'diagnostic preflight must not inherit a pending splice')
        const activeOps = (await operationLogs()).filter(log =>
          /(?:_channel$|^respond_splice_|^splice_|^lock_with_expand$)/.test(log.kind) &&
          ['pending', 'running'].includes(log.status))
        assert.deepEqual(activeOps, [], 'diagnostic preflight must not inherit active channel operation receipts')
      }
      if (fixture.splicingInDiagnostic || closeAfterSplice) await observeSplicingIn()
      await clickAssetOperation('Splicing in', amounts.splicing_asset, true)
      let observed
      if (fixture.splicingInDiagnostic || closeAfterSplice) {
        await expect.poll(() => page.evaluate(() => window.__SAT20_SPLICE_DIAGNOSTIC_SETTLED__), {
          timeout: 15000, intervals: [100, 250, 500],
        }).toBe(true)
        observed = await page.evaluate(() => ({
          calls: window.__SAT20_SPLICE_DIAGNOSTIC_CALLS__,
          ...window.__SAT20_SPLICE_DIAGNOSTIC__,
        }))
      }
      if (fixture.splicingInDiagnostic) {
        const fields = {
          channelId: observed.channelId,
          assetName: observed.assetName,
          amount: observed.amount,
          error: observed.error,
          txId: observed.txId,
          resvId: observed.resvId,
        }
        console.log(JSON.stringify({ event: 'splicing-in-diagnostic', calls: observed.calls, ...fields }))
        assert.equal(observed.calls, 1, `diagnostic must wrap exactly one splicingIn call: ${JSON.stringify(fields)}`)
        assert.equal(fields.channelId, prior.channelId, `splicingIn used an unexpected channel: ${JSON.stringify(fields)}`)
        assert.equal(fields.assetName, fixture.asset.key, `splicingIn used an unexpected asset: ${JSON.stringify(fields)}`)
        assert.equal(fields.amount, String(amounts.splicing_asset), `splicingIn used an unexpected amount: ${JSON.stringify(fields)}`)
        assert.equal(fields.error, '', `splicingIn returned an error: ${JSON.stringify(fields)}`)
      }
      const funding = await pendingFunding(before)
      if (closeAfterSplice) {
        assert.ok(observed.calls === 1 && observed.error === '' && observed.channelId === prior.channelId &&
          observed.assetName === fixture.asset.key && observed.amount === String(amounts.splicing_asset) &&
          observed.txId === funding.txid && /^[1-9][0-9]*$/.test(observed.resvId) &&
          Number.isSafeInteger(Number(observed.resvId)), 'splice submission did not identify the exact pending funding and Core reservation')
        const request = { resv_id: observed.resvId, txid: funding.txid, channel: prior.channelId }
        await expect.poll(() => control('splice-close-readiness', request), {
          ...pollOptions, message: 'Core must report this exact splice reservation active before its funding is confirmed',
        }).toEqual({ matched: true, active: true })
        spliceCloseHandoff = request
      }
      const signed = deanchorInputs(await readChannel())
      const { anchor } = await confirmFunding(funding, fixture.node_count, true)
      const handoffEnd = closeAfterSplice ? performance.now() + pollOptions.timeout : 0
      let channel = await readyChannelUI()
      const expected = channelAmount(prior, fixture.asset.key) + asInteger(amounts.splicing_asset)
      if (closeAfterSplice) {
        const anchorPoint = `${anchor.txid}:0`
        // These two signed commitments predate confirmation; a mismatch cannot converge.
        for (const side of ['localDeAnchorTx', 'remoteDeAnchorTx']) {
          assert.ok(signed[side].includes(anchorPoint), `${side} was signed for a different Anchor txid`)
        }
        let flags = { localRead: false, coreRead: false }
        try {
          const timeout = Math.floor(handoffEnd - performance.now())
          assert.ok(timeout > 0, 'splice handoff deadline elapsed in UI readiness')
          // readyChannelUI snapshots the SDK before its UI waits. Never hand that old record to close.
          // Share the existing Core-readiness budget, without refreshing, reopening or resubmitting.
          await expect.poll(async () => {
            flags = { localRead: false, coreRead: false }
            const fresh = await readChannel()
            const inputs = fresh.localDeAnchorTx?.TxIn?.length && fresh.remoteDeAnchorTx?.TxIn?.length
              ? deanchorInputs(fresh) : {}
            const local = {
              ready: fresh.status === 16, sameChannel: fresh.channelId === prior.channelId,
              heightAdvanced: Number.isSafeInteger(fresh.commitHeight) && fresh.commitHeight > prior.commitHeight,
              pointChanged: fresh.chanPoint !== prior.chanPoint,
              pointFromFunding: fresh.chanPoint?.startsWith(`${funding.txid}:`) === true,
              l1Funding: fresh.fundingUtxos?.includes(anchor.funding_outpoint) === true,
              l2Anchor: fresh.UtxosL2?.some(output => output.OutPointStr === anchorPoint) === true,
              localSigned: inputs.localDeAnchorTx?.includes(anchorPoint) === true,
              remoteSigned: inputs.remoteDeAnchorTx?.includes(anchorPoint) === true,
              amountMatches: channelAmount(fresh, fixture.asset.key) === expected,
              spliceCleared: fresh.pendingSplicing === undefined,
              l1PendingCleared: fresh.pendingUtxos?.length === 0,
              l2PendingCleared: fresh.pendingUtxosL2?.length === 0,
            }
            flags = { ...local, localRead: true, coreRead: false }
            if (!Object.values(local).every(Boolean)) return false
            const request = { ...spliceCloseHandoff, commit_height: fresh.commitHeight, channel_point: fresh.chanPoint,
              funding: anchor.funding_outpoint, anchor: anchorPoint }
            const peer = await control('splice-close-readiness', request)
            Object.assign(flags, { coreRead: true, coreMatched: peer.matched === true, coreRetired: peer.active === false })
            if (!flags.coreMatched || !flags.coreRetired) return false
            assert.deepEqual(peer, { matched: true, active: false })
            channel = fresh
            spliceCloseHandoff = request
            return true
          }, { ...pollOptions, timeout, message: 'the same confirmed splice must converge on the local wallet and Core' }).toBe(true)
        } catch (error) {
          console.error(JSON.stringify({ event: 'splice-close-handoff', stage: 'after-confirmation', ...flags }))
          throw error
        }
      }
      assert.equal(channelAmount(channel, fixture.asset.key), expected)
      assertSignedAnchor(signed, anchor, channel)
      await assertAssetVisible(expected)
    })

    await check(requiredPwaPosCases[4], async () => {
      await deposit(true, fixture.mainWalletFunds === true ? fixture.node_count : undefined)
      // A returning user must see the same confirmed credit. Reopen uses the
      // normal PWA unlock and refresh paths, never an injected balance.
      const expected = latestDeposit.amount
      const total = await readL2Total()
      const broadcasts = (await control('snapshot')).l1.broadcast_count
      await reopen(true)
      await showTab('SatoshiNet')
      await expect.poll(() => readL2Amount(fixture.asset.key), pollOptions).toBe(expected)
      await expect.poll(readL2Total, pollOptions).toBe(total)
      await assertAssetVisible(expected)
      assert.deepEqual((await control('snapshot')).l1.broadcast_count, broadcasts, 'Deposit reload must not replay its L1 broadcast')
    })
    await check(requiredPwaPosCases[5], async () => {
      await deposit(false, fixture.mainWalletFunds === true ? fixture.node_count : undefined)
    })

    await check(requiredPwaPosCases[6], async () => {
      const before = await readL2Amount('::')
      assert.ok(latestDeposit?.anchor?.txid, 'selected rotation continuation needs the verified V84 deposit receipt')
      await page.close()
      const rotated = await control('rotation')
      assertNodes(rotated)
      await reopen(true)
      // Go verifies each actual producer, approval and reward outpoint. The PWA
      // remains attached to that same network and must retain its confirmed funds.
      await showTab('Bitcoin')
      await showTab('SatoshiNet')
      assert.equal(await readL2Amount('::'), before)
      const confirmed = rotated.anchors.find(anchor => anchor.txid === latestDeposit.anchor.txid)
      assert.ok(confirmed, 'rotation lost the PWA confirmed Anchor')
    })

    await check(requiredPwaPosCases[7], async () => {
      await page.close()
      const offline = await control('miner-offline')
      assertNodes(offline, 2)
      await reopen(true)
      await deposit(false, 2)
    })

    await check(requiredPwaPosCases[8], async () => {
      const beforeAmount = await readL2Amount('::')
      const beforeChannel = await readChannel()
      await page.close()
      const restored = await control('restore-miner')
      assertNodes(restored)
      assert.ok(restored.anchors.some(anchor => anchor.txid === latestDeposit.anchor.txid))
      const restarted = await control('restart-core')
      assertNodes(restarted)
      await reopen(true)
      assert.equal(await readL2Amount('::'), beforeAmount)
      const channel = await readyChannelUI()
      assert.equal(channel.capacity, beforeChannel.capacity)
      assert.deepEqual(channelBalances(channel), channelBalances(beforeChannel))
      assert.deepEqual(deanchorInputs(channel), deanchorInputs(beforeChannel))
      await showTab('SatoshiNet')
      await expect.poll(() => readL2Amount('::'), pollOptions).toBe(beforeAmount)
      const final = await control('snapshot')
      assert.deepEqual(final.l1.pending_txids, [])
      assertNodes(final)
    })

    // These cases follow activation and recovery, so their ordinary transactions
    // cannot advance the chain past H before the POS boundary assertions run.
    await check(requiredPwaPosCases[9], async () => {
      if (!fixture.bitcoinFundsResume) return sendL1(false)
      // The original run already confirmed payment, fee and balance changes;
      // resume only its unfinished unit/UI/reload assertions, without resending.
      const { txid } = fixture.bitcoinFundsResume
      const tx = await readL1Transaction(txid)
      const paid = tx.outs.filter(output => output.script.toString('hex') === recipientScript)
      assert.equal(paid.length, 1)
      assert.equal(paid[0].value, 2000)
      const endpoint = fixture.config.IndexerL1
      const response = await fetch(`${endpoint.Scheme}://${endpoint.Host}/${endpoint.Proxy}/v3/bitcoin/tx/status/batch`, {
        method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ txids: [txid] }),
        signal: AbortSignal.timeout(30000),
      })
      assert.ok(response.ok)
      const result = await response.json()
      assert.equal(result.code, 0, result.msg)
      assert.equal(result.data.length, 1)
      assert.ok(result.data[0].exists && result.data[0].confirmed && result.data[0].confirmations >= 1)
      const before = await control('snapshot')
      await reopen(false)
      await assertWalletBalanceUI('Bitcoin')
      assert.deepEqual(await control('snapshot'), before, 'original payment readback must not broadcast or mine')
      console.log(JSON.stringify({ observation: 'original confirmed Bitcoin payment readback', txid }))
    })
    await check(requiredPwaPosCases[10], async () => { await sendL1(true) })
    await check(requiredPwaPosCases[11], async () => { await sendL1(false, true) })
    await check(requiredPwaPosCases[12], async () => { await sendL2(false) })
    await check(requiredPwaPosCases[13], async () => { await sendL2(true) })
    await check(requiredPwaPosCases[14], async () => { await privateRoundTrip(false) })
    await check(requiredPwaPosCases[15], async () => { await privateRoundTrip(true) })
    await check(requiredPwaPosCases[16], async () => { await splicingOut(false) })
    await check(requiredPwaPosCases[17], async () => { await splicingOut(true) })
    await check(requiredPwaPosCases[18], async () => { await withdraw(false) })
    await check(requiredPwaPosCases[19], async () => { await withdraw(true) })
    if (fixture.mainWalletFunds === true) await check(mainWalletORDXSendCase, async () => { await sendL2(true, true) })

    await check(requiredPwaPosCases[20], async () => {
      await openEscape()
      const current = await readChannel()
      const safety = await safetySnapshot()
      assert.equal(safety.commit_height, current.commitHeight)
      const info = await stpRead('getCommitTxAssetInfo', channelId)
      const inputs = JSON.parse(info.inputs)
      const outputs = JSON.parse(info.outputs)
      assert.ok(inputs.length && outputs.length)
      assert.ok(outputs.every(output => output.Outpoint.startsWith(safety.local_commitment_txid + ':')))
      for (const [title, expected] of [['Inputs', inputs], ['Outputs', outputs]]) {
        const table = page.getByRole('heading', { name: title, exact: true }).locator('..').locator('table')
        await expect(table.locator('tbody tr')).toHaveCount(expected.length)
        for (let i = 0; i < expected.length; i++) {
          const output = expected[i]
          const row = table.locator('tbody tr').nth(i)
          const link = row.getByRole('link')
          if (network === 'regtest') {
            // There is no public explorer for this isolated chain. Preserve
            // the outpoint identity check without linking to another network.
            await expect(link).toHaveAttribute('href', '')
            await expect(link).toHaveText(`${output.Outpoint.slice(0, 6)}*****${output.Outpoint.slice(-6)}`)
          } else {
            await expect(link).toHaveAttribute('href', new RegExp('/tx/' + output.Outpoint.split(':')[0] + '$'))
          }
          await expect(row.locator('td').nth(1)).toHaveText(String(output.Value))
          for (const asset of output.Assets || []) await expect(row).toContainText(asset.Name.Ticker + ': ' + asset.Amount)
        }
      }
    })
    await check(requiredPwaPosCases[21], async () => {
      await openEscape()
      const before = await control('snapshot')
      const current = await readChannel()
      const dialog = await requestCooperativeClose(current)
      await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(dialog).toBeHidden()
      await assertCloseCancelled(before, current)
    })
    await check(requiredPwaPosCases[22], async () => {
      await openEscape()
      const before = await control('snapshot')
      const current = await readChannel()
      const safety = await safetySnapshot()
      await page.getByRole('button', { name: 'Force Close', exact: true }).click()
      const dialog = page.getByRole('alertdialog')
      await expect(dialog.getByRole('heading', { name: 'Confirm Force Close', exact: true })).toBeVisible()
      for (const [label, value] of [
        ['Channel', safety.channel_id], ['Status', safety.status], ['Commit height', safety.commit_height],
        ['CSV delay', safety.csv_delay], ['Local commitment', safety.local_commitment_txid],
        ['Remote commitment', safety.remote_commitment_txid], ['Punish coverage', safety.punish_coverage.status],
      ]) await expect(dialog.getByText(label + ': ' + value, { exact: true })).toBeVisible()
      await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(dialog).toBeHidden()
      await assertCloseCancelled(before, current)
    })
    if (t.selectedCases?.includes(optionalPwaEscapeCases[0])) await check(optionalPwaEscapeCases[0], async () => {
      await openEscape()
      const current = await readChannel()
      const before = await control('snapshot')
      const beforeAmount = await addressAmount('Bitcoin', fixture.address, '::')
      const planValue = await stpRead('forceClosePlan', channelId)
      const plan = JSON.parse(planValue.json)
      assert.equal(plan.channel_id, channelId)
      assert.equal(plan.commit_height, current.commitHeight)
      assert.ok(Number.isInteger(plan.csv_delay) && plan.csv_delay >= 2 && plan.csv_delay <= 256)
      const commit = Transaction.fromHex(plan.commit_tx_hex)
      assert.equal(commit.getId(), plan.commit_txid)
      assert.ok((current.localbalanceL1 || []).every(asset => assetKey(asset.Name) === '::' || asInteger(asset.Amount) === 0n),
        'this independent CSV drill requires its opening/BTC-only channel')
      const endpoint = fixture.config.IndexerL1
      const rawL1 = async id => {
        const response = await fetch(`${endpoint.Scheme}://${endpoint.Host}/${endpoint.Proxy}/btc/rawtx/${id}`)
        assert.equal(response.ok, true)
        const raw = await response.json(); assert.equal(raw.code, 0, raw.msg)
        return Transaction.fromHex(raw.data)
      }
      let expectedGross = channelAmount(current, '::')
      for (const point of current.stubUtxos || []) {
        const [id, index] = point.split(':')
        expectedGross += asInteger((await rawL1(id)).outs[Number(index)].value)
      }
      let commitInputs = 0n
      for (const input of commit.ins) {
        commitInputs += asInteger((await rawL1(Buffer.from(input.hash).reverse().toString('hex'))).outs[input.index].value)
      }
      const commitFee = commitInputs - commit.outs.reduce((sum, output) => sum + asInteger(output.value), 0n)
      assert.ok(commitFee > 0n)
      const packageTxs = [...(plan.prev_tx_hex || []), plan.commit_tx_hex, ...(plan.next_tx_hex || [])].map(raw => Transaction.fromHex(raw))
      const expectedIDs = packageTxs.map(tx => tx.getId())
      assert.equal(new Set(expectedIDs).size, expectedIDs.length)
      // Observe a real SDK channel event, never invoke a callback in the test.
      await page.evaluate(() => {
        window.__channelE2EEvents = []
        const ret = window.sat20wallet_wasm.registerCallback((event, value) => window.__channelE2EEvents.push({ event, value }))
        if (ret.code !== 0) throw new Error(ret.msg)
      })
      await page.getByRole('button', { name: 'Force Close', exact: true }).click()
      const dialog = page.getByRole('alertdialog')
      await expect(dialog.getByRole('heading', { name: 'Confirm Force Close', exact: true })).toBeVisible()
      await expect(dialog.getByText(`Local commitment: ${plan.commit_txid}`, { exact: true })).toBeVisible()
      await dialog.getByRole('button', { name: 'Force Close', exact: true }).click()
      await expect(dialog).toBeHidden()
      await expect.poll(async () => (await control('snapshot')).l1.pending_txids.includes(plan.commit_txid), pollOptions).toBe(true)
      const pending = await control('snapshot')
      for (const id of expectedIDs) assert.ok(pending.l1.pending_txids.includes(id) || before.l1.confirmed_txids.includes(id))
      const expectedNewPackage = expectedIDs.filter(txid => !l1TransactionSet(before).has(txid))
      assertL1TransactionDelta(before, pending, expectedNewPackage, null,
        'force-close package must be the only new L1 transaction set')
      await reopen(true)
      await expect.poll(() => stpRead('getChannelStatus', channelId), pollOptions).toBe(12)
      const afterForceCloseReload = await control('snapshot')
      assertL1TransactionDelta(pending, afterForceCloseReload, [], 0,
        'reopening after force close must not broadcast again')
      await page.evaluate(() => {
        window.__channelE2EEvents = []
        const ret = window.sat20wallet_wasm.registerCallback((event, value) => window.__channelE2EEvents.push({ event, value }))
        if (ret.code !== 0) throw new Error(ret.msg)
      })
      const released = await page.evaluate(async () => await window.sat20wallet_wasm.release())
      assert.equal(released.code, 0, released.msg)
      const oldEvents = await page.evaluate(() => window.__channelE2EEvents)
      const confirmed = await control('confirm-l1', { wait_anchors: false })
      const closeHeight = confirmed.l1.height
      assertL1TransactionDelta(afterForceCloseReload, confirmed, [], 0,
        'confirming the commitment must only move existing transaction IDs')
      const alignedAfterClose = fixture.realBitcoinControl ? await control('snapshot') : await control('mine')
      assertL1TransactionDelta(confirmed, alignedAfterClose, [], 0,
        'post-confirmation node alignment must not mine or broadcast another transaction')
      assert.deepEqual(await page.evaluate(() => window.__channelE2EEvents), oldEvents,
        'the released manager must not dispatch a channel callback after chain confirmation')
      const initialized = await page.evaluate(async config => await window.sat20wallet_wasm.init(config, 2), fixture.config)
      assert.equal(initialized.code, 0, initialized.msg)
      await page.evaluate(() => {
        window.__channelE2EEvents = []
        const ret = window.sat20wallet_wasm.registerCallback((event, value) => window.__channelE2EEvents.push({ event, value }))
        if (ret.code !== 0) throw new Error(ret.msg)
      })
      const unlocked = await page.evaluate(async password => await window.sat20wallet_wasm.unlockWallet(password), fixture.password)
      assert.equal(unlocked.code, 0, unlocked.msg)
      await expect.poll(() => stpRead('getChannelStatus', channelId), pollOptions).toBe(13)
      assert.equal(await addressAmount('Bitcoin', fixture.address, '::'), beforeAmount, 'CSV funds must remain unavailable after commitment confirmation')
      await expect.poll(() => page.evaluate(txid => window.__channelE2EEvents.some(item => item.event === 'channelclosedforcely' && item.value === txid), plan.commit_txid), pollOptions).toBe(true)
      const premature = JSON.parse((await stpRead('sweepBuild', channelId, plan.commit_txid, closeHeight, false)).json)
      assert.equal(premature.signed, true); assert.equal(premature.verified, true)
      const l1Endpoint = fixture.config.IndexerL1
      const testSweep = async raw => {
        const dryRun = await fetch(`${l1Endpoint.Scheme}://${l1Endpoint.Host}/${l1Endpoint.Proxy}/btc/tx/test`, {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ signedTxs: [raw] }),
        })
        assert.equal(dryRun.ok, true)
        const admission = await dryRun.json(); assert.equal(admission.code, 0, admission.msg)
        assert.equal(admission.data.length, 1)
        return admission.data[0]
      }
      const refused = await testSweep(premature.sweep_tx_hex)
      assert.equal(refused.allowed, false, 'an otherwise signed premature sweep must fail relative block maturity')
      assert.match(refused['reject-reason'], /non-BIP68-final/)
      const beforeDirectBroadcast = await control('snapshot')
      const directBroadcast = await page.evaluate(async ({ channelId, txid, height }) =>
        await window.sat20wallet_wasm.sweepBuild(channelId, txid, height, true), { channelId, txid: plan.commit_txid, height: closeHeight })
      assert.notEqual(directBroadcast.code, 0, 'only the existing monitor owns sweep broadcasting')
      assertL1TransactionDelta(beforeDirectBroadcast, await control('snapshot'), [], 0,
        'rejected direct sweep broadcast must not change the actual L1 transaction set')
      // At this tip the next candidate block is exactly the BIP68 boundary.
      // Preflight may admit it, while the SDK monitor retains its own later
      // automatic broadcast threshold. Neither read may mutate the ledger.
      const beforeBoundary = await control('snapshot')
      const boundary = await control('confirm-l1', { wait_anchors: false, empty_blocks: plan.csv_delay - 1 })
      assertL1TransactionDelta(beforeBoundary, boundary, [], 0,
        'mining to the CSV boundary must not add or remove an L1 transaction')
      assert.equal(boundary.l1.height + 1, closeHeight + plan.csv_delay)
      const boundarySweep = JSON.parse((await stpRead('sweepBuild', channelId, plan.commit_txid, boundary.l1.height, false)).json)
      assert.equal((await testSweep(boundarySweep.sweep_tx_hex)).allowed, true, 'the exact relative block boundary must be admissible')
      assert.equal(await stpRead('getChannelStatus', channelId), 13)
      assertL1TransactionDelta(boundary, await control('snapshot'), [], 0,
        'BIP68 boundary preflight must not broadcast a sweep')
      const mature = await control('confirm-l1', { wait_anchors: false, empty_blocks: 2 })
      assert.equal(mature.l1.height, closeHeight + plan.csv_delay + 1)
      await expect.poll(() => stpRead('getChannelStatus', channelId), pollOptions).toBe(14)
      const sweepValue = await stpRead('sweepBuild', channelId, plan.commit_txid, mature.l1.height, false)
      const sweep = JSON.parse(sweepValue.json)
      assert.equal(sweep.signed, true); assert.equal(sweep.verified, true); assert.equal(sweep.broadcastable, true)
      assert.equal(sweep.commit_txid, plan.commit_txid)
      await expect.poll(async () => l1TransactionSet(await control('snapshot')).has(sweep.sweep_txid), pollOptions).toBe(true)
      const afterMaturity = await control('snapshot')
      assertL1TransactionDelta(boundary, afterMaturity, [sweep.sweep_txid], 1,
        'CSV maturity may add only its actual signed sweep transaction')
      const tx = Transaction.fromHex(sweep.sweep_tx_hex)
      assert.equal(tx.getId(), sweep.sweep_txid)
      assert.ok(tx.ins.some(input => Buffer.from(input.hash).reverse().toString('hex') === plan.commit_txid))
      assert.ok(tx.ins.every(input => input.witness.length > 0))
      let inputSats = 0n
      for (const input of tx.ins) {
        const id = Buffer.from(input.hash).reverse().toString('hex')
        assert.equal(id, plan.commit_txid, 'this funded BTC sweep must not debit unrelated wallet inputs')
        inputSats += asInteger((await rawL1(id)).outs[input.index].value)
      }
      const outputSats = tx.outs.reduce((sum, output) => sum + asInteger(output.value), 0n)
      assert.equal(inputSats - outputSats, asInteger(sweep.fee), 'signed sweep fee must equal independently decoded inputs minus outputs')
      const credit = tx.outs.filter(output => output.script.toString('hex') === walletScript).reduce((sum, output) => sum + asInteger(output.value), 0n)
      assert.ok(credit > 0n)
      assert.equal(credit, expectedGross - commitFee - asInteger(sweep.fee),
        'final return must preserve the pre-close wallet entitlement after exact commitment and sweep fees')
      const feeRate = asInteger(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate))
      assert.ok(asInteger(sweep.fee) >= BigInt(tx.virtualSize()) * feeRate)
      const sweepConfirmed = await control('confirm-l1', { wait_anchors: false })
      assertL1TransactionDelta(afterMaturity, sweepConfirmed, [], 0,
        'confirming the sweep must only move the existing sweep transaction')
      await expect.poll(() => stpRead('getChannelStatus', channelId), pollOptions).toBe(-1)
      await expect.poll(() => page.evaluate(txid => window.__channelE2EEvents.some(item => item.event === 'channelswept' && item.value === txid), sweep.sweep_txid), pollOptions).toBe(true)
      await expect.poll(() => addressAmount('Bitcoin', fixture.address, '::'), pollOptions).toBe(beforeAmount + credit)
      const finalSnapshot = await control('snapshot')
      assertL1TransactionDelta(afterMaturity, finalSnapshot, [], 0,
        'completed sweep must not create another L1 transaction')
      await reopen(true)
      assert.equal(await addressAmount('Bitcoin', fixture.address, '::'), beforeAmount + credit)
      assertL1TransactionDelta(finalSnapshot, await control('snapshot'), [], 0,
        'completed force close must not replay after reload')
      await assertWalletBalanceUI('Bitcoin')
    })
    await check(requiredPwaPosCases[23], async () => {
      await openEscape()
      const current = await readChannel()
      const safety = await safetySnapshot()
      assert.equal(safety.status, 'READY_SAFE')
      assert.equal(safety.commit_height, current.commitHeight)
      const feeRate = asInteger(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().btcFeeRate))
      assert.ok(Array.isArray(current.remotebalanceL1))
      assert.ok(current.remotebalanceL1.every(allocation => asInteger(allocation.Amount) === 0n),
        'this round-trip fixture must restore all channel equity to its initiator before close')
      const endpoint = fixture.config.IndexerL1
      const l1 = `${endpoint.Scheme}://${endpoint.Host}/${String(endpoint.Proxy || 'testnet').replace(/^\/+|\/+$/g, '')}`
      // Read the complete pool before signing: token carriers can also hold
      // plain sats above the amount bound to tokens, including dust padding.
      const poolPoints = [current.chanPoint, ...current.fundingUtxos, ...current.stubUtxos]
      assert.equal(new Set(poolPoints).size, poolPoints.length)
      let expectedGross = 0n
      for (const point of poolPoints) {
        const response = await fetch(`${l1}/v3/utxo/info/${point}`)
        assert.equal(response.ok, true)
        const output = await response.json()
        assert.equal(output.code, 0, output.msg)
        expectedGross += asInteger(output.data.Value ?? output.data.value)
      }
      const before = await control('snapshot')
      assert.deepEqual(before.l1.pending_txids, [])
      const l1SatsBefore = await addressAmount('Bitcoin', fixture.address, '::')
      const l1AssetBefore = await addressAmount('Bitcoin', fixture.address, fixture.asset.key)
      const l2SatsBefore = await readL2Total()
      assert.ok(l2SatsBefore > 0n, 'the fixture must have a confirmed balance outside the private channel')
      const channelAsset = channelAmount(current, fixture.asset.key)
      assert.ok(channelAsset > 0n, 'the cooperative close fixture must hold real ORDX')
      if (closeAfterSplice) {
        assert.ok(spliceCloseHandoff?.commit_height > 0 && current.channelId === spliceCloseHandoff.channel &&
          current.commitHeight === spliceCloseHandoff.commit_height && current.chanPoint === spliceCloseHandoff.channel_point &&
          current.fundingUtxos?.includes(spliceCloseHandoff.funding) &&
          current.UtxosL2?.some(output => output.OutPointStr === spliceCloseHandoff.anchor),
        'the local channel changed between confirming the splice and requesting close')
        // The joint handoff already waited for both sides. An intervening change before signing is a failure.
        const peer = await control('splice-close-readiness', spliceCloseHandoff)
        assert.deepEqual(peer, { matched: true, active: false }, 'Core no longer matches the confirmed splice before close')
      }
      const dialog = await requestCooperativeClose(current)
      const confirm = dialog.getByRole('button', { name: 'Confirm Close', exact: true })
      await expect(confirm).toHaveCount(1)
      const submission = closeAfterSplice ? await observeAssetCall('closeChannel', true) : undefined
      const checkSubmission = async () => {
        const { calls, settled, error } = await submission.evaluate(({ calls, settled, error }) => ({ calls, settled, error }))
        assert.ok(calls <= 1, 'one Confirm Close click must not invoke closeChannel more than once')
        if (error) throw new Error(`cooperative close rejected before funding: ${error}`)
        return calls === 1 && settled
      }
      let closing
      try {
        await confirm.click()
        if (submission) await expect.poll(checkSubmission, pollOptions).toBe(true)
        await expect(dialog).toBeHidden()
        if (submission) assert.equal(await checkSubmission(), true)
        closing = await pendingFunding(before)
        if (submission) assert.equal(await checkSubmission(), true)
      } finally {
        if (submission) {
          await submission.evaluate(state => state.restore())
          await submission.dispose()
        }
      }
      const tx = await confirmL1Payment(closing)
      const spent = new Set(tx.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index))
      assert.equal(spent.size, tx.ins.length, 'close transaction repeats an input')
      assert.deepEqual([...spent].sort(), [...poolPoints].sort(), 'close must spend exactly the independently valued channel pool')
      const returned = tx.outs.filter(output => output.script.toString('hex') === walletScript)
      assert.ok(returned.length, 'cooperative close has no return output to the wallet')
      const returnedSats = returned.reduce((sum, output) => sum + asInteger(output.value), 0n)
      // Channel closes reserve two maximal 73-byte signatures per input.
      // Fee is derived from the confirmed rate and transaction structure,
      // never from the refund amount under test.
      assert.ok(tx.ins.length < 253 && tx.outs.length < 253)
      const strippedSize = 10 + tx.ins.length * 41 + tx.outs.reduce((sum, output) => sum + 9 + output.script.length, 0)
      const closingVSize = BigInt(Math.ceil((strippedSize * 4 + 2 + tx.ins.length * 222) / 4))
      const expectedReturn = expectedGross - closingVSize * feeRate
      assert.equal(returnedSats, expectedReturn, 'cooperative close must return the complete pre-close local BTC equity minus the quoted network fee')
      await expect.poll(() => stpRead('getChannelStatus', channelId), pollOptions).toBe(0)
      await expect.poll(() => addressAmount('Bitcoin', fixture.address, '::'), pollOptions).toBe(l1SatsBefore + expectedReturn)
      await expect.poll(() => addressAmount('Bitcoin', fixture.address, fixture.asset.key), pollOptions)
        .toBe(l1AssetBefore + channelAsset)
      // Existing spendable L2 deposits are independent of the private channel.
      assert.equal(await readL2Total(), l2SatsBefore)
      await page.evaluate(() => { location.hash = '#/wallet' })
      await showTab(privateChannelTab)
      await expect(activePanel().getByRole('button', { name: 'Open Channel', exact: true })).toBeVisible()
      await assertWalletBalanceUI('Bitcoin', true)
      const confirmed = await control('snapshot')
      await reopen(false)
      await assertWalletBalanceUI('Bitcoin')
      await expect.poll(() => addressAmount('Bitcoin', fixture.address, fixture.asset.key), pollOptions)
        .toBe(l1AssetBefore + channelAsset)
      assertL1TransactionDelta(confirmed, await control('snapshot'), [], 0,
        'reopening the wallet must not replay the completed cooperative close')
      console.log(JSON.stringify({ pwaCooperativeClose: closing.txid, returnedSats: String(returnedSats),
        returnedAsset: String(channelAsset), fee: String(expectedGross - returnedSats), inputs: [...spent] }))
    })

    // Keep the known ORDX Advanced availability regression last. Its happy path
    // remains fully specified and will continue once the production UI is fixed.
    await check(requiredPwaPosCases[24], async () => { await sendL1(true, true) })
  } catch (error) {
    await t.preserveBrowserFailureState?.()
    throw error
  } finally {
    try { await ammMarketContext?.close() }
    finally { try { await buyerMarketContext?.close() } finally { await context.close() } }
  }
}

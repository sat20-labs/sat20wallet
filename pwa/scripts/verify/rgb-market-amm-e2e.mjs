import assert from 'node:assert/strict'
import { performance } from 'node:perf_hooks'
import { expect } from '@playwright/test'

const frameSelector = 'iframe[title="SAT20 Market"]'
const txPattern = /^[0-9a-f]{64}$/
const timeout = { timeout: 180000 }
const poll = { ...timeout, intervals: [250, 500, 1000, 2000] }
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const assetKey = ({ Protocol, Type, Ticker }) => [Protocol, Type, Ticker].join(':')

function units(value) {
  if (value && typeof value === 'object') {
    const { Precision, Value } = value
    assert.ok(Number.isInteger(Precision) && Precision >= 0 && Precision <= 64)
    assert.match(Value, /^\d+$/)
    const scale = 10n ** BigInt(Precision)
    assert.equal(BigInt(Value) % scale, 0n, 'AMM fixture uses whole RGB units')
    return BigInt(Value) / scale
  }
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value))
  assert.match(String(value), /^\d+(?:\.0+)?$/)
  return BigInt(String(value).split('.')[0])
}

const feePerK = 8n // AMM's 8 per 1,000 price-formula fee.
const inputRate = 1000n - feePerK
const invokeFee = 10n
const ammOutput = (input, from, to) => (to * input * inputRate) / (from * 1000n + input * inputRate)

const clock = (page, since) => page.evaluate(since =>
  Math.round(performance.timeOrigin + performance.now() - since), since)

async function measure(locator, event, act, observe) {
  const mark = await locator.evaluateHandle((element, event) => {
    const state = { at: null, stop: () => element.removeEventListener(event, stamp) }
    function stamp(e) { if (event !== 'click' || e.isTrusted) state.at = performance.timeOrigin + performance.now() }
    element.addEventListener(event, stamp, { once: true, capture: true })
    return state
  }, event)
  try {
    await act()
    const at = await mark.evaluate(state => state.at)
    assert.notEqual(at, null, 'did not observe the real user interaction')
    return await observe(at)
  } finally {
    await mark.evaluate(state => state.stop())
    await mark.dispose()
  }
}

function localURL(value, path) {
  const url = new URL(value)
  assert.equal(url.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost'].includes(url.hostname))
  assert.equal(url.pathname, path)
  assert.ok(!url.username && !url.password && !url.search && !url.hash)
  return url
}

async function openPair(page, address, market, asset, contract, mayAlreadyBeOpen = false) {
  await button(page, 'DApp').click()
  await expect(page).toHaveURL(/#\/wallet\/dapp$/)
  const iframe = page.locator(frameSelector)
  await expect(iframe).toBeVisible(timeout)
  const embedded = new URL(await iframe.getAttribute('src'))
  assert.equal(embedded.origin, market.origin)
  assert.match(embedded.pathname, /^\/swap\/?$/)
  assert.equal(embedded.searchParams.get('network'), 'regtest')
  const handle = await iframe.elementHandle()
  const frame = await handle.contentFrame()
  await handle.dispose()
  assert.ok(frame, 'PWA did not open the actual Market frame')

  const tail = address.slice(-4)
  const identity = frame.locator('nav').getByRole('button').filter({ has: frame.getByText(tail, { exact: true }) })
  await expect(identity).toHaveCount(1, timeout)
  await identity.click()
  await expect(frame.getByText(`${address.slice(0, 4)}*****${tail}`, { exact: true })).toBeVisible(timeout)
  await identity.press('Escape')
  const isExactDetail = () => {
    const url = new URL(frame.url())
    return /^\/swap\/detail\/?$/.test(url.pathname) && url.origin === market.origin &&
      url.searchParams.get('network') === 'regtest' && url.searchParams.get('asset') === asset &&
      url.searchParams.get('contractUrl') === contract
  }
  if (mayAlreadyBeOpen && isExactDetail()) return frame

  const detail = await frame.waitForFunction(({ asset, contract }) => {
    for (const link of document.querySelectorAll('a[href*="/swap/detail"]')) {
      if (!link.getClientRects().length) continue
      const url = new URL(link.href)
      if (/^\/swap\/detail\/?$/.test(url.pathname) && url.origin === location.origin &&
          url.searchParams.get('asset') === asset && url.searchParams.get('contractUrl') === contract &&
          url.searchParams.get('network') === 'regtest') return link.getAttribute('href')
    }
    return null
  }, { asset, contract }, timeout)
  try {
    const href = await detail.jsonValue()
    await frame.locator(`a[href=${JSON.stringify(href)}]:visible`).first().click()
  } finally { await detail.dispose() }
  await expect.poll(isExactDetail, poll).toBe(true)
  await expect(frame.getByRole('tab', { name: 'Swap', exact: true })).toHaveAttribute('aria-selected', 'true', timeout)
  return frame
}

async function swap(page, frame, { market, asset, contract }, side, amount, quote) {
  const panel = frame.getByRole('tabpanel', { name: 'Swap', exact: true })
  // Baseline 0238d81 uses "0" for both placeholders. These two production
  // inputs are respectively You Pay and You Receive, in that order.
  const inputs = panel.locator('input.input-swap')
  await expect(inputs).toHaveCount(2, timeout)
  const from = inputs.nth(0)
  const to = inputs.nth(1)
  const submit = button(panel, 'SWAP')
  const quoteTiming = await measure(from, 'input', () => from.fill(String(amount)), async start => {
    await expect(to).toHaveValue(String(quote), timeout)
    const quoteMs = await clock(page, start)
    await expect(submit).toBeEnabled(timeout)
    return { quoteMs, quoteReadyMs: await clock(page, start) }
  })

  // Only observe the native messages. Do not call, wrap or replace the
  // provider. The two origins, frame window and request ID all must match.
  const outbound = await page.evaluateHandle(({ origin, selector, contract }) => {
    const state = { count: 0, order: null, stop: () => window.removeEventListener('message', observe) }
    function observe(event) {
      const data = event.data
      if (event.origin !== origin || event.source !== document.querySelector(selector)?.contentWindow ||
          data?.protocol !== 'sat20-dapp-connect' || data.type !== 'SAT20_DAPP_REQUEST' ||
          data.action !== 'invokeContractV2_SatsNet' || data.params?.[0] !== contract) return
      state.count++
      try {
        const call = JSON.parse(data.params[1])
        const terms = JSON.parse(call.param)
        state.order = { id: data.requestId, action: call.action, side: terms.orderType,
          asset: terms.assetName, minimum: terms.amt, codecInput: terms.unitPrice,
          inputAsset: data.params[2], input: data.params[3] }
      } catch { state.order = null }
    }
    window.addEventListener('message', observe)
    return state
  }, { origin: market.origin, selector: frameSelector, contract })
  try {
    const approval = page.getByRole('dialog').filter({
      has: page.getByRole('heading', { name: 'Execute Contract', exact: true }),
    })
    const confirmBtn = button(approval, 'Confirm')
    const review = await measure(submit, 'click', () => submit.click(), async start => {
      await expect(approval).toBeVisible(timeout)
      const walletReviewMs = await clock(page, start)
      await expect(approval.getByText(contract, { exact: true })).toBeVisible()
      await expect(approval.getByText('SatoshiNet / regtest', { exact: true })).toBeVisible()
      await expect(approval.getByText(side === 2 ? 'Buy' : 'Sell', { exact: true })).toBeVisible()
      await expect(confirmBtn).toBeEnabled(timeout)
      return { walletReviewMs, walletReadyMs: await clock(page, start) }
    })
    const call = await outbound.evaluate(state => state.order)
    assert.ok(typeof call?.id === 'string' && call.id)
    assert.equal(call.action, 'swap')
    assert.equal(call.asset, asset)
    assert.equal(call.side, side)
    assert.equal(call.inputAsset, side === 2 ? '::' : asset)
    assert.equal(units(call.input), amount)
    assert.equal(units(call.codecInput), amount) // Existing AMM request uses unitPrice as input amount.
    assert.equal(units(call.minimum), 0n, 'the standard swap starts with the original default slippage')

    const receipt = await frame.evaluateHandle(({ id, origin }) => {
      const state = { result: null, count: 0, stop: () => window.removeEventListener('message', observe) }
      function observe(event) {
        const data = event.data
        if (event.source !== parent || event.origin !== origin || data?.protocol !== 'sat20-dapp-connect' ||
            data.type !== 'SAT20_DAPP_RESPONSE' || data.requestId !== id) return
        state.count++
        state.result = { success: data.success, txid: data.result?.txId }
      }
      window.addEventListener('message', observe)
      return state
    }, { id: call.id, origin: new URL(page.url()).origin })
    try {
      const sent = await measure(confirmBtn, 'click', () => confirmBtn.click(), async start => {
        await expect.poll(() => receipt.evaluate(state => state.result !== null), poll).toBe(true)
        const { count, result } = await receipt.evaluate(state => ({ count: state.count, result: state.result }))
        assert.equal(count, 1)
        assert.equal(result.success, true, 'PWA did not accept the reviewed AMM swap')
        assert.match(result.txid, txPattern)
        return { txid: result.txid, receiptMs: await clock(page, start) }
      })
      assert.equal(await outbound.evaluate(state => state.count), 1)
      return { ...quoteTiming, ...review, ...sent }
    } finally {
      await receipt.evaluate(state => state.stop())
      await receipt.dispose()
    }
  } finally {
    await outbound.evaluate(state => state.stop())
    await outbound.dispose()
  }
}

const matchedPair = (url, stp, asset, contract) => url.origin === stp.origin &&
  url.pathname === '/regtest/info/market/amm/detail' && url.searchParams.get('asset') === asset &&
  url.searchParams.get('url') === contract

const pool = (body, asset, contract) => {
  assert.equal(body.code, 0)
  const row = body.data
  assert.equal(row?.contractURL, contract)
  assert.equal(assetKey(row.assetName), asset)
  assert.equal(row.status, 100, 'AMM must be ACTIVE with funded reserves')
  return { rgb: units(row.AssetAmtInPool), sats: units(row.SatsValueInPool), trades: units(row.TotalDealCount) }
}

const outputUnits = (outputs, pkScript, asset) => outputs
  .filter(output => output.scriptPubKey?.hex === pkScript)
  .flatMap(output => output.Assets || [])
  .filter(row => assetKey(row.Name) === asset)
  .reduce((sum, row) => sum + units(row.Amount), 0n)

const payoutSats = (outputs, pkScript) => outputs
  .filter(output => output.scriptPubKey?.hex === pkScript)
  .reduce((sum, output) => {
    assert.equal(typeof output.value, 'number')
    const scaled = output.value * 1e8
    const sats = Math.round(scaled)
    assert.ok(Math.abs(scaled - sats) < 0.000001)
    return sum + units(sats)
  }, 0n)

export async function runRgbMarketAmm({
  page, address, pkScript, asset, contract, stpURL, marketURL, buySats, sellRgb, walletCall, confirmL2,
}) {
  assert.match(address, /^bcrt1[0-9a-z]+$/)
  assert.match(pkScript, /^[0-9a-f]+$/)
  assert.match(asset, /^rgb11:f:[a-z0-9]+(?:-[a-z0-9]+)*@[0-9a-f]{4}$/)
  assert.ok(contract.endsWith(`_${asset}_amm.tc`))
  const market = localURL(marketURL, '/swap/')
  const stp = localURL(stpURL, '/regtest')
  assert.equal(market.port, '3006')
  assert.notEqual(market.origin, stp.origin)
  const buyInput = units(buySats), sellInput = units(sellRgb)
  assert.ok(buyInput > 0n && sellInput > 0n)
  const pair = { market, asset, contract }
  const detailURL = new URL('/regtest/info/market/amm/detail', stp)
  detailURL.search = new URLSearchParams({ asset, url: contract })
  const historyURL = new URL(`/regtest/info/contract/history/${encodeURIComponent(contract)}?start=0&limit=100`, stp)
  const read = async url => {
    const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
    assert.equal(response.ok, true, 'local Regtest STP read failed')
    return response.json()
  }
  const readPool = async () => pool(await read(detailURL), asset, contract)
  const balances = async () => {
    const amounts = await Promise.all([asset, '::'].map(key => walletCall(page, 'getAssetAmount_SatsNet', address, key)))
    return amounts.map(({ availableAmt, lockedAmt }) => [units(availableAmt), units(lockedAmt)])
  }
  const confirmation = async txid => {
    const start = performance.now()
    const tx = await confirmL2(txid)
    assert.equal(tx.txid, txid)
    assert.ok(tx.confirmations >= 1)
    assert.match(tx.blockhash, txPattern)
    assert.ok(Array.isArray(tx.vout) && tx.vout.length)
    return { tx, chainMs: Math.round(performance.now() - start) }
  }
  const settle = async (order, side) => {
    const invoke = await confirmation(order.txid)
    let row
    await expect.poll(async () => {
      const body = await read(historyURL)
      assert.equal(body.code, 0)
      assert.equal(typeof body.status, 'string')
      const { data } = JSON.parse(body.status)
      assert.ok(Array.isArray(data))
      const hits = data.filter(row => String(row.InUtxo).split(':')[0] === order.txid)
      assert.ok(hits.length <= 1)
      row = hits[0]
      return row?.Done
    }, poll).toBe(1)
    assert.equal(row.OrderType, side)
    assert.equal(row.Address, address)
    assert.equal(row.AssetName, asset)
    assert.equal(row.Reason, '')
    assert.equal(row.FromL1, false)
    assert.equal(row.ToL1, false)
    assert.equal(units(row.RemainingValue), 0n)
    assert.match(row.OutTxId, txPattern)
    assert.notEqual(row.OutTxId, order.txid)
    const payout = await confirmation(row.OutTxId)
    return { row, payout: payout.tx, metrics: { ...order, invokeChainMs: invoke.chainMs,
      payoutTxId: row.OutTxId, payoutChainMs: payout.chainMs } }
  }

  const opening = await readPool()
  assert.equal(opening.trades, 0n, 'fixture already contains swaps')
  assert.ok(opening.rgb > 0n && opening.sats > 0n)
  const frame = await openPair(page, address, market, asset, contract)
  const [[startRgb, lockedRgb], [startSats, lockedSats]] = await balances()
  assert.deepEqual([startRgb, lockedRgb], [0n, 0n], 'use the verified empty non-LP trader')
  assert.ok(startSats > buyInput)
  const buyQuote = ammOutput(buyInput, opening.sats, opening.rgb)
  assert.ok(buyQuote >= sellInput)
  const buy = await settle(await swap(page, frame, pair, 2, buyInput, buyQuote), 2)
  // The SDK includes the quoted service charge in the actual pay-in;
  // the runtime records a fixed invocation fee and puts the rest into
  // reserves. Independently check both the UI principal and funded input.
  const marketCharge = buyInput * feePerK / 1000n
  assert.equal(units(buy.row.InValue), buyInput + marketCharge + invokeFee)
  assert.equal(units(buy.row.ServiceFee), invokeFee)
  const fundedSats = units(buy.row.InValue) - units(buy.row.ServiceFee)
  const buyOut = ammOutput(fundedSats, opening.sats, opening.rgb)
  assert.equal(units(buy.row.OutAmt), buyOut)
  assert.equal(buyOut, buyQuote, 'whole-unit fixture must settle the actual quoted RGB quantity')
  assert.equal(outputUnits(buy.payout.vout, pkScript, asset), buyQuote, 'confirmed payout must pay the trader in the exact RGB')
  const afterBuy = { rgb: opening.rgb - buyOut, sats: opening.sats + fundedSats, trades: opening.trades + 1n }
  await expect.poll(readPool, poll).toEqual(afterBuy)
  let paid
  await expect.poll(async () => {
    const [[rgb, rgbLock], [sats, satLock]] = await balances()
    paid = startSats - sats
    return rgb === buyQuote && rgbLock === 0n && satLock === lockedSats && paid >= units(buy.row.InValue)
  }, poll).toBe(true)

  // Refresh through the original Market action after chain settlement. Observe
  // its read-only response so a live but stale quote is never mistaken for a
  // new review. State on a separate lane cannot alter this dedicated pair.
  const panel = frame.getByRole('tabpanel', { name: 'Swap', exact: true })
  const refresh = panel.locator('div.mb-6:has(input.input-swap) button:has(svg.lucide-refresh-cw)')
  await expect(refresh).toHaveCount(1)
  const updated = page.waitForResponse(async response => {
    if (!matchedPair(new URL(response.url()), stp, asset, contract) || !response.ok()) return false
    const current = pool(await response.json(), asset, contract)
    return current.rgb === afterBuy.rgb && current.sats === afterBuy.sats && current.trades === afterBuy.trades
  }, timeout)
  await Promise.all([updated, refresh.click()])
  await button(panel, 'Switch Direction').click()
  const sellQuote = ammOutput(sellInput, afterBuy.rgb, afterBuy.sats)
  assert.ok(sellQuote > 0n)
  const sell = await settle(await swap(page, frame, pair, 1, sellInput, sellQuote), 1)
  assert.notEqual(sell.metrics.txid, buy.metrics.txid)
  assert.notEqual(sell.metrics.payoutTxId, buy.metrics.payoutTxId)
  assert.equal(units(sell.row.InAmt), sellInput)
  assert.equal(units(sell.row.OutValue), sellQuote)
  const actualPayout = payoutSats(sell.payout.vout, pkScript)
  assert.ok(actualPayout > 0n && actualPayout <= sellQuote, 'confirmed payout must pay real sats to trader')
  await expect.poll(readPool, poll).toEqual({
    rgb: afterBuy.rgb + sellInput, sats: afterBuy.sats - sellQuote, trades: afterBuy.trades + 1n,
  })
  let earned
  await expect.poll(async () => {
    const [[rgb, rgbLock], [sats, satLock]] = await balances()
    earned = sats - (startSats - paid)
    return rgb === buyQuote - sellInput && rgbLock === 0n && satLock === lockedSats && earned > 0n && earned <= actualPayout
  }, poll).toBe(true)
  return { buy: { ...buy.metrics, rgb: String(buyQuote), paidSats: String(paid) },
    sell: { ...sell.metrics, rgb: String(sellInput), earnedSats: String(earned) } }
}

// Make precise comparisons with the original LP Decimal wire format. The
// owner LP count and total are independently read; a UI number alone isn't proof.
const lptScale = 10n ** 10n
function lptUnits(value) {
  if (value == null) return 0n
  if (typeof value === 'object') {
    const { Precision, Value } = value
    assert.ok(Number.isInteger(Precision) && Precision >= 0 && Precision <= 64)
    if (typeof Value === 'number') assert.ok(Number.isSafeInteger(Value))
    assert.match(String(Value), /^\d+$/)
    const divisor = 10n ** BigInt(Precision)
    const scaled = BigInt(Value) * lptScale
    assert.equal(scaled % divisor, 0n, 'LP evidence exceeds the original 10-digit scale')
    return scaled / divisor
  }
  const parts = String(value).match(/^(\d+)(?:\.(\d{1,10}))?$/)
  assert.ok(parts, 'missing exact LP quantity')
  return BigInt(parts[1]) * lptScale + BigInt((parts[2] ?? '').padEnd(10, '0'))
}

async function submitLiquidity(page, frame, submit, { market, contract, asset }, kind, amount, sats) {
  const adding = kind === 'addliq'
  const outbound = await page.evaluateHandle(({ origin, selector, contract }) => {
    const state = { calls: [], stop: () => window.removeEventListener('message', receive) }
    function receive(event) {
      const data = event.data
      if (event.origin !== origin || event.source !== document.querySelector(selector)?.contentWindow ||
          data?.protocol !== 'sat20-dapp-connect' || data.type !== 'SAT20_DAPP_REQUEST' ||
          data.action !== 'invokeContractV2_SatsNet' || data.params?.[0] !== contract) return
      state.calls.push({ id: data.requestId, inputAsset: data.params[2], inputAmt: data.params[3], invoke: data.params[1] })
    }
    window.addEventListener('message', receive)
    return state
  }, { origin: market.origin, selector: frameSelector, contract })
  try {
    const approval = page.getByRole('dialog').filter({
      has: page.getByRole('heading', { name: 'Execute Contract', exact: true }),
    })
    const confirm = button(approval, 'Confirm')
    const reviewed = await measure(submit, 'click', () => submit.click(), async start => {
      await expect(approval.getByRole('heading', { name: 'Confirm contract call', exact: true })).toBeVisible(timeout)
      const reviewMs = await clock(page, start)
      await expect(approval.getByText(contract, { exact: true })).toBeVisible(timeout)
      await expect(approval.getByText('SatoshiNet / regtest', { exact: true })).toBeVisible(timeout)
      await expect(approval.getByText(kind, { exact: true })).toBeVisible(timeout)
      if (adding) {
        const label = approval.getByText('Liquidity principal', { exact: true })
        await expect(label.locator('..').getByText(`${sats} sats`, { exact: true })).toBeVisible(timeout)
      }
      await expect(confirm).toBeEnabled(timeout)
      return { reviewMs, reviewReadyMs: await clock(page, start) }
    })
    const calls = await outbound.evaluate(state => state.calls)
    assert.equal(calls.length, 1, 'the original liquidity form must issue exactly one request')
    const call = calls[0]
    assert.ok(typeof call.id === 'string' && call.id)
    assert.equal(call.inputAsset, asset)
    assert.equal(units(call.inputAmt), adding ? amount : 0n)
    const payload = JSON.parse(call.invoke)
    assert.equal(payload.action, kind)
    const args = JSON.parse(payload.param)
    assert.equal(args.assetName, asset)
    assert.equal(args.orderType, adding ? 9 : 10)
    if (adding) {
      assert.equal(units(args.amt), amount)
      assert.equal(units(args.value), sats)
    } else {
      assert.equal(lptUnits(args.lptAmt), amount * lptScale)
    }

    const inbound = await frame.evaluateHandle(({ id, origin }) => {
      const state = { results: [], stop: () => window.removeEventListener('message', receive) }
      function receive(event) {
        const data = event.data
        if (event.source !== parent || event.origin !== origin || data?.protocol !== 'sat20-dapp-connect' ||
            data.type !== 'SAT20_DAPP_RESPONSE' || data.requestId !== id) return
        state.results.push({ success: data.success, txid: data.result?.txId })
      }
      window.addEventListener('message', receive)
      return state
    }, { id: call.id, origin: new URL(page.url()).origin })
    try {
      const accepted = await measure(confirm, 'click', () => confirm.click(), async start => {
        await expect.poll(() => inbound.evaluate(state => state.results.length), poll).toBe(1)
        const results = await inbound.evaluate(state => state.results)
        assert.equal(results.length, 1)
        assert.equal(results[0].success, true)
        assert.match(results[0].txid, txPattern)
        return { txid: results[0].txid, receiptMs: await clock(page, start) }
      })
      assert.equal(await outbound.evaluate(state => state.calls.length), 1)
      return { ...reviewed, ...accepted }
    } finally {
      await inbound.evaluate(state => state.stop())
      await inbound.dispose()
    }
  } finally {
    await outbound.evaluate(state => state.stop())
    await outbound.dispose()
  }
}

// Call after the original full AMM buy/sell leaf with that same trader,
// price state and browser context. The trader was not the native seed LP.
export async function runRgbMarketAmmLiquidity({
  page, address, pkScript, asset, contract, stpURL, marketURL, walletCall, confirmL2,
}) {
  assert.match(address, /^bcrt1[0-9a-z]+$/)
  assert.match(pkScript, /^[0-9a-f]+$/)
  assert.match(asset, /^rgb11:f:[a-z0-9]+(?:-[a-z0-9]+)*@[0-9a-f]{4}$/)
  assert.ok(contract.endsWith(`_${asset}_amm.tc`))
  const market = localURL(marketURL, '/swap/')
  const stp = localURL(stpURL, '/regtest')
  assert.equal(market.port, '3006')
  assert.notEqual(market.origin, stp.origin)
  const frame = await openPair(page, address, market, asset, contract, true)
  const detailURL = new URL('/regtest/info/market/amm/detail', stp)
  detailURL.search = new URLSearchParams({ asset, url: contract })
  const historyURL = new URL(`/regtest/info/contract/history/${encodeURIComponent(contract)}?start=0&limit=100`, stp)
  const stateURL = new URL(`/regtest/info/contract/user/${encodeURIComponent(contract)}/${encodeURIComponent(address)}`, stp)
  const read = async url => {
    const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
    assert.equal(response.ok, true, 'local Regtest LP read failed')
    const body = await response.json()
    assert.equal(body.code, 0, 'local Regtest LP query failed')
    return body
  }
  const poolView = body => ({ ...pool(body, asset, contract), lpt: lptUnits(body.data.TotalLptAmt) })
  const readPool = async () => poolView(await read(detailURL))
  const userLpt = async () => {
    const { status } = await read(stateURL)
    const body = typeof status === 'string' ? JSON.parse(status) : status
    assert.ok(body?.status, 'the existing two trades must identify this Core trader')
    return lptUnits(body.status.LptAmt)
  }
  const balance = async key => {
    const { availableAmt, lockedAmt } = await walletCall(page, 'getAssetAmount_SatsNet', address, key)
    return [units(availableAmt), units(lockedAmt)]
  }
  const confirmed = async txid => {
    const start = performance.now()
    const tx = await confirmL2(txid)
    assert.equal(tx.txid, txid)
    assert.ok(tx.confirmations >= 1)
    assert.match(tx.blockhash, txPattern)
    assert.ok(Array.isArray(tx.vout) && tx.vout.length > 0)
    return { tx, chainMs: Math.round(performance.now() - start) }
  }
  const settledRow = async (txid, type) => {
    let row
    await expect.poll(async () => {
      const { status } = await read(historyURL)
      const { data } = typeof status === 'string' ? JSON.parse(status) : status
      assert.ok(Array.isArray(data))
      const matches = data.filter(item => String(item.InUtxo).split(':')[0] === txid)
      assert.ok(matches.length <= 1)
      row = matches[0]
      return row?.Done
    }, poll).toBe(1)
    assert.equal(row.Address, address)
    assert.equal(row.AssetName, asset)
    assert.equal(row.OrderType, type)
    assert.equal(row.Reason, '')
    assert.equal(row.FromL1, false)
    assert.equal(row.ToL1, false)
    assert.equal(units(row.RemainingAmt ?? '0'), 0n)
    assert.equal(units(row.RemainingValue), 0n)
    return row
  }

  const opening = await readPool()
  assert.equal(opening.trades, 2n, 'requires the two real swaps first')
  assert.ok(opening.lpt > 0n && opening.sats > opening.rgb && opening.rgb > 0n)
  assert.equal(await userLpt(), 0n, 'the market trader was not the native seed LP')
  const [startRgb, startRgbLock] = await balance(asset)
  const [startSats, startSatLock] = await balance('::')
  assert.equal(startRgbLock, 0n)
  // Choose a whole-unit amount whose UI rounded quote covers every unit.
  // This avoids leaving an unpaired fraction in an independently pending payout.
  let stakeRgb = startRgb < 10n ? startRgb : 10n
  while (stakeRgb > 0n) {
    const remainder = stakeRgb * opening.sats % opening.rgb
    if (remainder === 0n || remainder * 2n >= opening.rgb) break
    stakeRgb--
  }
  assert.ok(stakeRgb >= 3n, 'the existing trader cannot fund a meaningful LP round trip')
  const stakeSats = (stakeRgb * opening.sats * 2n + opening.rgb) / (2n * opening.rgb)
  assert.ok(stakeSats > 0n && startSats > stakeSats + 20n)

  // Use the original UI refresh to get a quote from the same confirmed pool.
  await frame.getByRole('tab', { name: 'Swap', exact: true }).click()
  const swapPanel = frame.getByRole('tabpanel', { name: 'Swap', exact: true })
  const refresh = swapPanel.locator('div.mb-6:has(input.input-swap) button:has(svg.lucide-refresh-cw)')
  await expect(refresh).toHaveCount(1)
  const refreshed = page.waitForResponse(async response => {
    if (!matchedPair(new URL(response.url()), stp, asset, contract) || !response.ok()) return false
    const current = poolView(await response.json())
    return Object.keys(opening).every(key => current[key] === opening[key])
  }, timeout)
  await Promise.all([refreshed, refresh.click()])
  await frame.getByRole('tab', { name: 'Liquidity', exact: true }).click()
  const liquidity = frame.getByRole('tabpanel', { name: 'Liquidity', exact: true })
  await liquidity.getByRole('tab', { name: 'Add', exact: true }).click()
  const add = liquidity.getByRole('tabpanel', { name: 'Add', exact: true })
  const assetInput = add.locator('input[type="number"]:not([readonly]):visible')
  const satsInput = add.locator('input[readonly]')
  await expect(assetInput).toHaveCount(1, timeout)
  await expect(satsInput).toHaveCount(1, timeout)
  await assetInput.fill(String(stakeRgb))
  await expect(satsInput).toHaveValue(String(stakeSats), timeout)
  const addResult = await submitLiquidity(page, frame, button(add, 'Add Liquidity'),
    { market, asset, contract }, 'addliq', stakeRgb, stakeSats)
  addResult.chainMs = (await confirmed(addResult.txid)).chainMs
  const added = await settledRow(addResult.txid, 9)
  assert.equal(units(added.InAmt), stakeRgb)
  assert.equal(units(added.InValue) - units(added.ServiceFee), stakeSats)
  assert.equal(units(added.OutAmt), stakeRgb)
  assert.equal(units(added.OutValue), stakeSats)
  await expect.poll(() => balance(asset), poll).toEqual([startRgb - stakeRgb, startRgbLock])
  await expect.poll(async () => {
    const [sats, lock] = await balance('::')
    return lock === startSatLock && startSats - sats >= stakeSats + invokeFee
  }, poll).toBe(true)
  let expanded, minted
  await expect.poll(async () => {
    expanded = await readPool()
    minted = await userLpt()
    return expanded.rgb === opening.rgb + stakeRgb && expanded.sats === opening.sats + stakeSats &&
      expanded.trades === opening.trades && minted > 0n && expanded.lpt === opening.lpt + minted
  }, poll).toBe(true)

  await liquidity.getByRole('tab', { name: 'Remove', exact: true }).click()
  const remove = liquidity.getByRole('tabpanel', { name: 'Remove', exact: true })
  const removeLpt = minted / (2n * lptScale)
  assert.ok(removeLpt >= 1n, 'insufficient newly minted LP for original UI minimum')
  const removeInput = remove.getByRole('spinbutton')
  await expect(removeInput).toBeEnabled(timeout)
  // Confirm the real tab has actually discovered those shares, not just
  // that a form rendered. The HTML max mirrors the same displayed balance.
  const max = Number(await removeInput.getAttribute('max'))
  assert.ok(Number.isFinite(max) && Math.abs(max - Number(minted) / Number(lptScale)) <= Number.EPSILON * Math.max(1, max) * 2)
  await removeInput.fill(String(removeLpt))
  await expect(removeInput).toHaveValue(String(removeLpt), timeout)
  const beforeRemoveSats = (await balance('::'))[0]
  const removeResult = await submitLiquidity(page, frame, button(remove, 'Remove Liquidity'),
    { market, asset, contract }, 'removeliq', removeLpt, 0n)
  assert.notEqual(removeResult.txid, addResult.txid)
  removeResult.chainMs = (await confirmed(removeResult.txid)).chainMs
  const removed = await settledRow(removeResult.txid, 10)
  assert.equal(lptUnits(removed.ExpectedAmt), removeLpt * lptScale)
  assert.match(removed.OutTxId, txPattern)
  assert.notEqual(removed.OutTxId, removeResult.txid)
  assert.notEqual(removed.OutTxId, addResult.txid)
  const payout = await confirmed(removed.OutTxId)
  const paidRgb = outputUnits(payout.tx.vout, pkScript, asset)
  const paidSats = payoutSats(payout.tx.vout, pkScript)
  // Same fixed-point order as the chain: 10-digit LP ratio, then floors
  // at whole-asset and whole-sat resolution. Net payout can include fees.
  const ratio = removeLpt * lptScale * lptScale / expanded.lpt
  const poolOutRgb = expanded.rgb * ratio / lptScale
  const poolOutSats = expanded.sats * ratio / lptScale
  assert.ok(poolOutRgb > 0n && poolOutSats > 0n)
  assert.equal(paidRgb, units(removed.OutAmt))
  assert.ok(paidRgb > 0n && paidRgb <= poolOutRgb, 'confirmed receiver RGB exceeds original reserve share')
  assert.ok(paidSats > 0n && paidSats <= units(removed.OutValue) && units(removed.OutValue) <= poolOutSats,
    'confirmed receiver sats exceed original reserve share')
  await expect.poll(async () => {
    const current = await readPool()
    return current.rgb === expanded.rgb - poolOutRgb && current.sats === expanded.sats - poolOutSats &&
      current.trades === opening.trades && current.lpt < expanded.lpt
  }, poll).toBe(true)
  await expect.poll(userLpt, poll).toBe(minted - removeLpt * lptScale)
  await expect.poll(() => balance(asset), poll).toEqual([startRgb - stakeRgb + paidRgb, startRgbLock])
  await expect.poll(async () => {
    const [sats, lock] = await balance('::')
    return lock === startSatLock && sats > beforeRemoveSats && sats - beforeRemoveSats <= paidSats
  }, poll).toBe(true)
  return { add: { ...addResult, rgb: String(stakeRgb), sats: String(stakeSats) },
    remove: { ...removeResult, lpt: String(removeLpt), payoutTxId: removed.OutTxId, payoutChainMs: payout.chainMs,
      paidRgb: String(paidRgb), paidSats: String(paidSats) } }
}

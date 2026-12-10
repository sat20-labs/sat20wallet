import assert from 'node:assert/strict'
import { performance } from 'node:perf_hooks'
import { expect } from '@playwright/test'

const marketFrame = 'iframe[title="SAT20 Market"]'
const txid = /^[0-9a-f]{64}$/
const timeout = { timeout: 180000 }
const settlement = { timeout: 360000, intervals: [250, 500, 1000, 2000] }
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const key = ({ Protocol, Type, Ticker }) => [Protocol, Type, Ticker].join(':')

function units(value) {
  if (value && typeof value === 'object') {
    const { Precision, Value } = value
    assert.ok(Number.isInteger(Precision) && Precision >= 0 && Precision <= 64)
    assert.match(Value, /^\d+$/)
    const scale = 10n ** BigInt(Precision)
    assert.equal(BigInt(Value) % scale, 0n)
    return BigInt(Value) / scale
  }
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value))
  assert.match(String(value), /^\d+(?:\.0+)?$/)
  return BigInt(String(value).split('.')[0])
}

const elapsed = (page, start) => page.evaluate(start =>
  Math.round(performance.timeOrigin + performance.now() - start), start)

async function measure(locator, event, act, observe) {
  const mark = await locator.evaluateHandle((element, event) => {
    const state = { at: null, stop: () => element.removeEventListener(event, stamp) }
    function stamp() { state.at = performance.timeOrigin + performance.now() }
    element.addEventListener(event, stamp, { once: true, capture: true })
    return state
  }, event)
  try {
    await act()
    const at = await mark.evaluate(state => state.at)
    assert.notEqual(at, null, 'the user interaction did not reach the original control')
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

async function choosePool(page, market, address, ticker) {
  await button(page, 'DApp').click()
  await expect(page).toHaveURL(/#\/wallet\/dapp$/)
  const iframe = page.locator(marketFrame)
  await expect(iframe).toBeVisible(timeout)
  const embedded = new URL(await iframe.getAttribute('src'))
  assert.equal(embedded.origin, market.origin)
  assert.equal(embedded.searchParams.get('network'), 'regtest')
  const handle = await iframe.elementHandle()
  const frame = await handle.contentFrame()
  await handle.dispose()
  assert.ok(frame, 'the PWA did not mount the actual Market')

  const tail = address.slice(-4)
  const identity = frame.locator('nav').getByRole('button').filter({ has: frame.getByText(tail, { exact: true }) })
  await expect(identity).toHaveCount(1, timeout)
  await identity.click()
  await expect(frame.getByText(`${address.slice(0, 4)}*****${tail}`, { exact: true })).toBeVisible(timeout)
  await identity.press('Escape')
  const launch = frame.getByRole('link', { name: 'Launch', exact: true })
  if (!(await launch.isVisible())) await button(frame, 'Toggle Menu').click()
  await expect(launch).toBeVisible(timeout)
  await launch.click()
  await expect.poll(() => new URL(frame.url()).pathname, settlement).toMatch(/^\/launchpool\/?$/)
  assert.equal(new URL(frame.url()).origin, market.origin)

  // 0238d81 mounts a desktop table or mobile cards. The only normal
  // entry is the visible Join Pool action on the exact displayed RGB ticker.
  const desktop = frame.getByRole('row').filter({ has: frame.getByText(ticker, { exact: true }) })
  const mobile = frame.locator('div.rounded-lg.p-3').filter({
    has: frame.locator(`[data-full=${JSON.stringify(ticker)}]`),
  })
  const join = button(desktop.or(mobile), 'Join Pool')
  await expect(join).toHaveCount(1, timeout)
  await expect(join).toBeEnabled(timeout)
  return { frame, join }
}

async function joinPool(page, frame, join, { market, contract, amount, cost }) {
  const heading = frame.getByRole('heading', { name: 'Join Pool', exact: true })
  // Header is a direct child of the card; JoinPool is not an ARIA dialog.
  const card = heading.locator('xpath=../..')
  const field = card.getByRole('spinbutton', { name: 'Amount to Join', exact: true })
  const marketConfirm = button(card, 'Confirm')
  const opened = await measure(join, 'click', () => join.click(), async start => {
    await expect(heading).toBeVisible(timeout)
    const formMs = await elapsed(page, start)
    await expect(card.getByText(contract, { exact: true })).toBeVisible()
    await expect(field).toBeEnabled(timeout)
    return { formMs, formReadyMs: await elapsed(page, start) }
  })
  const quoted = await measure(field, 'input', () => field.fill(String(amount)), async start => {
    await expect(card.getByText(`Sats Cost: ${cost}`, { exact: true })).toBeVisible(timeout)
    const quoteMs = await elapsed(page, start)
    await expect(marketConfirm).toBeEnabled(timeout)
    return { quoteMs, quoteReadyMs: await elapsed(page, start) }
  })

  // Passive browser observations only: authentic iframe/source/target,
  // exact call terms, same request ID, actual approved transaction ID.
  const outbound = await page.evaluateHandle(({ origin, selector, contract }) => {
    const state = { order: null, count: 0, stop: () => window.removeEventListener('message', observe) }
    function observe(event) {
      const data = event.data
      if (event.origin !== origin || event.source !== document.querySelector(selector)?.contentWindow ||
          data?.protocol !== 'sat20-dapp-connect' || data.type !== 'SAT20_DAPP_REQUEST' ||
          data.action !== 'invokeContract_SatsNet' || data.params?.[0] !== contract) return
      state.count++
      try {
        const terms = JSON.parse(data.params[1])
        state.order = { id: data.requestId, action: terms.action, quantity: terms.param }
      } catch { state.order = null }
    }
    window.addEventListener('message', observe)
    return state
  }, { origin: market.origin, selector: marketFrame, contract })
  try {
    const approval = page.getByRole('dialog').filter({
      has: page.getByRole('heading', { name: 'Execute Contract', exact: true }),
    })
    const confirm = button(approval, 'Confirm')
    const reviewed = await measure(marketConfirm, 'click', () => marketConfirm.click(), async start => {
      await expect(approval.getByRole('heading', { name: 'Confirm contract call', exact: true })).toBeVisible(timeout)
      const reviewMs = await elapsed(page, start)
      await expect(approval.getByText(contract, { exact: true })).toBeVisible()
      await expect(approval.getByText(JSON.stringify({ action: 'mint', param: String(amount) }), { exact: true })).toBeVisible()
      await expect(approval.getByText(`${cost} sats`, { exact: true })).toBeVisible(timeout)
      await expect(confirm).toBeEnabled(timeout)
      return { reviewMs, reviewReadyMs: await elapsed(page, start) }
    })
    const request = await outbound.evaluate(state => state.order)
    assert.ok(typeof request?.id === 'string' && request.id)
    assert.equal(request.action, 'mint')
    assert.equal(units(request.quantity), amount)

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
    }, { id: request.id, origin: new URL(page.url()).origin })
    try {
      const paid = await measure(confirm, 'click', () => confirm.click(), async start => {
        await expect.poll(() => receipt.evaluate(state => state.result !== null), settlement).toBe(true)
        const { count, result } = await receipt.evaluate(state => ({ count: state.count, result: state.result }))
        assert.equal(count, 1)
        assert.equal(result.success, true)
        assert.match(result.txid, txid)
        return { txid: result.txid, receiptMs: await elapsed(page, start) }
      })
      assert.equal(await outbound.evaluate(state => state.count), 1)
      return { ...opened, ...quoted, ...reviewed, ...paid }
    } finally {
      await receipt.evaluate(state => state.stop())
      await receipt.dispose()
    }
  } finally {
    await outbound.evaluate(state => state.stop())
    await outbound.dispose()
  }
}

// Run only against the funded, original Core/Bootstrap Regtest. The one
// Market Join fills this dedicated fixed-supply pool. The contract's own
// automatic distribution and AMM launch are observed; there is no click
// or hidden route for a manual distribution or a claim.
export async function runRgbMarketLaunchpool({
  page, address, pkScript, poolScript, asset, contract, stpURL, marketURL, amount, cost, supply, walletCall, confirmL2,
}) {
  assert.match(address, /^bcrt1[0-9a-z]+$/)
  assert.match(pkScript, /^[0-9a-f]+$/)
  assert.match(poolScript, /^[0-9a-f]+$/)
  const name = asset.match(/^rgb11:f:([a-z0-9]+(?:-[a-z0-9]+)*@[0-9a-f]{4})$/)
  assert.ok(name, 'requires the exact canonical fungible RGB')
  assert.ok(contract.endsWith(`_${asset}_launchpool.tc`))
  const market = localURL(marketURL, '/swap/')
  const stp = localURL(stpURL, '/regtest')
  assert.equal(market.port, '3006')
  assert.notEqual(market.origin, stp.origin)
  const target = units(amount), price = units(cost), issued = units(supply)
  assert.ok(target > 0n && price > 0n && issued > target)

  const get = async path => {
    const url = new URL(`/regtest${path}`, stp)
    assert.equal(url.origin, stp.origin)
    const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
    assert.equal(response.ok, true, 'local Regtest STP read failed')
    const result = await response.json()
    assert.equal(result.code, 0)
    return result
  }
  const contractStatus = async id => {
    const res = await get(`/info/contract/${encodeURIComponent(id)}`)
    assert.equal(typeof res.status, 'string')
    return JSON.parse(res.status)
  }
  const balance = async asset => {
    const r = await walletCall(page, 'getAssetAmount_SatsNet', address, asset)
    return [units(r.availableAmt), units(r.lockedAmt)]
  }
  const confirmed = async id => {
    const start = performance.now()
    const tx = await confirmL2(id)
    assert.equal(tx.txid, id)
    assert.ok(tx.confirmations >= 1)
    assert.match(tx.blockhash, txid)
    assert.ok(Array.isArray(tx.vout) && tx.vout.length)
    return { tx, ms: Math.round(performance.now() - start) }
  }

  const list = await get('/info/market/launchpool')
  const pools = list.data.filter(row => row.contractURL === contract)
  assert.equal(pools.length, 1)
  const initial = pools[0]
  assert.equal(key(initial.assetName), asset)
  assert.equal(initial.status, 100)
  assert.equal(units(initial.maxSupply), issued)
  assert.equal(units(initial.limit), target)
  assert.equal(units(initial.mintAmtPerSat) * price, target)
  assert.equal(issued * units(initial.launchRation) / 100n, target)
  if (initial.TotalMinted !== null) assert.equal(units(initial.TotalMinted), 0n)
  const entry = await contractStatus(contract)
  assert.equal(entry.HasRun, 1, 'the RGB pool must be actually installed')
  assert.match(entry.AnchorTxId, txid)
  assert.equal(units(entry.TotalInputAssets), issued)
  assert.equal(units(entry.AssetAmtInPool), issued)
  assert.deepEqual(await balance(asset), [0n, 0n], 'native preflight verified this buyer has no exact RGB outpoint')
  const [startSats, lockedSats] = await balance('::')
  assert.ok(startSats > price)

  const { frame, join } = await choosePool(page, market, address, name[1])
  const paid = await joinPool(page, frame, join, { market, contract, amount: target, cost: price })
  const payment = await confirmed(paid.txid)
  const sentSats = payment.tx.vout.reduce((n, out, i) =>
    out.scriptPubKey?.hex === poolScript ? n + units(payment.tx.output_sats[i]) : n, 0n)
  assert.equal(sentSats, price, 'reviewed mint must fund the exact on-chain Launchpool output')
  let row
  const settlementStart = performance.now()
  await expect.poll(async () => {
    const result = await get(`/info/contract/history/${encodeURIComponent(contract)}?start=0&limit=100`)
    assert.equal(typeof result.status, 'string')
    const { data, total } = JSON.parse(result.status)
    if (data === null && total === 0) return undefined
    assert.ok(Array.isArray(data))
    const matches = data.filter(item => String(item.InUtxo).split(':')[0] === paid.txid)
    assert.ok(matches.length <= 1)
    row = matches[0]
    return row?.Done
  }, settlement).toBe(1)
  assert.equal(row.OrderType, 8)
  assert.equal(row.Address, address)
  assert.equal(row.AssetName, asset)
  assert.equal(row.FromL1, false)
  assert.equal(row.ToL1, false)
  assert.equal(row.Reason, '')
  assert.equal(units(row.InValue), price)
  assert.equal(units(row.OutValue), 0n)
  assert.equal(units(row.OutAmt), target)
  assert.match(row.OutTxId, txid)
  assert.notEqual(row.OutTxId, paid.txid)
  const payout = await confirmed(row.OutTxId)
  const credited = payout.tx.vout.filter(out => out.scriptPubKey?.hex === pkScript)
    .flatMap(out => out.Assets || []).filter(out => key(out.Name) === asset)
    .reduce((n, out) => n + units(out.Amount), 0n)
  assert.equal(credited, target, 'automatic payout is the exact confirmed RGB output to the participant')
  await expect.poll(() => balance(asset), settlement).toEqual([target, 0n])
  await expect.poll(() => balance('::'), settlement).toEqual([startSats - price - 10n, lockedSats])

  let ended
  await expect.poll(async () => {
    ended = await contractStatus(contract)
    return ended.status === -1 && typeof ended.AmmContractURL === 'string' && ended.AmmContractURL !== ''
  }, settlement).toBe(true)
  assert.equal(units(ended.TotalMinted), target)
  assert.equal(units(ended.TotalOutputAssets), target)
  assert.equal(units(ended.AssetAmtInPool), issued - target)
  assert.ok(ended.LaunchTxIDs.includes(row.OutTxId))
  assert.ok(ended.AmmContractURL.endsWith(`_${asset}_amm.tc`))

  const query = new URLSearchParams({ asset, url: ended.AmmContractURL })
  let amm
  await expect.poll(async () => {
    // The AMM appears in the original listing once its own activation
    // transaction has arrived; tolerate absent rows (not a bad response).
    const list = await get('/info/market/amm')
    const rows = list.data.filter(row => row.contractURL === ended.AmmContractURL)
    assert.ok(rows.length <= 1)
    amm = rows[0]
    return amm?.status
  }, settlement).toBe(100)
  const readback = await get(`/info/market/amm/detail?${query.toString()}`)
  assert.equal(readback.data.contractURL, ended.AmmContractURL)
  assert.equal(key(readback.data.assetName), asset)
  assert.equal(units(readback.data.AssetAmtInPool), issued - target)
  assert.equal(units(readback.data.SatsValueInPool), units(ended.SatsValueInPool))
  return { ...paid, paymentChainMs: payment.ms, payoutTxId: row.OutTxId, payoutChainMs: payout.ms,
    settlementMs: Math.round(performance.now() - settlementStart), creditedRgb: String(credited),
    autoAmmContract: ended.AmmContractURL }
}

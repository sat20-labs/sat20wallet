import assert from 'node:assert/strict'
import { performance } from 'node:perf_hooks'
import { expect } from '@playwright/test'
import { address as bitcoinAddress, networks } from 'bitcoinjs-lib'

const marketFrame = 'iframe[title="SAT20 Market"]'
const rgbKey = /^rgb11:f:[a-z0-9]+(?:-[a-z0-9]+)*@[0-9a-f]{4}$/
const txId = /^[0-9a-f]{64}$/
const timeout = { timeout: 180000 }
const poll = { ...timeout, intervals: [250, 500, 1000, 2000] }

const loopback = value => {
  const url = new URL(value)
  assert.equal(url.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname), 'requires the local Regtest runner')
  assert.ok(!url.username && !url.password && !url.search && !url.hash, 'unexpected fixture endpoint')
  return url
}

// This fixture uses a whole-unit RGB ticker. SDK balances and the STP
// Decimal JSON represent the same amount, but have different encodings.
const units = value => {
  if (value && typeof value === 'object') {
    const { Precision, Value } = value
    assert.ok(Number.isInteger(Precision) && Precision >= 0 && Precision <= 64)
    assert.match(Value, /^\d+$/)
    const divisor = 10n ** BigInt(Precision)
    assert.equal(BigInt(Value) % divisor, 0n, 'expected whole units')
    return BigInt(Value) / divisor
  }
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value), 'unsafe market amount')
  assert.match(String(value), /^\d+(?:\.0+)?$/)
  return BigInt(String(value).split('.')[0])
}

const waitMs = async (locator, next) => {
  await expect(locator).toBeEnabled(timeout)
  const mark = await locator.evaluateHandle(button => {
    const result = { time: null }
    button.addEventListener('click', event => {
      if (event.isTrusted) result.time = performance.timeOrigin + performance.now()
    }, { capture: true, once: true })
    return result
  })
  try {
    await locator.click()
    const start = await mark.evaluate(result => result.time)
    assert.notEqual(start, null, 'did not observe the actual click')
    return await next(start)
  } finally {
    await mark.dispose()
  }
}

const elapsed = (page, start) => page.evaluate(start =>
  Math.round(performance.timeOrigin + performance.now() - start), start)

const visible = href => `a[href=${JSON.stringify(href)}]:visible`
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const walletIdentity = (frame, address) =>
  frame.locator('nav').getByRole('button').filter({ has: frame.getByText(address.slice(-4), { exact: true }) })

async function seeSellerDepth(frame, { price, quantity }) {
  const row = frame.getByRole('row', { name: 'sell order at price ' + price, exact: true })
  const cells = row.locator(':scope > span')
  await expect(row).toHaveCount(1, timeout)
  await expect(row).toBeVisible(timeout)
  const sats = String(price * quantity).padStart(9, '0')
  await expect(cells).toHaveText([String(price), String(quantity), sats.slice(0, -8) + '.' + sats.slice(-8)], timeout)
  for (const index of [0, 1, 2]) await expect(cells.nth(index)).toBeVisible(timeout)
}

async function clickBuySubmit(frame, { price, quantity }, next) {
  const submit = button(frame, 'Submit')
  await expect(submit).toHaveCount(1, timeout)
  await expect(submit).toBeVisible(timeout)
  await expect(submit).toBeEnabled(timeout)
  const node = await submit.elementHandle()
  assert.ok(node, 'the Buy Submit control disappeared')
  let mark
  try {
    mark = await node.evaluateHandle((original, terms) => {
      const panel = original.parentElement
      const visible = element => element?.getClientRects().length > 0 &&
        getComputedStyle(element).visibility === 'visible'
      const quotes = [...(panel?.querySelectorAll('p') ?? [])]
        .filter(el => /^Est\. Pay:/.test(el.textContent.trim()) && visible(el))
      const ready = original.isConnected && !original.disabled && visible(original) && quotes.length === 1 &&
        panel?.querySelector('input[placeholder="Price"]')?.value === terms.price &&
        panel?.querySelector('input[placeholder="Quantity"]')?.value === terms.quantity
      const result = { ready, time: null, clicks: 0, stop: () => original.removeEventListener('click', stamp, true) }
      function stamp(event) {
        if (!event.isTrusted) return
        result.clicks++
        result.time ??= performance.timeOrigin + performance.now()
      }
      original.addEventListener('click', stamp, true)
      return result
    }, { price: String(price), quantity: String(quantity) })
    assert.ok(await mark.evaluate(result => result.ready),
      'the exact visible quote and fields did not belong to the original Buy Submit')
    // Bind the click to this node. A rerender must not redirect it to another Submit.
    await node.click()
    const clicked = await mark.evaluate(({ time, clicks }) => ({ time, clicks }))
    assert.equal(clicked.clicks, 1, 'the original Buy control must receive one trusted click')
    assert.notEqual(clicked.time, null, 'the original Buy control did not receive a trusted click')
    return await next(clicked.time)
  } finally {
    if (mark) {
      await mark.evaluate(result => result.stop()).catch(() => {})
      await mark.dispose().catch(() => {})
    }
    await node.dispose().catch(() => {})
  }
}

async function openPair(actor, market, asset, contract) {
  const { page, address } = actor
  await button(page, 'DApp').click()
  await expect(page).toHaveURL(/#\/wallet\/dapp$/)
  const iframe = page.locator(marketFrame)
  await expect(iframe).toBeVisible(timeout)
  const url = new URL(await iframe.getAttribute('src'))
  assert.equal(url.origin, market.origin)
  assert.equal(url.searchParams.get('network'), 'regtest')
  const handle = await iframe.elementHandle()
  const frame = await handle.contentFrame()
  await handle.dispose()
  assert.ok(frame, 'the PWA has no Market frame')

  // The production embedded Market connects automatically on authenticated
  // ready. In this mode the header has an address popover, not Connect.
  const tail = address.slice(-4)
  const identity = walletIdentity(frame, address)
  await expect(identity).toHaveCount(1, timeout)
  await identity.click()
  await expect(frame.getByText(`${address.slice(0, 4)}*****${tail}`, { exact: true })).toBeVisible(timeout)
  await identity.press('Escape')

  const limit = frame.getByRole('link', { name: 'Limit', exact: true })
  if (!(await limit.isVisible())) await button(frame, 'Toggle Menu').click()
  await expect(limit).toBeVisible(timeout)
  await limit.click()
  await expect.poll(() => new URL(frame.url()).pathname, poll).toMatch(/^\/limitOrder\/?$/)

  // The released All view is sufficient. Use a real displayed pair link
  // instead of navigating directly or assuming a display ticker is unique.
  const detail = await frame.waitForFunction(({ asset, contract }) => {
    for (const link of document.querySelectorAll('a[href*="/limitOrder/detail"]')) {
      if (!link.getClientRects().length) continue
      const url = new URL(link.href)
      if (/^\/limitOrder\/detail\/?$/.test(url.pathname) && url.origin === location.origin &&
          url.searchParams.get('asset') === asset && url.searchParams.get('contractUrl') === contract &&
          url.searchParams.get('network') === 'regtest') return link.getAttribute('href')
    }
    return null
  }, { asset, contract }, timeout)
  try {
    await frame.locator(visible(await detail.jsonValue())).first().click()
  } finally {
    await detail.dispose()
  }
  await expect.poll(() => {
    const current = new URL(frame.url())
    return /^\/limitOrder\/detail\/?$/.test(current.pathname) &&
      current.origin === market.origin && current.searchParams.get('network') === 'regtest' &&
      current.searchParams.get('asset') === asset && current.searchParams.get('contractUrl') === contract
  }, poll).toBe(true)
  return frame
}

async function place(actor, frame, pair, direction) {
  const { page } = actor
  const { market, contract, asset, quantity, price } = pair
  const buy = direction === 'Buy'
  const size = buy ? quantity * price : quantity
  const orderType = buy ? 2 : 1
  const tab = frame.getByRole('tab', { name: `Limit ${direction}`, exact: true })
  const priceField = frame.getByPlaceholder('Price', { exact: true })
  const quantityField = frame.getByPlaceholder('Quantity', { exact: true })
  await tab.click()
  await priceField.fill(String(price))
  await quantityField.fill(String(quantity))
  if (buy) {
    await expect(tab).toHaveAttribute('aria-selected', 'true', timeout)
    await expect(priceField).toHaveValue(String(price), timeout)
    await expect(quantityField).toHaveValue(String(quantity), timeout)
    const identity = walletIdentity(frame, actor.address)
    await expect(identity).toHaveCount(1, timeout)
    await expect(identity).toBeVisible(timeout)
    await seeSellerDepth(frame, { price, quantity: pair.depthQuantity ?? quantity })
  }
  const order = frame.getByRole('dialog').filter({ hasText: 'Order Summary' })
  const readReview = async start => {
    await expect(order).toBeVisible(timeout)
    const marketReviewMs = await elapsed(page, start)
    await expect(button(order, 'Submit')).toBeEnabled(timeout)
    return { marketReviewMs, marketActionableMs: await elapsed(page, start) }
  }
  const marketTiming = buy ? await clickBuySubmit(frame, pair, readReview)
    : await waitMs(button(frame, 'Submit'), readReview)

  // Observe native events without wrapping the bridge or calling it. Match
  // this trusted iframe's exact outgoing order to just its wallet response.
  const outbound = await page.evaluateHandle(({ marketOrigin, frameSelector, contract }) => {
    const state = { order: null, duplicate: false, stop: () => window.removeEventListener('message', receive) }
    function receive(event) {
      const data = event.data
      if (event.origin !== marketOrigin || event.source !== document.querySelector(frameSelector)?.contentWindow ||
          data?.protocol !== 'sat20-dapp-connect' || data.type !== 'SAT20_DAPP_REQUEST' ||
          data.action !== 'invokeContractV2_SatsNet' || data.params?.[0] !== contract) return
      if (state.order) { state.duplicate = true; return }
      try {
        const invoke = JSON.parse(data.params[1])
        const terms = JSON.parse(invoke.param)
        state.order = { id: data.requestId, action: invoke.action, orderType: terms.orderType, asset: terms.assetName,
          quantity: terms.amt, price: terms.unitPrice, input: data.params[2], value: data.params[3] }
      } catch { state.order = { malformed: true } }
    }
    window.addEventListener('message', receive)
    return state
  }, { marketOrigin: market.origin, frameSelector: marketFrame, contract })
  try {
    const approval = page.getByRole('dialog').filter({
      has: page.getByRole('heading', { name: 'Execute Contract', exact: true }),
    })
    const review = await waitMs(button(order, 'Submit'), async start => {
      await expect(approval).toBeVisible(timeout)
      const walletReviewMs = await elapsed(page, start)
      await expect(approval.getByText('SatoshiNet / regtest', { exact: true })).toBeVisible()
      await expect(approval.getByText(contract, { exact: true })).toBeVisible()
      await expect(approval.getByText(direction, { exact: true })).toBeVisible()
      await expect(button(approval, 'Confirm')).toBeEnabled(timeout)
      return { walletReviewMs, walletActionableMs: await elapsed(page, start) }
    })
    const observed = await outbound.evaluate(state => state.order)
    assert.ok(observed?.id && !observed.malformed, 'no matching Market order reached the original bridge')
    assert.equal(observed.action, 'swap')
    assert.equal(observed.orderType, orderType)
    assert.equal(observed.asset, asset)
    assert.equal(observed.input, buy ? '::' : asset)
    assert.equal(units(observed.value), size)
    assert.equal(units(observed.quantity), quantity)
    assert.equal(units(observed.price), price)

    const inbound = await frame.evaluateHandle(({ id, origin }) => {
      const state = { result: null, count: 0, stop: () => window.removeEventListener('message', receive) }
      function receive(event) {
        const data = event.data
        if (event.source !== parent || event.origin !== origin || data?.protocol !== 'sat20-dapp-connect' ||
            data.type !== 'SAT20_DAPP_RESPONSE' || data.requestId !== id) return
        state.result = { success: data.success, txId: data.result?.txId }
        state.count++
      }
      window.addEventListener('message', receive)
      return state
    }, { id: observed.id, origin: new URL(page.url()).origin })
    try {
      const receipt = await waitMs(button(approval, 'Confirm'), async start => {
        await expect.poll(() => inbound.evaluate(state => state.result !== null), poll).toBe(true)
        const response = await inbound.evaluate(state => ({ result: state.result, count: state.count }))
        assert.equal(response.count, 1, 'duplicate wallet approval result')
        assert.equal(response.result.success, true, 'embedded wallet rejected the order')
        assert.match(response.result.txId, txId)
        return { txid: response.result.txId, walletReceiptMs: await elapsed(page, start) }
      })
      assert.equal(await outbound.evaluate(state => state.duplicate), false, 'market issued the order twice')
      return { ...receipt, ...review, ...marketTiming }
    } finally {
      await inbound.evaluate(state => state.stop())
      await inbound.dispose()
    }
  } finally {
    await outbound.evaluate(state => state.stop())
    await outbound.dispose()
  }
}

const readHistory = async (stp, contract) => {
  const url = new URL(`/regtest/info/contract/history/${encodeURIComponent(contract)}?start=0&limit=100`, stp)
  const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
  assert.equal(response.ok, true, 'Regtest STP history is unavailable')
  const body = await response.json()
  assert.equal(body.code, 0, 'Regtest STP history returned an error')
  const status = typeof body.status === 'string' ? JSON.parse(body.status) : body.status
  // The original runtime marshals an unallocated empty slice as null.
  if (status?.total === 0 && status.data === null) return []
  assert.ok(Array.isArray(status?.data), 'missing exact STP order history')
  return status.data
}

const findOrder = (history, txid) => {
  const rows = history.filter(row => String(row.InUtxo).split(':')[0] === txid)
  assert.ok(rows.length <= 1, 'multiple STP invocations from one reviewed order')
  return rows[0]
}

const assertOrder = (row, address, pair, side) => {
  assert.equal(row.Address, address)
  assert.equal(row.AssetName, pair.asset)
  assert.equal(row.OrderType, side)
  assert.equal(row.FromL1, false)
  assert.equal(row.Reason, '', 'the contract did not accept the order normally')
  assert.equal(units(row.ExpectedAmt), pair.quantity)
  assert.equal(units(row.UnitPrice), pair.price)
}

async function cancelRemainder(seller, frame, { market, contract }) {
  const { page } = seller
  const outbound = await page.evaluateHandle(({ origin, selector, contract }) => {
    const state = { calls: [], stop: () => window.removeEventListener('message', receive) }
    function receive(event) {
      const data = event.data
      if (event.origin !== origin || event.source !== document.querySelector(selector)?.contentWindow ||
          data?.protocol !== 'sat20-dapp-connect' || data.type !== 'SAT20_DAPP_REQUEST' ||
          data.action !== 'invokeContract_SatsNet' || data.params?.[0] !== contract) return
      state.calls.push({ id: data.requestId, parameters: data.params[1] })
    }
    window.addEventListener('message', receive)
    return state
  }, { origin: market.origin, selector: marketFrame, contract })
  try {
    const approval = page.getByRole('dialog').filter({
      has: page.getByRole('heading', { name: 'Execute Contract', exact: true }),
    })
    const confirm = button(approval, 'Confirm')
    // This is the detail page's visible Cancel, not the order preview's
    // dismiss button or the unused callback in the My Orders component.
    const review = await waitMs(button(frame, 'Cancel'), async start => {
      await expect(approval.getByRole('heading', { name: 'Confirm contract call', exact: true })).toBeVisible(timeout)
      const reviewMs = await elapsed(page, start)
      await expect(approval.getByText(contract, { exact: true })).toBeVisible(timeout)
      await expect(approval.getByText(JSON.stringify({ action: 'refund' }), { exact: true })).toBeVisible(timeout)
      await expect(confirm).toBeEnabled(timeout)
      return { reviewMs, reviewReadyMs: await elapsed(page, start) }
    })
    const calls = await outbound.evaluate(state => state.calls)
    assert.equal(calls.length, 1, 'one real Cancel must send one refund request')
    assert.ok(typeof calls[0].id === 'string' && calls[0].id)
    assert.deepEqual(JSON.parse(calls[0].parameters), { action: 'refund' })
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
    }, { id: calls[0].id, origin: new URL(page.url()).origin })
    try {
      const result = await waitMs(confirm, async start => {
        await expect.poll(() => inbound.evaluate(state => state.results.length), poll).toBe(1)
        const results = await inbound.evaluate(state => state.results)
        assert.equal(results.length, 1)
        assert.equal(results[0].success, true)
        assert.match(results[0].txid, txId)
        // Both Market Toasters receive the same Sonner notification.
        const toastTitle = `Order cancelled successfully, txid: ${results[0].txid}`
        const toast = frame.locator('[data-sonner-toaster][data-y-position="top"][data-x-position="center"]')
          .locator('[data-sonner-toast][data-type="success"][data-mounted="true"][data-visible="true"][data-removed="false"]')
        await expect(toast.locator(`[data-title]:text-is(${JSON.stringify(toastTitle)})`)).toBeVisible(timeout)
        return { txid: results[0].txid, receiptMs: await elapsed(page, start) }
      })
      assert.equal(await outbound.evaluate(state => state.calls.length), 1)
      return { ...review, ...result }
    } finally {
      await inbound.evaluate(state => state.stop())
      await inbound.dispose()
    }
  } finally {
    await outbound.evaluate(state => state.stop())
    await outbound.dispose()
  }
}

function paidSats(tx, address) {
  const script = bitcoinAddress.toOutputScript(address, networks.regtest).toString('hex')
  assert.ok(Array.isArray(tx.vout) && tx.vout.length)
  return tx.vout.filter(out => out.scriptPubKey?.hex === script).reduce((sum, out) => {
    assert.equal(typeof out.value, 'number')
    const scaled = out.value * 1e8
    const sats = Math.round(scaled)
    assert.ok(Number.isSafeInteger(sats) && sats >= 0 && Math.abs(scaled - sats) < 0.000001,
      'SatoshiNet RPC must report whole sats')
    return sum + BigInt(sats)
  }, 0n)
}

function paidRGB(tx, address, key) {
  const script = bitcoinAddress.toOutputScript(address, networks.regtest).toString('hex')
  assert.ok(Array.isArray(tx.vout) && tx.vout.length)
  return tx.vout.filter(out => out.scriptPubKey?.hex === script)
    .flatMap(out => out.Assets ?? [])
    .filter(({ Name }) => [Name.Protocol, Name.Type, Name.Ticker].join(':') === key)
    .reduce((sum, row) => sum + units(row.Amount), 0n)
}

// Inputs: ready, unlocked seller/buyer PWA pages in different BrowserContexts;
// their Regtest public addresses; a fresh active swap.tc for one integer RGB
// asset in this same chain. walletCall is the runner's existing reader and
// confirmL2(txid) must return its existing real Regtest transaction receipt.
export async function runRgbMarketLimit({
  seller, buyer, marketURL, stpURL, asset, contract, amount, unitPrice, walletCall, confirmL2, partial = false,
}) {
  const market = loopback(marketURL)
  const stp = loopback(stpURL)
  assert.equal(market.port, '3006')
  assert.notEqual(stp.origin, market.origin)
  assert.match(asset, rgbKey)
  assert.ok(contract.endsWith(`_${asset}_swap.tc`), 'fixture is not this exact RGB Limit contract')
  assert.notEqual(seller.page.context(), buyer.page.context(), 'market traders share browser storage')
  assert.notEqual(seller.address, buyer.address, 'market traders share one account')
  for (const actor of [seller, buyer]) assert.match(actor.address, /^bcrt1[0-9a-z]+$/)
  const quantity = units(amount)
  const price = units(unitPrice)
  assert.ok(quantity > 0n && price > 0n)
  const pair = { market, asset, contract, quantity, price }
  const balance = async (actor, key, expectEmpty = false) => {
    const result = await walletCall(actor.page, 'getAssetAmount_SatsNet', actor.address, key)
    const available = units(result.availableAmt)
    const locked = units(result.lockedAmt)
    if (expectEmpty) assert.deepEqual([available, locked], [0n, 0n], 'the buyer must start without this exact RGB')
    return available + locked
  }
  const readConfirmed = async txid => {
    const start = performance.now()
    const tx = await confirmL2(txid)
    assert.equal(tx.txid, txid)
    assert.ok(tx.confirmations >= 1)
    assert.match(tx.blockhash, txId)
    return { tx, chainMs: Math.round(performance.now() - start) }
  }
  const confirm = async txid => (await readConfirmed(txid)).chainMs

  const sellerFrame = await openPair(seller, market, asset, contract)
  const [sellRgb, buyRgb, sellSats, buySats] = await Promise.all([
    balance(seller, asset), balance(buyer, asset, !partial), balance(seller, '::'), balance(buyer, '::'),
  ])
  const buyQuantity = partial ? quantity / 2n : quantity
  assert.ok(buyQuantity > 0n)
  const gross = buyQuantity * price
  assert.ok(sellRgb >= quantity && buySats > gross, 'unfunded market fixture')
  const initial = await readHistory(stp, contract)
  assert.ok(!initial.some(row => [1, 2].includes(row.OrderType) && row.Done === 0), 'preexisting open orders on the dedicated fixture')

  const sell = await place(seller, sellerFrame, pair, 'Sell')
  sell.chainMs = await confirm(sell.txid)
  let pending
  await expect.poll(async () => {
    pending = findOrder(await readHistory(stp, contract), sell.txid)
    return pending?.Done
  }, poll).toBe(0)
  assertOrder(pending, seller.address, pair, 1)
  assert.equal(units(pending.RemainingAmt), quantity, 'confirmed sell did not escrow the exact RGB quantity')
  await expect.poll(() => balance(seller, asset), poll).toBe(sellRgb - quantity)

  // The buyer opens the Market after the seller really locked the RGB.
  const buyerFrame = await openPair(buyer, market, asset, contract)
  const buyPair = { ...pair, quantity: buyQuantity, depthQuantity: quantity }
  const buy = await place(buyer, buyerFrame, buyPair, 'Buy')
  assert.notEqual(buy.txid, sell.txid)
  buy.chainMs = await confirm(buy.txid)
  let sellDone, buyDone
  await expect.poll(async () => {
    const history = await readHistory(stp, contract)
    sellDone = findOrder(history, sell.txid)
    buyDone = findOrder(history, buy.txid)
    return [sellDone?.Done, buyDone?.Done]
  }, poll).toEqual([partial ? 0 : 1, 1])
  assertOrder(sellDone, seller.address, pair, 1)
  assertOrder(buyDone, buyer.address, buyPair, 2)
  const remaining = quantity - buyQuantity
  assert.equal(units(sellDone.RemainingAmt ?? '0'), remaining)
  assert.equal(units(buyDone.RemainingValue), 0n)
  assert.equal(units(buyDone.OutAmt), buyQuantity)
  assert.equal(units(sellDone.OutValue), gross, 'settlement proceeds differ from the matched limit price')
  if (partial) {
    assert.match(buyDone.OutTxId, txId)
    assert.notEqual(buyDone.OutTxId, buy.txid)
    assert.ok(!sellDone.OutTxId, 'partially filled seller must not already be fully settled')
    const filled = await readConfirmed(buyDone.OutTxId)
    assert.equal(paidRGB(filled.tx, buyer.address, asset), buyQuantity)
    assert.equal(paidSats(filled.tx, seller.address), 0n, 'seller proceeds stay escrowed until refund')
    await expect.poll(() => Promise.all([balance(seller, asset), balance(buyer, asset)]), poll)
      .toEqual([sellRgb - quantity, buyRgb + buyQuantity])

    // Refund operates on all open orders for this address and contract.
    // Prove its scope contains exactly this one partially filled sell.
    const open = (await readHistory(stp, contract)).filter(row => row.Address === seller.address &&
      [1, 2].includes(row.OrderType) && row.Done === 0)
    assert.equal(open.length, 1)
    assert.equal(findOrder(open, sell.txid)?.Id, sellDone.Id)
    // Cancel is a separate legacy SatoshiNet invocation: SWAP_INVOKE_FEE
    // to the contract plus DEFAULT_FEE_SATSNET to the network.
    const invokeFee = 10n
    const networkFee = 10n
    const satsBeforeCancel = await balance(seller, '::')
    assert.ok(satsBeforeCancel >= invokeFee + networkFee, 'unfunded seller Cancel')
    const cancel = await cancelRemainder(seller, sellerFrame, pair)
    assert.equal(new Set([sell.txid, buy.txid, buyDone.OutTxId, cancel.txid]).size, 4)
    const cancelInvoke = await readConfirmed(cancel.txid)
    cancel.chainMs = cancelInvoke.chainMs
    assert.equal(paidSats(cancelInvoke.tx, contract.split('_')[0]), invokeFee,
      'the confirmed Cancel must pay the original invoke fee to this contract')
    let refunded, cancelDone
    await expect.poll(async () => {
      const history = await readHistory(stp, contract)
      refunded = findOrder(history, sell.txid)
      cancelDone = findOrder(history, cancel.txid)
      return [refunded?.Done, cancelDone?.Done]
    }, poll).toEqual([2, 1])
    assert.equal(refunded.Id, sellDone.Id)
    assert.equal(refunded.Address, seller.address)
    assert.equal(refunded.AssetName, asset)
    assert.equal(refunded.OrderType, 1)
    assert.equal(refunded.Reason, 'refund')
    assert.equal(units(refunded.RemainingAmt ?? '0'), 0n)
    assert.equal(units(refunded.OutAmt), remaining)
    assert.equal(units(refunded.OutValue), gross)
    assert.equal(cancelDone.Address, seller.address)
    assert.equal(cancelDone.OrderType, 3)
    assert.equal(cancelDone.FromL1, false)
    assert.equal(cancelDone.Reason, '')
    assert.match(refunded.OutTxId, txId)
    assert.equal(refunded.OutTxId, cancelDone.OutTxId)
    assert.equal(new Set([sell.txid, buy.txid, buyDone.OutTxId, cancel.txid, refunded.OutTxId]).size, 5)
    const refund = await readConfirmed(refunded.OutTxId)
    assert.equal(paidRGB(refund.tx, seller.address, asset), remaining)
    assert.equal(paidRGB(refund.tx, buyer.address, asset), 0n, 'cancelling never credits the filled buyer again')
    // The Limit contract pays the matched proceeds in full with the
    // zero-binding RGB remainder; the payout's network fee is paid by the contract.
    const paidProceeds = paidSats(refund.tx, seller.address)
    assert.equal(paidProceeds, gross, 'the confirmed refund must pay the seller all matched sats')
    const netProceeds = gross - invokeFee - networkFee
    await expect.poll(() => Promise.all([balance(seller, asset), balance(buyer, asset), balance(seller, '::')]), poll)
      .toEqual([sellRgb - buyQuantity, buyRgb + buyQuantity, satsBeforeCancel + netProceeds])
    return { sell, buy, cancel, filled: String(buyQuantity), returned: String(remaining),
      settlementTxId: buyDone.OutTxId, settlementChainMs: filled.chainMs,
      refundTxId: refunded.OutTxId, refundChainMs: refund.chainMs,
      refundSats: String(paidProceeds), sellerCancelNetSats: String(netProceeds) }
  }
  assert.match(sellDone.OutTxId, txId)
  assert.equal(buyDone.OutTxId, sellDone.OutTxId, 'orders were not included in the same actual settlement')
  const settlementTxId = sellDone.OutTxId
  const settlementChainMs = await confirm(settlementTxId)
  await expect.poll(() => Promise.all([balance(seller, asset), balance(buyer, asset)]), poll)
    .toEqual([sellRgb - quantity, buyRgb + quantity])
  // Base sats are net of the order and settlement fees; do not equate the
  // balance changes to the order preview gross or assume a zero network fee.
  let sellerNet, buyerPaid
  await expect.poll(async () => {
    sellerNet = (await balance(seller, '::')) - sellSats
    buyerPaid = buySats - (await balance(buyer, '::'))
    return sellerNet > 0n && sellerNet <= gross && buyerPaid >= gross
  }, poll).toBe(true)
  return { sell, buy, settlementTxId, settlementChainMs, sellerNetSats: String(sellerNet), buyerPaidSats: String(buyerPaid) }
}

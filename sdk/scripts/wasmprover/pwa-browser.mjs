import assert from 'node:assert/strict'
import { randomBytes } from 'node:crypto'
import { createInterface } from 'node:readline'

const origin = 'http://127.0.0.1:4179'
const api = 'http://127.0.0.1:18088/v1/xap/'
const button = (element, name) => element.getByRole('button', { name, exact: true })
const panel = page => page.getByText('XAP private assets', { exact: true }).locator('../..')
const issuedBalance = page => page.getByText('webasset', { exact: true }).locator('..').getByText('80', { exact: true })
const mib = n => Math.round(n / 104857.6) / 10

async function createWallet(browser, coins, offline = false) {
  const context = await browser.newContext({ locale: 'en-US', serviceWorkers: 'block' })
  if (offline) await context.routeWebSocket('**/*', socket => socket.close())
  const page = await context.newPage()
  page.setDefaultTimeout(45000)
  const requests = { bytes: [], ethSends: 0, originals: 0, keys: 0, discardErrors: 0, calls: [], atSend: [] }
  await context.route('**/*', route => {
    const req = route.request()
    const url = req.url()
    if (offline && !url.startsWith(origin + '/')) {
      if (url.startsWith(api)) requests.calls.push(url.slice(api.length).split('?')[0])
      return route.abort()
    }
    if (url.startsWith(origin + '/') || url.startsWith(api)) {
      if (url === api + 'broadcast' && req.method() === 'POST') {
        // Stop before the independent receipt and balance refresh.
        requests.atSend.push(requests.calls.length)
        requests.bytes.push(Buffer.byteLength(req.postDataJSON().signed_transaction, 'base64'))
      } else if (url.startsWith(api + 'account/proving-key/') && req.method() === 'GET') {
        requests.keys++
        requests.calls.push('download')
      } else if (url === api + 'account/btc-payment' && req.method() === 'POST') {
        const q = req.postDataJSON()
        requests.calls.push(q.funding ? 'funding' : q.inputs ? 'fees' : 'heads')
      } else if (url.startsWith(api)) {
        if (url === api + 'host/ethereum' && req.method() === 'POST' && req.postDataJSON().signed) requests.ethSends++
        if (url === api + 'account/plan-view' && req.method() === 'POST' && req.postDataJSON().btc_id) {
          requests.originals++
        }
        requests.calls.push('other')
      }
      return route.continue()
    }
    // The full stack always uses the actual L1 classification. Only the
    // isolated browser benchmark supplies its own known plain outputs.
    if (coins.address && decodeURIComponent(url) ===
        'http://127.0.0.1:30143/btc/regtest/v3/address/asset/' + coins.address + '/::') {
      requests.calls.push('plain')
      if (coins.live) return route.continue()
      return route.fulfill({ headers: { 'Access-Control-Allow-Origin': origin },
        json: { code: 0, start: 0, total: coins.rows.length, data: coins.rows } })
    }
    return route.abort()
  })
  await page.addInitScript(() => {
    const instantiate = WebAssembly.instantiate
    WebAssembly.instantiate = async (...args) => {
      const result = await instantiate(...args)
      const mem = result.instance?.exports.mem
      if (mem) window.walletBytes = () => mem.buffer.byteLength
      return result
    }
  })
  page.on('pageerror', e => console.error('PWA error', e.name, e.message.slice(0, 80)))
  page.on('console', e => {
    if (e.text().startsWith('XAP WebGPU unavailable')) console.error(e.text())
    if (e.text() === 'discardDevPayment failed') requests.discardErrors++
  })
  const password = randomBytes(16).toString('hex') + 'Aa1!'
  const home = () => page.getByRole('tab', { name: 'Bitcoin', exact: true }).waitFor()
  await page.goto(origin + '/#/create')
  await page.getByLabel('Password', { exact: true }).fill(password)
  await page.getByLabel('Confirm Password', { exact: true }).fill(password)
  await button(page, 'Continue').click()
  await page.getByRole('heading', { name: 'Save your recovery phrase', exact: true }).waitFor()
  await page.getByRole('link', { name: "I've saved my recovery phrase", exact: true }).click()
  await home()
  await panel(page).waitFor()
  const cdp = await context.newCDPSession(page)
  const memory = async () => {
    const { usedSize, backingStorageSize } = await cdp.send('Runtime.getHeapUsage')
    return { wasmMiB: mib(await page.evaluate(() => window.walletBytes())), jsMiB: mib(usedSize),
      backingMiB: mib(backingStorageSize) }
  }
  const reload = async () => {
    await page.reload()
    await page.locator('form input[type="password"]').fill(password)
    await page.locator('form button[type="submit"]').click()
    await home()
    await panel(page).waitFor()
  }
  return { page, memory, reload, requests }
}

async function invoice(page, mode, instance, chain = 2) {
  const code = await page.evaluate(async ({ tag, m }) => {
    const [err, data] = await window.sat20.getDevPrivate(tag, m, '', true)
    if (err || !data?.recipient) throw Error('PWA receiving code unavailable')
    return data.recipient
  }, { tag: chain, m: mode })
  const r = JSON.parse(code)
  assert.equal(r.instance, instance)
  assert.equal(r.chain, chain)
  assert.equal(r.mode, mode)
  return code
}

async function check(view, target) {
  const alert = view.getByRole('alert')
  await target.or(alert).first().waitFor()
  if (await alert.isVisible()) throw Error(await alert.textContent())
  await target.waitFor()
}

// Use only the wallet forms and a second, independently created wallet.
// Keep the single opening in this process. Never modify the OS clipboard.
async function manageAssets(payer, receiver, point, next) {
  async function choose(page, action) {
    await button(page, 'Manage assets').click()
    const select = page.getByLabel('Manage assets', { exact: true })
    await select.selectOption(action)
    return select.locator('xpath=ancestor::form[1]')
  }
  const show = await choose(payer.page, 'reveal')
  await show.getByPlaceholder('txid:vout').fill(point)
  await button(show, 'Disclose M receipt').click()
  await check(show, show.getByText('40 gas', { exact: true }))
  const opening = await show.locator('textarea[readonly]').inputValue()
  assert.ok(opening.length > 0)
  await button(show, 'Done').click()
  const verify = await choose(receiver.page, 'verify')
  await verify.locator('textarea').fill(opening)
  await button(verify, 'Verify disclosure').click()
  await check(verify, verify.getByText('40 gas', { exact: true }))
  await verify.getByText(point, { exact: true }).waitFor()
  await button(verify, 'Done').click()
  assert.equal(payer.requests.bytes.length, 2)
  for (const [i, op] of ['deploy', 'mint', 'burn'].entries()) {
    const form = await choose(payer.page, op)
    if (op === 'burn') {
      await form.locator('fieldset select').selectOption('webasset')
      await form.locator('input[inputmode=decimal]').fill('20')
    } else {
      await form.getByLabel('Ticker').fill('webasset')
      if (op === 'deploy') {
        await form.getByLabel('Supply limit').fill('100')
        await form.getByLabel('Batch size').fill('100')
      }
    }
    await button(form, 'Review').click()
    const confirm = button(form, 'Confirm ' + op[0].toUpperCase() + op.slice(1))
    await check(form, confirm)
    await form.getByText((op === 'burn' ? '20' : '100') + ' webasset', { exact: true }).waitFor()
    assert.equal(payer.requests.bytes.length, i + 2)
    await confirm.click()
    const receipt = payer.page.locator('[aria-live="polite"] span').filter({ hasText: /^[a-f0-9]{64}$/ })
    await check(form, receipt)
    assert.equal(payer.requests.bytes.length, i + 3)
    console.log(JSON.stringify({ Step: op, TxID: await receipt.textContent() }))
    await next(op)
    await button(payer.page, 'Check receipt').click()
    await payer.page.getByText('Local transfer settled', { exact: true }).waitFor()
    await button(payer.page, 'Close receipt').click()
  }
  await issuedBalance(payer.page).waitFor()
  console.log(JSON.stringify({ Step: 'managed' }))
}

async function chainPage(page, name) {
  await page.getByRole('tab', { name, exact: true }).click()
  await panel(page).waitFor()
}
const ethCard = page => page.getByText('Local dev', { exact: true }).locator('xpath=ancestor::section[1]')
const ethText = raw => {
  const amount = BigInt(raw)
  const whole = amount / 10n ** 18n
  const decimal = (amount % 10n ** 18n).toString().padStart(18, '0').replace(/0+$/, '')
  return whole + (decimal ? '.' + decimal : '') + ' ETH'
}
async function sendETH(payer, receiver, next) {
  const incoming = async wallet => {
    await chainPage(wallet.page, 'Ethereum')
    const card = ethCard(wallet.page)
    await card.getByText('0 ETH', { exact: true }).waitFor()
    assert.equal(await button(card, 'Send').isEnabled(), false)
    await button(card, 'Receive').click()
    await card.locator('canvas').waitFor()
    return card.getByText(/^0x[0-9a-f]{40}$/i).innerText()
  }
  const From = await incoming(payer)
  const To = await incoming(receiver)
  assert.notEqual(From, To)
  console.log(JSON.stringify({ Step: 'ethPair', From, To }))
  await next('ethReady')
  const card = ethCard(payer.page)
  await button(card, 'Refresh').click()
  await card.getByText('1 ETH', { exact: true }).waitFor()
  await button(card, 'Send').click()
  await card.locator('input[placeholder="0x…"]').fill(To)
  await card.locator('input[inputmode=decimal]').fill('0.125')
  await button(card, 'Review transfer').click()
  const confirm = button(card, 'Confirm send')
  await check(card, confirm)
  await card.getByText('0.125 ETH', { exact: true }).waitFor()
  await card.getByText(To, { exact: true }).waitFor()
  await card.getByText(/Maximum network fee/).waitFor()
  assert.equal(payer.requests.ethSends, 0)
  await confirm.click()
  const txid = card.getByText(/^0x[0-9a-f]{64}$/i)
  await check(card, txid)
  console.log(JSON.stringify({ Step: 'ethSend', TxID: await txid.innerText() }))
  const { Fee, Height, Remaining } = await next('ethPaid')
  await button(card, 'Check receipt').click()
  await check(card, card.getByText('Included', { exact: true }))
  await card.getByText('#' + Height + ' · Network fee paid ' + ethText(Fee), { exact: true }).waitFor()
  await card.getByText(ethText(Remaining), { exact: true }).waitFor()
  assert.equal(payer.requests.ethSends, 1)
  assert.equal(receiver.requests.ethSends, 0)
  await button(ethCard(receiver.page), 'Refresh').click()
  await ethCard(receiver.page).getByText('0.125 ETH', { exact: true }).waitFor()
  for (const wallet of [payer, receiver]) await chainPage(wallet.page, 'Bitcoin')
  console.log(JSON.stringify({ Step: 'ethDone' }))
  return ethText(Remaining)
}
async function activity(page, row) {
  await button(page, 'XAP activity +').click()
  const close = button(page, 'XAP activity −')
  const view = close.locator('../..')
  await check(view, view.getByText(row, { exact: true }).first())
  await close.click()
}
async function markets(page, amm = false) {
  const toggle = button(page, 'Markets +')
  await toggle.click()
  const section = button(page, 'Markets −').locator('xpath=ancestor::section[1]')
  await check(section, button(section, 'Limit orders'))
  await button(section, amm ? 'AMM' : 'Limit orders').click()
  return section
}

async function crossAfterReload(payer, coins, script, next) {
  const { page, requests } = payer
  const { To, Outpoint, Value } = await next('cross')
  coins.rows = [{ UtxoId: 3, Outpoint, Value, PkScript: script, Assets: [] }]
  await chainPage(page, 'Bitcoin')
  const card = page.getByText('XAP · Transparent assets (T)', { exact: true }).locator('../..')
  const gas = card.getByText('gas', { exact: true }).locator('../..')
  await button(gas, 'Send').click()
  const form = card.locator('form')
  await form.getByLabel('Destination network').selectOption('258')
  await form.locator('input').first().fill(To)
  await form.locator('input[inputmode=decimal]').fill('25')
  await button(form, 'Review transfer').click()
  const sign = button(card, 'Confirm send')
  await check(card, sign)
  await card.getByText('Bitcoin → SatoshiNet · XAP T', { exact: true }).waitFor()
  await card.getByText('25 gas', { exact: true }).waitFor()
  assert.equal(requests.bytes.length, 11)
  await sign.click()
  const receipt = card.locator('[aria-live="polite"] span').filter({ hasText: /^[a-f0-9]{64}$/ })
  await check(card, receipt)
  const id = await receipt.textContent()
  assert.equal(requests.bytes.length, 12)
  console.log(JSON.stringify({ Step: 'cross', TxID: id }))
  const { Anchor } = await next('debited')
  coins.rows = []
  await payer.reload()
  await button(page, 'XAP activity +').click()
  await check(card, card.getByText(id + ':0', { exact: true }))
  await button(card, 'Check progress').click()
  await check(card, button(card, 'Register on SatoshiNet'))
  await card.getByText('SatoshiNet · ' + Anchor, { exact: true }).waitFor()
  assert.equal(requests.bytes.length, 12)
  await button(card, 'Register on SatoshiNet').click()
  await check(card, card.getByText('Registration submitted, awaiting inclusion', { exact: true }))
  assert.equal(requests.bytes.length, 13)
  console.log(JSON.stringify({ Step: 'register' }))
  await next('credited')
  await button(card, 'Check receipt').click()
  await check(card, card.getByText('Credited on target. Maturity rules apply.', { exact: true }))
  assert.equal(requests.bytes.length, 13)
  await button(card, 'Close receipt').click()
  console.log(JSON.stringify({ Step: 'tracked' }))
}

async function trade(payer, instance, next) {
  const { page, requests } = payer
  await next('market')
  await chainPage(page, 'SatoshiNet')
  await activity(page, 'Arrival')
  const finish = async (step, count) => {
    const receipt = page.locator('[aria-live="polite"] span').filter({ hasText: /^[a-f0-9]{64}$/ })
    const card = page.getByText('XAP · Transparent assets (T)', { exact: true }).locator('../..')
    await check(card, receipt)
    assert.equal(requests.bytes.length, count)
    console.log(JSON.stringify({ Step: step, TxID: await receipt.textContent() }))
    const result = await next(step)
    await button(page, 'Check receipt').click()
    const message = { convert: 'Local transfer settled', book: 'Market call executed', ask: 'Market order open', cancel: 'Cancellation executed',
      pool: 'Market call executed', deposit: 'Market call executed', swapBuy: 'Order filled', swapSell: 'Order filled', withdraw: 'Market call executed' }[step]
    await check(card, page.getByText(message, { exact: true }))
    await button(page, 'Close receipt').click()
    await panel(page).waitFor()
    return result
  }
  const code = await invoice(page, 'M', instance, 258)
  const coin = page.getByText('weborder', { exact: true }).locator('../..')
  await button(coin, 'Convert and send').click()
  const form = page.locator('form').filter({ hasText: 'SatoshiNet · T →' })
  await form.getByLabel('Receive as').selectOption('M')
  await form.locator('textarea').fill(code)
  await form.locator('input[inputmode=decimal]').fill('2000')
  await button(form, 'Review transfer').click()
  await awaitPrepared(form)
  await button(form, 'Confirm send').click()
  await finish('convert', 3)
  await holdings(page, 'M', 2000, 'weborder')
  const approve = async (view, step, count) => {
    const sign = button(view, 'Sign and submit')
    await check(view, sign)
    assert.equal(await sign.isEnabled(), false)
    assert.equal(requests.bytes.length, count - 1)
    await view.getByText(/I agree to disclose/).waitFor()
    await view.getByRole('checkbox').check()
    await check(view, sign)
    await sign.click()
    return finish(step, count)
  }
  let view = await markets(page)
  await view.getByLabel('Ticker').fill('weborder')
  await button(view, 'Review · Create market').click()
  await approve(view, 'book', 4)
  view = await markets(page)
  await button(view, 'Sell').click()
  await view.getByLabel('Token amount').fill('800')
  await view.getByLabel('Price per token in sats').fill('100')
  const submit = button(view, 'Review · Sell')
  assert.equal(await submit.isEnabled(), false)
  await button(view, 'M').click()
  await submit.click()
  const { Order } = await approve(view, 'ask', 5)
  await holdings(page, 'M', 1200, 'weborder')
  view = await markets(page)
  const order = view.getByText(`#${Order} M`, { exact: true }).locator('../..')
  await order.getByText(/800 weborder/).waitFor()
  await button(order, 'Cancel order').click()
  await view.getByText('800 weborder', { exact: true }).waitFor()
  await approve(view, 'cancel', 6)
  await holdings(page, 'M', 2000, 'weborder')
  const poolOrder = async (label, fields, mode, step, count) => {
    const market = await markets(page, true)
    if (step !== 'pool') await button(market, label).click()
    for (const [key, amount] of Object.entries(fields)) await market.getByLabel(key, { exact: true }).fill(amount)
    if (mode) await button(market, mode).click()
    await button(market, 'Review · ' + label).click()
    return approve(market, step, count)
  }
  const liquidity = { 'Token amount': '300', 'Amount in sats': '30000' }
  await poolOrder('Create market', { Ticker: 'weborder', ...liquidity }, '', 'pool', 7)
  const { Shares } = await poolOrder('Add liquidity', liquidity, 'M', 'deposit', 8)
  await holdings(page, 'M', 1700, 'weborder')
  const buy = await poolOrder('Buy', { 'Amount in sats': '2000', 'Minimum tokens received': '1' }, 'C', 'swapBuy', 9)
  const received = 300 - Number(buy.Pool)
  assert.ok(Number.isInteger(received) && received > 1 && received < 300)
  await holdings(page, 'C', received, 'weborder')
  const sell = await poolOrder('Sell', { 'Token amount': '1', 'Minimum sats received': '1' }, 'C', 'swapSell', 10)
  assert.equal(Number(sell.Pool), 301 - received)
  await holdings(page, 'C', received - 1, 'weborder')
  const end = await poolOrder('Remove liquidity', { 'LP shares to remove': Shares }, 'M', 'withdraw', 11)
  const amounts = { C: received - 1, M: 1700 + Number(end.PaidM) }
  assert.equal(Number(end.Pool), 0)
  assert.equal(amounts.M + amounts.C + Number(end.Custody), 2000)
  assert.ok(amounts.M > 1700)
  await holdings(page, 'M', amounts.M, 'weborder')
  console.log(JSON.stringify({ Step: 'marketDone' }))
  return amounts
}

async function holdings(page, mode, amount, ticker = 'gas') {
  const view = panel(page)
  await button(view, mode).click()
  await button(view, 'Recover balances').click()
  await check(view, view.getByText(ticker, { exact: true }))
  await view.getByText(String(amount), { exact: true }).waitFor()
}

async function fillTransfer(view, code, amount) {
  await button(view, 'Send').click()
  await view.locator('textarea').fill(code)
  await view.locator('input[inputmode=decimal]').fill(amount)
  await view.locator('input[inputmode=numeric]').fill('2000')
}

async function awaitPrepared(view) {
  await view.getByRole('status').waitFor({ state: 'hidden' })
  await check(view, button(view, 'Confirm send'))
}

async function preparation(page, reuse) {
  const stats = await page.evaluate(() => {
    const [event] = performance.getEntriesByName('xap-prepare')
    if (!event) throw Error('missing payment preparation')
    performance.clearMeasures('xap-prepare')
    return { ...event.detail, prepareMs: event.duration }
  })
  assert.equal(stats.reuse, reuse, 'reuse only the matching in-memory relation')
  assert.equal(stats.bytes === 0, reuse, 'a repeat quote must not copy the proving file again')
  assert.ok(stats.sdkMs > 0 && stats.prepareMs >= stats.sdkMs)
  return stats
}

async function checkStale(payer, code, index, next) {
  const { page, requests } = payer
  const view = panel(page)
  await fillTransfer(view, code, '75')
  await button(view, 'Review transfer').click()
  await check(view, view.getByText('75 gas', { exact: true }))
  await awaitPrepared(view)
  await preparation(page, true)
  console.log(JSON.stringify({ Step: 'advance' }))
  await next('advanced')
  await button(view, 'Confirm send').click()
  const alert = view.getByRole('alert')
  await alert.waitFor()
  assert.match(await alert.innerText(), /Account or network state changed/)
  const stats = await page.evaluate(() => performance.getEntriesByName('xap-gpu-confirm')[0].detail)
  assert.equal(stats.proofMs, 0, 'a stale quote must fail before proving')
  assert.equal(stats.uploadBytes, 0, 'a stale quote must not stage proof inputs')
  assert.equal(stats.ntt, index)
  assert.equal(requests.bytes.length, index)
  await button(view, 'Cancel').click()
  await holdings(page, 'F', 100)
  console.error('PWA F stale review rejected before proof and broadcast')
}

async function pay(payer, mode, code, index, priorAlloc, timing, next) {
  const { page, requests, memory } = payer
  const view = panel(page)
  const before = requests.originals
  const open = performance.now()
  await holdings(page, mode, 100)
  const balanceMs = Math.round(performance.now() - open)
  assert.equal(requests.keys, index)
  if (timing === 'review') {
    const firstOriginals = requests.originals - before
    const previous = requests.originals
    const start = performance.now()
    await holdings(page, mode, 100)
    const repeatMs = Math.round(performance.now() - start)
    const repeatOriginals = requests.originals - previous
    assert.equal(repeatOriginals, 0, 'same-view recovery fetched BTC originals again')
    assert.equal(requests.keys, index)
    console.error('PWA', mode, 'recovery', JSON.stringify({ balanceMs, repeatMs, firstOriginals, repeatOriginals }))
    // Cancel a fully prepared transfer with a different amount. Reuse
    // the same visible balance and verified public key, never the approval.
    await fillTransfer(view, code, '76')
    const initial = performance.now()
    await button(view, 'Review transfer').click()
    await check(view, view.getByText('76 gas', { exact: true }))
    await awaitPrepared(view)
    const firstReadyMs = Math.round(performance.now() - initial)
    const cold = await preparation(page, false)
    assert.equal(requests.keys, index + 1)
    await button(view, 'Cancel').click()
    await button(view, 'Send').waitFor()
    assert.equal(requests.bytes.length, index)
    console.error('PWA', mode, 'cancelled before signing', JSON.stringify({ firstReadyMs, ...cold }))
    if (mode === 'F') await checkStale(payer, code, index, next)
  }
  await fillTransfer(view, code, '75')
  // Measure in the page, independently of Playwright action and polling time.
  // Observe the first rendered quote even when the user confirms immediately.
  await button(view, 'Review transfer').evaluate(button => {
    performance.clearResourceTimings()
    const form = button.form
    const times = window.paymentTimes = {}
    button.addEventListener('click', () => { times.start = performance.now() }, { capture: true, once: true })
    const observer = new MutationObserver(() => {
      const confirm = [...form.querySelectorAll('button')].find(b => b.textContent.trim() === 'Confirm send')
      if (!confirm || confirm.disabled) return
      times.quote = performance.now()
      requestAnimationFrame(() => { times.frame = performance.now() })
      confirm.addEventListener('click', () => { times.click = performance.now() }, { capture: true, once: true })
      observer.disconnect()
    })
    observer.observe(form, { childList: true, subtree: true, attributes: true, characterData: true })
  })
  const firstCall = requests.calls.length
  const preview = performance.now()
  await button(view, 'Review transfer').click()
  const confirm = button(view, 'Confirm send')
  await check(view, confirm)
  const previewMs = Math.round(performance.now() - preview)
  const quote = await view.innerText()
  assert.ok(quote.includes('75 gas') && quote.includes('Asset inputs · 2'))
  assert.ok(quote.includes('Protocol fee · ' + (mode === 'M' ? 150 : 300) + ' T GAS'))
  assert.ok(quote.includes('Network fee · 2000 sat'))
  assert.equal(quote.includes('Additional BTC sent to recipient · 330 sat'), mode === 'M')
  if (timing === 'review') await awaitPrepared(view)
  assert.equal(requests.bytes.length, index)
  const start = performance.now()
  await confirm.click()
  const receipt = page.locator('[aria-live="polite"] span').filter({ hasText: /^[a-f0-9]{64}$/ })
  try {
    await check(view, receipt)
  } catch (err) {
    console.error('Confirmation sequence', requests.calls.slice(firstCall), requests.bytes.length)
    throw err
  }
  const receiptMs = Math.round(performance.now() - start)
  const totalMs = Math.round(performance.now() - preview)
  const txid = await receipt.textContent()
  assert.equal(requests.bytes.length, index + 1)
  assert.equal(requests.keys, index + 1)
  const network = requests.calls.slice(firstCall, requests.atSend[index])
  const queries = network.filter(x => x !== 'download')
  console.error('PWA', mode, 'preview through submission', JSON.stringify({ network, queries: queries.length, broadcasts: 1 }))
  assert.deepEqual(queries, ['plain', 'funding', 'fees', 'plain', 'heads'],
    'one page includes GAS balance and supply, selected inputs and originals, without a full holdings scan')
  assert.equal(network.length - queries.length, timing === 'review' ? 0 : 1)
  const { stats, ready, timings } = await page.evaluate(() => {
    const [r] = performance.getEntriesByName('xap-gpu-confirm')
    if (window.xapHardware || !r) throw Error('incorrect prover lifecycle')
    const ready = performance.getEntriesByName('xap-gpu-ready').map(g => ({ ...g.detail, totalMs: g.duration }))
    const { start, quote, frame, click } = window.paymentTimes
    const local = performance.getEntriesByType('resource').filter(e =>
      /^http:\/\/127\.0\.0\.1:(18088|30143)\//.test(e.name))
    const reads = local.filter(e => e.startTime >= start && e.startTime < quote)
    const calls = local.filter(e => e.startTime >= r.startTime && e.startTime <= r.startTime + r.duration)
    return { stats: { ...r.detail, confirmMs: r.duration, otherMs: r.duration - r.detail.proofMs,
      resources: calls.map(e => {
        const u = new URL(e.name)
        const kind = u.port === '30143' ? (u.pathname.includes('/address/asset/') ? 'plain' : 'other-l1')
          : u.pathname.endsWith('/btc-payment') ? 'payment' : u.pathname.endsWith('/broadcast') ? 'send' : 'other-xap'
        return [kind, Math.round(e.startTime - r.startTime), Math.round(e.duration), e.responseStatus]
      }),
      httpCount: calls.length, httpMs: calls.reduce((sum, e) => sum + e.duration, 0) }, ready,
      timings: { localMs: quote - start, frameMs: frame - start, readCount: reads.length,
        reviewMs: click - quote, afterClickMs: r.startTime - click } }
  })
  const prep = await preparation(page, timing === 'review')
  console.error('PWA', mode, 'review', JSON.stringify({ balanceMs, previewMs, ready, ...prep, ...timings }))
  console.error('PWA', mode, 'receipt', JSON.stringify({ ...stats, receiptMs, totalMs, ...await memory() }))
  assert.equal(ready.length, 1, 'expect a single hardware initialization across M and F')
  assert.equal(timings.readCount, 0, 'preview must not fetch ledger data or parameters')
  assert.ok(timings.frameMs >= timings.localMs && timings.localMs >= 0 && timings.afterClickMs >= 0)
  assert.equal(stats.errors, 0)
  assert.equal(stats.ntt, index + 1)
  assert.ok(stats.high > 0)
  assert.ok(stats.proofMs > 0 && stats.proofMs <= stats.confirmMs + 5)
  // Both proofs share three public tables and a four-byte unused input.
  assert.equal(stats.size, 65536)
  // One transform and five group sums share a single host upload buffer
  // for these specific circuits. No driver allocations are counted here.
  assert.equal(stats.uploadCalls, 6)
  assert.equal(stats.uploadAllocs, 1)
  assert.equal(stats.uploadBytes, 3 * 32 * stats.size)
  assert.equal(stats.alloc, 4 + 80 * stats.size)
  if (index > 0) assert.equal(stats.alloc, priorAlloc, 'F must reuse the M allocation')
  console.log(JSON.stringify({ Step: 'sent', Mode: mode, TxID: txid, Bytes: requests.bytes[index] }))
  return stats.alloc
}

export async function testnet(chromium) {
  const browser = await chromium.launch({ channel: 'chrome', headless: true, args: ['--disable-background-networking'] })
  try {
    const { page, requests, reload } = await createWallet(browser, {}, true)
    const visit = async () => {
      await page.getByRole('tab', { name: 'SatoshiNet', exact: true }).click()
      await panel(page).waitFor()
      await page.getByText(/XAP holdings unavailable/).waitFor()
      await page.getByRole('tab', { name: 'Ethereum', exact: true }).click()
      await panel(page).waitFor()
      await page.getByText('Ethereum Sepolia · 11155111', { exact: true }).waitFor()
      const card = page.getByText('Sepolia', { exact: true }).locator('../..').locator('..')
      await card.getByText('Ethereum is unavailable. Refresh to try again.', { exact: true }).waitFor()
      assert.equal(await button(card, 'Send').isEnabled(), false)
      await button(card, 'Receive').click()
      await card.getByText('Ethereum Sepolia · 11155111', { exact: true }).waitFor()
      const address = await card.getByText(/^0x[\da-f]{40}$/i).innerText()
      assert.equal(await page.getByText(/1337|Local dev/).count(), 0)
      return address
    }
    const first = await visit()
    await reload()
    assert.equal(await visit(), first, 'Sepolia address on reopen')
    assert.ok(requests.calls.length > 0 && !requests.calls.includes('broadcast'))
    console.error('PASS desktop Chrome', browser.version(), 'Testnet4 / SatoshiNet / Sepolia, offline send disabled, receive and reopen')
  } finally {
    await browser.close()
  }
}

export async function run(chromium, instance, timing) {
  assert.ok(['immediate', 'review'].includes(timing))
  const input = createInterface({ input: process.stdin })
  const ctrl = input[Symbol.asyncIterator]()
  const next = async action => {
    const msg = JSON.parse((await ctrl.next()).value)
    assert.equal(msg.Action, action)
    return msg
  }
  let browser
  try {
    browser = await chromium.launch({ channel: 'chrome', headless: true, args: ['--disable-background-networking'] })
    console.error('PWA desktop Chrome', browser.version(), timing)
    const coins = {}
    const payer = await createWallet(browser, coins)
    const receiver = await createWallet(browser, {})
    console.error('PWA payer baseline', JSON.stringify(await payer.memory()))
    assert.equal(await payer.page.evaluate(() => performance.getEntriesByName('xap-gpu-ready').length), 0)
    const m = JSON.parse(await invoice(payer.page, 'M', instance))
    const f = JSON.parse(await invoice(payer.page, 'F', instance))
    const id = h => [...Buffer.from(h, 'hex')]
    console.log(JSON.stringify({ Step: 'fund',
      M: { Address: m.address, View: id(m.view), Signature: Buffer.from(m.signature, 'hex').toString('base64') },
      F: { Owner: id(f.owner), ViewPublicKey: id(f.view) } }))
    const funded = await next('funded')
    coins.live = funded.Stack
    coins.address = m.address
    coins.rows = Object.entries(funded.Plain).map(([Outpoint, Value], i) => ({
      UtxoId: i + 1, Outpoint, Value, PkScript: funded.Script, Assets: [],
    }))
    const verify = async mode => {
      await holdings(payer.page, mode, 25)
      await holdings(receiver.page, mode, 75)
    }
    const modes = ['M', 'F']
    let priorAlloc
    for (const [i, mode] of modes.entries()) {
      const code = await invoice(receiver.page, mode, instance)
      priorAlloc = await pay(payer, mode, code, i, priorAlloc, timing, next)
      const settled = await next('settle' + mode)
      if (!funded.Stack && mode === 'M') {
        coins.rows = coins.rows.filter(row => settled.Plain[row.Outpoint] === row.Value)
        assert.equal(coins.rows.length, 1)
      }
      await button(payer.page, 'Check receipt').click()
      await payer.page.getByText('Local transfer settled', { exact: true }).waitFor()
      await button(payer.page, 'Close receipt').click()
      await verify(mode)
      console.log(JSON.stringify({ Step: 'verified', Mode: mode }))
    }
    let afterETH, afterPool
    if (funded.Stack) {
      await manageAssets(payer, receiver, funded.Point, next)
      afterETH = await sendETH(payer, receiver, next)
    } else {
      afterPool = await trade(payer, instance, next)
      await crossAfterReload(payer, coins, funded.Script, next)
    }
    await next('replay')
    await payer.reload()
    await receiver.reload()
    for (const mode of modes) await verify(mode)
    if (funded.Stack) {
      await issuedBalance(payer.page).waitFor()
      await activity(payer.page, 'Burn')
      await chainPage(payer.page, 'Ethereum')
      await ethCard(payer.page).getByText(afterETH, { exact: true }).waitFor()
      await chainPage(receiver.page, 'Ethereum')
      await ethCard(receiver.page).getByText('0.125 ETH', { exact: true }).waitFor()
      await activity(payer.page, 'No confirmed records found')
      await chainPage(payer.page, 'SatoshiNet')
      await activity(payer.page, 'No confirmed records found')
      await markets(payer.page)
    } else {
      await activity(payer.page, 'Credited on target. Maturity rules apply.')
      await chainPage(payer.page, 'SatoshiNet')
      for (const mode of ['C', 'M']) await holdings(payer.page, mode, afterPool[mode], 'weborder')
      const view = await markets(payer.page)
      await view.getByText('No open orders', { exact: true }).waitFor()
    }
    assert.equal(payer.requests.bytes.length, funded.Stack ? 5 : 13)
    assert.equal(receiver.requests.bytes.length, 0)
    assert.equal(payer.requests.discardErrors + receiver.requests.discardErrors, 0)
    await payer.page.waitForFunction(() => performance.getEntriesByName('xap-gpu-ready').length > 0)
    const ready = await payer.page.evaluate(() =>
      performance.getEntriesByName('xap-gpu-ready').map(r => ({ ...r.detail, totalMs: r.duration })))
    console.error('PWA after reload', JSON.stringify({ initializations: ready.length, ready }))
    assert.equal(ready.length, 1, 'expect a single hardware initialization after reload')
    console.log(JSON.stringify({ Step: 'done' }))
  } finally {
    input.close()
    await browser?.close()
  }
}

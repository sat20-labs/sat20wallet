import assert from 'node:assert/strict'
import { randomBytes } from 'node:crypto'
import { createInterface } from 'node:readline'

const origin = 'http://127.0.0.1:4179'
const api = 'http://127.0.0.1:18088/v1/xap/'
const button = (element, name) => element.getByRole('button', { name, exact: true })
const panel = page => page.getByText('XAP private assets', { exact: true }).locator('../..')
const issuedBalance = page => page.getByText('webasset', { exact: true }).locator('..').getByText('80', { exact: true })
const mib = n => Math.round(n / 104857.6) / 10

async function createWallet(browser, coins) {
  const context = await browser.newContext({ locale: 'en-US', serviceWorkers: 'block' })
  const page = await context.newPage()
  page.setDefaultTimeout(45000)
  const requests = { bytes: [], originals: 0, keys: 0, discardErrors: 0, calls: [], atSend: [] }
  await context.route('**/*', route => {
    const req = route.request()
    const url = req.url()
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

async function invoice(page, mode, instance) {
  const code = await page.evaluate(async m => {
    const [err, data] = await window.sat20.getDevPrivate(2, m, '', true)
    if (err || !data?.recipient) throw Error('PWA receiving code unavailable')
    return data.recipient
  }, mode)
  const r = JSON.parse(code)
  assert.equal(r.instance, instance)
  assert.equal(r.chain, 2)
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

async function holdings(page, mode, amount) {
  const view = panel(page)
  await button(view, mode).click()
  await button(view, 'Recover balances').click()
  await check(view, view.getByText('gas', { exact: true }))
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
      await next('settle' + mode)
      await button(payer.page, 'Check receipt').click()
      await payer.page.getByText('Local transfer settled', { exact: true }).waitFor()
      await button(payer.page, 'Close receipt').click()
      await verify(mode)
      console.log(JSON.stringify({ Step: 'verified', Mode: mode }))
    }
    if (funded.Stack) await manageAssets(payer, receiver, funded.Point, next)
    await next('replay')
    await payer.reload()
    await receiver.reload()
    for (const mode of modes) await verify(mode)
    if (funded.Stack) await issuedBalance(payer.page).waitFor()
    assert.equal(payer.requests.bytes.length, funded.Stack ? 5 : 2)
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

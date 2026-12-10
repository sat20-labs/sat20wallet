import assert from 'node:assert/strict'
import { readFile, realpath, stat } from 'node:fs/promises'
import { createServer, request } from 'node:http'
import { isAbsolute, relative, sep } from 'node:path'
import { expect } from '@playwright/test'
import { address, initEccLib, networks, Transaction } from 'bitcoinjs-lib'
import * as secp256k1 from '@bitcoin-js/tiny-secp256k1-asmjs'

initEccLib(secp256k1)

const txidPattern = /^[a-f0-9]{64}$/
const poll = { timeout: 90000 }
const name = 'Release test child'
const payment = 2000n
const btn = (page, name) => page.getByRole('button', { name, exact: true })
const endpoints = [
  [30143, 'indexer_l1', '/btc/regtest'],
  [30262, 'indexer_l2', '/regtest'],
  [30253, 'bootstrap_stp', '/regtest'],
  [30263, 'core_stp', '/regtest'],
]

const endpoint = (raw, path) => {
  assert.ok(typeof raw === 'string' && /^http:\/\/127\.0\.0\.1:\d+(?:\/|$)/.test(raw),
    'funded release requires explicit IPv4 loopback endpoints with ports')
  const url = new URL(raw)
  assert.ok(url.port && Number(url.port) > 1023 && url.hostname === '127.0.0.1' && !url.username &&
    !url.password && !url.search && !url.hash && url.pathname === path, 'unexpected Regtest endpoint')
  return url
}

async function loadFixture(path) {
  const runtime = process.env.SAT20_REAL_REGTEST_RUNTIME
  assert.ok(process.env.SAT20_E2E_LOCAL_REAL === '1' && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
    typeof runtime === 'string' && isAbsolute(runtime) && isAbsolute(path),
  'funded release needs the existing locally owned real-Regtest run and an absolute private fixture')
  const realRuntime = await realpath(runtime)
  const realFile = await realpath(path)
  const rel = relative(realRuntime, realFile)
  const [dir, file] = await Promise.all([stat(realRuntime), stat(realFile)])
  assert.ok(rel && rel !== '..' && !rel.startsWith('..' + sep) && !isAbsolute(rel) && realFile === path &&
    dir.isDirectory() && !(dir.mode & 0o077) && file.isFile() && !(file.mode & 0o077) && file.size <= 8192 &&
    dir.uid === process.getuid() && file.uid === process.getuid(),
  'funded release fixture must be a private regular file in the owned runtime')
  // Do not allow parse errors to repeat a synthetic phrase or password in the log.
  const fixture = await readFile(realFile, 'utf8').then(JSON.parse).catch(() => {
    throw new Error('funded release fixture is not valid JSON')
  })
  const chain = fixture?.chain, wallet = fixture?.wallet, funding = fixture?.funding
  assert.ok(chain === 'regtest' && typeof wallet?.mnemonic === 'string' &&
    /^[a-z]+(?: [a-z]+){11}(?:(?: [a-z]+){3}){0,4}$/.test(wallet.mnemonic) &&
    typeof wallet.password === 'string' && wallet.password.length >= 6 && wallet.password.length <= 128 &&
    txidPattern.test(funding?.txid ?? '') && Number.isSafeInteger(funding.vout) && funding.vout >= 0,
  'funded release fixture needs a synthetic root and one exact funding outpoint')
  const accounts = [wallet.rootAddress, wallet.childAddress, fixture.recipient]
  assert.ok(accounts.every(value => typeof value === 'string' && /^bcrt1[0-9a-z]+$/.test(value)) &&
    new Set(accounts).size === 3, 'funded release must use separate Regtest root, child and recipient addresses')
  const [, childScript, paidScript] = accounts.map(value => address.toOutputScript(value, networks.regtest))
  const bindings = endpoints.map(([port, key, prefix]) => ({
    port, prefix, upstream: endpoint(fixture[key], prefix),
  }))
  const control = endpoint(fixture.control_url, '/'), esplora = endpoint(fixture.esplora, '/')
  assert.ok(bindings[0].upstream.href === endpoint(process.env.SAT20_REAL_L1_INDEXER, '/btc/regtest').href &&
    esplora.href === endpoint(process.env.SAT20_REAL_ESPLORA, '/').href,
  'funded release endpoints do not belong to the selected runner')
  const extraPorts = [...bindings.map(binding => binding.upstream), control, esplora].map(url => Number(url.port))
  assert.ok(new Set([...extraPorts, ...endpoints.map(([port]) => port)]).size === extraPorts.length + endpoints.length,
    'funded release upstream ports must be distinct and avoid the baked listener ports')
  return { bindings, control, esplora, wallet, funding, recipient: fixture.recipient, childScript, paidScript }
}

// Lease the compiled build's four loopback ports for the duration of this case.
// The SW and the browser use real HTTP, without interception, storage changes,
// injected chain results, a modified artifact, or a route to unrelated services.
async function installPorts(bindings, appOrigin, childAddress) {
  const servers = []
  let childReads = 0
  const close = async () => Promise.all(servers.map(server => new Promise((resolve, reject) => {
    server.close(error => error && error.code !== 'ERR_SERVER_NOT_RUNNING' ? reject(error) : resolve())
    server.closeAllConnections()
  })))
  const hop = new Set(['connection', 'keep-alive', 'transfer-encoding', 'upgrade', 'proxy-connection',
    'proxy-authorization', 'proxy-authenticate', 'trailer', 'te', 'host'])
  const headers = source => Object.fromEntries(Object.entries(source).filter(([key]) => !hop.has(key)))
  try {
    for (const { port, prefix, upstream } of bindings) {
      const server = createServer((incoming, outgoing) => {
        let path
        try { path = new URL(incoming.url, upstream) } catch { outgoing.writeHead(400).end(); return }
        if (!incoming.url.startsWith('/') || path.origin !== upstream.origin ||
          !(path.pathname === prefix || path.pathname.startsWith(prefix + '/')) ||
          !['GET', 'POST', 'OPTIONS'].includes(incoming.method) ||
          incoming.headers.origin !== appOrigin) {
          outgoing.writeHead(403).end()
          return
        }
        const proxied = request(path, { method: incoming.method, headers: headers(incoming.headers), timeout: 30000 }, response => {
          if ([301, 302, 303, 307, 308].includes(response.statusCode)) {
            response.resume(); outgoing.writeHead(502).end(); return
          }
          if (port === 30143 && incoming.method === 'GET' && response.statusCode === 200 &&
            path.pathname.split('/').includes(childAddress)) childReads++
          outgoing.writeHead(response.statusCode, headers(response.headers))
          response.on('error', () => outgoing.destroy())
          response.pipe(outgoing)
        })
        proxied.on('timeout', () => proxied.destroy())
        proxied.on('error', () => {
          if (outgoing.headersSent) outgoing.destroy()
          else outgoing.writeHead(502).end()
        })
        outgoing.on('close', () => proxied.destroy())
        incoming.pipe(proxied)
      })
      servers.push(server)
      await new Promise((resolve, reject) => {
        server.once('error', reject)
        server.listen({ host: '127.0.0.1', port, exclusive: true }, resolve)
      }).catch(() => { throw new Error('funded release baked Regtest loopback port is unavailable: ' + port) })
    }
  } catch (error) {
    try { await close() }
    catch {
      console.error(JSON.stringify({ event: 'runner-cleanup-errors', count: 1, primary_preserved: true }))
    }
    throw error
  }
  return { close, childReads: () => childReads, origins: endpoints.map(([port]) => 'http://127.0.0.1:' + port) }
}

const get = async (base, path, init = {}) => fetch(new URL(path, base), {
  ...init, redirect: 'error', signal: AbortSignal.timeout(30000),
})
const json = async (base, path, init) => {
  const response = await get(base, path, init)
  assert.ok(response.ok, 'owned Regtest endpoint returned HTTP ' + response.status)
  return response.json()
}
const chain = data => async (action, body = {}) => {
  const reply = await json(data.control, '/' + action, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
  })
  const block = reply?.l1
  assert.ok(!reply?.error && txidPattern.test(block?.hash ?? '') && Number.isSafeInteger(block?.height) &&
    Array.isArray(block.pending_txids) && block.pending_txids.every(value => txidPattern.test(value)) &&
    Array.isArray(block.confirmed_txids) && block.confirmed_txids.every(value => txidPattern.test(value)),
  'owned Core controller did not return actual Bitcoin chain state')
  return block
}
const utxos = (data, addr) => json(data.esplora, '/address/' + addr + '/utxo')
const spend = (data, point) => json(data.esplora, '/tx/' + point.txid + '/outspend/' + point.vout)
const saneUtxo = entry => entry.status?.confirmed === true && Number.isSafeInteger(entry.value)
const onlyUnspent = async (data, point) => {
  const utxo = await utxos(data, data.wallet.childAddress)
  assert.ok(utxo.length === 1 && saneUtxo(utxo[0]) && utxo[0].txid === point.txid && utxo[0].vout === point.vout,
    'expected one indexed, confirmed, exact child outpoint')
  assert.equal((await spend(data, point)).spent, false, 'exact child outpoint is unspent')
  return BigInt(utxo[0].value)
}
const transaction = async (data, txid) => {
  let hex
  await expect.poll(async () => {
    const response = await get(data.esplora, '/tx/' + txid + '/hex')
    if (response.status === 404) return false
    assert.ok(response.ok, 'independent Electrs transaction is unavailable')
    hex = (await response.text()).trim()
    return true
  }, poll).toBe(true)
  assert.ok(/^(?:[\da-f]{2})+$/.test(hex), 'independent Electrs did not return transaction bytes')
  const tx = Transaction.fromHex(hex)
  assert.equal(tx.getId(), txid)
  return { tx, hex }
}
const inBlock = async (data, txid, height, hash) => {
  const status = await json(data.esplora, '/tx/' + txid + '/status')
  if (status.confirmed !== true || status.block_height !== height || status.block_hash !== hash) return false
  const response = await get(data.esplora, '/block-height/' + height)
  return response.ok && (await response.text()).trim() === hash
}

const go = (page, origin, route) => page.goto(origin + '#' + route)
const secret = (locator, value) => locator.fill(value).catch(() => {
  throw new Error('could not enter synthetic wallet credential')
})
const balance = async (page, amount) => {
  const btc = page.getByRole('tab', { name: 'Bitcoin', exact: true })
  await btc.click()
  await expect(btc).toHaveAttribute('aria-selected', 'true')
  // BalanceSummary is above AssetList, not inside its tab panel.
  const total = page.getByTestId('wallet-balance-total')
  await expect(total).toHaveText((Number(amount) / 1e8).toFixed(8) + ' rBTC', poll)
  return total.locator('..')
}
// Read confirmed funds as a returning wallet user, like the ordinary BTC
// acceptance case. An already-selected Bitcoin tab does not refresh its query.
const settledBalance = async (page, amount) => {
  const satsnet = page.getByRole('tab', { name: 'SatoshiNet', exact: true })
  await satsnet.click()
  await expect(satsnet).toHaveAttribute('aria-selected', 'true')
  await balance(page, amount)
}
const getCatalog = page => page.evaluate(async () => {
  const result = await window.sat20wallet_wasm.getWalletCatalog()
  return result.code === 0 ? result.data : null
})
const identity = async (page, wallet, index) => {
  await expect.poll(async () => (await getCatalog(page))?.current_account_index, poll).toBe(index)
  const catalog = await getCatalog(page)
  assert.ok(catalog?.wallets?.length === 1 && catalog.current_wallet_id && catalog.current_wallet_id !== '0' &&
    catalog.root_account_id && catalog.wallets[0].accounts?.length === index + 1, 'unexpected funded release catalog')
  const entry = catalog.wallets[0]
  const root = entry.accounts.find(item => item.index === 0)
  const child = entry.accounts.find(item => item.index === 1)
  assert.equal(root?.address, wallet.rootAddress)
  if (index === 1) assert.ok(child?.name === name && child.address === wallet.childAddress &&
    child.pub_key && child.account_id, 'selected child identity did not match independent fixture')
  return catalog
}
const shownChild = async (page, childAddress) => {
  await btn(page, 'Receive').click()
  await expect(page.getByRole('heading', { name: 'Receive Address', exact: true })).toBeVisible(poll)
  await page.evaluate(() => navigator.clipboard.writeText(''))
  await btn(page, 'Copy Address').click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText()), poll).toBe(childAddress)
  await btn(page, '✕').click()
}
const logRows = page => page.evaluate(async () => {
  const result = await window.sat20wallet_operation_log.getOperationLogs()
  if (result.code !== 0 || !Array.isArray(result.data)) throw new Error('local operation history unavailable')
  return result.data.filter(row => row.kind === 'send_asset_l1').map(row => ({
    id: row.id, status: row.status, txids: row.tx_ids, amounts: row.amounts,
  }))
})

async function verifySend(page, data, point, amount, oldRows) {
  const control = chain(data)
  const before = await control('snapshot')
  assert.deepEqual(before.pending_txids, [], 'do not submit while other L1 transactions are pending')
  const panel = await balance(page, amount)
  await btn(panel, 'Send').click()
  const modal = page.getByRole('dialog')
  await expect(modal.getByRole('heading', { name: 'Send Asset', exact: true })).toBeVisible(poll)
  await btn(modal, 'Normal').click()
  await modal.getByPlaceholder('Enter amount', { exact: true }).fill(String(payment))
  await modal.getByPlaceholder('Enter address', { exact: true }).fill(data.recipient)
  await btn(modal, 'Confirm').click()
  await expect(modal.getByRole('heading', { name: 'Please Confirm', exact: true })).toBeVisible(poll)
  for (const label of [payment + ' sats', data.recipient, 'Bitcoin', 'regtest']) {
    await expect(modal.locator('dl').getByText(label, { exact: true })).toBeVisible(poll)
  }
  // Real PWA signs and broadcasts once; the harness never submits a transaction.
  await btn(modal, 'Confirm').click()
  await expect(modal).toBeHidden(poll)
  let receipt
  await expect.poll(async () => {
    const added = (await logRows(page)).filter(row => !oldRows.some(old => old.id === row.id))
    assert.ok(added.length <= 1 && added[0]?.status !== 'failed', 'PWA send failed or produced duplicate receipts')
    receipt = added[0]
    return receipt?.status === 'succeeded' && receipt.txids?.length === 1 && txidPattern.test(receipt.txids[0])
  }, poll).toBe(true)
  const [txid] = receipt.txids
  await expect.poll(async () => (await control('snapshot')).pending_txids, poll).toEqual([txid])
  const pending = await transaction(data, txid)
  const tx = pending.tx
  assert.ok(tx.ins.length === 1 && tx.ins[0].witness.length > 0 &&
    Buffer.from(tx.ins[0].hash).reverse().toString('hex') === point.txid && tx.ins[0].index === point.vout,
  'signed PWA transaction must spend exactly the expected output')
  assert.equal(tx.outs.length, 2, 'PWA transaction must have one payment and one change output')
  const change = tx.outs.findIndex(out => Buffer.from(out.script).equals(data.childScript))
  const paid = tx.outs.findIndex(out => Buffer.from(out.script).equals(data.paidScript))
  assert.ok(change >= 0 && paid >= 0 && change !== paid)
  const remainder = BigInt(tx.outs[change].value)
  assert.equal(BigInt(tx.outs[paid].value), payment)
  const fee = amount - remainder - payment
  assert.ok(remainder > payment && fee > 0n && fee <= 5000n, 'unexpected balance conservation or Regtest fee')
  const after = await control('confirm-l1', { wait_anchors: false, empty_blocks: 1 })
  assert.equal(after.height, before.height + 1)
  assert.deepEqual(after.pending_txids, [])
  assert.deepEqual(after.confirmed_txids.filter(id => !before.confirmed_txids.includes(id)), [txid])
  await expect.poll(() => inBlock(data, txid, after.height, after.hash), poll).toBe(true)
  const consumed = await spend(data, point)
  assert.ok(consumed.spent === true && consumed.txid === txid && consumed.vin === 0 &&
    consumed.status?.confirmed === true && consumed.status.block_hash === after.hash, 'wrong confirmed outspend')
  assert.equal((await transaction(data, txid)).hex, pending.hex, 'confirmed transaction bytes changed')
  const next = { txid, vout: change }
  assert.equal(await onlyUnspent(data, next), remainder)
  const credited = (await utxos(data, data.recipient)).find(row => row.txid === txid && row.vout === paid)
  assert.ok(credited && saneUtxo(credited) && BigInt(credited.value) === payment,
    'independent recipient never received the exact confirmed spend')
  return { receipt, next, remainder }
}

export async function runFundedRelease({ fixturePath, origin, openContext, bootA, update, releaseIds }) {
  let ports, context, failed = false
  let stage = 'private fixture and endpoint ownership checks'
  try {
    const data = await loadFixture(fixturePath)
    const appOrigin = new URL(origin).origin
    stage = 'lease four compiled loopback ports (no existing listeners)'
    ports = await installPorts(data.bindings, appOrigin, data.wallet.childAddress)
    stage = 'confirm funding on both Electrs and the routed BTC indexer'
    const start = await chain(data)('snapshot')
    assert.deepEqual(start.pending_txids, [])
    await expect.poll(async () => (await (await get(data.esplora, '/blocks/tip/hash')).text()).trim(), poll).toBe(start.hash)
    const initial = await onlyUnspent(data, data.funding)
    assert.ok(initial >= 25000n && initial <= 100000n, 'synthetic funding limit exceeded')
    assert.deepEqual(await utxos(data, data.wallet.rootAddress), [], 'root wallet must be unfunded')
    assert.deepEqual(await utxos(data, data.recipient), [], 'recipient must be fresh')
    const proof = await transaction(data, data.funding.txid)
    const output = proof.tx.outs[data.funding.vout]
    assert.ok(output && Buffer.from(output.script).equals(data.childScript) && BigInt(output.value) === initial)
    const indexerRaw = await json(data.bindings[0].upstream,
      data.bindings[0].prefix + '/btc/rawtx/' + data.funding.txid)
    assert.ok(indexerRaw.code === 0 && typeof indexerRaw.data === 'string' && indexerRaw.data.toLowerCase() === proof.hex, 'browser BTC indexer and Electrs are not on the same funding')
    stage = 'A funded real PWA installation and synthetic wallet import'
    context = await openContext(ports.origins)
    await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: appOrigin })
    let page = await bootA(context)
    assert.deepEqual((await getCatalog(page))?.wallets, [], 'A context is not fresh')
    await page.getByRole('link', { name: 'Import Existing Wallet', exact: true }).click()
    await secret(page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }), data.wallet.mnemonic)
    await secret(page.getByLabel('New Wallet Password', { exact: true }), data.wallet.password)
    await secret(page.getByLabel('Confirm Password', { exact: true }), data.wallet.password)
    await btn(page, 'Import Wallet').click()
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible(poll)
    await identity(page, data.wallet, 0)
    stage = 'A create and select funded child; verify copied address and owned balance query'
    const readsA = ports.childReads()
    await btn(page, 'Account Manager').click()
    await btn(page, 'Create New Account').click()
    const create = page.getByRole('dialog', { name: 'Create New Account', exact: true })
    await create.getByLabel('Name', { exact: true }).fill(name)
    await btn(create, 'Create Account').click()
    const original = await identity(page, data.wallet, 1)
    await balance(page, initial)
    await shownChild(page, data.wallet.childAddress)
    await expect.poll(() => ports.childReads(), poll).toBeGreaterThan(readsA)
    const emptyRows = await logRows(page)
    assert.deepEqual(emptyRows, [], 'fresh child operation history already contains L1 sends')
    stage = 'A user BTC send and exact confirmed change'
    const before = await verifySend(page, data, data.funding, initial, emptyRows)
    stage = 'A confirmed child BTC balance on returning to Bitcoin'
    await settledBalance(page, before.remainder)
    stage = 'same-origin and context SW update with old cache retained until B READY'
    page = await update(page, context)
    assert.equal(page.context(), context)
    assert.equal(new URL(page.url()).origin, appOrigin)
    stage = 'B actual password unlock and selected child, balance and persistent send history'
    const readsB = ports.childReads()
    await expect.poll(() => new URL(page.url()).hash.startsWith('#/unlock'), poll).toBe(true)
    await secret(page.locator('form input[type="password"]'), data.wallet.password)
    await page.locator('form button[type="submit"]').click()
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible(poll)
    // Do not switch to the child to rescue a failed persisted account selection.
    assert.deepEqual(await identity(page, data.wallet, 1), original)
    await balance(page, before.remainder)
    await shownChild(page, data.wallet.childAddress)
    await expect.poll(() => ports.childReads(), poll).toBeGreaterThan(readsB)
    assert.deepEqual(await logRows(page), [before.receipt])
    await go(page, origin, '/wallet/setting/operation-logs')
    await expect(page.getByRole('heading', { name: 'Operation logs', exact: true })).toBeVisible(poll)
    const details = page.locator('details').filter({
      has: page.getByText(before.next.txid, { exact: true }),
    })
    await expect(details).toHaveCount(1)
    await details.locator('summary').click()
    await expect(details.getByText(before.next.txid, { exact: true })).toBeVisible(poll)
    await expect(details.getByText(payment + ' sats', { exact: true })).toBeVisible(poll)
    await expect(details.locator('summary')).toContainText('Succeeded')
    await go(page, origin, '/wallet')
    stage = 'B real user spend of the exact confirmed pre-update child outpoint'
    assert.equal(await onlyUnspent(data, before.next), before.remainder)
    const after = await verifySend(page, data, before.next, before.remainder, [before.receipt])
    stage = 'B confirmed child BTC balance on returning to Bitcoin'
    await settledBalance(page, after.remainder)
    console.log(JSON.stringify({ fundedRelease: { kind: 'same-source A/B release; not old-version migration',
      releaseA: releaseIds[0], releaseB: releaseIds[1], accountIndex: 1,
      beforeUpdateTx: before.next.txid, spentAfterUpdate: before.next,
      afterUpdateTx: after.next.txid, confirmedRecipientSatsPerSend: Number(payment) } }))
  } catch (error) {
    failed = true
    // Playwright diagnostics contain input values or browser text on failure.
    // A stage is enough to localize failures without logging those values.
    throw new Error('funded release failed at: ' + stage + ' (' + (error?.name === 'AssertionError' ? 'assertion' : 'operation') + ')')
  } finally {
    let failures = 0
    try { await context?.close() } catch { failures++ }
    try { await ports?.close() } catch { failures++ }
    if (failures) {
      console.error(JSON.stringify({ event: 'runner-cleanup-errors', count: failures, primary_preserved: failed }))
      if (!failed) throw new Error('funded release owned browser context or loopback close failed')
    }
  }
}

import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { address, networks, script, Transaction } from 'bitcoinjs-lib'

export const runeOpenMintCase = 'Mint PWA: Runes open terms etch and mint confirm on Bitcoin and survive reload'

const poll = { timeout: 120000, intervals: [250, 500, 1000] }
const txidPattern = /^[0-9a-f]{64}$/
const maxAtoms = 4940n
const mintAtoms = 1235n
const divisibility = 2
const matchAsset = (item, ticker) =>
  item?.Name?.Protocol === 'runes' && item.Name.Type === 'f' && item.Name.Ticker === ticker

const atoms = value => {
  assert.match(String(value), /^\d+(?:\.\d{1,2})?$/, 'Rune amount must be an exact decimal')
  const [whole, fraction = ''] = String(value).split('.')
  return BigInt(whole + fraction.padEnd(divisibility, '0'))
}

// Independent narrow Runestone reader: the expected etch/mint have no edicts.
// Decode u128 LEB128 tags from the actual raw Bitcoin transaction, not SDK results.
function runeTags(tx) {
  const outputs = tx.outs.filter(out => out.script[0] === 0x6a && out.script[1] === 0x5d)
  assert.equal(outputs.length, 1, 'expected one Runestone output')
  assert.equal(BigInt(outputs[0].value), 0n)
  const pushes = script.decompile(outputs[0].script)?.slice(2)
  assert.ok(pushes?.length && pushes.every(Buffer.isBuffer), 'Runestone payload must be pushed bytes')
  const values = []
  let value = 0n, shift = 0n
  for (const byte of Buffer.concat(pushes)) {
    assert.ok(shift < 128n && (shift !== 126n || byte < 4), 'Runestone integer exceeds u128')
    value |= BigInt(byte & 0x7f) << shift
    if (byte & 0x80) shift += 7n
    else {
      assert.ok(shift === 0n || byte !== 0, 'Runestone integer was encoded noncanonically')
      values.push(value)
      value = shift = 0n
    }
  }
  assert.equal(shift, 0n, 'incomplete Runestone integer')
  assert.ok(values.length && values.length % 2 === 0)
  const result = new Map()
  for (let i = 0; i < values.length; i += 2) {
    assert.notEqual(values[i], 0n, 'an open etch or mint has no Body edicts')
    result.set(values[i], [...(result.get(values[i]) ?? []), values[i + 1]])
  }
  return result
}

function runeNameData(name) {
  let rune = 0n, spacers = 0n, letters = 0n
  for (const char of name) {
    if (char === '•') spacers |= 1n << (letters - 1n)
    else {
      assert.match(char, /^[A-Z]$/)
      rune = rune * 26n + BigInt(char.charCodeAt(0) - 64)
      letters++
    }
  }
  rune--
  let le = rune
  const commitment = []
  for (; le > 0n; le >>= 8n) commitment.push(Number(le & 0xffn))
  return { rune, spacers, commitment: Buffer.from(commitment) }
}

async function observeEtch(page) {
  return page.evaluateHandle(async () => {
    const sdk = (await import('/utils/sat20.ts')).default
    const original = sdk.DeployRunes_Remote
    const state = { calls: 0, settled: false, failure: '', receipt: null,
      restore: () => { sdk.DeployRunes_Remote = original } }
    const recordError = error => {
      const message = String(error?.message ?? error)
      const known = ['server node is not initialized', 'peer is offline', 'no utxos for fee',
        'no enough utxos for fee', 'same action exist', 'wallet is not created/unlocked']
      state.failure = known.find(item => item === message) ??
        (/not allowed to deploy/.test(message) ? 'Core rejected etching permission' : 'wallet or Core rejected etching')
    }
    sdk.DeployRunes_Remote = async function (...args) {
      state.calls++
      try {
        const response = await original.apply(this, args)
        const [error, result] = response
        if (error) recordError(error)
        else {
          let receipt
          try { receipt = JSON.parse(result?.result) } catch {}
          const validTxid = id => typeof id === 'string' && /^[0-9a-f]{64}$/.test(id)
          if (validTxid(result?.txId) && validTxid(receipt?.commitTxId) && validTxid(receipt?.revealTxId) &&
            /^runes:f:[A-Z•]{1,52}$/.test(receipt?.assetName ?? '')) {
            state.receipt = { fee: result.txId, commit: receipt.commitTxId, reveal: receipt.revealTxId, asset: receipt.assetName }
          } else state.failure = 'Core did not return its fee, commit and reveal identities'
        }
        return response
      } catch (error) {
        recordError(error)
        throw error
      } finally { state.settled = true }
    }
    return state
  })
}

// Keep the original thrown object and expose only fixed test checkpoints.
const runeFailures = new WeakMap()
const unexpectedRuneFailure = Object.freeze({ phase: 'unexpected', assertion: 'unexpected', reason: 'failure' })
export const runeOpenFailure = error => runeFailures.get(error) ?? unexpectedRuneFailure

export async function runRuneOpenMint(args) {
  let phase = 'setup', assertion = 'owned-fixture'
  const mark = (nextPhase, nextAssertion) => { phase = nextPhase; assertion = nextAssertion }
  try {
    return await runeOpenMint(args, mark)
  } catch (error) {
    // A thrown primitive cannot always be a WeakMap key; preserve it too.
    try { runeFailures.set(error, Object.freeze({ phase, assertion, reason: 'failure' })) } catch {}
    throw error
  }
}

async function runeOpenMint({ t, fixture, actor, page, card, field, input, select,
  assertRow, prepareDeploy, visit, indexerJSON, indexerURL, snapshot }, mark) {
  assert.equal(fixture.config.Chain, 'regtest')
  assert.equal(fixture.realBitcoinControl, true)
  const l1URL = new URL(indexerURL(''))
  assert.equal(l1URL.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost', '[::1]'].includes(l1URL.hostname))
  assert.equal(l1URL.pathname, '/btc/regtest/')
  assert.ok(!l1URL.username && !l1URL.password && !l1URL.search && !l1URL.hash)
  const controller = new URL(fixture.control_url)
  const ownerScript = address.toOutputScript(actor.address, networks.regtest)
  const api = async (path, body) => {
    const data = body === undefined ? await indexerJSON(path) : await (async () => {
      const response = await fetch(indexerURL(path), {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
        signal: AbortSignal.timeout(30000), redirect: 'error',
      })
      assert.equal(response.status, 200, `${path}: Bitcoin evidence transport failed`)
      return response.json()
    })()
    assert.equal(data.code, 0, `${path}: L1 indexer rejected the evidence query`)
    return data.data
  }
  const signedTx = async id => {
    const tx = Transaction.fromHex(await api(`btc/rawtx/${id}`))
    assert.equal(tx.getId(), id)
    assert.ok(tx.ins.length && tx.ins.every(input => input.witness.length > 0), 'confirmed Bitcoin inputs must be signed')
    return tx
  }
  const confirm = async (id, blocks, phase, mintConfirmation = false) => {
    if (mintConfirmation) mark('mint-confirm', 'exact-mempool')
    await expect.poll(async () => (await snapshot()).l1.pending_txids, {
      ...poll, message: `real Bitcoin mempool must contain only the ${phase} transaction`,
    }).toEqual([id])
    const before = (await snapshot()).l1
    assert.deepEqual(before.pending_txids, [id])
    if (mintConfirmation) mark('mint-confirm', 'chain-advance')
    const response = await fetch(new URL('/confirm-l1', controller), {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ wait_anchors: false, empty_blocks: blocks }),
      signal: AbortSignal.timeout(120000), redirect: 'error',
    })
    assert.equal(response.status, 200, `${phase}: failed to advance actual Bitcoin Core`)
    const after = (await response.json()).l1
    assert.equal(after.height, before.height + blocks)
    assert.deepEqual(after.confirmed_txids.filter(txid => !before.confirmed_txids.includes(txid)), [id],
      `${phase}: only the already observed original transaction may confirm`)
    if (mintConfirmation) mark('mint-confirm', 'tx-status')
    const statuses = await api('v3/bitcoin/tx/status/batch', { txids: [id] })
    assert.equal(statuses.length, 1)
    const [status] = statuses
    assert.equal(status.txid, id)
    assert.ok(!status.error && status.exists && status.confirmed && !status.in_mempool &&
      status.confirmations >= blocks && txidPattern.test(status.block_hash), `${phase}: missing real block evidence`)
    assert.equal(status.block_height, before.height + 1)
    return status
  }
  const candidates = Array.from({ length: 26 }, (_, i) => `PWA•OPEN•MINT•AA${String.fromCharCode(65 + i)}`)
  let ticker
  for (const name of candidates) {
    const path = encodeURIComponent(`runes:f:${name}`)
    const current = await indexerJSON(`v3/tick/info/${path}`)
    if (current.code === 0) continue
    assert.equal(current.code, -1)
    assert.equal(current.msg, `can't find ticker runes:f:${name}`)
    assert.equal(current.data, null)
    const permission = await indexerJSON(`deploy/${path}`)
    if (permission.code === 0) { ticker = name; break }
    assert.fail('the real indexer will not allow the next unused Rune name')
  }
  assert.ok(ticker, 'no unused Rune name in the bounded test namespace')
  const key = `runes:f:${ticker}`
  const tickerPath = `v3/tick/info/${encodeURIComponent(key)}`
  const carrierPath = `v3/address/asset/${actor.address}/${encodeURIComponent(key)}`
  assert.deepEqual((await snapshot()).l1.pending_txids, [], 'Runes journey requires a quiet shared Bitcoin mempool')
  mark('etch', 'open-terms-etch')
  const deployValues = { 'Max supply': String(maxAtoms), 'Mint limit': String(mintAtoms) }
  const { deploy, button } = await prepareDeploy(page, 'runes', ticker, deployValues)
  await input(deploy, 'Divisibility').fill(String(divisibility))
  await expect(deploy.getByRole('checkbox')).not.toBeChecked()
  const dialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
  const review = async expected => {
    await expect(dialog).toBeVisible()
    for (const [label, value] of Object.entries({
      To: actor.address, Network: 'Bitcoin regtest', 'Fee rate': '2', Protocol: 'runes', Ticker: ticker, ...expected,
    })) await assertRow(dialog, label, value)
  }
  const approve = async () => {
    const confirm = dialog.getByRole('button', { name: 'Confirm', exact: true })
    await expect(confirm).toBeEnabled()
    const start = performance.now()
    await confirm.click()
    await expect(dialog).toBeHidden()
    return start
  }

  const etchObserver = await observeEtch(page)
  let etch, etchSubmitMs
  try {
    await button.click()
    await review({ Purpose: 'Deploy ticker', ...deployValues, Divisibility: String(divisibility), 'Only deployer can mint': 'Disable' })
    assert.deepEqual((await snapshot()).l1.pending_txids, [], 'review alone must not pay the Rune service')
    const started = await approve()
    await expect.poll(async () => {
      const { calls, settled, failure } = await etchObserver.evaluate(({ calls, settled, failure }) => ({ calls, settled, failure }))
      assert.ok(calls <= 1, 'one approval must start only one Rune etching')
      if (failure) throw new Error(failure)
      return calls === 1 && settled
    }, poll).toBe(true)
    etch = await etchObserver.evaluate(state => state.receipt)
    assert.equal(etch.asset, key)
    assert.equal(new Set([etch.fee, etch.commit, etch.reveal]).size, 3)
    await expect(deploy.getByText(`txid: ${etch.fee}`, { exact: true })).toBeVisible()
    etchSubmitMs = Math.round(performance.now() - started)
  } finally {
    await etchObserver.evaluate(state => state.restore())
    await etchObserver.dispose()
  }

  const etchChainStart = performance.now()
  const fee = await confirm(etch.fee, 1, 'Runes service fee')
  const commit = await confirm(etch.commit, 7, 'Rune commit (seven confirmations)')
  const etched = await confirm(etch.reveal, 1, 'Rune reveal')
  assert.ok(commit.block_height > fee.block_height && etched.block_height >= commit.block_height + 7)
  const feeTx = await signedTx(etch.fee)
  assert.ok(feeTx.outs.some(out => out.script[0] === 0x6a && out.script[1] !== 0x5d),
    'the service fee must be a distinct signed action transaction, not the Rune reveal')
  const commitTx = await signedTx(etch.commit)
  const reveal = await signedTx(etch.reveal)
  const name = runeNameData(ticker)
  assert.equal(reveal.ins.length, 1)
  const [spend] = reveal.ins
  assert.equal(Buffer.from(spend.hash).reverse().toString('hex'), commitTx.getId())
  assert.equal(spend.index, 0)
  const taproot = commitTx.outs[spend.index].script
  assert.equal(taproot.length, 34)
  assert.ok(taproot.subarray(0, 2).equals(Buffer.from([0x51, 0x20])))
  const tapscript = script.decompile(spend.witness.at(-2))
  assert.ok(tapscript?.some(chunk => Buffer.isBuffer(chunk) && chunk.equals(name.commitment)),
    'the reveal did not spend the original Rune name commitment')
  const etching = runeTags(reveal)
  assert.deepEqual(etching.get(2n), [3n], 'open terms must set the Etching and Terms flags only')
  assert.deepEqual(etching.get(4n), [name.rune])
  assert.deepEqual(etching.get(3n), [name.spacers])
  assert.deepEqual(etching.get(1n), [BigInt(divisibility)])
  assert.deepEqual(etching.get(8n), [maxAtoms / mintAtoms])
  assert.deepEqual(etching.get(10n), [mintAtoms])
  assert.ok(!etching.has(6n) && !etching.has(20n) && !etching.has(126n), 'the etch must not premine, mint or be a cenotaph')
  // The controller proved the one-block reveal contained exactly one non-coinbase transaction.
  const runeID = `${etched.block_height}:1`
  const tickerIs = async (amount, mints) => {
    const info = await api(tickerPath)
    assert.deepEqual(info.name, { Protocol: 'runes', Type: 'f', Ticker: ticker })
    assert.equal(info.displayname, runeID)
    assert.equal(info.deployTx, etch.reveal)
    assert.equal(info.deployHeight, etched.block_height)
    assert.equal(info.divisibility, divisibility)
    assert.equal(atoms(info.maxSupply), maxAtoms)
    assert.equal(atoms(info.limit), mintAtoms)
    assert.equal(atoms(info.totalMinted), amount)
    assert.equal(info.mintTimes, mints)
  }
  const waitTicker = async amount => expect.poll(async () => {
    const current = await indexerJSON(tickerPath)
    if (current.code === -1 && current.msg === `can't find ticker ${key}` && current.data === null) return null
    assert.equal(current.code, 0, 'real L1 ticker lookup rejected')
    return atoms(current.data.totalMinted)
  }, poll).toBe(amount)
  await waitTicker(0n)
  await tickerIs(0n, 0)
  assert.deepEqual(await api(carrierPath), [], 'etching with open terms must not issue a wallet carrier')
  const etchChainMs = Math.round(performance.now() - etchChainStart)

  mark('mint-submit', 'mint-approval-and-result')
  const mint = card(page, 'Mint Asset')
  await select(page, field(mint, 'Protocol').getByRole('combobox'), 'runes')
  await mint.getByPlaceholder('Ticker name', { exact: true }).fill(ticker)
  await expect(input(mint, 'Amount')).toBeDisabled()
  await mint.getByRole('button', { name: 'Check', exact: true }).click()
  const mintButton = mint.getByRole('button', { name: 'Mint Asset', exact: true })
  await expect(mintButton).toBeEnabled({ timeout: poll.timeout })
  await expect(input(mint, 'Amount')).toHaveValue('12.35')
  await mintButton.click()
  await review({ Purpose: 'Mint asset', Asset: key, Amount: 'Defined by deployment terms' })
  assert.deepEqual((await snapshot()).l1.pending_txids, [], 'review alone must not broadcast a Rune mint')
  const mintStarted = await approve()
  const resultLine = mint.getByText(/^txid: [0-9a-f]{64}$/)
  await expect(resultLine).toBeVisible({ timeout: poll.timeout })
  const mintID = (await resultLine.textContent()).slice('txid: '.length)
  assert.match(mintID, txidPattern)
  assert.ok(![etch.fee, etch.commit, etch.reveal].includes(mintID))
  const mintSubmitMs = Math.round(performance.now() - mintStarted)
  const mintChainStart = performance.now()
  await confirm(mintID, 1, 'Rune mint', true)
  mark('mint-proof', 'signed-tx')
  const mintTx = await signedTx(mintID)
  mark('mint-proof', 'runestone')
  assert.deepEqual(runeTags(mintTx), new Map([[20n, [BigInt(etched.block_height), 1n]]]),
    'mint transaction must name the exact confirmed Rune and neither etch nor redirect it')
  mark('mint-proof', 'owner-output')
  const vout = mintTx.outs.findIndex(out => out.script[0] !== 0x6a)
  assert.ok(vout >= 0)
  assert.ok(mintTx.outs[vout].script.equals(ownerScript))
  assert.equal(BigInt(mintTx.outs[vout].value), 330n)
  const outpoint = `${mintID}:${vout}`

  const balance = rows => rows.filter(item => matchAsset(item, ticker)).reduce((sum, item) => sum + atoms(item.Amount), 0n)
  const confirmedCarrier = async () => {
    const carriers = await api(carrierPath)
    assert.equal(carriers.length, 1)
    assert.equal(carriers[0].Outpoint, outpoint)
    assert.equal(carriers[0].Assets.length, 1)
    assert.equal(carriers[0].Assets[0].Precision, divisibility)
    assert.equal(balance(carriers[0].Assets), mintAtoms)
    const statuses = await api('v3/bitcoin/utxos/status', { outpoints: [outpoint] })
    assert.equal(statuses.length, 1)
    const [current] = statuses
    assert.equal(current.outpoint, outpoint)
    assert.ok(!current.error && current.exists && current.unspent && current.confirmations >= 1)
    assert.equal(BigInt(current.value), 330n)
    assert.equal(current.pk_script, ownerScript.toString('hex'))
    assert.equal(balance(await api(`v3/address/summary/${actor.address}`)), mintAtoms)
  }
  mark('mint-proof', 'indexed-ticker')
  await waitTicker(mintAtoms)
  await tickerIs(mintAtoms, 1)
  mark('mint-proof', 'indexed-carrier')
  await confirmedCarrier()
  const mintChainMs = Math.round(performance.now() - mintChainStart)

  const walletBalance = async () => balance((await t.walletCall(page, 'getAssetSummary', actor.address)).assets)
  const walletUi = async phase => {
    mark(phase, 'wallet-balance')
    await expect.poll(walletBalance, poll).toBe(mintAtoms)
    mark(phase, 'asset-panel')
    await page.getByRole('tab', { name: 'Bitcoin', exact: true }).click()
    const active = page.locator('[role="tabpanel"][data-state="active"]')
    await active.getByRole('button', { name: 'Runes', exact: true }).click()
    const row = active.locator('div.bg-muted.border').filter({ has: page.getByText(ticker, { exact: true }) })
    mark(phase, 'asset-row')
    await expect(row).toBeVisible()
    mark(phase, 'asset-amount')
    await expect(row.locator('div.text-sm.font-semibold').first()).toHaveText('12.35')
  }
  mark('wallet-display', 'wallet-route')
  const entryURL = new URL(page.url())
  const sameWalletDocument = url => url.origin === entryURL.origin && url.pathname === entryURL.pathname &&
    url.search === entryURL.search && !url.username && !url.password
  await visit(page, '/wallet')
  await walletUi('wallet-display')
  mark('no-replay', 'before-snapshot')
  const beforeReload = (await snapshot()).l1
  mark('no-replay', 'before-pending')
  assert.deepEqual(beforeReload.pending_txids, [])
  mark('no-replay', 'wallet-route')
  const walletURL = new URL(page.url())
  const walletPath = walletURL.hash.slice(1)
  // Selecting the Bitcoin tab can add its canonical query to the wallet route.
  assert.ok(sameWalletDocument(walletURL) && (walletPath === '/wallet' || walletPath === '/wallet?tab=l1'),
    'expected the original wallet page and Bitcoin tab before reload')
  mark('reload-unlock', 'reload')
  await page.reload()
  await t.ready(page)
  mark('reload-unlock', 'unlock-route')
  let unlockMode
  await page.waitForURL(url => {
    if (!sameWalletDocument(url)) return false
    // Cold wallet hydration can present Unlock without a saved redirect.
    if (url.hash === '#/unlock') {
      unlockMode = 'bare'
      return true
    }
    if (!url.hash.startsWith('#/unlock?')) return false
    const params = [...new URLSearchParams(url.hash.slice('#/unlock?'.length))]
    if (params.length !== 1 || params[0][0] !== 'redirect' || params[0][1] !== walletPath) return false
    unlockMode = 'redirect'
    return true
  })
  mark('reload-unlock', 'unlock-form')
  const form = page.locator('form').filter({ has: page.getByLabel('Enter Your Password', { exact: true }) })
  try {
    await form.getByLabel('Enter Your Password', { exact: true }).fill(actor.password)
    await form.getByRole('button', { name: 'Unlock', exact: true }).click()
  } catch {
    throw new Error('Runes reload did not submit the wallet password form')
  }
  const returnHref = unlockMode === 'bare' ? new URL('#/wallet', walletURL).href : walletURL.href
  mark('reload-unlock', unlockMode === 'bare' ? 'return-bare-wallet' : 'return-redirect-wallet')
  await page.waitForURL(url => url.href === returnHref)
  mark('reload-unlock', 'wallet-address')
  assert.equal((await t.walletCall(page, 'getWalletAddress', 0)).address, actor.address)
  await walletUi('reload-unlock')
  mark('reload-unlock', 'indexed-carrier')
  await confirmedCarrier()
  mark('reload-unlock', 'indexed-ticker')
  await tickerIs(mintAtoms, 1)
  mark('no-replay', 'after-snapshot')
  const after = (await snapshot()).l1
  assert.deepEqual(after.pending_txids, [])
  mark('no-replay', 'confirmed-set')
  assert.deepEqual(after.confirmed_txids, beforeReload.confirmed_txids, 'reloading must not replay the etch or the mint')
  mark('no-replay', 'broadcast-count')
  assert.deepEqual(after.broadcast_count, beforeReload.broadcast_count, 'reloading must not rebroadcast the etch or the mint')
  return { metrics: { deploy_confirm_to_result_ms: etchSubmitMs, etch_chain_and_index_ms: etchChainMs,
    mint_confirm_to_result_ms: mintSubmitMs, mint_chain_and_index_ms: mintChainMs, rune_id: runeID,
    etch_txid: etch.reveal, mint_outpoint: outpoint, amount: '12.35', ticker,
    fee_txid: etch.fee, commit_txid: etch.commit, reveal_txid: etch.reveal, mint_txid: mintID } }
}

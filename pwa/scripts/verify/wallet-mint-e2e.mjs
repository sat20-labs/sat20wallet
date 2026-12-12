import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { Transaction } from 'bitcoinjs-lib'
import { runeOpenMintCase, runRuneOpenMint } from './wallet-runes-mint-e2e.mjs'

// Reuse the configured L1 indexer. Regtest runs use actual Core-backed queries
// and confirm the original signed commit/reveal package through the existing controller.
export const requiredPwaMintCases = [
  'Mint PWA: ORDX deployment parameters reach review and cancellation preserves funds',
  'Mint PWA: BRC20 ticker length and self-mint parameters reach review without signing',
  'Mint PWA: Runes normalization and deployment terms survive review cancellation',
  'Mint PWA: absent ORDX BRC20 and Runes tickers cannot enter transaction review',
  'Mint PWA: DID validation and available-name review cancel without reserving or spending',
  'Mint PWA: partial and remainder amounts survive rechecks and reach review',
  'Mint PWA: ORDX deploy and mint are signed indexed confirmed and survive reload',
  'Mint PWA: BRC20 deploy and mint are signed indexed confirmed and survive reload',
  'Mint PWA: DID inscription confirms ownership and duplicate registration is rejected',
]

export { runeOpenMintCase }
export const requiredPwaRegtestMintCases = [...requiredPwaMintCases, runeOpenMintCase]

const poll = { timeout: 120000, intervals: [250, 500, 1000] }

export async function runPwaMintCases(t, fixture) {
  const { check, device, ready, unlock, walletCall, accountCall, selectedCases } = t
  const runeOnly = selectedCases?.includes(runeOpenMintCase) === true
  if (runeOnly || fixture.runeOpenWallet !== undefined) {
    assert.ok(runeOnly && selectedCases.length === 1 && fixture.config.Chain === 'regtest' &&
      fixture.realBitcoinControl === true && typeof fixture.runeOpenWallet?.address === 'string' &&
      typeof fixture.basicWallet?.address === 'string' && fixture.runeOpenWallet.address !== fixture.basicWallet.address,
    'the focused Runes case must use its dedicated Regtest wallet, not the provenance wallet')
  }
  const actor = runeOnly ? fixture.runeOpenWallet : fixture.basicWallet
  assert.ok(actor?.mnemonic && actor.password && actor.address)
  assert.ok(['testnet', 'regtest'].includes(fixture.config.Chain))
  const bitcoinLabel = `Bitcoin ${fixture.config.Chain}`
  const observedBroadcasts = Object.create(null)
  const broadcastErrors = []
  const controller = new URL(fixture.control_url)
  assert.equal(controller.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost'].includes(controller.hostname))
  const snapshot = async () => {
    const response = await fetch(new URL('/snapshot', controller), {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
      signal: AbortSignal.timeout(120000),
    })
    const result = await response.json()
    assert.ok(response.ok && !result.error, JSON.stringify(result))
    if (fixture.realBitcoinControl) {
      assert.deepEqual(broadcastErrors, [], 'actual L1 broadcast request observation failed')
      result.l1.broadcast_count = { ...observedBroadcasts }
    }
    return result
  }
  const confirmPendingL1 = async expectedTxIDs => {
    const before = await snapshot()
    assert.deepEqual(before.l1.pending_txids.slice().sort(), expectedTxIDs.slice().sort(),
      'only this inscription commit/reveal package may be confirmed')
    const response = await fetch(new URL('/confirm-l1', controller), {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ wait_anchors: false }), signal: AbortSignal.timeout(120000),
    })
    const result = await response.json()
    assert.ok(response.ok && !result.error, JSON.stringify(result))
    const after = await snapshot()
    assert.deepEqual(after.l1.pending_txids, [])
    for (const txid of expectedTxIDs) assert.ok(after.l1.confirmed_txids.includes(txid), `L1 did not confirm ${txid}`)
    return after
  }
  const observeInscribeCall = async (page, method) => page.evaluate(async method => {
    const sdk = (await import('/utils/sat20.ts')).default
    const original = sdk[method].bind(sdk)
    window.__PWA_MINT_E2E_CALLS__ ||= {}
    sdk[method] = async (...args) => {
      const note = phase => window.__SAT20_E2E_NOTE__?.(method, phase, {
        same_global_instance: sdk === window.sat20,
        same_verify_instance: sdk === window.__SAT20_PWA_VERIFY__?.sat20,
      })
      note('enter')
      try {
        const response = await original(...args)
        const [error, result] = response
        note(error ? 'returned-error' : 'returned')
        window.__PWA_MINT_E2E_CALLS__[method] = { args, error: error?.message || '', result }
        return response
      } catch (error) { note('threw'); throw error }
    }
  }, method)
  const indexerL1 = fixture.config.IndexerL1
  const indexerProxy = String(indexerL1.Proxy || 'testnet').replace(/^\/+|\/+$/g, '')
  const indexerURL = path => `${indexerL1.Scheme}://${indexerL1.Host}/${indexerProxy}/${String(path).replace(/^\/+/, '')}`
  const indexerJSON = async path => {
    const response = await fetch(indexerURL(path))
    assert.equal(response.ok, true, `L1 indexer query ${path} failed with HTTP ${response.status}`)
    return response.json()
  }
  const unusedMintName = async protocol => {
    // An attached regtest retains earlier deployments. Find an unused fixture
    // name without treating transport/indexer errors as proof of absence.
    for (let serial = 0; serial < 100; serial++) {
      const suffix = serial.toString(36).padStart(3, '0')
      const name = protocol === 'did' ? `pwamint${suffix}.sats`
        : protocol === 'brc20' ? `P${suffix.toUpperCase()}` : `PWAMINT${suffix.toUpperCase()}`
      const key = protocol === 'did' ? name : `${protocol}:f:${name.toLowerCase()}`
      const result = await indexerJSON(`${protocol === 'did' ? 'ns/name' : 'v3/tick/info'}/${key}`)
      if (result.code === 0) continue
      assert.equal(result.code, -1)
      assert.equal(result.msg, `can't find ${protocol === 'did' ? 'name' : 'ticker'} ${key}`)
      assert.equal(result.data, null)
      return name
    }
    throw new Error(`No unused ${protocol} mint fixture name in the bounded test range`)
  }
  const rawL1Transaction = async txid => {
    const result = await indexerJSON(`btc/rawtx/${txid}`)
    assert.equal(result.code, 0, result.msg)
    return Transaction.fromHex(result.data)
  }
  const assertSignedCommitReveal = async receipt => {
    assert.match(receipt?.commitTxId || '', /^[0-9a-f]{64}$/)
    assert.match(receipt?.revealTxId || '', /^[0-9a-f]{64}$/)
    assert.equal(receipt.txId, receipt.revealTxId)
    const commit = await rawL1Transaction(receipt.commitTxId)
    const reveal = await rawL1Transaction(receipt.revealTxId)
    assert.equal(commit.getId(), receipt.commitTxId)
    assert.equal(reveal.getId(), receipt.revealTxId)
    assert.ok(commit.ins.length > 0 && commit.ins.every(input => input.witness.length > 0), 'commit transaction is not signed')
    assert.ok(reveal.ins.length > 0 && reveal.ins.every(input => input.witness.length > 0), 'reveal transaction is not signed')
    assert.equal(reveal.ins.length, 1)
    assert.ok(reveal.ins[0].hash.equals(Buffer.from(receipt.commitTxId, 'hex').reverse()), 'reveal does not spend its commit transaction')
    assert.equal(reveal.ins[0].index, 0)
  }
  const visit = async (page, path) => {
    await page.evaluate(path => { location.hash = `#${path}` }, path)
    await expect.poll(() => new URL(page.url()).hash, poll).toBe(`#${path}`)
  }
  const openMint = async page => {
    if (fixture.realBitcoinControl) page.context().on('request', request => {
      const url = new URL(request.url())
      if (request.method() !== 'POST' || !['btc/tx', 'btc/txs', 'v3/bitcoin/tx/broadcast'].some(path => url.href === indexerURL(path))) return
      try {
        const body = request.postDataJSON()
        const raws = body.signedTxsHex ?? body.SignedTxsHex ?? [body.signedTxHex ?? body.SignedTxHex ?? body.raw_tx]
        for (const raw of raws) {
          const txid = Transaction.fromHex(raw).getId()
          observedBroadcasts[txid] = (observedBroadcasts[txid] ?? 0) + 1
        }
      } catch (error) { broadcastErrors.push(error.message) }
    })
    await visit(page, '/import')
    await page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }).fill(actor.mnemonic)
    await page.getByLabel('New Wallet Password', { exact: true }).fill(actor.password)
    await page.getByLabel('Confirm Password', { exact: true }).fill(actor.password)
    await page.getByRole('button', { name: 'Import Wallet', exact: true }).click()
    try { await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible({ timeout: 90000 }) } catch (error) {
      const diagnostic = await page.evaluate(async () => {
        const { snapshotWasmRuntimeDiagnostics } = await import('/utils/wasmRuntimeDiagnostics.ts')
        return { route: location.hash, visibility: document.visibilityState,
          breadcrumbs: snapshotWasmRuntimeDiagnostics(),
          tabs: [...document.querySelectorAll('[role="tab"]')].map(element => element.textContent),
          alerts: [...document.querySelectorAll('[role="alert"]')].map(element => element.textContent),
          importing: document.querySelector('button[type="submit"]')?.disabled }
      }).catch(() => null)
      error.message += `; mint_startup=${JSON.stringify(diagnostic)}`
      throw error
    }
    await expect.poll(() => page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().address), poll).toBe(actor.address)
    // A previous RGB case may have issued assets to this existing fixture
    // identity. Reconcile its carrier locks before taking the no-spend baseline.
    // This direct SDK refresh writes local projection state. A local-only
    // account may write; an activated account needs its verified baseline.
    await expect.poll(async () => {
      const view = await accountCall(page, 'getAccountView')
      return view.state === 'local' || view.state === 'ready' ? 'ready' : view.state
    }, { timeout: 90000 }).toBe('ready')
    await walletCall(page, 'refreshRGB11State')
    await visit(page, '/wallet/tools')
    const tab = page.getByRole('tab', { name: 'Mint', exact: true })
    await tab.click()
    await expect(tab).toHaveAttribute('aria-selected', 'true')
  }
  const logs = page => page.evaluate(async () => {
    const records = await (await import('/utils/operationLog.ts')).getOperationLogs()
    return records.map(record => ({ id: record.id, kind: record.kind, status: record.status }))
      .sort((a, b) => a.id.localeCompare(b.id))
  })
  const clearOperationHistory = async page => {
    await visit(page, '/wallet/setting/operation-logs')
    await expect(page.getByRole('heading', { name: 'Operation logs', exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Delete all', exact: true }).click()
    const confirmation = page.getByRole('alertdialog', { name: 'Delete all', exact: true })
    await expect(confirmation.getByText(
      'Delete all operation logs? This does not delete wallet, channel, contract, or transaction data.',
      { exact: true },
    )).toBeVisible()
    await confirmation.getByRole('button', { name: 'Delete all', exact: true }).click()
    await expect(confirmation).toBeHidden()
    await expect(page.getByRole('button', { name: 'Refresh', exact: true })).toBeEnabled()
  }
  const evidence = async page => ({
    l1: (await snapshot()).l1,
    amount: await walletCall(page, 'getAssetAmount', actor.address, '::'),
    logs: await logs(page),
  })
  const unchanged = async (page, before, checkAmount = true) => {
    const after = await evidence(page)
    assert.deepEqual(after.l1.broadcast_count, before.l1.broadcast_count, 'a cancelled or invalid mint broadcast an L1 transaction')
    assert.deepEqual(after.l1.pending_txids, before.l1.pending_txids)
    assert.deepEqual(after.l1.confirmed_txids.slice().sort(), before.l1.confirmed_txids.slice().sort())
    if (checkAmount) assert.deepEqual(after.amount, before.amount, 'review/cancellation reserved or spent wallet funds')
    assert.deepEqual(after.logs, before.logs, 'review/cancellation started a signing operation')
    await expect(page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })).toBeHidden()
    await expect(page.getByText(/^txid: [0-9a-f]{64}$/)).toHaveCount(0)
  }
  const card = (page, title) => page.getByRole('heading', { name: title, exact: true }).locator('../..')
  const field = (scope, label) => scope.locator('label').filter({ hasText: new RegExp(`^${label}$`) }).locator('..')
  const input = (scope, label) => field(scope, label).locator('input')
  const select = async (page, locator, option) => {
    await locator.click()
    await page.getByRole('option', { name: option, exact: true }).click()
  }
  const assertRow = async (dialog, label, expected) => {
    const values = await dialog.getByText(label, { exact: true }).locator('..').locator('span:last-child').allTextContents()
    assert.ok(values.length, `review omitted ${label}`)
    assert.ok(values.every(value => value.trim() === expected), `${label}: ${JSON.stringify(values)} != ${expected}`)
  }
  const cancelReview = async (page, purpose, details) => {
    const dialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
    await expect(dialog).toBeVisible()
    for (const [label, value] of Object.entries({
      Purpose: purpose, To: actor.address, Asset: 'sats',
      Amount: 'Calculated when the wallet builds the transaction',
      Network: bitcoinLabel, 'Fee rate': '2', ...details,
    })) await assertRow(dialog, label, value)
    await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
    await expect(dialog).toBeHidden()
  }
  const prepareDeploy = async (page, protocol, ticker, values = {}) => {
    const deploy = card(page, 'Deploy ticker')
    await select(page, field(deploy, 'Protocol').getByRole('combobox'), protocol)
    await input(deploy, 'Fee rate').fill('2')
    await deploy.getByPlaceholder('Ticker name', { exact: true }).fill(ticker)
    await input(deploy, 'Max supply').fill(values['Max supply'] ?? '12000')
    await input(deploy, 'Mint limit').fill(values['Mint limit'] ?? '120')
    const button = deploy.getByRole('button', { name: 'Deploy ticker', exact: true })
    await expect(button).toBeDisabled()
    await deploy.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(button).toBeEnabled()
    return { deploy, button }
  }
  if (runeOnly) {
    let runePage
    try {
      return await check(runeOpenMintCase, async () => {
        const page = runePage = await device()
        await openMint(page)
        return runRuneOpenMint({ t, fixture, actor, page, card, field, input, select,
          assertRow, prepareDeploy, visit, indexerJSON, indexerURL, snapshot })
      })
    } finally {
      if (runePage) {
        await runePage.context().unrouteAll({ behavior: 'wait' })
        await runePage.context().close().catch(() => {})
      }
    }
  }


  // Separate contexts keep a failed validation from hiding other independent
  // protocol entries. All failures remain required failures in the report.
  const failures = []
  const run = async (index, fn) => {
    let page
    try {
      await check(requiredPwaMintCases[index], async () => {
        page = await device()
        await openMint(page)
        const before = await evidence(page)
        await fn(page)
        await unchanged(page, before)
      })
    } catch (error) {
      failures.push(error)
      if (t.selectedCases) throw error
    }
    finally {
      if (page) {
        await page.context().unrouteAll({ behavior: 'wait' })
        await page.context().close()
      }
    }
  }

  await run(0, async page => {
    const { deploy, button } = await prepareDeploy(page, 'ordx', 'PWAPREVIEW')
    await select(page, field(deploy, 'Assets per sat').getByRole('combobox'), '10')
    await button.click()
    await cancelReview(page, 'Deploy ticker', {
      Protocol: 'ordx', Ticker: 'PWAPREVIEW', 'Max supply': '12000', 'Mint limit': '120', 'Assets per sat': '10',
    })
    await expect(button).toBeEnabled()
    await deploy.getByPlaceholder('Ticker name', { exact: true }).fill('PWAPREVIEWB')
    await expect(button).toBeDisabled()
  })

  await run(1, async page => {
    const deploy = card(page, 'Deploy ticker')
    await select(page, field(deploy, 'Protocol').getByRole('combobox'), 'brc20')
    await deploy.getByPlaceholder('Ticker name', { exact: true }).fill('ABC')
    await deploy.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(page.getByText('BRC20 tickers must be 4 or 5 characters. 4-character tickers are not self-mint; 5-character tickers are always self-mint', { exact: true })).toBeVisible()
    await expect(deploy.getByRole('button', { name: 'Deploy ticker', exact: true })).toBeDisabled()
    const { button } = await prepareDeploy(page, 'brc20', 'PWAX')
    await input(deploy, 'Decimal').fill('8')
    await expect(deploy.getByRole('checkbox')).toHaveCount(0)
    await button.click()
    await cancelReview(page, 'Deploy ticker', {
      Protocol: 'brc20', Ticker: 'PWAX', 'Max supply': '12000', 'Mint limit': '120', Decimal: '8', 'Only deployer can mint': 'Disable',
    })
    await expect(button).toBeEnabled()
    await deploy.getByPlaceholder('Ticker name', { exact: true }).fill('PWAXY')
    await expect(button).toBeDisabled()
    await expect(deploy.getByRole('checkbox')).toBeChecked()
    await expect(deploy.getByRole('checkbox')).toBeDisabled()
    await deploy.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(button).toBeEnabled()
    await button.click()
    await cancelReview(page, 'Deploy ticker', {
      Protocol: 'brc20', Ticker: 'PWAXY', 'Max supply': '12000', 'Mint limit': '120', Decimal: '8', 'Only deployer can mint': 'Enable',
    })
    await expect(button).toBeEnabled()
  })

  await run(2, async page => {
    const { deploy, button } = await prepareDeploy(page, 'runes', 'pwa.preview')
    await expect(deploy.getByPlaceholder('Ticker name', { exact: true })).toHaveValue('PWA•PREVIEW')
    await input(deploy, 'Divisibility').fill('2')
    await button.click()
    await cancelReview(page, 'Deploy ticker', {
      Protocol: 'runes', Ticker: 'PWA•PREVIEW', 'Max supply': '12000', 'Mint limit': '120', Divisibility: '2', 'Only deployer can mint': 'Disable',
    })
    await expect(button).toBeEnabled()
    await deploy.getByRole('checkbox').check()
    await expect(input(deploy, 'Mint limit')).toHaveCount(0)
    await button.click()
    const dialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByText('Mint limit', { exact: true })).toHaveCount(0)
    await cancelReview(page, 'Deploy ticker', {
      Protocol: 'runes', Ticker: 'PWA•PREVIEW', 'Max supply': '12000', Divisibility: '2', 'Only deployer can mint': 'Enable',
    })
    await expect(button).toBeEnabled()
  })

  await run(3, async page => {
    const mint = card(page, 'Mint Asset')
    for (const protocol of ['ordx', 'brc20', 'runes']) {
      await select(page, field(mint, 'Protocol').getByRole('combobox'), protocol)
      if (protocol === 'runes') {
        await expect(input(mint, 'Amount')).toBeDisabled()
        await expect(mint.getByText('Runes mint amount is defined by the deployment terms.', { exact: true })).toBeVisible()
      } else await input(mint, 'Amount').fill('120')
      await mint.getByPlaceholder('Ticker name', { exact: true }).fill(protocol === 'brc20' ? 'NONE' : 'PWAMISSING')
      // Await removal of the previous error so the next toast cannot satisfy
      // this action's completion assertion before its indexer read finishes.
      const error = page.getByText('Ticker info was not found', { exact: true })
      // Production toasts last 6s, longer than Playwright's default 5s.
      await expect(error).toBeHidden({ timeout: poll.timeout })
      await mint.getByRole('button', { name: 'Check', exact: true }).click()
      await expect(error).toBeVisible()
      await expect(mint.getByRole('button', { name: 'Mint Asset', exact: true })).toBeDisabled()
      await expect(page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })).toBeHidden()
    }
  })

  await run(4, async page => {
    const did = card(page, 'Mint DID')
    const name = did.getByPlaceholder('Enter name', { exact: true })
    const button = did.getByRole('button', { name: 'Mint DID', exact: true })
    await name.fill('invalid/name')
    await did.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(page.getByText('Name must be valid UTF-8 up to 32 bytes, contain one or two dot-separated parts, and contain no punctuation, separators, or control characters', { exact: true })).toBeVisible()
    await expect(button).toBeDisabled()
    await expect(page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })).toBeHidden()
    await input(card(page, 'Deploy ticker'), 'Fee rate').fill('2')
    await name.fill('PwaPreview.sats')
    await did.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(button).toBeEnabled()
    await button.click()
    await cancelReview(page, 'Mint DID', { Name: 'pwapreview.sats' })
    await expect(button).toBeEnabled()
    // Cancellation must not mark the name as pending. Rechecking the same
    // name must still allow another preview without creating an operation.
    await did.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(button).toBeEnabled()
    await button.click()
    await cancelReview(page, 'Mint DID', { Name: 'pwapreview.sats' })
    await expect(button).toBeEnabled()
    await name.fill('pwapreviewother.sats')
    await expect(button).toBeDisabled()
  })

  await run(5, async page => {
    const mint = card(page, 'Mint Asset')
    await select(page, field(mint, 'Protocol').getByRole('combobox'), 'ordx')
    await input(card(page, 'Deploy ticker'), 'Fee rate').fill('2')
    await mint.getByPlaceholder('Ticker name', { exact: true }).fill('PWAMINT')
    for (const amount of ['100', '200']) {
      await input(mint, 'Amount').fill(amount)
      await mint.getByRole('button', { name: 'Check', exact: true }).click()
      await expect(mint.getByRole('button', { name: 'Mint Asset', exact: true })).toBeEnabled()
      await expect(input(mint, 'Amount')).toHaveValue(amount)
      await mint.getByRole('button', { name: 'Mint Asset', exact: true }).click()
      const dialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
      await expect(dialog).toBeVisible()
      await assertRow(dialog, 'Amount', amount)
      await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(input(mint, 'Amount')).toHaveValue(amount)
    }
    await input(mint, 'Amount').fill('201')
    await mint.getByRole('button', { name: 'Check', exact: true }).click()
    await expect(mint.getByRole('button', { name: 'Mint Asset', exact: true })).toBeDisabled()
  })

  let successPage
  try {
    await check(requiredPwaMintCases[6], async () => {
      const ticker = fixture.realBitcoinControl && !fixture.resumeMintOrdxDeploy
        ? await unusedMintName('ordx') : 'PWASUCCESS'
      const amount = '20'
      const asset = `ordx:f:${ticker}`
      const canonicalAsset = `ordx:f:${ticker.toLowerCase()}`
      const page = successPage = await device()
      await openMint(page)
      let deployTx
      if (fixture.resumeMintOrdxDeploy) {
        deployTx = fixture.resumeMintOrdxDeploy
        await assertSignedCommitReveal(deployTx)
        const response = await fetch(indexerURL('v3/bitcoin/tx/status/batch'), {
          method: 'POST', headers: { 'content-type': 'application/json' },
          body: JSON.stringify({ txids: [deployTx.commitTxId, deployTx.revealTxId] }),
        })
        assert.equal(response.ok, true)
        const known = await response.json()
        assert.equal(known.code, 0, known.msg)
        assert.equal(known.data.length, 2)
        assert.ok(known.data.every(tx => tx.exists && tx.confirmed && tx.confirmations >= 1))
        assert.deepEqual((await snapshot()).l1.pending_txids, [], 'resume the original confirmed deployment without deploying again')
      } else {
        await assert.rejects(walletCall(page, 'getTickerInfo', asset), 'fresh ORDX ticker must not exist before deployment')
        const beforeDeploy = await snapshot()
        assert.deepEqual(beforeDeploy.l1.pending_txids, [], 'prior PWA group left L1 transactions pending')

        const { deploy, button } = await prepareDeploy(page, 'ordx', ticker)
        await select(page, field(deploy, 'Assets per sat').getByRole('combobox'), '1')
        await observeInscribeCall(page, 'deployTickerOrdx')
        await button.click()
        const deployDialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
        await expect(deployDialog).toBeVisible()
        await assertRow(deployDialog, 'Protocol', 'ordx')
        await assertRow(deployDialog, 'Ticker', ticker)
        await assertRow(deployDialog, 'Max supply', '12000')
        await assertRow(deployDialog, 'Mint limit', '120')
        await assertRow(deployDialog, 'Assets per sat', '1')
        await deployDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
        await expect(deployDialog).toBeHidden()
        await expect.poll(() => page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.deployTickerOrdx), poll).toBeTruthy()
        const deployReceipt = await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.deployTickerOrdx)
        assert.equal(deployReceipt?.error, '')
        deployTx = deployReceipt?.result
        assert.match(deployTx?.commitTxId || '', /^[0-9a-f]{64}$/)
        assert.match(deployTx?.revealTxId || '', /^[0-9a-f]{64}$/)
        assert.equal(deployTx.txId, deployTx.revealTxId)
        await expect(deploy.getByText(/^txid: [0-9a-f]{64}$/)).toHaveText(`txid: ${deployTx.revealTxId}`)
        await confirmPendingL1([deployTx.commitTxId, deployTx.revealTxId])
      }
      await expect.poll(async () => {
        try { return await walletCall(page, 'getTickerInfo', asset) } catch { return null }
      }, poll).toBeTruthy()
      const indexedTicker = await walletCall(page, 'getTickerInfo', asset)
      const tickerInfo = JSON.parse(indexedTicker.ticker)
      assert.equal(tickerInfo.name.Ticker, ticker.toLowerCase())
      if (fixture.resumeMintOrdxDeploy) assert.equal(tickerInfo.deployTx, deployTx.revealTxId)
      assert.equal(String(tickerInfo.maxSupply), '12000')
      assert.equal(String(tickerInfo.limit), '120')
      assert.equal(Number(tickerInfo.n), 1)
      assert.equal(String(tickerInfo.totalMinted), '0', 'a confirmed deployment must not pre-mint its supply')

      const mint = card(page, 'Mint Asset')
      await select(page, field(mint, 'Protocol').getByRole('combobox'), 'ordx')
      await mint.getByPlaceholder('Ticker name', { exact: true }).fill(ticker)
      await input(mint, 'Amount').fill(amount)
      await mint.getByRole('button', { name: 'Check', exact: true }).click()
      const mintButton = mint.getByRole('button', { name: 'Mint Asset', exact: true })
      await expect(mintButton).toBeEnabled({ timeout: poll.timeout })
      await observeInscribeCall(page, 'mintAssetOrdx')
      await mintButton.click()
      const mintDialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
      await expect(mintDialog).toBeVisible()
      await assertRow(mintDialog, 'Asset', asset)
      await assertRow(mintDialog, 'Amount', amount)
      await mintDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
      await expect(mintDialog).toBeHidden()
      await expect.poll(() => page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.mintAssetOrdx), poll).toBeTruthy()
      const mintReceipt = await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.mintAssetOrdx)
      assert.equal(mintReceipt?.error, '')
      const mintTx = mintReceipt?.result
      assert.match(mintTx?.commitTxId || '', /^[0-9a-f]{64}$/)
      assert.match(mintTx?.revealTxId || '', /^[0-9a-f]{64}$/)
      assert.equal(mintTx.txId, mintTx.revealTxId)
      await expect(mint.getByText(/^txid: [0-9a-f]{64}$/)).toHaveText(`txid: ${mintTx.revealTxId}`)
      const afterMint = await confirmPendingL1([mintTx.commitTxId, mintTx.revealTxId])

      for (const [txid, expectedParent] of [
        [deployTx.commitTxId, null], [deployTx.revealTxId, deployTx.commitTxId],
        [mintTx.commitTxId, null], [mintTx.revealTxId, mintTx.commitTxId],
      ]) {
        const tx = await rawL1Transaction(txid)
        assert.equal(tx.getId(), txid)
        assert.ok(tx.ins.length > 0 && tx.ins.every(input => input.witness.length > 0), `${txid} is not signed`)
        if (expectedParent) {
          assert.equal(tx.ins.length, 1)
          assert.ok(tx.ins[0].hash.equals(Buffer.from(expectedParent, 'hex').reverse()), 'reveal does not spend its commit transaction')
          assert.equal(tx.ins[0].index, 0)
        }
      }
      if (!fixture.resumeMintOrdxDeploy) {
        assert.ok(afterMint.l1.confirmed_txids.includes(deployTx.commitTxId))
        assert.ok(afterMint.l1.confirmed_txids.includes(deployTx.revealTxId))
      }
      assert.ok(afterMint.l1.confirmed_txids.includes(mintTx.commitTxId))
      assert.ok(afterMint.l1.confirmed_txids.includes(mintTx.revealTxId))
      const balance = async () => {
        const value = await walletCall(page, 'getAssetAmount', actor.address, canonicalAsset)
        return BigInt(value.availableAmt) + BigInt(value.lockedAmt)
      }
      await expect.poll(balance, poll).toBe(BigInt(amount))

      await page.reload()
      await ready(page)
      await unlock(page, actor.password)
      await expect.poll(async () => (await walletCall(page, 'getWalletAddress', 0)).address, poll).toBe(actor.address)
      await expect.poll(balance, poll).toBe(BigInt(amount))
      const reloadedTicker = JSON.parse((await walletCall(page, 'getTickerInfo', asset, true)).ticker)
      assert.equal(reloadedTicker.name.Ticker, ticker.toLowerCase())
      assert.equal(String(reloadedTicker.maxSupply), '12000')
      assert.equal(String(reloadedTicker.limit), '120')
      assert.equal(String(reloadedTicker.totalMinted), amount, 'confirmed minted supply must equal the real reveal amount')
    })
  } finally {
    if (successPage) {
      await successPage.context().unrouteAll({ behavior: 'wait' })
      await successPage.context().close().catch(() => {})
    }
  }

  let brc20Page
  try {
    await check(requiredPwaMintCases[7], async () => {
      const ticker = fixture.realBitcoinControl ? await unusedMintName('brc20') : 'PWBX'
      const amount = '20'
      const asset = `brc20:f:${ticker}`
      const canonicalAsset = `brc20:f:${ticker.toLowerCase()}`
      const page = brc20Page = await device()
      await openMint(page)
      await assert.rejects(walletCall(page, 'getTickerInfo', asset), /GetTickerInfo error/i,
        'fresh BRC20 ticker must not exist before deployment')
      assert.deepEqual((await snapshot()).l1.pending_txids, [], 'prior PWA group left L1 transactions pending')

      const { deploy, button } = await prepareDeploy(page, 'brc20', ticker)
      await input(deploy, 'Decimal').fill('0')
      await observeInscribeCall(page, 'deployTickerBrc20')
      await button.click()
      const deployDialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
      await expect(deployDialog).toBeVisible()
      await assertRow(deployDialog, 'Protocol', 'brc20')
      await assertRow(deployDialog, 'Ticker', ticker)
      await assertRow(deployDialog, 'Max supply', '12000')
      await assertRow(deployDialog, 'Mint limit', '120')
      await assertRow(deployDialog, 'Decimal', '0')
      await assertRow(deployDialog, 'Only deployer can mint', 'Disable')
      await deployDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
      await expect(deployDialog).toBeHidden()
      await expect.poll(() => page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.deployTickerBrc20), poll).toBeTruthy()
      const deployTx = (await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.deployTickerBrc20))?.result
      await assertSignedCommitReveal(deployTx)
      await expect(deploy.getByText(/^txid: [0-9a-f]{64}$/)).toHaveText(`txid: ${deployTx.revealTxId}`)
      await confirmPendingL1([deployTx.commitTxId, deployTx.revealTxId])

      const readTicker = async (refreshMint = false) => {
        const response = await walletCall(page, 'getTickerInfo', asset, refreshMint)
        return JSON.parse(response.ticker)
      }
      await expect.poll(async () => {
        try { return await readTicker() } catch { return null }
      }, poll).toBeTruthy()
      const deployedTicker = await readTicker()
      assert.equal(deployedTicker.name.Protocol, 'brc20')
      assert.equal(deployedTicker.name.Ticker, ticker.toLowerCase())
      assert.equal(String(deployedTicker.maxSupply), '12000')
      assert.equal(String(deployedTicker.limit), '120')
      assert.equal(Number(deployedTicker.divisibility || 0), 0)
      assert.equal(Number(deployedTicker.selfmint || 0), 0)
      assert.equal(String(deployedTicker.totalMinted), '0', 'confirmed BRC20 deployment must not pre-mint its supply')

      const mint = card(page, 'Mint Asset')
      await select(page, field(mint, 'Protocol').getByRole('combobox'), 'brc20')
      await mint.getByPlaceholder('Ticker name', { exact: true }).fill(ticker)
      await input(mint, 'Amount').fill(amount)
      await mint.getByRole('button', { name: 'Check', exact: true }).click()
      const mintButton = mint.getByRole('button', { name: 'Mint Asset', exact: true })
      await expect(mintButton).toBeEnabled({ timeout: poll.timeout })
      await observeInscribeCall(page, 'mintAssetBrc20')
      await mintButton.click()
      const mintDialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
      await expect(mintDialog).toBeVisible()
      await assertRow(mintDialog, 'Asset', asset)
      await assertRow(mintDialog, 'Amount', amount)
      await mintDialog.getByRole('button', { name: 'Confirm', exact: true }).click()
      await expect(mintDialog).toBeHidden()
      await expect.poll(() => page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.mintAssetBrc20), poll).toBeTruthy()
      const mintTx = (await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.mintAssetBrc20))?.result
      await assertSignedCommitReveal(mintTx)
      await expect(mint.getByText(/^txid: [0-9a-f]{64}$/)).toHaveText(`txid: ${mintTx.revealTxId}`)
      await confirmPendingL1([mintTx.commitTxId, mintTx.revealTxId])

      const balance = async () => {
        // BRC20 mints credit the address ledger; transferable inscription
        // carriers are created only by a later transfer inscription.
        const value = await walletCall(page, 'getAssetSummary', actor.address)
        return value.assets.filter(item => `${item.Name.Protocol}:${item.Name.Type}:${item.Name.Ticker}` === canonicalAsset)
          .reduce((sum, item) => sum + BigInt(item.Amount), 0n)
      }
      await expect.poll(balance, poll).toBe(BigInt(amount))
      const mintedTicker = await readTicker(true)
      assert.equal(String(mintedTicker.totalMinted), amount, 'confirmed BRC20 supply must reflect the real mint inscription')
      const carriers = await walletCall(page, 'getAssetAmount', actor.address, asset)
      assert.equal(BigInt(carriers.availableAmt) + BigInt(carriers.lockedAmt), 0n,
        'mint must not fabricate a transferable BRC20 inscription')

      await page.reload()
      await ready(page)
      await unlock(page, actor.password)
      await expect.poll(async () => (await walletCall(page, 'getWalletAddress', 0)).address, poll).toBe(actor.address)
      await expect.poll(balance, poll).toBe(BigInt(amount))
      const reloadedTicker = await readTicker()
      assert.equal(reloadedTicker.name.Ticker, ticker.toLowerCase())
      assert.equal(String(reloadedTicker.maxSupply), '12000')
      assert.equal(String(reloadedTicker.limit), '120')
      assert.equal(Number(reloadedTicker.divisibility || 0), 0)
      assert.equal(String(reloadedTicker.totalMinted), amount)
    })
  } finally {
    if (brc20Page) {
      await brc20Page.context().unrouteAll({ behavior: 'wait' })
      await brc20Page.context().close().catch(() => {})
    }
  }

  let didPage
  try {
    await check(requiredPwaMintCases[8], async () => {
      const nameValue = fixture.realBitcoinControl && !fixture.resumeMintDID
        ? await unusedMintName('did') : 'pwafresh.sats'
      const namePath = `ns/name/${encodeURIComponent(nameValue)}`
      const page = didPage = await device()
      await openMint(page)
      let didTx
      if (fixture.resumeMintDID) {
        didTx = fixture.resumeMintDID
        await assertSignedCommitReveal(didTx)
        const response = await fetch(indexerURL('v3/bitcoin/tx/status/batch'), {
          method: 'POST', headers: { 'content-type': 'application/json' },
          body: JSON.stringify({ txids: [didTx.commitTxId, didTx.revealTxId] }),
        })
        assert.equal(response.ok, true)
        const known = await response.json()
        assert.equal(known.code, 0, known.msg)
        assert.equal(known.data.length, 2)
        assert.ok(known.data.every(tx => tx.exists && tx.confirmed && tx.confirmations >= 1))
      } else {
        const absent = await indexerJSON(namePath)
        assert.equal(absent.code, -1)
        assert.equal(absent.msg, `can't find name ${nameValue}`)
        assert.equal(absent.data, null)
        const preexistingNames = await indexerJSON(`ns/address/${actor.address}`)
        assert.equal(preexistingNames.code, 0, preexistingNames.msg)
        const ownerNames = preexistingNames.data?.names
        assert.ok(ownerNames === null || Array.isArray(ownerNames))
        assert.ok(!(ownerNames ?? []).some(item => item.name === nameValue), 'DID name already belongs to an address')
        assert.deepEqual((await snapshot()).l1.pending_txids, [], 'prior PWA group left L1 transactions pending')

        await input(card(page, 'Deploy ticker'), 'Fee rate').fill('2')
        const did = card(page, 'Mint DID')
        const name = did.getByPlaceholder('Enter name', { exact: true })
        const button = did.getByRole('button', { name: 'Mint DID', exact: true })
        await name.fill(nameValue.toUpperCase())
        await did.getByRole('button', { name: 'Check', exact: true }).click()
        await expect(button).toBeEnabled()
        await observeInscribeCall(page, 'inscribeName')
        await button.click()
        const dialog = page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })
        await expect(dialog).toBeVisible()
        for (const [label, value] of Object.entries({
          Purpose: 'Mint DID', To: actor.address, Asset: 'sats',
          Amount: 'Calculated when the wallet builds the transaction',
          Network: bitcoinLabel, 'Fee rate': '2', Name: nameValue,
        })) await assertRow(dialog, label, value)
        await dialog.getByRole('button', { name: 'Confirm', exact: true }).click()
        await expect(dialog).toBeHidden()
        await expect.poll(() => page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.inscribeName), poll).toBeTruthy()
        didTx = (await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.inscribeName))?.result
        await assertSignedCommitReveal(didTx)
        await expect(did.getByText(/^txid: [0-9a-f]{64}$/)).toHaveText(`txid: ${didTx.revealTxId}`)
        // Clearing display history must not forget an already-broadcast DID.
        // Exercise the actual page and confirmation before any block is mined.
        await clearOperationHistory(page)
        const afterClear = await evidence(page)
        assert.deepEqual(afterClear.l1.pending_txids.slice().sort(), [didTx.commitTxId, didTx.revealTxId].sort())
        // The existing observer still forwards to the real SDK; clear only its
        // captured result so any second inscription invocation is detectable.
        await page.evaluate(() => { delete window.__PWA_MINT_E2E_CALLS__.inscribeName })
        await visit(page, '/wallet/tools')
        const pendingMintTab = page.getByRole('tab', { name: 'Mint', exact: true })
        await pendingMintTab.click()
        await expect(pendingMintTab).toHaveAttribute('aria-selected', 'true')
        const pendingDid = card(page, 'Mint DID')
        await pendingDid.getByPlaceholder('Enter name', { exact: true }).fill(nameValue)
        await pendingDid.getByRole('button', { name: 'Check', exact: true }).click()
        const pendingName = await walletCall(page, 'checkDIDName', nameValue)
        assert.equal(pendingName.status, 'submitted', JSON.stringify({
          status: pendingName.status,
          mint_disabled: await pendingDid.getByRole('button', { name: 'Mint DID', exact: true }).isDisabled(),
          did_text: await pendingDid.innerText(),
          logs_after_clear: afterClear.logs,
          pending_transactions: afterClear.l1.pending_txids,
        }))
        await expect(page.getByText('This name was already submitted and is waiting for a confirmed result', { exact: true })).toBeVisible()
        await expect(pendingDid.getByRole('button', { name: 'Mint DID', exact: true })).toBeDisabled()
        assert.ok(afterClear.logs.some(record => record.kind === 'inscribe_name' && record.status === 'pending'),
          'the unconfirmed DID submission guard must survive clearing history')
        assert.equal(await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.inscribeName), undefined,
          'clearing history must not dispatch a second DID inscription')
        // The original DID is already broadcast; indexer reconciliation can
        // move its fee out of available/locked balance during this guard check.
        // Broadcast count, pending/confirmed txids, and operation logs prove
        // that rechecking the submitted name did not submit it a second time.
        await unchanged(page, afterClear, false)
        const confirmed = await confirmPendingL1([didTx.commitTxId, didTx.revealTxId])
        assert.ok(confirmed.l1.confirmed_txids.includes(didTx.revealTxId))
        await clearOperationHistory(page)
        assert.equal((await logs(page)).some(record => record.kind === 'inscribe_name'), false,
          'a confirmed DID operation must remain removable')
      }
      await expect.poll(async () => {
        const response = await indexerJSON(namePath)
        return response.code === 0 ? response : null
      }, poll).toBeTruthy()
      const ownership = await indexerJSON(namePath)
      assert.equal(ownership.code, 0, ownership.msg)
      assert.equal(ownership.data.name, nameValue)
      assert.equal(ownership.data.address, actor.address)
      assert.equal(ownership.data.inscriptionAddress, actor.address)
      assert.equal(ownership.data.inscriptionId, `${didTx.revealTxId}i0`)
      assert.equal(ownership.data.utxo, `${didTx.revealTxId}:0`)
      assert.ok(Number.isSafeInteger(Number(ownership.data.height)) && Number(ownership.data.height) > 0)

      const addressNames = await indexerJSON(`ns/address/${actor.address}`)
      assert.equal(addressNames.code, 0, addressNames.msg)
      assert.ok(addressNames.data.total >= 1)
      assert.ok(addressNames.data.names.some(item => item.name === nameValue
        && item.address === actor.address && item.inscriptionId === `${didTx.revealTxId}i0`),
      'confirmed DID ownership is missing from the address name index')

      await page.reload()
      await ready(page)
      await unlock(page, actor.password)
      await visit(page, '/wallet/tools')
      const mintTab = page.getByRole('tab', { name: 'Mint', exact: true })
      await mintTab.click()
      await expect(mintTab).toHaveAttribute('aria-selected', 'true')
      const afterConfirm = await evidence(page)
      await observeInscribeCall(page, 'inscribeName')
      const reloadedDid = card(page, 'Mint DID')
      const reloadedName = reloadedDid.getByPlaceholder('Enter name', { exact: true })
      const reloadedButton = reloadedDid.getByRole('button', { name: 'Mint DID', exact: true })
      await reloadedName.fill(nameValue)
      await reloadedDid.getByRole('button', { name: 'Check', exact: true }).click()
      await expect(page.getByText('Name already exists', { exact: true })).toBeVisible()
      await expect(reloadedButton).toBeDisabled()
      await expect(page.getByRole('dialog', { name: 'Confirm Transaction', exact: true })).toBeHidden()
      assert.equal(await page.evaluate(() => window.__PWA_MINT_E2E_CALLS__?.inscribeName), undefined,
        'duplicate DID validation must reject before signing')
      await unchanged(page, afterConfirm)
    })
  } finally {
    if (didPage) {
      await didPage.context().unrouteAll({ behavior: 'wait' })
      await didPage.context().close().catch(() => {})
    }
  }


  if (failures.length) throw new AggregateError(failures, 'PWA mint review/cancellation cases failed')
}

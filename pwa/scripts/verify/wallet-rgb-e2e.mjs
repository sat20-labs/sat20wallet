import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { expect } from '@playwright/test'
import { loadEnv } from 'vite'
import { setupAccount } from './account-fixture-e2e.mjs'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

const messages = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = messages.rgb11Transfer
const inv = messages.rgb11Invoice
const pwaRoot = fileURLToPath(new URL('../../', import.meta.url))
const offlineBalanceCase = 'RGB PWA: local NIA balance survives an unavailable public Bitcoin summary'
export const requiredPwaRgbCases = [
  'RGB PWA: NIA manual batch review receipt cancellation and pending resume',
  'RGB PWA: IFA issue and inflation through actual forms',
  'RGB PWA: UDA direct transfer pending status and confirmed receipt',
  offlineBalanceCase,
]
const poll = { timeout: 180000, intervals: [500, 1000, 2000] }

export async function runPwaRgbCases(t, fixture) {
  const network = fixture.config.Chain
  assert.ok(['testnet', 'regtest'].includes(network), `unsupported RGB fixture network: ${network}`)
  const explorerBase = network === 'testnet'
    ? 'https://mempool.space/testnet4'
    : loadEnv('regtest', pwaRoot, 'VITE_').VITE_SAT20_REGTEST_L1_MEMPOOL_URL
  const { walletCall, accountCall, ready, unlock } = t
  const actors = fixture.rgbWallets || { sender: fixture.basicWallet, recipient: fixture.recipient }
  const pages = []
  const button = (scope, name) => scope.getByRole('button', { name, exact: true })
  const dialog = (page, name) => page.getByRole('dialog', { name, exact: true })
  const card = (page, asset) => page.locator(`[data-asset-key=${JSON.stringify(asset.asset)}]`)
  const assetNameKey = name => `${name.Protocol}:${name.Type}:${name.Ticker}`
  const assetDisplay = async (page, key, expectedName) => {
    const info = JSON.parse((await walletCall(page, 'getTickerInfo', key)).ticker)
    assert.equal(assetNameKey(info.name), key, 'RGB ticker info must preserve the canonical asset name')
    assert.equal(info.displayname, expectedName, 'RGB display name must match the normalized ticker and contract suffix')
    return expectedName
  }
  const checkBitcoinReference = async (scope, reference) => {
    await expect(scope.getByText(reference, { exact: true })).toBeVisible()
    const link = scope.getByRole('link', { name: reference, exact: true })
    if (explorerBase) {
      await expect(link).toHaveAttribute('href', `${explorerBase.replace(/\/+$/, '')}/tx/${reference.split(':')[0]}`)
    } else {
      await expect(link).toHaveCount(0)
    }
  }
  const view = page => walletCall(page, 'getRGB11View')
  const observe = async (page, method, action, success = true, api = 'sat20wallet_wasm') => {
    await page.evaluate(({ api, method }) => {
      window.__rgbPageResult = null
      const original = window[api][method]
      window[api][method] = async (...args) => {
        window[api][method] = original
        window.__rgbPageArgs = args
        const result = await original(...args)
        window.__rgbPageResult = result
        return result
      }
    }, { api, method })
    await action()
    await page.waitForFunction(() => window.__rgbPageResult !== null, undefined, { timeout: 180000 })
    const result = await page.evaluate(() => { const result = window.__rgbPageResult; delete window.__rgbPageResult; return result })
    if (success) assert.equal(result.code, 0, `${method}: ${result.msg}`)
    else assert.notEqual(result.code, 0, `${method} must reject invalid input`)
    return result.data
  }
  const fresh = async actor => {
    const page = await t.device(); pages.push(page)
    await page.evaluate(async actor => {
      const store = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const [error] = await store.importWallet(actor.mnemonic, actor.password)
      if (error) throw error
      location.hash = '#/wallet'
    }, actor)
    await waitForAccountWrite(page, accountCall)
    const index = Number(actor.account_index || 0)
    if (index !== 0) {
      await page.evaluate(index => window.__SAT20_PWA_VERIFY__.useWalletStore().switchToAccount(index), index)
      await waitForAccountWrite(page, accountCall)
    }
    assert.equal(await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().address),
      actor.address, 'RGB fixture scope does not match the selected wallet address')
    await button(page, 'RGB').click()
    await expect(button(page, tr.issue)).toBeVisible()
    return page
  }
  const close = async form => { await form.getByRole('button', { name: 'Close', exact: true }).last().click(); await expect(form).not.toBeVisible() }
  const mine = async () => {
    const response = await fetch(new URL('/confirm-l1', fixture.control_url), {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ wait_anchors: false, empty_blocks: 1 }), signal: AbortSignal.timeout(240000),
    })
    assert.equal(response.ok, true)
    assert.equal(Boolean((await response.json()).error), false)
  }
  const refreshed = async page => {
    await walletCall(page, 'refreshRGB11State')
    await page.evaluate(() => window.dispatchEvent(new Event('sat20:wallet-data-updated')))
  }
  const balance = async (page, asset, expected) => {
    await expect.poll(async () => {
      await refreshed(page)
      return (await view(page)).assets.find(item => item.asset === asset.asset)?.available
    }, poll).toBe(expected)
  }
  // A real NIA asset is already saved in the WASM wallet. Remove only the
  // active account's Bitcoin display cache, reload the page (losing JS memory),
  // and make the public address summary unavailable without touching SDK DB.
  const assertOfflineSharedAssetView = async (page, actor, asset, amount) => {
    const summaryURLs = new Set([fixture.config.IndexerL1, fixture.config.SlaveIndexerL1].filter(indexer => indexer?.Host).map(indexer => {
      const base = `${indexer.Scheme}://${indexer.Host}/${String(indexer.Proxy || '').replace(/^\/+|\/+$/g, '')}`.replace(/\/$/, '')
      return `${base}/v3/address/summary/${encodeURIComponent(actor.address)}`
    }))
    assert.ok(summaryURLs.size, 'fixture must supply a public Bitcoin summary endpoint')
    const cacheKey = await page.evaluate(async () => {
      const { useGlobalStore } = await import('/store/global.ts')
      const { assetContextKey } = await import('/lib/assetContext.ts')
      const { address, network, walletId, accountIndex } = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return `local:wallet_asset_snapshot:${assetContextKey({ env: useGlobalStore().env, network, chain: 'btc', walletId, accountIndex, address })}`
    })
    const sharedAmount = () => page.evaluate(async key => {
      const { useL1Store } = await import('/store/l1.ts')
      const row = useL1Store().rgb11List.find(item => item.key === key)
      return row ? String(row.amount) : null
    }, asset.asset)
    await expect.poll(sharedAmount, { timeout: 30000, message: 'issued NIA must be present in the shared online L1 view' }).toBe(amount)
    let requests = 0
    let failures = 0
    let releaseSummary
    const holdSummary = new Promise(resolve => { releaseSummary = resolve })
    const rejectSummary = async route => {
      if (route.request().method() !== 'GET') return route.continue()
      requests++
      await holdSummary
      failures++
      await route.fulfill({
        status: 503,
        headers: { 'Access-Control-Allow-Origin': '*', 'Cache-Control': 'no-store' },
        json: { code: 503, msg: 'test: public Bitcoin address summary unavailable' },
      })
    }
    try {
      await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().lockWallet())
      await page.evaluate(async key => {
        const { Storage } = await import('/lib/storage-adapter.ts')
        await Storage.remove({ key })
        if ((await Storage.get({ key })).value !== null) throw new Error('PWA display cache survived deletion')
      }, cacheKey)
      for (const url of summaryURLs) await page.route(url, rejectSummary)
      await page.reload({ waitUntil: 'domcontentloaded' })
      await ready(page)
      await unlock(page, actor.password)
      await page.evaluate(() => { location.hash = '#/wallet' })
      await expect.poll(() => page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().address)).toBe(actor.address)
      await expect.poll(() => requests, { timeout: 30000, message: 'the exact current-account summary must still be pending' }).toBeGreaterThan(0)
      const bitcoin = page.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
      await button(bitcoin, 'RGB').click()
      const localQuantity = () => page.evaluate(async key => {
        const { useL1Store } = await import('/store/l1.ts')
        const row = useL1Store().rgb11List.find(item => item.key === key)
        if (!row) return null
        return String(Number(row.available_amount ?? row.amount) + Number(row.locked_amount ?? 0))
      }, asset.asset)
      await expect.poll(localQuantity, { timeout: 30000, message: 'SDK local RGB must be visible without waiting for a hanging public request' }).toBe(amount)
      await expect(card(bitcoin, asset)).toBeVisible()
      assert.equal(failures, 0, 'the SDK must supply the local card before the public request finishes')
      const publicBalance = page.getByTestId('wallet-balance-total')
      await expect(publicBalance).toHaveText('—')
      releaseSummary()
      await expect.poll(() => failures, { timeout: 30000, message: 'the same public request must now fail with 503' }).toBeGreaterThan(0)
      await expect.poll(localQuantity).toBe(amount)
      await expect(publicBalance).toHaveText('—')
    } finally {
      releaseSummary()
      for (const url of summaryURLs) await page.unroute(url, rejectSummary)
    }
  }

  const isUtxoLocked = async (page, address, outpoint) => {
    const result = await page.evaluate(([address, outpoint]) =>
      window.sat20wallet_wasm.isUtxoLocked(address, outpoint), [address, outpoint])
    assert.equal(result.code, 0, `isUtxoLocked: ${result.msg}`)
    assert.equal(typeof result.data, 'boolean', 'isUtxoLocked must return a boolean')
    return result.data
  }
  const assertWalletSettingsRelease = async (page, actor, asset, retained) => {
    const initial = await view(page)
    const findLock = asset => initial.locks.find(row => row.chain === 'btc' && row.scope === 'current' &&
      row.assets?.some(item => item.asset === asset.asset))
    const locked = findLock(asset)
    const otherLock = findLock(retained)
    assert.ok(locked, 'the healthy issued RGB carrier must have an actual Settings row')
    assert.ok(otherLock, 'the independent RGB carrier must have an actual Settings row')
    const point = locked.outpoint
    assert.notEqual(point, otherLock.outpoint)
    const assertHoldings = async amount => {
      const state = await view(page)
      const holding = asset => state.assets.find(row => row.asset === asset.asset)
      assert.equal(holding(asset)?.available ?? '0', amount)
      assert.equal(holding(asset)?.pending ?? '0', '0')
      assert.equal(holding(retained)?.available, '100')
      assert.equal(await isUtxoLocked(page, actor.address, otherLock.outpoint), true)
    }
    await observe(page, 'unlockUtxo', async () => {
      await page.evaluate(([address, point]) => window.sat20wallet_wasm.unlockUtxo(address, point), [actor.address, point])
    }, false)
    await page.evaluate(() => { location.hash = '#/wallet/setting/utxo' })
    await page.getByRole('tab', { name: 'RGB', exact: true }).click()
    const row = page.locator(`tr[data-outpoint=${JSON.stringify(point)}]`)
    await expect(row).toBeVisible()
    const release = button(row, messages.utxoManager.reviewRelease)
    let warning
    const clickWithConfirmation = async confirmed => {
      const response = page.waitForEvent('dialog').then(async dialog => {
        warning = dialog.message()
        if (confirmed) await dialog.accept()
        else await dialog.dismiss()
      })
      await Promise.all([response, release.click()])
      assert.ok(warning.includes(point), 'Settings must identify the reviewed physical output')
      assert.ok(warning.includes(messages.utxoManager.releaseRGBRisk), 'Settings must disclose that confirmation removes the RGB holding')
    }
    await clickWithConfirmation(false)
    await expect(row).toBeVisible()
    assert.equal(await isUtxoLocked(page, actor.address, point), true)
    await assertHoldings('100')
    await clickWithConfirmation(true)
    await expect(row).toHaveCount(0)
    assert.equal(await isUtxoLocked(page, actor.address, point), false)
    await assertHoldings('0')
    await page.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().lockWallet())
    await page.reload({ waitUntil: 'domcontentloaded' })
    await ready(page)
    await unlock(page, actor.password)
    assert.equal(await isUtxoLocked(page, actor.address, point), false,
      'cold reopen must not re-enable the same released lock')
    await assertHoldings('0')
  }
  const issue = async (page, kind, ticker, description = '') => {
    await button(page, tr.issue).click()
    const form = dialog(page, tr.issueTitle)
    await form.locator('select').selectOption(kind)
    await form.getByRole('textbox', { name: /^Asset symbol\b/ }).fill(ticker)
    await form.getByRole('textbox', { name: /^Display name\b/ }).fill(`PWA ${kind} acceptance`)
    if (description) await form.getByRole('textbox', { name: tr.details, exact: true }).fill(description)
    await form.locator('input[type=number]').fill(kind === 'UDA' ? '0' : '2')
    if (kind !== 'UDA') await form.getByPlaceholder('1000', { exact: true }).fill('100')
    if (kind === 'IFA') await form.getByPlaceholder('9000', { exact: true }).fill('20')
    const asset = await observe(page, 'issueRGB11Asset', () => button(form, tr.issue).click())
    await expect(form.getByText(asset.contract_id, { exact: true })).toBeVisible()
    const [protocol, type] = asset.asset.split(':')
    assert.match(asset.contract_id ?? '', /^rgb:/)
    const exported = JSON.parse((await walletCall(page, 'exportPublicRGB11Contract', asset.contract_id)).result)
    assert.match(exported.contract_id, /^[0-9a-f]{64}$/)
    const displayName = `${ticker.toLowerCase()}@${exported.contract_id.slice(-4)}`
    const canonicalName = `rgb11:${kind === 'UDA' ? 'o' : 'f'}:${displayName}`
    assert.equal(asset.asset, canonicalName, 'the issued asset name must retain its protocol and type prefix')
    assert.equal(protocol, 'rgb11')
    assert.equal(type, kind === 'UDA' ? 'o' : 'f')
    const pending = page.waitForEvent('download')
    await button(form, tr.downloadContract).click()
    const download = await pending
    await expect(form.getByText(messages.common.fileDownloadStarted.replace('{filename}', download.suggestedFilename()), { exact: true })).toBeVisible()
    const contract = readFileSync(await download.path())
    await close(form)
    await expect(card(page, asset)).toBeVisible()
    return { asset, contract, displayName }
  }
  const importContract = async (page, issued) => {
    await button(page, tr.import).click()
    const form = dialog(page, tr.importTitle)
    await form.locator('textarea').fill('invalid contract')
    await observe(page, 'importRGB11Contract', () => button(form, tr.import).click(), false)
    await expect(form.locator('p.text-red-400')).toBeVisible()
    await form.locator('#rgb11-contract-file').setInputFiles({ name: 'pwa-contract.rgb', mimeType: 'application/octet-stream', buffer: issued.contract })
    const asset = await observe(page, 'importRGB11Contract', () => button(form, tr.import).click())
    assert.equal(asset.contract_id, issued.asset.contract_id)
    await expect(form.getByRole('status').filter({ hasText: tr.imported })).toBeVisible()
    assert.equal(asset.available, '0')
    await close(form)
    await expect(card(page, asset)).toBeVisible()
  }
  const receive = async (page, asset, amount, mode = 'witness', transport = 'manual') => {
    await button(card(page, asset), messages.l1AssetsTabs.receive).click()
    const form = dialog(page, inv.title)
    await form.locator('input').first().fill(amount)
    await form.locator('select:has(option[value="witness"])').selectOption(mode)
    await form.locator('select:has(option[value="manual"])').selectOption(transport)
    if (transport === 'proxy') {
      assert.ok(fixture.rgbProxy, 'the real RGB relay must be provided')
      await expect(form.locator('input').nth(1)).toBeVisible()
      await form.locator('input').nth(1).fill('')
      await observe(page, 'createRGB11Invoice', () => button(form, inv.generate).click(), false)
      await expect(form.getByRole('alert')).toBeVisible()
      await form.locator('input').nth(1).fill(fixture.rgbProxy)
    } else await expect(form.locator('input')).toHaveCount(1)
    const result = await observe(page, 'createRGB11Invoice', () => button(form, inv.generate).click())
    const input = await page.evaluate(() => JSON.parse(window.__rgbPageArgs[0]))
    assert.equal(input.receive_mode, mode)
    assert.equal(input.transport, transport)
    if (transport === 'proxy') assert.equal(input.proxy_endpoint, fixture.rgbProxy)
    assert.equal(result.receive_mode, mode)
    assert.equal(result.transport, transport)
    await expect(form.locator('textarea[readonly]').first()).toHaveValue(result.invoice)
    await close(form)
    return result
  }
  const receivePackage = async (page, asset, request, data, keepOpen = false) => {
    await button(card(page, asset), messages.l1AssetsTabs.receive).click()
    const form = dialog(page, inv.title)
    await form.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
    await expect(form.locator('textarea[readonly]').first()).toHaveValue(request.invoice)
    await expect(form.getByText(inv.validateFilesHelp, { exact: true })).toBeVisible()
    await form.locator('input[type=file]').setInputFiles({ name: 'pwa-transfer.asc', mimeType: 'text/plain', buffer: Buffer.from(data, 'base64') })
    const result = await observe(page, 'prepareRGB11Consignment', () => button(form, tr.prepareReceive).click())
    assert.equal(Boolean(result.receipt), true)
    await expect(form.locator('textarea[readonly]').last()).toHaveValue(result.receipt)
    await expect(form.getByText(inv.shareReceiptHelp, { exact: true })).toBeVisible()
    if (!keepOpen) await close(form)
    return result
  }
  const checkRecipients = async (page, form, prepared, displayName) => {
    for (const [index, recipient] of prepared.recipients.entries()) {
      const row = form.getByRole('listitem').nth(index)
      await expect(row.getByText(recipient.amount.amount, { exact: true })).toBeVisible()
      await assetDisplay(page, recipient.amount.asset, displayName)
      await expect(row.getByText(recipient.amount.asset, { exact: true })).toBeVisible()
      await expect(row.getByText(recipient.destination, { exact: true })).toBeVisible()
    }
  }
  const prepare = async (owner, asset, requests, inflate = false, displayName) => {
    await button(card(owner, asset), inflate ? tr.inflate : tr.invoiceMode).click()
    const form = dialog(owner, inflate ? tr.inflate : tr.sendTitle)
    if (!inflate) {
      const guide = form.getByText(inv.guide.title, { exact: true })
      await guide.click()
      await expect(form.getByText(inv.guide.step3, { exact: true })).toBeVisible()
      await guide.click()
    }
    await form.locator('textarea').fill(requests.map(item => item.invoice).join('\n'))
    const prepared = await observe(owner, inflate ? 'prepareRGB11Inflation' : 'prepareRGB11Transfer', () => button(form, tr.prepare).click())
    await checkRecipients(owner, form, prepared, displayName)
    assert.equal(prepared.needs_receipts, true)
    return { form, prepared }
  }
  const cancel = async (page, form) => {
    await button(form, tr.cancelTransfer).click()
    await expect(form.getByText(tr.taskCancelConfirm, { exact: true })).toBeVisible()
    await button(form, tr.keepTransfer).click()
    await expect(form.getByText(tr.taskCancelConfirm, { exact: true })).toHaveCount(0)
    await button(form, tr.cancelTransfer).click()
    const result = await observe(page, 'cancelRGB11Transfer', () => button(form, tr.confirmCancel).click())
    assert.equal(result.status, 'cancelled')
    assert.equal(result.can_confirm, false)
    await expect(form).not.toBeVisible()
  }
  const manual = async (owner, recipient, asset, amounts, inflate = false, displayName) => {
    const requests = []
    for (const amount of amounts) requests.push(await receive(recipient, asset, amount))
    let { form, prepared } = await prepare(owner, asset, requests, inflate, displayName)
    // Close and continue from the actual pending list. Preparing again would
    // create a different intent and would miss the UI recovery boundary.
    await button(form, tr.close).first().click()
    await expect(form).not.toBeVisible()
    const assets = owner.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
    const snapshot = await observe(owner, 'refreshRGB11State', () => button(assets, messages.common.refresh).click())
    const saved = snapshot.transfers.find(item => item.id === prepared.id)
    assert.ok(saved?.can_confirm && saved.needs_receipts, 'the asset refresh must return the saved manual transfer')
    const pending = owner.locator('div.rounded.border.border-zinc-700').filter({ has: owner.getByText(prepared.id, { exact: true }) })
    await expect(pending.getByText(tr.taskReceiptHint, { exact: true })).toBeVisible()
    await button(pending, tr.retryTask).click()
    form = dialog(owner, tr.sendTitle)
    await form.getByText(tr.transferDetails, { exact: true }).click()
    await expect(form.getByText(prepared.id, { exact: true })).toBeVisible()
    await checkRecipients(owner, form, prepared, displayName)
    const files = await observe(owner, 'exportRGB11Transfer', () => button(form, tr.downloadConsignment).click())
    const receipts = []
    for (const [index, request] of requests.entries()) {
      const file = files.find(item => item.recipient_index === index && item.file.name.endsWith('.asc'))
      assert.ok(file, 'each recipient needs its own consignment')
      receipts.push((await receivePackage(recipient, asset, request, file.file.data, index === requests.length - 1)).receipt)
    }
    const broadcastButton = button(form, inv.confirmAndBroadcast)
    await expect(broadcastButton).toBeDisabled()
    for (const [index, receipt] of receipts.entries()) await form.locator('textarea').nth(index).fill(receipt)
    await form.locator('textarea').first().fill('invalid receipt')
    await observe(owner, 'confirmRGB11Transfer', () => broadcastButton.click(), false)
    await expect(form.getByRole('alert')).toHaveText(tr.summaryMismatch)
    await form.locator('textarea').first().fill(receipts[0])
    const broadcast = await observe(owner, 'confirmRGB11Transfer', () => broadcastButton.click())
    assert.match(broadcast.tx_id, /^[0-9a-f]{64}$/)
    assert.notEqual(broadcast.status, 'completed', 'broadcast is not confirmed receipt')
    await close(form)
    await mine()
    // Keep the last invoice open to verify that the SDK's chain update reaches
    // the dialog without a user action.
    const openReceive = dialog(recipient, inv.title)
    const completed = messages.walletComponents.states_completed
    await expect(openReceive.getByRole('status').filter({ hasText: completed })).toBeVisible({ timeout: poll.timeout })
    await close(openReceive)
    for (const request of requests) {
      await button(card(recipient, asset), messages.l1AssetsTabs.receive).click()
      const receiveForm = dialog(recipient, inv.title)
      await receiveForm.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
      await expect(receiveForm.locator('textarea[readonly]').first()).toHaveValue(request.invoice)
      await expect(receiveForm.getByRole('status').filter({ hasText: completed })).toBeVisible()
      await close(receiveForm)
    }
    return broadcast
  }
  let sender, receiver
  try {
    const selected = t.selectedCases || requiredPwaRgbCases
    if (selected.includes(offlineBalanceCase)) {
      await t.check(offlineBalanceCase, async () => {
        const page = await fresh(actors.sender)
        const issued = await issue(page, 'NIA', 'PWAOFFLN')
        const retained = await issue(page, 'NIA', 'PWAKKEEP')
        await assertOfflineSharedAssetView(page, actors.sender, issued.asset, '100')
        await assertWalletSettingsRelease(page, actors.sender, issued.asset, retained.asset)
      })
      if (selected.every(name => name === offlineBalanceCase)) return
    }
    sender = await fresh(actors.sender); receiver = await fresh(actors.recipient)
    const cases = [async () => {
      const description = 'Issued for the PWA contract import check.'
      const issued = await issue(sender, 'NIA', 'PWANIA', description)
      const details = dialog(sender, messages.rgb11Contract.title)
      const metadata = await observe(sender, 'getTickerInfo', () =>
        button(card(sender, issued.asset), issued.asset.contract_id).click())
      const { genesis_outpoint: outpoint } = JSON.parse(Buffer.from(JSON.parse(metadata.ticker).content, 'base64').toString())
      assert.match(outpoint, /^[0-9a-f]{64}:\d+$/)
      await expect(details.getByText(messages.rgb11Contract.genesisOutput, { exact: true })).toBeVisible()
      await checkBitcoinReference(details, outpoint)
      await expect(details.getByText(description, { exact: true })).toBeVisible()
      await close(details)
      await importContract(receiver, issued)
      await button(card(receiver, issued.asset), issued.asset.contract_id).click()
      const importedDetails = dialog(receiver, messages.rgb11Contract.title)
      await expect(importedDetails.getByText(description, { exact: true })).toBeVisible()
      await close(importedDetails)
      await receive(receiver, issued.asset, '1', 'blind', 'proxy')
      const request = await receive(receiver, issued.asset, '1')
      const other = await issue(sender, 'NIA', 'PWAOTHER')
      const canceled = await prepare(sender, other.asset, [request], false, issued.displayName)
      assert.equal(canceled.prepared.recipients[0].amount.asset, issued.asset.asset)
      await expect(canceled.form.getByText(await assetDisplay(sender, other.asset.asset, other.displayName), { exact: true })).toHaveCount(0)
      await expect(canceled.form.getByText(/PWAOTHER/i)).toHaveCount(0)
      await cancel(sender, canceled.form)
      const sent = await manual(sender, receiver, issued.asset, ['1', '2'], false, issued.displayName)
      await balance(receiver, issued.asset, '3')
      await balance(sender, issued.asset, '97')
      await sender.evaluate(() => { location.hash = '#/wallet/setting/operation-logs' })
      const logRow = sender.locator(`details[data-transfer-id=${JSON.stringify(sent.id)}]`)
      await expect(logRow.locator('summary')).toContainText(messages.walletComponents.states_completed)
      const deleteAll = messages.pwaUi.logs.deleteAll
      await button(sender, deleteAll).click()
      await button(sender.getByRole('alertdialog'), deleteAll).click()
      await expect(logRow).toHaveCount(0)
      await sender.evaluate(() => { location.hash = '#/wallet' })
      await button(sender, 'RGB').click()
      await sender.getByText(tr.completedFiles, { exact: true }).click()
      const archiveRow = sender.locator('div.rounded.border.border-zinc-700').filter({ has: sender.getByText(sent.tx_id, { exact: true }) })
      await button(archiveRow, tr.viewTransfer).click()
      const saved = dialog(sender, tr.sendTitle)
      const files = await observe(sender, 'exportRGB11Transfer', () => button(saved, tr.downloadConsignment).click())
      assert.deepEqual(files.filter(item => item.file.name.endsWith('.rgb') && item.file.data).map(item => item.recipient_index), [0, 1])
      await close(saved)
    }, async () => {
      const issued = await issue(sender, 'IFA', 'PWAIFA')
      await importContract(receiver, issued)
      await manual(sender, receiver, issued.asset, ['10'], true, issued.displayName)
      await balance(receiver, issued.asset, '10')
      await balance(sender, issued.asset, '100')
    }, async () => {
      const pair = fixture.directWallets
      assert.ok(pair, 'Direct needs independent root wallet actors')
      for (const actor of Object.values(pair)) assert.equal(Number(actor.account_index || 0), 0)
      sender = await fresh(pair.sender); receiver = await fresh(pair.recipient)
      for (const [page, actor] of [[sender, pair.sender], [receiver, pair.recipient]]) {
        await setupAccount({ ...t, catalog: async p => (await walletCall(p, 'getWalletCatalog')).wallets }, page, actor.password)
      }
      const issued = await issue(sender, 'UDA', 'PWAUDA')
      await importContract(receiver, issued)
      await button(card(receiver, issued.asset), issued.asset.contract_id).click()
      const uniqueDetails = dialog(receiver, messages.rgb11Contract.title)
      for (const label of [tr.initialSupply, tr.fixedSupply]) {
        await expect(uniqueDetails.getByText(label, { exact: true }).locator('+ dd')).toHaveText('1')
      }
      await close(uniqueDetails)
      await refreshed(receiver) // SDK registers its own Direct receive endpoint.
      const review = messages.assetOperationDialog
      const reviewDirect = async () => {
        await button(card(sender, issued.asset), messages.l1AssetsTabs.send).click()
        const form = sender.getByRole('dialog')
        await form.getByPlaceholder(review.enterAddress, { exact: true }).fill(pair.recipient.address)
        await form.getByPlaceholder(review.enterAmount, { exact: true }).fill('1')
        const preview = await observe(sender, 'previewAssetSend', () => button(form, review.confirm).click())
        assert.ok(preview.previewId && Number(preview.feeSats) > 0)
        const confirmation = dialog(sender, review.pleaseConfirm)
        await expect(confirmation.getByText(pair.recipient.address, { exact: true })).toBeVisible()
        await expect(confirmation.getByText(preview.feeSats + ' sats', { exact: true })).toBeVisible()
        return { confirmation, preview }
      }
      await receiver.context().setOffline(true)
      const before = (await view(sender)).transfers.map(item => item.id)
      const locksBeforeReview = await walletCall(sender, 'getAllLockedUtxo', pair.sender.address)
      const abandoned = await reviewDirect()
      await observe(sender, 'discardAssetSendPreview', () => close(abandoned.confirmation))
      assert.deepEqual((await view(sender)).transfers.map(item => item.id), before, 'review must not save a transfer')
      assert.deepEqual(await walletCall(sender, 'getAllLockedUtxo', pair.sender.address), locksBeforeReview, 'review must not reserve inputs')

      const { confirmation: confirmed, preview } = await reviewDirect()
      let deliveryFailures = 0
      const unavailable = route => { deliveryFailures++; return route.abort('failed') }
      await sender.route('**/message/service', unavailable)
      try {
        await observe(sender, 'sendAssets', () => button(confirmed, review.confirm).click(), false)
        assert.equal(await sender.evaluate(() => window.__rgbPageArgs[4]), preview.previewId)
        assert.ok(deliveryFailures > 0, 'the actual Direct delivery request must hit the outage')
        await expect(sender.getByText(review.sendPending, { exact: true })).toBeVisible()
      } finally { await sender.unroute('**/message/service', unavailable) }
      const prepared = (await view(sender)).transfers.find(item => !before.includes(item.id) &&
        item.recipients.some(recipient => recipient.amount.asset === issued.asset.asset))
      assert.ok(prepared && prepared.status !== 'preview', 'failed delivery must retain the approved candidate')
      assert.equal(prepared.id, preview.previewId.split('/').at(-1), 'the saved send must be the exact candidate the user reviewed')
      assert.equal(prepared.can_cancel, false)
      assert.equal(prepared.can_confirm, true)

      // Continue the original transfer from the log. Do not open a second send.
      const broadcastRoute = '**/v3/bitcoin/tx/broadcast'
      let broadcastRejected = false
      const denyBroadcast = async route => {
        broadcastRejected = true
        await route.fulfill({ status: 503, body: 'Bitcoin broadcast unavailable' })
      }
      await sender.route(broadcastRoute, denyBroadcast)
      await sender.evaluate(() => { location.hash = '#/wallet/setting/operation-logs' })
      const pending = sender.locator(`details[data-transfer-id=${JSON.stringify(prepared.id)}]`)
      await pending.locator('summary').click()
      await button(pending, tr.viewTransfer).click()
      const form = dialog(sender, tr.sendTitle)
      await observe(sender, 'confirmRGB11Transfer', () => button(form, messages.common.confirm).click(), false)
      await expect.poll(() => broadcastRejected, poll).toBe(true)
      const attempted = (await view(sender)).transfers.find(item => item.id === prepared.id)
      assert.equal(attempted?.tx_id, prepared.tx_id, 'retry must continue the original candidate')
      assert.equal(attempted?.status, 'broadcast-attempted')
      assert.equal(attempted?.can_cancel, false)
      assert.equal((await view(receiver)).assets.find(a => a.asset === issued.asset.asset).available, '0')
      await close(form)
      // Do not trigger a retry while the broadcast outage is still active.
      // Inspect the real pending transaction's protection locks. Merely
      // visiting Settings must not release a carrier or fee input.
      const pendingLocks = await walletCall(sender, 'getAllLockedUtxo', pair.sender.address)
      const rgbLocks = Object.entries(pendingLocks).filter(([, raw]) => {
        const lock = JSON.parse(raw)
        return ['rgb', 'pending-rgb'].includes(lock.reason) || lock.reservation_previous_reason === 'rgb'
      })
      assert.ok(rgbLocks.some(([, raw]) => JSON.parse(raw).reason === 'pending-rgb'))
      await sender.evaluate(() => { location.hash = '#/wallet/setting/utxo' })
      await expect(sender.getByRole('tab', { name: 'RGB', exact: true })).toBeVisible()
      await sender.getByRole('tab', { name: 'RGB', exact: true }).click()
      for (const [outpoint] of rgbLocks) {
        await expect(sender.locator(`tr[data-outpoint=${JSON.stringify(outpoint)}]`)).toBeVisible()
      }
      await expect(button(sender, 'Unlock')).toHaveCount(0)
      await expect(sender.getByPlaceholder('Enter UTXO (e.g. txid:vout)', { exact: true })).toHaveCount(0)
      const lockView = await view(sender)
      assert.ok(lockView.locks.some(row => row.scope === 'current' && row.transfer_ids.includes(prepared.id)),
        'pending RGB locks must identify their existing transfer, including its fee inputs')
      await sender.getByRole('tab', { name: 'BTC', exact: true }).click()
      for (const [outpoint] of rgbLocks) await expect(sender.locator(`tr[data-outpoint=${JSON.stringify(outpoint)}]`)).toHaveCount(0)
      assert.deepEqual(await walletCall(sender, 'getAllLockedUtxo', pair.sender.address), pendingLocks,
        'read-only RGB lock inspection changed protection locks')
      await sender.evaluate(() => { location.hash = '#/wallet' })
      await button(sender, 'RGB').click()
      const task = sender.locator('div.rounded.border.border-zinc-700').filter({ has: sender.getByText(prepared.id, { exact: true }) })
      await expect(task).toHaveCount(0)
      await sender.evaluate(() => { location.hash = '#/wallet/setting/operation-logs' })
      const operation = sender.locator(`details[data-transfer-id=${JSON.stringify(prepared.id)}]`)
      await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_broadcast_attempted)
      await operation.locator('summary').click()
      await expect(operation.getByText(prepared.id, { exact: true })).toBeVisible()
      await expect(button(operation, messages.common.confirm)).toHaveCount(0)
      await button(operation, tr.viewTransfer).click()
      const original = dialog(sender, tr.sendTitle)
      await expect(original.getByRole('status')).toHaveText(messages.walletComponents.states_broadcast_attempted)
      await original.getByText(tr.transferDetails, { exact: true }).click()
      await expect(original.getByText(prepared.id, { exact: true })).toBeVisible()
      await close(original)
      await sender.unroute(broadcastRoute, denyBroadcast)
      await refreshed(sender)
      let transfer
      // The sender resumes the already approved transaction while the recipient
      // remains offline. No replacement or extra confirmation is needed.
      await expect.poll(async () => {
        transfer = (await view(sender)).transfers.find(item => item.id === prepared.id)
        return transfer?.status
      }, poll).toBe('pending_chain')
      assert.equal(transfer.tx_id, prepared.tx_id)
      await button(sender, messages.common.refresh).click()
      await expect(operation).toHaveCount(1)
      await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_pending_chain)
      if (await operation.getAttribute('open') === null) await operation.locator('summary').click()
      await expect(operation.getByText(tr.taskChainHint, { exact: true })).toBeVisible()
      await checkBitcoinReference(operation, prepared.tx_id)
      await receiver.context().setOffline(false)
      await expect.poll(async () => {
        const state = await accountCall(receiver, 'getAccountView')
        return state.state === 'ready' && state.modules?.some(module => module.name === 'rgb11' && module.can_write)
      }, { timeout: 90000, message: 'reconnected recipient must regain SDK write qualification' }).toBe(true)
      await refreshed(receiver)
      await mine()
      await expect.poll(async () => {
        await refreshed(sender)
        await button(sender, messages.common.refresh).click()
        return operation.locator('summary').textContent()
      }, poll).toContain(messages.walletComponents.states_completed)
      await balance(receiver, issued.asset, '1'); await balance(sender, issued.asset, '0')
    }]
    for (const [index, run] of cases.entries()) {
      if (t.selectedCases && !t.selectedCases.includes(requiredPwaRgbCases[index])) continue
      await t.check(requiredPwaRgbCases[index], run)
    }
  } catch (error) { await t.preserveBrowserFailureState?.(); throw error }
  finally { for (const page of pages) if (!page.isClosed()) await page.context().close() }
}

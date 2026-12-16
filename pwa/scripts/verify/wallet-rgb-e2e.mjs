import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { expect } from '@playwright/test'
import { Transaction } from 'bitcoinjs-lib'
import { loadEnv } from 'vite'
import { setupAccount } from './account-fixture-e2e.mjs'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

const messages = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const tr = messages.rgb11Transfer
const inv = messages.rgb11Invoice
const pwaRoot = fileURLToPath(new URL('../../', import.meta.url))
const offlineBalanceCase = 'RGB PWA: local NIA balance survives an unavailable public Bitcoin summary'
export const rgbOfficialOutCase = 'RGB PWA: original CLI no-expiry invoice is rejected before a transfer is saved'
export const rgbOfficialAcceptCase = 'RGB PWA: official CLI accepts the confirmed no-expiry invoice transfer'
export const rgbOfficialReturnCase = 'RGB PWA: official CLI returns the NIA it received from the issuing wallet'
export const rgbOfficialBlindCase = 'RGB PWA: clean official CLI no-expiry Blind transfer survives a cold reopen'
import { rgbChildInvoiceCase, runRgbChildInvoice } from './rgb-child-invoice-e2e.mjs'
export const rgbColdCheckpointCase = 'RGB PWA: first Witness receive settles after a same-backup cold reopen with a canonical local checkpoint'
export const rgbColdProbeCases = Object.freeze([
  'RGB PWA: first Witness receive settles after a same-backup cold reopen without a prior checkpoint',
  'RGB PWA: two independently relayed Witness invoices survive one sender cold reopen and each broadcast once',
])

export const rgbScopeCase = 'RGB PWA: NIA Direct between roots keeps the created subaccount separate'
export const rgbPriBackupCase = 'RGB PWA: account backup restores exact RGB holdings and history in a clean browser'
export const rgbOrdinarySendCases = Object.freeze([
  'RGB PWA: ordinary IFA Direct sends 10 and preserves inflation control',
  'RGB PWA: ordinary IFA manual Witness sends 10 and preserves inflation control',
  'RGB PWA: first ordinary UDA Direct sends its single allocation',
  'RGB PWA: first ordinary UDA manual Witness sends its single allocation',
])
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
    if (success === null) return result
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
    const holding = (state, asset) => state.assets.find(row => row.asset === asset.asset)
    const assertHoldings = async (amount, cold = false) => {
      const state = await view(page)
      const released = holding(state, asset)
      const sibling = holding(state, retained)
      assert.equal(released?.available ?? '0', amount)
      assert.equal(released?.pending ?? '0', '0')
      assert.ok(sibling, 'the independent RGB holding must still be visible')
      if (cold) {
        assert.equal(BigInt(sibling.available) + BigInt(sibling.pending), 100n,
          'cold reopen must retain the full independent RGB holding')
      } else {
        assert.equal(sibling.available, '100')
      }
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
    await assertHoldings('0', true)
    let lastView
    try {
      await expect.poll(async () => {
        try {
          const state = await view(page)
          const sibling = holding(state, retained)
          lastView = { available: sibling?.available, pending: sibling?.pending,
            syncing: state.syncing, errorCode: state.error_code }
          return sibling?.available === '100' && sibling.pending === '0'
        } catch (error) {
          lastView = { error: error.message }
          return false
        }
      }, { ...poll, timeout: 30000 }).toBe(true)
    } catch (error) {
      throw new Error(`Independent RGB balance did not settle after cold reopen: ${JSON.stringify(lastView)}`, { cause: error })
    }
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
  const importContract = async (page, issued, normalOnly = false) => {
    await button(page, tr.import).click()
    const form = dialog(page, tr.importTitle)
    if (!normalOnly) {
      await form.locator('textarea').fill('invalid contract')
      await observe(page, 'importRGB11Contract', () => button(form, tr.import).click(), false)
      await expect(form.locator('p.text-red-400')).toBeVisible()
    }
    await form.locator('#rgb11-contract-file').setInputFiles({ name: 'pwa-contract.rgb', mimeType: 'application/octet-stream', buffer: issued.contract })
    const asset = await observe(page, 'importRGB11Contract', () => button(form, tr.import).click())
    assert.equal(asset.contract_id, issued.asset.contract_id)
    await expect(form.getByRole('status').filter({ hasText: tr.imported })).toBeVisible()
    assert.equal(asset.available, '0')
    await close(form)
    await expect(card(page, asset)).toBeVisible()
  }
  const receive = async (page, asset, amount, mode = 'witness', transport = 'manual', normalOnly = false, verifyDefaults = false) => {
    await button(card(page, asset), messages.l1AssetsTabs.receive).click()
    const form = dialog(page, inv.title)
    await form.locator('input').first().fill(amount)
    const modeSelect = form.locator('select:has(option[value="witness"])')
    const transportSelect = form.locator('select:has(option[value="manual"])')
    if (verifyDefaults) {
      await expect(modeSelect).toHaveValue(mode)
      await expect(transportSelect).toHaveValue(transport)
    } else {
      await modeSelect.selectOption(mode)
      await transportSelect.selectOption(transport)
    }
    if (transport === 'proxy') {
      assert.ok(fixture.rgbProxy, 'the real RGB relay must be provided')
      await expect(form.locator('input').nth(1)).toBeVisible()
      if (!normalOnly) {
        await form.locator('input').nth(1).fill('')
        await observe(page, 'createRGB11Invoice', () => button(form, inv.generate).click(), false)
        await expect(form.getByRole('alert')).toBeVisible()
      }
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
  const receiveFile = async (page, asset, request, file, keepOpen = false) => {
    await button(card(page, asset), messages.l1AssetsTabs.receive).click()
    const form = dialog(page, inv.title)
    await form.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
    await expect(form.locator('textarea[readonly]').first()).toHaveValue(request.invoice)
    await expect(form.getByText(inv.validateFilesHelp, { exact: true })).toBeVisible()
    await form.locator('input[type=file]').setInputFiles(file)
    const result = await observe(page, 'prepareRGB11Consignment', () => button(form, tr.prepareReceive).click())
    assert.equal(Boolean(result.receipt), true)
    await expect(form.locator('textarea[readonly]').last()).toHaveValue(result.receipt)
    await expect(form.getByText(inv.shareReceiptHelp, { exact: true })).toBeVisible()
    if (!keepOpen) await close(form)
    return result
  }
  const receivePackage = (page, asset, request, data, keepOpen = false) => receiveFile(page, asset, request, {
    name: 'pwa-transfer.asc', mimeType: 'text/plain', buffer: Buffer.from(data, 'base64'),
  }, keepOpen)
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
  const priorityBackup = async () => {
    const { rgbPriClick, rgbPriImport } = t
    const pair = fixture.rgbPriorityBackup
    assert.ok(fixture.rgbPriority && network === 'regtest' && fixture.realBitcoinControl && pair?.owner && pair?.peer)
    assert.notEqual(pair.owner.address, pair.peer.address)
    const controller = new URL(fixture.control_url)
    assert.ok(controller.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(controller.hostname) &&
      controller.port && !controller.username && !controller.password)
    const ep = fixture.config.IndexerL1
    const base = new URL(ep.Scheme + '://' + ep.Host + '/' + ep.Proxy.replace(/^\/+|\/+$/g, ''))
    assert.ok(base.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(base.hostname) &&
      base.port && !base.username && !base.password)
    const query = async (path, body) => {
      const response = await fetch(new URL(base.pathname + path, base), {
        ...(body === undefined ? {} : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
        redirect: 'error', signal: AbortSignal.timeout(10000),
      })
      assert.ok(response.ok)
      const result = await response.json()
      assert.equal(result.code, 0)
      return result.data
    }
    const observeChain = async (path = 'snapshot') => {
      const response = await fetch(new URL('/' + path, controller), {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(path === 'confirm-l1' ? { wait_anchors: false, empty_blocks: 1 } : {}),
        redirect: 'error', signal: AbortSignal.timeout(240000),
      })
      assert.ok(response.ok)
      const result = await response.json()
      assert.ok(result.l1 && !result.error)
      return result.l1
    }
    const readTx = async txid => {
      const tx = Transaction.fromHex(await query('/btc/rawtx/' + txid))
      assert.equal(tx.getId(), txid)
      return tx
    }
    const outpointStatus = async outpoint => {
      const statuses = await query('/v3/bitcoin/utxos/status', { outpoints: [outpoint] })
      assert.equal(statuses.length, 1)
      assert.equal(statuses[0].outpoint, outpoint)
      return statuses[0]
    }
    const walletAndAssets = async (target) => {
      const panel = target.getByRole('tabpanel', { name: 'Bitcoin', exact: true })
      await target.getByRole('tab', { name: 'Bitcoin', exact: true }).click()
      await button(panel, 'RGB').click()
      return panel
    }
    const imported = async (actor, stage, requireBackedUp = false) => {
      const target = await t.device()
      pages.push(target)
      await rgbPriImport(target, actor, stage, requireBackedUp)
      await walletAndAssets(target)
      return target
    }
    const owner = await imported(pair.owner, 'backup-source-import')
    const peer = await imported(pair.peer, 'backup-partner-import')
    const ownerView = await accountCall(owner, 'getAccountView')
    assert.equal(ownerView.state, 'local', 'the backup owner must have no prior cloud account')
    assert.equal(ownerView.backup_state, 'none')
    const issued = await issue(peer, 'NIA', 'PWAPRBK')
    const { asset } = issued
    // Import a valid contract once, using the original Import form. This is
    // preparation, not a rerun of the existing contract-import verdict.
    await button(owner, tr.import).click()
    const importForm = dialog(owner, tr.importTitle)
    await importForm.locator('#rgb11-contract-file').setInputFiles({ name: 'priority-contract.rgb',
      mimeType: 'application/octet-stream', buffer: issued.contract })
    const initial = await observe(owner, 'importRGB11Contract', () => button(importForm, tr.import).click())
    assert.equal(initial.contract_id, asset.contract_id)
    assert.equal(initial.available, '0')
    await close(importForm)

    // Reuse the normal invoice/consignment helpers to create the two history
    // entries. No cancellation, fake response or SDK business write.
    const exchange = async (source, destination, quantity, phase) => {
      const request = await receive(destination, asset, quantity)
      const { form, prepared } = await prepare(source, asset, [request], false, issued.displayName)
      assert.equal(prepared.recipients.length, 1)
      assert.equal(prepared.recipients[0].amount.amount, quantity)
      const files = await observe(source, 'exportRGB11Transfer', () => button(form, tr.downloadConsignment).click())
      const consignment = files.find(item => item.recipient_index === 0 && item.file.name.endsWith('.asc'))
      assert.ok(consignment, 'one actual recipient consignment is needed')
      const receipt = (await receivePackage(destination, asset, request, consignment.file.data, true)).receipt
      try {
        await form.getByPlaceholder(tr.pasteRecipientSummary, { exact: true }).fill(receipt)
      } catch { throw new Error('The transfer receipt input was not usable') }
      const before = await observeChain()
      assert.deepEqual(before.pending_txids, [], 'do not confirm an unrelated Bitcoin transaction')
      const confirmation = observe(source, 'confirmRGB11Transfer', () =>
        rgbPriClick(button(form, inv.confirmAndBroadcast), phase, () => expect(form.getByRole('status')
          .filter({ hasText: messages.walletComponents.states_pending_chain })).toBeVisible({ timeout: 30000 })))
      const broadcast = await confirmation
      assert.equal(broadcast.id, prepared.id)
      assert.match(broadcast.tx_id, /^[0-9a-f]{64}$/)
      await close(form)
      const started = performance.now()
      await expect.poll(async () => (await observeChain()).pending_txids, poll).toEqual([broadcast.tx_id])
      const confirmed = await observeChain('confirm-l1')
      assert.deepEqual(confirmed.pending_txids, [])
      assert.deepEqual(confirmed.confirmed_txids.filter(txid => !before.confirmed_txids.includes(txid)), [broadcast.tx_id])
      const tx = await readTx(broadcast.tx_id)
      const elapsed = Math.round(performance.now() - started)
      console.log(JSON.stringify({ event: 'rgb-priority-confirmation', phase, txid: broadcast.tx_id, confirmation_ms: elapsed }))
      const receiveForm = dialog(destination, inv.title)
      await expect(receiveForm.getByRole('status').filter({ hasText: messages.walletComponents.states_completed }))
        .toBeVisible({ timeout: poll.timeout })
      await close(receiveForm)
      return { request, broadcast, tx }
    }

    const incoming = await exchange(peer, owner, '30', 'backup-send-to-owner')
    const outgoing = await exchange(owner, peer, '10', 'backup-send-from-owner')
    const expected = { asset: asset.asset, contract: asset.contract_id,
      inflow: { id: incoming.request.id, tx: incoming.broadcast.tx_id, amount: '30', status: 'completed' },
      outflow: { id: outgoing.broadcast.id, tx: outgoing.broadcast.tx_id, amount: '10', status: 'completed' }, available: '20', pending: '0' }
    const business = async target => {
      const state = await view(target)
      const own = state.assets.filter(item => item.asset === asset.asset && item.contract_id === asset.contract_id)
      const receipts = state.receives.filter(item => item.amount.asset === asset.asset)
      const transfers = state.transfers.filter(item => item.recipients.some(row => row.amount.asset === asset.asset))
      if (own.length !== 1 || receipts.length !== 1 || transfers.length !== 1 || transfers[0].recipients.length !== 1) return null
      const [holding] = own, [receipt] = receipts, [transfer] = transfers
      return { asset: holding.asset, contract: holding.contract_id,
        inflow: { id: receipt.id, tx: receipt.tx_id, amount: receipt.amount.amount, status: receipt.status },
        outflow: { id: transfer.id, tx: transfer.tx_id, amount: transfer.recipients[0].amount.amount, status: transfer.status },
        available: holding.available, pending: holding.pending }
    }
    const carrier = async target => {
      const state = await view(target)
      const matching = state.locks.filter(lock => lock.scope === 'current' && lock.chain === 'btc' && lock.reason === 'rgb' &&
        !lock.damaged && !lock.verification_pending && lock.assets?.some(row => row.asset === asset.asset && row.amount === '20'))
      return matching.map(lock => lock.outpoint).sort()
    }
    await expect.poll(() => business(owner), poll).toEqual(expected)
    let beforeCarrier
    await expect.poll(async () => { beforeCarrier = await carrier(owner); return beforeCarrier.length }, poll).toBe(1)
    const point = beforeCarrier[0]
    const [changeTx, changeIndex] = point.split(':')
    assert.equal(changeTx, outgoing.broadcast.tx_id, 'the carrier must be the exact 20-unit change from the prior send')
    assert.match(changeIndex, /^\d+$/)
    const script = outgoing.tx.outs[Number(changeIndex)]?.script.toString('hex')
    assert.equal(script, pair.owner.pk_script)
    const unspent = await outpointStatus(point)
    assert.ok(unspent.exists && unspent.unspent && unspent.confirmations >= 1 && unspent.pk_script === script)

    // Activate the actual account backup only after the newer RGB records
    // are settled. The source never exports/imports its local browser state.
    const ui = messages.accountManagement.ui
    const backupStatus = messages.accountManagement.backupState.backed_up
    const accountPage = owner.locator('a[href="#/wallet/setting/account-management"]').filter({ visible: true })
    await rgbPriClick(accountPage, 'open-backup-settings', () =>
      expect(owner.getByRole('heading', { name: ui.managementTitle, exact: true })).toBeVisible())
    const passwordBox = owner.getByRole('dialog', { name: messages.walletPasswordPrompt.title, exact: true })
    await rgbPriClick(button(owner, ui.startBackupSetup), 'start-backup-setup', () => expect(passwordBox).toBeVisible())
    try { await passwordBox.locator('input[type=password]').fill(pair.owner.password) }
    catch { throw new Error('The existing backup password dialog was not usable') }
    const enable = button(owner, ui.enableBackup)
    await rgbPriClick(passwordBox.locator('button[type=submit]'), 'confirm-backup-password', () => expect(enable).toBeEnabled({ timeout: 30000 }))
    const status = owner.getByText(ui.backupStatusLabel, { exact: true }).locator('+ dd')
    await rgbPriClick(enable, 'enable-backup', () => expect(status).toHaveText(backupStatus, { timeout: poll.timeout }))
    let saved
    await expect.poll(async () => {
      saved = await accountCall(owner, 'getAccountView')
      return saved.state === 'ready' && saved.backup_state === 'backed_up' && saved.active
    }, poll).toBe(true)
    assert.ok(saved.account_id, 'the original backup must have an authenticated root account')
    assert.equal(saved.locator, '', 'restore through the original root phrase, not a recovery file')
    await expect(owner.getByText(ui.rootRestoreHint, { exact: true })).toBeVisible()
    await expect.poll(() => business(owner), poll).toEqual(expected)
    await owner.context().close()

    const restored = await imported(pair.owner, 'restore-empty-browser', true)
    assert.notEqual(restored.context(), peer.context())
    await expect.poll(async () => {
      const recovered = await accountCall(restored, 'getAccountView')
      return { id: recovered.account_id, backedUp: recovered.backup_state, state: recovered.state, active: recovered.active }
    }, poll).toEqual({ id: saved.account_id, backedUp: 'backed_up', state: 'ready', active: true })
    await expect.poll(() => business(restored), poll).toEqual(expected)
    await expect.poll(() => carrier(restored), poll).toEqual([point])
    await expect(card(restored, asset)).toBeVisible()
    const available = tr.availableAmount.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    await expect(card(restored, asset).getByText(new RegExp(`^${available}: 20(?:\\.0+)?$`))).toBeVisible()
    await button(card(restored, asset), messages.l1AssetsTabs.receive).click()
    const receiveForm = dialog(restored, inv.title)
    await receiveForm.locator('select:has(option[value=' + JSON.stringify(incoming.request.id) + '])').selectOption(incoming.request.id)
    await expect(receiveForm.getByRole('status').filter({ hasText: messages.walletComponents.states_completed })).toBeVisible()
    await close(receiveForm)

    // The cold browser must actually sign and send from that one restored
    // carrier. Another output with the same ticker is not sufficient.
    const spend = await exchange(restored, peer, '5', 'spend-restored-carrier')
    const inputs = spend.tx.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index)
    assert.ok(inputs.includes(point), 'on-chain spend did not use the precise recovered output')
    assert.equal((await outpointStatus(point)).unspent, false)
    const holding = async target => {
      const item = (await view(target)).assets.find(item => item.asset === asset.asset && item.contract_id === asset.contract_id)
      return [item?.available, item?.pending]
    }
    await expect.poll(() => holding(restored), poll).toEqual(['15', '0'])
    await expect.poll(() => holding(peer), poll).toEqual(['85', '0'])
    return { metrics: { asset: asset.asset, contract_id: asset.contract_id, received: incoming.broadcast.tx_id,
      sent: outgoing.broadcast.tx_id, recovered_carrier: point, spent: spend.broadcast.tx_id,
      recovered: '20', final_owner: '15', final_peer: '85' } }
  }

  const ordinarySends = async () => {
    assert.ok(network === 'regtest' && fixture.rgbOrdinarySend === true && fixture.realBitcoinControl === true)
    assert.deepEqual(t.selectedCases, rgbOrdinarySendCases)
    const { rgbProxyEvidence: { ownedURL, chainSnapshot, localAssetLocks } } = await import('./rgb-proxy-invoice-e2e.mjs')
    const core = ownedURL(fixture.control_url, ['http:'])
    const electrs = ownedURL(fixture.rgbOrdinaryEsplora, ['http:'])
    assert.equal(core.pathname, '/')
    assert.equal(electrs.pathname, '/')
    assert.notEqual(core.origin, electrs.origin)
    const endpoints = new Set([fixture.config.IndexerL1, fixture.config.SlaveIndexerL1].filter(item => item?.Host)
      .map(({ Scheme, Host, Proxy }) => {
        assert.equal(String(Proxy).replace(/^\/+|\/+$/g, ''), 'btc/regtest')
        return ownedURL(Scheme + '://' + Host + '/btc/regtest/v3/bitcoin/tx/broadcast', ['http:']).href
      }))
    assert.ok(endpoints.size > 0)
    const txPattern = /^[0-9a-f]{64}$/
    const pointPattern = /^[0-9a-f]{64}:(0|[1-9][0-9]*)$/
    const get = path => fetch(new URL(path, electrs), { redirect: 'error', signal: AbortSignal.timeout(15_000) })
    const json = async path => {
      const reply = await get(path)
      assert.ok(reply.ok, 'owned Electrs evidence read failed')
      return reply.json()
    }
    const outspend = point => {
      assert.match(point, pointPattern)
      const [txid, vout] = point.split(':')
      return json('/tx/' + txid + '/outspend/' + vout)
    }
    const checkUnspent = async (point, script) => {
      assert.match(point, pointPattern)
      const [txid, vout] = point.split(':')
      const tx = await json('/tx/' + txid)
      const output = tx.vout[Number(vout)]
      assert.ok(tx.txid === txid && tx.status.confirmed === true &&
        output?.scriptpubkey === script && Number.isSafeInteger(output.value) && output.value > 0)
      assert.equal((await outspend(point)).spent, false)
    }
    const holding = (state, asset) => state.assets.find(row => row.asset === asset.asset && row.contract_id === asset.contract_id)
    const amounts = (state, asset) => {
      const row = holding(state, asset)
      return [row?.available ?? '0', row?.pending ?? '0']
    }
    const healthy = row => row.reason === 'rgb' && !row.damaged && !row.verification_pending
    const exactCarrier = (state, asset, amount) => {
      assert.equal(state.lock_scope.network, 'regtest')
      assert.equal(state.lock_scope.account_index, 0)
      const rows = localAssetLocks(state, asset).filter(healthy)
      assert.equal(rows.length, 1, 'expected one healthy RGB carrier in the original account')
      assert.ok(rows[0].assets.some(item => item.asset === asset.asset && item.amount === amount))
      assert.match(rows[0].outpoint, pointPattern)
      return rows[0].outpoint
    }
    const noCredit = async (page, asset, request) => {
      const state = await view(page)
      assert.equal(amounts(state, asset)[0], '0', 'validation and delivery must not credit spendable RGB before confirmation')
      if (request) assert.ok(state.receives.some(row => row.id === request.id && row.status !== 'completed'))
    }
    const jobs = [
      { pair: 'directWallets', kind: 'IFA', ticker: 'PWAIFD', amount: '10', change: '90' },
      { pair: 'rgbWallets', kind: 'IFA', ticker: 'PWAIFW', amount: '10', change: '90' },
      { pair: 'directWallets', kind: 'UDA', ticker: 'PWAUDD', amount: '1', change: '0' },
      { pair: 'rgbWallets', kind: 'UDA', ticker: 'PWAUDW', amount: '1', change: '0' },
    ]
    const actors = [fixture.directWallets, fixture.rgbWallets].flatMap(pair => [pair?.sender, pair?.recipient])
    assert.ok(actors.every(actor => actor?.address && /^bcrt1p[0-9a-z]+$/.test(actor.address) &&
      /^5120[0-9a-f]{64}$/.test(actor.pk_script) && Number(actor.account_index || 0) === 0))
    assert.equal(new Set(actors.map(actor => actor.address)).size, 4, 'the two lanes require four independently funded roots')

    const sessions = new Map()
    const open = async key => {
      if (sessions.has(key)) return sessions.get(key)
      const pair = fixture[key]
      const from = await fresh(pair.sender)
      const to = await fresh(pair.recipient)
      if (key === 'directWallets') {
        // Direct uses the original active-account mailbox registration.
        for (const [page, actor] of [[from, pair.sender], [to, pair.recipient]]) {
          await setupAccount(t, page, actor.password)
        }
        await refreshed(to)
      }
      const submitted = []
      const expected = []
      let unreadable = false
      const watch = request => {
        if (request.method() !== 'POST' || !endpoints.has(request.url())) return
        try {
          const body = request.postData()
          assert.ok(body && body.length <= (8 << 20))
          const { raw_tx: rawTx } = JSON.parse(body)
          assert.ok(typeof rawTx === 'string' && rawTx.length % 2 === 0 && /^[0-9a-f]+$/i.test(rawTx))
          submitted.push(Transaction.fromHex(rawTx).getId())
        } catch { unreadable = true }
      }
      const contexts = [from.context(), to.context()]
      for (const context of contexts) context.on('request', watch)
      const checkPosts = () => {
        assert.equal(unreadable, false, 'the actual Bitcoin broadcast request must be readable')
        assert.deepEqual(submitted, expected, 'each original transaction must be posted exactly once')
      }
      const session = { pair, from, to, expected, checkPosts,
        stop: () => contexts.forEach(context => context.off('request', watch)) }
      sessions.set(key, session)
      return session
    }

    const confirmClick = async (page, method, confirm, feedback) => {
      await expect(confirm).toBeEnabled()
      let started, firstFeedback
      const result = await observe(page, method, async () => {
        started = performance.now()
        await Promise.all([confirm.click(), feedback().then(() => { firstFeedback = performance.now() })])
      }, null)
      return { result, started, firstFeedback }
    }
    const operation = async (page, id, txid) => {
      await button(page.getByRole('navigation'), messages.navigation.setting).click()
      await button(page, messages.pwaUi.settings.logs).click()
      const row = page.locator('details[data-transfer-id=' + JSON.stringify(id) + ']')
      await expect(row).toHaveCount(1, { timeout: poll.timeout })
      await row.locator('summary').click()
      await expect(row.locator('summary')).toContainText(messages.walletComponents.states_completed, { timeout: poll.timeout })
      await checkBitcoinReference(row, txid)
      await button(page.getByRole('navigation'), messages.navigation.home).click()
      await button(page, 'RGB').click()
    }
    const seenContracts = new Set(), seenTransactions = new Set()
    try {
      for (const [index, job] of jobs.entries()) {
        await t.check(rgbOrdinarySendCases[index], async () => {
          const session = await open(job.pair)
          const { from, to, pair, expected, checkPosts } = session
          const { kind, ticker, amount, change } = job
          const direct = job.pair === 'directWallets'
          t.markOrdinaryPhase('asset-setup')
          const issued = await issue(from, kind, ticker)
          const { asset } = issued
          assert.equal(asset.kind, kind)
          assert.ok(!seenContracts.has(asset.contract_id), 'each leaf must issue its own contract')
          seenContracts.add(asset.contract_id)
          await importContract(to, issued, true)
          const fromBefore = await view(from)
          assert.deepEqual(amounts(fromBefore, asset), [kind === 'IFA' ? '100' : '1', '0'])
          assert.deepEqual(amounts(await view(to), asset), ['0', '0'])
          assert.ok(!fromBefore.transfers.some(row => row.recipients.some(recipient => recipient.amount.asset === asset.asset)))
          const source = exactCarrier(fromBefore, asset, kind === 'IFA' ? '100' : '1')
          await checkUnspent(source, pair.sender.pk_script)
          let right, control
          if (kind === 'IFA') {
            control = { asset: asset.asset.replace(/^rgb11:f:/, 'rgb11:control:') }
            assert.notEqual(control.asset, asset.asset)
            right = exactCarrier(fromBefore, control, '20')
            assert.notEqual(right, source)
            assert.equal(holding(fromBefore, asset).can_inflate, true)
            await checkUnspent(right, pair.sender.pk_script)
          }
          const before = await chainSnapshot(core)
          assert.deepEqual(before.pending_txids, [], 'each leaf must start with an idle owned Bitcoin mempool')
          await expect.poll(async () => {
            const response = await get('/blocks/tip/hash')
            return response.ok ? (await response.text()).trim() : ''
          }, poll).toBe(before.hash)
          checkPosts()

          let request, receiptPoint, id, txid, start, feedback, actionable, destination
          if (direct) {
            t.markOrdinaryPhase('direct-preview')
            const review = messages.assetOperationDialog
            const confirmDialog = dialog(from, review.pleaseConfirm)
            await button(card(from, asset), messages.l1AssetsTabs.send).click()
            const form = from.getByRole('dialog')
            destination = pair.recipient.address
            await form.getByPlaceholder(review.enterAddress, { exact: true }).fill(destination)
            await form.getByPlaceholder(review.enterAmount, { exact: true }).fill(amount)
            const preview = await observe(from, 'previewAssetSend', () => button(form, review.confirm).click())
            assert.ok(preview.previewId && Number(preview.feeSats) > 0)
            await expect(confirmDialog.getByText(destination, { exact: true })).toBeVisible()
            await expect(confirmDialog.getByText(review.amount, { exact: true }).locator('+ dd')).toHaveText(new RegExp('^' + amount + '(?:\\s+.+)?$'))
            await expect(confirmDialog.getByText(preview.feeSats + ' sats', { exact: true })).toBeVisible()
            checkPosts()
            await noCredit(to, asset)
            const confirm = button(confirmDialog, review.confirm)
            t.markOrdinaryPhase('broadcast')
            const measured = await confirmClick(from, 'sendAssets', confirm, () => Promise.any([
              expect(confirm).toBeDisabled({ timeout: poll.timeout }),
              expect(confirmDialog).toBeHidden({ timeout: poll.timeout }),
            ]))
            start = measured.started; feedback = measured.firstFeedback
            const submitted = measured.result
            assert.ok(submitted.code === 0 || submitted.data?.code === 'ASSET_SEND_PENDING', 'original Direct submit failed')
            assert.ok(await from.evaluate(({ destination, asset, amount, preview }) => {
              const args = window.__rgbPageArgs
              return args[0] === destination && args[1] === asset && args[2] === amount && args[4] === preview
            }, { destination, asset: asset.asset, amount, preview: preview.previewId }))
            await expect(confirmDialog).toBeHidden()
            await expect(button(from.getByRole('tabpanel', { name: 'Bitcoin', exact: true }), messages.common.refresh)).toBeEnabled()
            actionable = performance.now()
            id = preview.previewId.split('/').at(-1)
            let pending
            await expect.poll(async () => {
              pending = (await view(from)).transfers.find(row => row.id === id)
              return pending?.status
            }, poll).toBe('pending_chain')
            txid = pending.tx_id
            if (submitted.code === 0) assert.equal(submitted.data.txId, txid)
          } else {
            t.markOrdinaryPhase('invoice-validation')
            request = await receive(to, asset, amount, 'witness', 'manual', true, true)
            assert.ok(request.invoice && request.status === 'waiting' && request.amount.asset === asset.asset &&
              request.amount.amount === amount)
            destination = request.invoice
            const { form, prepared } = await prepare(from, asset, [request], false, issued.displayName)
            id = prepared.id
            txid = prepared.tx_id
            assert.match(txid, txPattern)
            assert.ok(prepared.recipients.length === 1 && prepared.recipients[0].destination === request.invoice)
            const files = await observe(from, 'exportRGB11Transfer', () => button(form, tr.downloadConsignment).click())
            const packages = files.filter(item => item.recipient_index === 0 && item.file.name.endsWith('.asc') && item.file.data)
            assert.equal(packages.length, 1)
            const received = await receivePackage(to, asset, request, packages[0].file.data, true)
            assert.ok(received.id === request.id && received.invoice === request.invoice &&
              received.tx_id === txid && received.status === 'awaiting_confirmation' && received.receipt)
            const receipt = JSON.parse(received.receipt)
            assert.ok(receipt.stage === 'validated-awaiting-broadcast' && receipt.contract_id === asset.contract_id &&
              receipt.witness_txid === txid && receipt.invoice_hash === createHash('sha256').update(request.invoice).digest('hex') &&
              receipt.amount_raw === (BigInt(amount) * 10n ** BigInt(asset.precision)).toString())
            receiptPoint = receipt.recipient_outpoint
            assert.match(receiptPoint, pointPattern)
            assert.ok(receiptPoint.startsWith(txid + ':'))
            checkPosts()
            assert.deepEqual(await chainSnapshot(core), before, 'receipt validation must leave the original mempool unchanged')
            await noCredit(to, asset, request)

            const confirm = button(form, inv.confirmAndBroadcast)
            await expect(confirm).toBeDisabled()
            await form.getByPlaceholder(tr.pasteRecipientSummary, { exact: true }).fill(received.receipt)
            const pendingStatus = form.getByRole('status').filter({ hasText: messages.walletComponents.states_pending_chain })
            t.markOrdinaryPhase('broadcast')
            const measured = await confirmClick(from, 'confirmRGB11Transfer', confirm, () => Promise.any([
              expect(confirm).toBeDisabled({ timeout: poll.timeout }),
              expect(pendingStatus).toBeVisible({ timeout: poll.timeout }),
            ]))
            start = measured.started; feedback = measured.firstFeedback
            assert.equal(measured.result.code, 0, 'the original receipt must confirm the ordinary send')
            const sent = measured.result.data
            assert.ok(sent.id === id && sent.tx_id === txid && sent.status === 'pending_chain')
            await expect(pendingStatus).toBeVisible({ timeout: poll.timeout })
            await expect(form.getByRole('button', { name: 'Close', exact: true }).last()).toBeEnabled()
            actionable = performance.now()
            await close(form)
          }
          assert.match(txid, txPattern)
          assert.ok(!seenTransactions.has(txid))
          seenTransactions.add(txid)
          expected.push(txid)
          t.markOrdinaryPhase('chain-confirmation')
          await expect.poll(async () => (await chainSnapshot(core)).pending_txids, poll).toEqual([txid])
          const pending = await chainSnapshot(core)
          assert.equal(pending.hash, before.hash)
          assert.ok(!pending.confirmed_txids.includes(txid))
          checkPosts()
          await noCredit(to, asset, request)

          const mining = performance.now()
          const mined = await chainSnapshot(core, '/confirm-l1')
          assert.equal(mined.height, before.height + 1)
          assert.deepEqual(mined.pending_txids, [])
          assert.deepEqual(mined.confirmed_txids.filter(value => !before.confirmed_txids.includes(value)), [txid])
          await expect.poll(async () => {
            const response = await get('/tx/' + txid + '/status')
            if (!response.ok) return false
            const status = await response.json()
            return status.confirmed === true && status.block_height === mined.height && status.block_hash === mined.hash
          }, poll).toBe(true)
          const confirmation = performance.now()
          const raw = await get('/tx/' + txid + '/hex')
          assert.ok(raw.ok)
          const tx = Transaction.fromHex((await raw.text()).trim())
          assert.equal(tx.getId(), txid)
          assert.ok(tx.ins.every(input => input.witness.length > 0))
          const inputs = tx.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index)
          const vin = inputs.indexOf(source)
          assert.ok(vin >= 0 && inputs.lastIndexOf(source) === vin)
          const spent = await outspend(source)
          assert.ok(spent.spent === true && spent.txid === txid && spent.vin === vin &&
            spent.status.confirmed === true && spent.status.block_hash === mined.hash)

          t.markOrdinaryPhase('settlement')
          await balance(from, asset, change)
          await balance(to, asset, amount)
          const a = await view(from), b = await view(to)
          assert.deepEqual(amounts(a, asset), [change, '0'])
          assert.deepEqual(amounts(b, asset), [amount, '0'])
          const credited = exactCarrier(b, asset, amount)
          assert.ok(credited.startsWith(txid + ':'))
          const output = tx.outs[Number(credited.split(':')[1])]
          assert.ok(output?.value > 0)
          if (direct) assert.equal(output.script.toString('hex'), pair.recipient.pk_script)
          else assert.equal(credited, receiptPoint, 'the receiver must hold the precise output in its own validated receipt')
          await checkUnspent(credited, output.script.toString('hex'))

          if (change !== '0') {
            const changePoint = exactCarrier(a, asset, change)
            assert.ok(changePoint.startsWith(txid + ':') && changePoint !== credited)
            assert.equal(tx.outs[Number(changePoint.split(':')[1])]?.script.toString('hex'), pair.sender.pk_script)
            await checkUnspent(changePoint, pair.sender.pk_script)
            assert.equal(exactCarrier(a, control, '20'), right)
            assert.equal(holding(a, asset).can_inflate, true)
            assert.equal(holding(b, asset).can_inflate, false)
            assert.equal(localAssetLocks(b, control).length, 0)
            await checkUnspent(right, pair.sender.pk_script)
          } else {
            assert.equal(localAssetLocks(a, asset).filter(healthy).length, 0)
          }
          for (const state of [a, b]) {
            assert.ok(!state.locks.some(lock => lock.reason === 'pending-rgb' &&
              (lock.outpoint === source || lock.outpoint.startsWith(txid + ':') || lock.transfer_ids.includes(id))),
            'the completed send must release pending locks')
          }
          for (const [page, actor] of [[from, pair.sender], [to, pair.recipient]]) {
            const locks = await walletCall(page, 'getAllLockedUtxo', actor.address)
            assert.ok(!Object.hasOwn(locks, source), 'the spent RGB source must have no remaining wallet lock')
          }
          const senderCard = card(from, asset)
          const senderAmount = senderCard.getByText(tr.availableAmount + ': ' + change, { exact: true })
          if (kind === 'IFA') {
            await expect(senderAmount).toBeVisible()
          } else {
            await expect(button(from, tr.issue)).toBeVisible()
            await expect.poll(async () => (await senderCard.count()) === 0 || await senderAmount.isVisible(), poll).toBe(true)
          }
          t.markOrdinaryPhase('history')
          const history = a.transfers.filter(row => row.id === id || row.tx_id === txid ||
            row.recipients.some(recipient => recipient.amount.asset === asset.asset))
          assert.equal(history.length, 1)
          const [send] = history
          assert.deepEqual([send.id, send.tx_id, send.status], [id, txid, 'completed'])
          assert.ok(send.recipients.length === 1 && send.recipients[0].destination === destination)
          assert.deepEqual(send.recipients.map(({ amount }) => [amount.asset, amount.amount]), [[asset.asset, amount]])
          if (request) {
            const receives = b.receives.filter(row => row.id === request.id || row.tx_id === txid || row.amount.asset === asset.asset)
            assert.equal(receives.length, 1)
            const [receive] = receives
            assert.ok(receive.id === request.id && receive.tx_id === txid && receive.invoice === request.invoice && receive.status === 'completed')
            const receiveForm = dialog(to, inv.title)
            await expect(receiveForm.getByRole('status').filter({ hasText: messages.walletComponents.states_completed }))
              .toBeVisible({ timeout: poll.timeout })
            await close(receiveForm)
          }
          await expect(card(to, asset).getByText(tr.availableAmount + ': ' + amount, { exact: true })).toBeVisible()
          await operation(from, id, txid)
          checkPosts()
          const final = await chainSnapshot(core)
          assert.deepEqual(final.pending_txids, [])
          assert.deepEqual(final.confirmed_txids.filter(value => !before.confirmed_txids.includes(value)), [txid])
          return { metrics: { txid, recipient_outpoint: credited, sender_available: change, recipient_available: amount,
            broadcast_count: 1, core_electrs_same_block: true,
            submit_first_feedback_ms: Math.round(feedback - start), submit_ui_actionable_ms: Math.round(actionable - start),
            chain_confirmation_ms: Math.round(confirmation - mining),
            ...(right ? { sender_control: '20', recipient_control: '0' } : {}) } }
        })
      }
      assert.equal(seenContracts.size, rgbOrdinarySendCases.length)
      assert.equal(seenTransactions.size, rgbOrdinarySendCases.length)
      for (const { checkPosts } of sessions.values()) checkPosts()
    } finally {
      for (const { stop } of sessions.values()) stop()
    }
  }
  let sender, receiver
  try {
    if (fixture.rgbOrdinarySend) {
      await ordinarySends()
      return
    }
    const selected = t.selectedCases || requiredPwaRgbCases
    if (t.rgbColdProbe) {
      const withCheckpoint = fixture.rgbColdCheckpoint === true
      const permitted = withCheckpoint ? [rgbColdCheckpointCase] : rgbColdProbeCases
      assert.ok(fixture.rgbColdProbe === true && fixture.realBitcoinControl === true && network === 'regtest' &&
        selected.length === 1 && permitted.includes(selected[0]) && !t.accountProxy,
      'cold probe requires exactly one selected leaf in the dedicated owned fixture')
      const [name] = selected
      if (name === rgbColdProbeCases[0] || name === rgbColdCheckpointCase) {
        const { rgbFirstReceiveCase, rgbCheckpointReceiveCase, runRgbFirstReceive } = await import('./rgb-first-receive-e2e.mjs')
        assert.equal(name, withCheckpoint ? rgbCheckpointReceiveCase : rgbFirstReceiveCase)
        await t.check(name, async () => {
          const result = await runRgbFirstReceive({ t, fixture, issue, importContract, receive, prepare, observe, receivePackage, withCheckpoint })
          const preimages = withCheckpoint ? ['prior_checkpoint_canonical', 'reopen_checkpoint_canonical'] : ['no_prior_checkpoint']
          assert.ok([...preimages, 'same_backup_at_reopen', 'original_confirmed', 'original_carrier',
            'checkpoint', 'write', 'available'].every(key => result?.metrics?.[key] === true),
          'first Witness receive did not attest its exact completion')
          return result
        })
      } else {
        const { rgbTwoRelayedCase, runRgbTwoRelayed, RgbTwoRelayedResult } = await import('./rgb-proxy-two-relayed-e2e.mjs')
        assert.equal(name, rgbTwoRelayedCase)
        await t.check(name, async () => {
          const pair = fixture.rgbProxyWallets[0]
          const open = async (actor, role) => {
            const page = await t.device()
            pages.push(page)
            await t.rgbPriImport(page, actor, `rgb-cold-proxy-${role}`)
            await setupAccount(t, page, actor.password)
            return { page, password: actor.password }
          }
          try {
            const result = await runRgbTwoRelayed(
              { sender: await open(pair.sender, 'sender'), receiver: await open(pair.receiver, 'receiver') }, fixture,
              { button, card, dialog, close, issue, importContract, receive, observe, view, device: t.device,
                waitForWrite: page => waitForAccountWrite(page, accountCall),
                accountView: page => accountCall(page, 'getAccountView') })
            assert.equal(result?.outcome, 'two-originals-confirmed-once')
            return { metrics: result }
          } catch (error) {
            if (typeof RgbTwoRelayedResult === 'function' && error instanceof RgbTwoRelayedResult &&
              ['NOT_HIT', 'INVALID', 'FAIL'].includes(error.status)) {
              throw Object.assign(new Error('Cold Relay Probe Result'), { coldRelayStatus: error.status, coldRelayReason: error.reason })
            }
            throw error
          }
        })
      }
      return
    }
    if (t.accountProxy) {
      const { rgbAccountSyncCase, rgbProxyInvoiceCases, rgbBlindColdCase, rgbBlindPreparedCase, rgbWitnessBatchCase, rgbBlindAssetCase, runRgbAccountSync, runRgbProxyInvoice } = t.accountProxy
      assert.equal(selected.length, 1)
      const [name] = selected
      if (t.rgbManualCold) {
        await t.check(name, () => t.accountProxy.runRgbManualCold(name, t, fixture,
          { button, card, dialog, close, issue, importContract, receive, prepare, receivePackage, observe, view }))
      } else if (name === rgbAccountSyncCase) {
        await t.check(name, () => runRgbAccountSync({ t, fixture, issue, importContract, receive, prepare, observe, receivePackage }))
      } else {
        const index = rgbProxyInvoiceCases.indexOf(name)
        assert.ok(index >= 0 || [rgbBlindColdCase, rgbBlindPreparedCase, rgbWitnessBatchCase, rgbBlindAssetCase].includes(name),
          'unknown RGB Proxy Invoice case')
        await t.check(name, async () => {
          const run = async (leaf, pair, isolated = false) => {
            assert.ok(pair?.sender && pair.receiver)
            const own = []
            const originalOwner = !isolated && rgbProxyInvoiceCases.includes(leaf)
            const open = async (actor, role) => {
              const page = await t.device()
              if (originalOwner) pages.push(page)
              else own.push(page.context())
              await t.rgbPriImport(page, actor, `rgb-proxy-${role}`)
              await setupAccount(t, page, actor.password)
              return { page, password: actor.password }
            }
            try {
              const result = await runRgbProxyInvoice(leaf, {
                sender: await open(pair.sender, 'sender'), receiver: await open(pair.receiver, 'receiver'),
                ...(leaf === rgbWitnessBatchCase ? { secondReceiver: await open(pair.secondReceiver, 'second-receiver') } : {}),
                ...(isolated ? { alternateReceiver: await open(pair.alternateReceiver, 'alternate-receiver') } : {}),
              }, originalOwner ? fixture : { ...fixture, rgbProxyWallets: [pair, { receiver: pair.secondReceiver }] },
              { button, card, dialog, close, issue, importContract, receive, observe, view, device: t.device,
                accountView: page => accountCall(page, 'getAccountView'), walletCatalog: page => walletCall(page, 'getWalletCatalog'),
                waitForWrite: page => waitForAccountWrite(page, accountCall) })
              return result
            } finally {
              await Promise.all(own.map(context => context.close()))
            }
          }
          if (name === rgbBlindAssetCase) {
            const selections = [
              [rgbBlindPreparedCase, 'isolation-prepared'],
              [rgbBlindColdCase, 'isolation-relayed'],
              [rgbWitnessBatchCase, 'isolation-batch'],
            ]
            const isolationPhases = selections.map(([, key]) => ({ phase: key, status: 'not-run' }))
            let priorFailure
            for (const [index, [leaf, key]] of selections.entries()) {
              const phase = isolationPhases[index]
              try {
                const result = await run(leaf, fixture.rgbBlindWallets?.[key], true)
                assert.ok(result.outcome === 'other-confirmed-original-held' && result.otherAssetSettledWhileOriginalHeld)
                phase.status = 'pass'
              } catch (error) {
                const reason = error?.message
                if (reason === 'PROXY_OTHER_CONFIRMED_ASSET_READ_ONLY') {
                  phase.status = 'fail'
                  priorFailure ??= reason
                  // These actors are independent, but do not start another
                  // case if a genuinely quiet owned chain cannot be proven.
                  let quiet = false
                  try {
                    const tip = await t.accountProxy.rgbProxyEvidence.chainSnapshot(fixture.control_url)
                    quiet = tip.pending_txids.length === 0
                  } catch {}
                  if (quiet) continue
                } else {
                  phase.status = reason === 'BLIND_COLD_NOT_HIT' ? 'not-hit' : 'invalid'
                  priorFailure ??= reason === 'BLIND_COLD_NOT_HIT' ? reason : 'PROXY_ISOLATION_PHASE_UNVERIFIED'
                }
                break
              }
            }
            if (priorFailure) throw Object.assign(new Error(priorFailure), { isolationPhases })
            assert.ok(isolationPhases.every(phase => phase.status === 'pass'))
            return { metrics: { isolationPhases } }
          }
          const extra = name === rgbBlindColdCase ? 'blind-cold' : name === rgbBlindPreparedCase ? 'blind-prepared' :
            name === rgbWitnessBatchCase ? 'witness-batch' : null
          const pair = extra ? fixture.rgbBlindWallets?.[extra] : fixture.rgbProxyWallets[index]
          return { metrics: await run(name, pair) }
        })
      }
      return
    }
    if (selected.includes(rgbPriBackupCase)) {
      assert.deepEqual(selected, [rgbPriBackupCase])
      await t.check(rgbPriBackupCase, priorityBackup)
      return
    }
    if (selected.includes(rgbChildInvoiceCase)) {
      assert.deepEqual(selected, [rgbChildInvoiceCase])
      assert.equal(network, 'regtest')
      const pair = fixture.childInvoiceWallets
      assert.ok(fixture.realBitcoinControl === true && pair?.sender?.address && pair?.recipient?.address)
      await t.check(rgbChildInvoiceCase, async () => {
        sender = await fresh(pair.sender); receiver = await fresh(pair.recipient)
        for (const [page, actor] of [[sender, pair.sender], [receiver, pair.recipient]]) {
          await setupAccount(t, page, actor.password)
        }
        return runRgbChildInvoice({ sender, receiver, fixture, actors: pair, walletCall, accountCall, ready,
          issue, importContract, receive, prepare, observe, receivePackage })
      })
      return
    }
    if (selected.includes(rgbScopeCase)) {
      assert.deepEqual(selected, [rgbScopeCase])
      assert.equal(network, 'regtest')
      assert.equal(fixture.rgbAccountScope, true)
      await t.check(rgbScopeCase, async () => {
        const pair = fixture.directWallets
        assert.ok(pair?.sender?.address && pair?.recipient?.address && pair.sender.address !== pair.recipient.address)
        sender = await fresh(pair.sender); receiver = await fresh(pair.recipient)
        for (const [page, actor] of [[sender, pair.sender], [receiver, pair.recipient]]) {
          // Recovery enrollment and prefunding prepare the synthetic roots; neither is UI recovery acceptance.
          await setupAccount(t, page, actor.password)
        }
        await receiver.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: new URL(receiver.url()).origin })
        const account = messages.subWalletManager
        const accountButton = button(receiver, account.title)
        const selectedIndex = async () => (await walletCall(receiver, 'getWalletCatalog')).current_account_index
        const copyAddress = async expected => {
          await button(receiver, 'Receive').click()
          const heading = receiver.getByRole('heading', { name: messages.receiveQRcode.title, exact: true })
          await expect(heading).toBeVisible()
          const clipboard = () => receiver.evaluate(() => navigator.clipboard.readText())
          const sentinel = await receiver.evaluate(async () => {
            const marker = `SAT20 test sentinel (not an address): ${crypto.randomUUID()}`
            await navigator.clipboard.writeText(marker)
            return marker
          })
          assert.notEqual(expected, sentinel)
          await expect.poll(clipboard, poll).toBe(sentinel)
          await button(receiver, messages.receiveQRcode.copyAddress).click()
          await expect.poll(clipboard, poll).toBe(expected)
          const address = await clipboard()
          await button(receiver, '✕').click()
          await expect(heading).toBeHidden()
          return address
        }
        const switchAccount = async index => {
          await accountButton.click()
          const row = receiver.locator('div.rounded-xl').filter({ has: receiver.getByText(new RegExp(`^#${index} · `)) })
          await button(row, account.switch).click()
          await expect(accountButton).toBeVisible({ timeout: poll.timeout })
          await expect.poll(selectedIndex, poll).toBe(index)
          await waitForAccountWrite(receiver, accountCall)
        }
        assert.equal(await selectedIndex(), 0)
        const rootAddress = await copyAddress(pair.recipient.address)
        await accountButton.click()
        await button(receiver, account.createNewAccount).click()
        const create = dialog(receiver, account.createNewAccount)
        await create.getByLabel(account.name, { exact: true }).fill('NIA acceptance child')
        await button(create, account.createAccount).click()
        await expect(accountButton).toBeVisible({ timeout: poll.timeout })
        await expect.poll(selectedIndex, poll).toBe(1)
        await waitForAccountWrite(receiver, accountCall)
        const childAddress = await copyAddress((await walletCall(receiver, 'getWalletAddress', 1)).address)
        assert.notEqual(childAddress, rootAddress)
        assert.notEqual(childAddress, pair.sender.address)
        await switchAccount(0)
        assert.equal(await copyAddress(rootAddress), rootAddress)
        await refreshed(receiver) // Original Direct endpoint registration, not a transfer.

        const issued = await issue(sender, 'NIA', 'PWASCOPE')
        const asset = issued.asset
        const holdings = async page => {
          const row = (await view(page)).assets.find(item => item.asset === asset.asset)
          return [row?.available ?? '0', row?.pending ?? '0']
        }
        await expect.poll(() => holdings(sender), poll).toEqual(['100', '0'])
        const review = messages.assetOperationDialog
        const reviewDialog = dialog(sender, review.pleaseConfirm)
        const openSend = async address => {
          await button(card(sender, asset), messages.l1AssetsTabs.send).click()
          const form = sender.getByRole('dialog')
          await form.getByPlaceholder(review.enterAddress, { exact: true }).fill(address)
          await form.getByPlaceholder(review.enterAmount, { exact: true }).fill('25')
          return form
        }
        const core = async (path, body = {}) => {
          const response = await fetch(new URL(path, fixture.control_url), {
            method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal: AbortSignal.timeout(240000),
          })
          assert.ok(response.ok, 'the existing Bitcoin Core oracle must answer')
          const result = await response.json()
          assert.ifError(result.error)
          return result.l1
        }
        const prior = await view(sender)
        const beforeLocks = await walletCall(sender, 'getAllLockedUtxo', pair.sender.address)
        const coreBefore = await core('/snapshot')
        const childForm = await openSend(childAddress)
        await observe(sender, 'previewAssetSend', () => button(childForm, review.confirm).click(), false)
        await expect(childForm.getByRole('alert')).toHaveText(/use a traditional RGB invoice/i)
        await expect(reviewDialog).toHaveCount(0)
        await childForm.press('Escape')
        await expect(childForm).toHaveCount(0)
        assert.deepEqual((await view(sender)).transfers, prior.transfers)
        assert.deepEqual(await walletCall(sender, 'getAllLockedUtxo', pair.sender.address), beforeLocks,
          'child address rejection must not reserve or release any sender input')
        assert.deepEqual(await holdings(sender), ['100', '0'])
        assert.deepEqual(await core('/snapshot'), coreBefore, 'child address rejection must not submit a Bitcoin transaction')

        const form = await openSend(rootAddress)
        const reviewButton = button(form, review.confirm)
        await expect(reviewButton).toBeEnabled()
        let reviewStart, reviewFeedback
        const preview = await observe(sender, 'previewAssetSend', async () => {
          reviewStart = Date.now()
          await reviewButton.click()
          await Promise.any([expect(reviewButton).toBeDisabled({ timeout: poll.timeout }),
            expect(reviewDialog).toBeVisible({ timeout: poll.timeout })])
          reviewFeedback = Date.now() - reviewStart
        })
        assert.ok(preview.previewId && Number(preview.feeSats) > 0)
        await expect(reviewDialog.getByText(rootAddress, { exact: true })).toBeVisible()
        await expect(reviewDialog.getByText(review.amount, { exact: true }).locator('+ dd')).toHaveText(/^25\s+PWASCOPE(?:@[A-F0-9]{4})?$/)
        await expect(reviewDialog.getByText(`${preview.feeSats} sats`, { exact: true })).toBeVisible()
        const confirm = button(reviewDialog, review.confirm)
        await expect(confirm).toBeEnabled()
        const reviewReady = Date.now() - reviewStart
        let sendStart, confirmDialogClosed
        const submitted = await observe(sender, 'sendAssets', async () => {
          sendStart = Date.now()
          await confirm.click()
          await expect(reviewDialog).not.toBeVisible({ timeout: poll.timeout })
          confirmDialogClosed = Date.now() - sendStart
        }, null)
        assert.ok(submitted.code === 0 || submitted.data?.code === 'ASSET_SEND_PENDING', `unexpected Direct submit: ${submitted.msg}`)
        const sendResultWait = Date.now() - sendStart
        const args = await sender.evaluate(() => window.__rgbPageArgs)
        assert.deepEqual([args[0], args[1], args[2], args[4]], [rootAddress, asset.asset, '25', preview.previewId])
        const id = preview.previewId.split('/').at(-1)
        const transfer = async () => (await view(sender)).transfers.find(row => row.id === id)
        await expect.poll(async () => (await transfer())?.status, poll).toBe('pending_chain')
        const { tx_id: txid, recipients } = await transfer()
        assert.match(txid, /^[0-9a-f]{64}$/)
        assert.deepEqual(recipients.map(row => [row.destination, row.amount.asset, row.amount.amount]), [[rootAddress, asset.asset, '25']])
        if (submitted.code === 0) assert.equal(submitted.data.txId, txid)
        const pending = await core('/snapshot')
        assert.ok(pending.pending_txids.includes(txid) && !pending.confirmed_txids.includes(txid), 'exact UI transfer must be in the real mempool before mining')
        await button(sender.getByRole('navigation'), messages.navigation.setting).click()
        await button(sender, messages.pwaUi.settings.logs).click()
        const operation = sender.locator(`details[data-transfer-id=${JSON.stringify(id)}]`)
        await expect(operation).toHaveCount(1, { timeout: poll.timeout })
        if (await operation.getAttribute('open') === null) await operation.locator('summary').click()
        await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_pending_chain, { timeout: poll.timeout })
        await checkBitcoinReference(operation, txid)
        await expect.poll(() => holdings(receiver), poll).toEqual(['0', '25'])
        const preMiningEvidence = Date.now() - sendStart
        const confirmStart = Date.now()
        const confirmed = await core('/confirm-l1', { wait_anchors: false, empty_blocks: 1 })
        assert.ok(confirmed.confirmed_txids.includes(txid) && !confirmed.pending_txids.includes(txid))
        const confirmationWait = Date.now() - confirmStart
        await expect.poll(async () => (await transfer())?.status, poll).toBe('completed')
        assert.equal((await transfer()).tx_id, txid)
        await button(sender, messages.common.refresh).click()
        await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_completed, { timeout: poll.timeout })
        await button(sender.getByRole('navigation'), messages.navigation.home).click()
        await button(sender, 'RGB').click()
        await expect.poll(() => holdings(sender), poll).toEqual(['75', '0'])
        await expect.poll(() => holdings(receiver), poll).toEqual(['25', '0'])
        await expect(card(sender, asset).getByText(`${tr.availableAmount}: 75`, { exact: true })).toBeVisible()
        await button(receiver, 'RGB').click()
        await expect(card(receiver, asset).getByText(`${tr.availableAmount}: 25`, { exact: true })).toBeVisible()
        const credited = await view(receiver)
        const carrier = row => row.scope === 'current' && row.chain === 'btc' && row.outpoint.startsWith(`${txid}:`) &&
          row.assets?.some(item => item.asset === asset.asset && item.amount === '25')
        assert.equal(credited.lock_scope.account_index, 0)
        assert.ok(credited.locks.some(row => carrier(row) && !row.damaged && !row.verification_pending),
          'the credited root must have the same confirmed transaction’s protected RGB carrier')
        await switchAccount(1)
        assert.equal(await copyAddress(childAddress), childAddress)
        const checkChild = async () => {
          assert.deepEqual(await holdings(receiver), ['0', '0'])
          const child = await view(receiver)
          assert.equal(child.lock_scope.account_index, 1)
          assert.ok(!child.locks.some(carrier), 'the root’s protected carrier must not appear in the child scope')
        }
        await checkChild()
        const reloadStart = Date.now()
        await receiver.reload()
        await ready(receiver)
        const password = receiver.locator('form input[type="password"]')
        await expect(password).toBeVisible({ timeout: poll.timeout })
        const reloadUnlockForm = Date.now() - reloadStart
        await password.fill(pair.recipient.password)
        const unlockButton = receiver.locator('form button[type="submit"]')
        await expect(unlockButton).toBeEnabled()
        const unlockStart = Date.now()
        await unlockButton.click()
        await expect(accountButton).toBeVisible({ timeout: poll.timeout })
        const unlockHomeVisible = Date.now() - unlockStart
        await expect.poll(selectedIndex, poll).toBe(1)
        await waitForAccountWrite(receiver, accountCall)
        await expect(button(receiver, 'Receive')).toBeEnabled()
        const unlockAccountReady = Date.now() - unlockStart
        assert.equal(await copyAddress(childAddress), childAddress)
        await checkChild()
        return { metrics: { issued: '100', sent: '25', sender: '75', recipientRoot: '25', child: '0',
          childAddressRejected: true, sameTxConfirmedAndCredited: true, persistedUiSelection: true,
          review_first_feedback_ms: reviewFeedback, review_actionable_ms: reviewReady, confirm_dialog_closed_ms: confirmDialogClosed,
          send_submit_result_ms: sendResultWait, pre_mining_evidence_elapsed_ms: preMiningEvidence, chain_controller_ms: confirmationWait,
          reload_to_unlock_form_ms: reloadUnlockForm, unlock_home_visible_ms: unlockHomeVisible, unlock_account_actionable_ms: unlockAccountReady } }
      })
      return
    }
    if (fixture.officialInvoiceOutPath) {
      assert.ok(selected.length === 1 && [rgbOfficialOutCase, rgbOfficialAcceptCase, rgbOfficialReturnCase, rgbOfficialBlindCase].includes(selected[0]))
      const blind = selected[0] === rgbOfficialBlindCase
      const accept = selected[0] === rgbOfficialAcceptCase || selected[0] === rgbOfficialReturnCase
      const roundTrip = selected[0] === rgbOfficialReturnCase
      if (accept || blind) assert.ok(!process.env.DEBUG && !process.env.PWDEBUG && !process.env.SAT20_PWA_DIAGNOSTIC,
        'official invoice-out requires browser debugging and diagnostics to be disabled')
      await t.check(selected[0], async () => {
        const { runOfficialOut, runOfficialBlindPrepare } = await import('./rgb-official-invoice-out-e2e.mjs')
        sender = await fresh(actors.sender)
        const issued = await issue(sender, 'NIA', 'PWACLOUT')
        const coldReopen = async page => {
          const timeOrigin = await page.evaluate(async () => {
            if (typeof window.sat20wallet_wasm?.getRGB11View !== 'function') throw new Error('old wallet WASM is missing')
            window.__rgbOfficialOldRuntime = true
            // Prepare the normal locked state; reloading replaces the document runtime.
            await window.__SAT20_PWA_VERIFY__.useWalletStore().lockWallet()
            return performance.timeOrigin
          })
          await page.reload({ waitUntil: 'domcontentloaded' })
          await ready(page)
          assert.ok(await page.evaluate(previous => !window.__rgbOfficialOldRuntime && performance.timeOrigin !== previous &&
            typeof window.sat20wallet_wasm?.getRGB11View === 'function' &&
            window.__SAT20_PWA_VERIFY__.useWalletStore().locked, timeOrigin), 'expected a new locked wallet WASM runtime')
          const password = page.locator('form input[type="password"]')
          const submit = page.locator('form button[type="submit"]')
          await expect(password).toBeVisible({ timeout: poll.timeout })
          await page.evaluate(() => {
            const wasm = window.sat20wallet_wasm
            const original = wasm.unlockWallet
            wasm.unlockWallet = async (...args) => {
              wasm.unlockWallet = original
              const reply = await original(...args)
              window.__rgbOfficialUnlockOK = reply.code === 0
              return reply
            }
          })
          try { await password.fill(actors.sender.password) }
          catch { throw new Error('could not fill the wallet unlock password field') }
          await expect(submit).toBeEnabled()
          try { await submit.click() }
          catch { throw new Error('could not submit the wallet unlock form') }
          await expect.poll(() => page.evaluate(() => window.__rgbOfficialUnlockOK === true), poll).toBe(true)
          await expect.poll(() => new URL(page.url()).hash, poll).toBe('#/wallet')
          await waitForAccountWrite(page, accountCall)
          assert.ok(await page.evaluate(address => window.__SAT20_PWA_VERIFY__.useWalletStore().address === address, actors.sender.address),
            'cold reopen must restore the same sender')
          await button(page, 'RGB').click()
          await expect(card(page, issued.asset)).toBeVisible()
        }
        if (blind) return runOfficialBlindPrepare(fixture, sender, issued, { button, card, close, coldReopen,
          dialog, labels: tr, observe, view, invoiceLabels: inv })
        return runOfficialOut(fixture, sender, issued, { button, card, close, coldReopen, dialog, labels: tr, observe, view,
          receive, receiveFile, invoiceLabels: inv, refresh: messages.common.refresh,
          completedLabel: messages.walletComponents.states_completed }, accept, roundTrip)
      })
      return
    }
    if (fixture.officialInvoicePath) {
      assert.equal(network, 'regtest')
      assert.equal(selected.length, 1)
      await t.check(selected[0], async () => {
        const { openOfficialInvoice } = await import('./rgb-official-invoice-e2e.mjs')
        const official = await openOfficialInvoice(fixture.officialInvoicePath)
        receiver = await fresh(actors.recipient)
        await button(receiver, tr.import).click()
        const importer = dialog(receiver, tr.importTitle)
        await importer.locator('#rgb11-contract-file').setInputFiles({ name: 'official-contract.rgb',
          mimeType: 'application/octet-stream', buffer: official.contract })
        const asset = await observe(receiver, 'importRGB11Contract', () => button(importer, tr.import).click())
        assert.ok(asset.contract_id === official.contractID && asset.kind === 'NIA' && asset.precision === 2 &&
          asset.available === '0' && asset.pending === '0', 'official NIA contract import must start without a balance')
        await expect(importer.getByRole('status').filter({ hasText: tr.imported })).toBeVisible()
        await close(importer)
        const ticker = JSON.parse((await walletCall(receiver, 'getTickerInfo', asset.asset)).ticker)
        const { schema_id: schemaID } = JSON.parse(Buffer.from(ticker.content, 'base64').toString())

        const request = await receive(receiver, asset, '10')
        const transfer = await official.prepare(request.invoice)
        await button(card(receiver, asset), messages.l1AssetsTabs.receive).click()
        const form = dialog(receiver, inv.title)
        await form.locator('select:has(option[value=' + JSON.stringify(request.id) + '])').selectOption(request.id)
        await expect(form.locator('textarea[readonly]').first()).toHaveValue(request.invoice)
        await expect(form.getByText(inv.validateFilesHelp, { exact: true })).toBeVisible()
        await form.locator('input[type=file]').setInputFiles({ name: 'official-transfer.rgb',
          mimeType: 'application/octet-stream', buffer: transfer.proof })
        const prepared = await observe(receiver, 'prepareRGB11Consignment', () => button(form, tr.prepareReceive).click())
        assert.ok(prepared.id === request.id && prepared.tx_id === transfer.txid && prepared.status === 'awaiting_confirmation' &&
          prepared.amount.asset === asset.asset && prepared.amount.amount === '10' && prepared.receipt,
        'PWA validation must preserve the exact invoice while awaiting the official broadcast')
        await expect(form.locator('textarea[readonly]').last()).toHaveValue(prepared.receipt)
        const held = (await view(receiver)).assets.find(item => item.asset === asset.asset)
        assert.equal(held?.available, '0', 'validated unbroadcast asset must not be spendable')

        const confirmed = await transfer.publish(prepared.receipt, schemaID)
        const completed = messages.walletComponents.states_completed
        await expect(form.getByRole('status').filter({ hasText: completed })).toBeVisible({ timeout: poll.timeout })
        await expect(form.locator('textarea[readonly]').first()).toHaveValue(request.invoice)
        const settled = (await view(receiver)).receives.find(item => item.id === request.id)
        assert.ok(settled?.status === 'completed' && settled.tx_id === confirmed.txid && settled.invoice === request.invoice,
          'the same saved invoice must auto-complete on the confirmed Bitcoin witness')
        let credited
        await expect.poll(async () => {
          const state = await view(receiver)
          credited = state.assets.find(item => item.asset === asset.asset)
          const lock = state.locks.find(row => row.outpoint === confirmed.outpoint && row.scope === 'current' && row.chain === 'btc')
          return { available: credited?.available, pending: credited?.pending, carrierProtected: Boolean(lock &&
            !lock.damaged && !lock.verification_pending && lock.assets?.some(item =>
              item.asset === asset.asset && item.amount === '10' && item.precision === 2)) }
        }, { ...poll, message: 'the confirmed invoice must credit 10 and protect its exact derived carrier' })
          .toEqual({ available: '10', pending: '0', carrierProtected: true })
        await close(form)
        return { metrics: { issued: '100', senderChange: '90', received: credited.available,
          validatedBeforeBroadcast: true, confirmedOnCoreAndEsplora: true, sameInvoiceAutoCompleted: true } }
      })
      return
    }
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
      if (await logRow.getAttribute('open') === null) await logRow.locator('summary').click()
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
      if (await operation.getAttribute('open') === null) await operation.locator('summary').click()
      await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_broadcast_attempted)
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
      if (await operation.getAttribute('open') === null) await operation.locator('summary').click()
      await expect(operation.locator('summary')).toContainText(messages.walletComponents.states_pending_chain)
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
  } catch (error) { if (!t.rgbColdProbe && !t.rgbManualCold) await t.preserveBrowserFailureState?.(); throw error }
  finally {
    if (t.accountProxy || t.rgbColdProbe) {
      // A Proxy sender may have closed and reopened its tab in the same context.
      for (const page of pages) await page.context().close()
    } else for (const page of pages) if (!page.isClosed()) await page.context().close()
  }
}

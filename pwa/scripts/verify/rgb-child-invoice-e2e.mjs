import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { expect } from '@playwright/test'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

const en = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const invoiceUI = en.rgb11Invoice
const transferUI = en.rgb11Transfer
const accounts = en.subWalletManager
const timeout = { timeout: 180000 }
const poll = { ...timeout, intervals: [250, 500, 1000, 2000] }
const button = (scope, name) => scope.getByRole('button', { name, exact: true })
const dialog = (page, name) => page.getByRole('dialog', { name, exact: true })
const card = (page, asset) => page.locator(`[data-asset-key=${JSON.stringify(asset.asset)}]`)
const amount = '25'

export const rgbChildInvoiceCase = 'RGB PWA: a real child account receives NIA by witness invoice without crediting the root'

// The caller reuses the wallet RGB runner's already-funded independent root
// pages and existing real UI helpers. This case owns no chain or browser.
export async function runRgbChildInvoice({ sender, receiver, fixture, actors, walletCall, accountCall, ready,
  issue, importContract, receive, prepare, observe, receivePackage }) {
  assert.equal(fixture.config.Chain, 'regtest')
  assert.equal(fixture.realBitcoinControl, true)
  const control = new URL(fixture.control_url)
  assert.equal(control.protocol, 'http:')
  assert.ok(['127.0.0.1', 'localhost'].includes(control.hostname) && control.port)
  assert.ok(!control.username && !control.password && !control.search && !control.hash)
  const senderAddress = actors.sender.address
  const rootAddress = actors.recipient.address
  assert.match(senderAddress, /^bcrt1[0-9a-z]+$/)
  assert.match(rootAddress, /^bcrt1[0-9a-z]+$/)
  assert.notEqual(senderAddress, rootAddress)
  assert.notEqual(sender.context(), receiver.context())

  const core = async (path, body = {}) => {
    const response = await fetch(new URL(path, control), {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body), signal: AbortSignal.timeout(240000), redirect: 'error',
    })
    assert.equal(response.ok, true, 'the original real Bitcoin controller must answer')
    const result = await response.json()
    assert.ifError(result.error)
    assert.ok(Array.isArray(result.l1?.pending_txids) && Array.isArray(result.l1.confirmed_txids))
    return result.l1
  }
  const catalog = page => walletCall(page, 'getWalletCatalog')
  const view = page => walletCall(page, 'getRGB11View')
  const accountButton = button(receiver, accounts.title)
  const selected = async (index, accountReader = accountCall) => {
    await expect(accountButton).toBeVisible(timeout)
    await expect.poll(async () => (await catalog(receiver)).current_account_index, poll).toBe(index)
    await waitForAccountWrite(receiver, accountReader)
  }
  const switchAccount = async (index, accountReader) => {
    await accountButton.click()
    const row = receiver.locator('div.rounded-xl').filter({ has: receiver.getByText(new RegExp(`^#${index} · `)) })
    await button(row, accounts.switch).click()
    await selected(index, accountReader)
  }
  await receiver.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: new URL(receiver.url()).origin })
  const copyAddress = async expected => {
    await button(receiver, 'Receive').click()
    const heading = receiver.getByRole('heading', { name: en.receiveQRcode.title, exact: true })
    await expect(heading).toBeVisible(timeout)
    const clipboard = () => receiver.evaluate(() => navigator.clipboard.readText())
    const sentinel = await receiver.evaluate(async () => {
      const marker = `test clipboard, not an address: ${crypto.randomUUID()}`
      await navigator.clipboard.writeText(marker)
      return marker
    })
    await expect.poll(clipboard, poll).toBe(sentinel)
    await button(receiver, en.receiveQRcode.copyAddress).click()
    await expect.poll(clipboard, poll).toBe(expected)
    await button(receiver, '✕').click()
    await expect(heading).toBeHidden(timeout)
  }

  await waitForAccountWrite(sender, accountCall)
  assert.equal((await catalog(sender)).current_account_index, 0)
  assert.equal((await walletCall(sender, 'getWalletAddress', 0)).address, senderAddress)
  await selected(0)
  await copyAddress(rootAddress)
  await button(sender, 'RGB').click()
  const { asset, contract, displayName } = await issue(sender, 'NIA', 'PWAINVCH')
  assert.ok(contract.length && asset.kind === 'NIA' && asset.precision === 2)
  const qty = (state) => {
    const holding = state.assets.find(row => row.asset === asset.asset)
    return [holding?.available ?? '0', holding?.pending ?? '0']
  }
  const rootBefore = await view(receiver)
  assert.equal(rootBefore.lock_scope.account_index, 0)
  assert.deepEqual(qty(rootBefore), ['0', '0'])
  await expect.poll(async () => qty(await view(sender)), poll).toEqual(['100', '0'])

  await accountButton.click()
  await button(receiver, accounts.createNewAccount).click()
  const create = dialog(receiver, accounts.createNewAccount)
  await create.getByLabel(accounts.name, { exact: true }).fill('NIA invoice child')
  await button(create, accounts.createAccount).click()
  await selected(1)
  const { address: childAddress } = await walletCall(receiver, 'getWalletAddress', 1)
  assert.match(childAddress, /^bcrt1[0-9a-z]+$/)
  assert.notEqual(childAddress, rootAddress)
  assert.notEqual(childAddress, senderAddress)
  await copyAddress(childAddress)
  await button(receiver, 'RGB').click()
  await importContract(receiver, { asset, contract, displayName })
  assert.equal((await view(receiver)).lock_scope.account_index, 1)
  const request = await receive(receiver, asset, amount, 'witness', 'manual')
  assert.ok(request.id && request.invoice)
  assert.deepEqual([request.receive_mode, request.transport, request.amount.asset, request.amount.amount],
    ['witness', 'manual', asset.asset, amount])

  const { form, prepared } = await prepare(sender, asset, [request], false, displayName)
  assert.ok(prepared.id && prepared.needs_receipts)
  assert.deepEqual(prepared.recipients.map(item => [item.destination, item.amount.asset, item.amount.amount]),
    [[request.invoice, asset.asset, amount]])
  const confirm = button(form, invoiceUI.confirmAndBroadcast)
  await expect(confirm).toBeDisabled(timeout)
  const files = await observe(sender, 'exportRGB11Transfer', () => button(form, transferUI.downloadConsignment).click())
  const file = files.find(item => item.recipient_index === 0 && item.file.name.endsWith('.asc'))
  assert.ok(file?.file.data)
  const verified = await receivePackage(receiver, asset, request, file.file.data, true)
  assert.ok(verified.id === request.id && verified.invoice === request.invoice && verified.receipt)
  assert.equal(verified.status, 'awaiting_confirmation')
  assert.match(verified.tx_id, /^[0-9a-f]{64}$/)
  assert.equal(prepared.tx_id, verified.tx_id)
  assert.equal(qty(await view(receiver))[0], '0', 'validation is not a spendable receipt')
  const before = await core('/snapshot')
  assert.ok(!before.pending_txids.includes(verified.tx_id) && !before.confirmed_txids.includes(verified.tx_id))
  await form.locator('textarea').first().fill(verified.receipt)
  await expect(confirm).toBeEnabled(timeout)
  let submitStart
  const sent = await observe(sender, 'confirmRGB11Transfer', async () => {
    submitStart = Date.now()
    await confirm.click()
  })
  const submitResult = Date.now() - submitStart
  assert.ok(sent.id === prepared.id && sent.tx_id === verified.tx_id && sent.status !== 'completed')
  const txid = sent.tx_id
  const pending = await core('/snapshot')
  assert.ok(pending.pending_txids.includes(txid) && !pending.confirmed_txids.includes(txid))
  const chainStart = Date.now()
  const chain = await core('/confirm-l1', { wait_anchors: false, empty_blocks: 1 })
  const confirmation = Date.now() - chainStart
  assert.ok(chain.confirmed_txids.includes(txid) && !chain.pending_txids.includes(txid))

  const completed = en.walletComponents.states_completed
  const receipt = dialog(receiver, invoiceUI.title)
  await expect(receipt.getByRole('status').filter({ hasText: completed })).toBeVisible(timeout)
  await expect(receipt.locator('textarea[readonly]').first()).toHaveValue(request.invoice, timeout)
  const carrier = row => row.scope === 'current' && row.chain === 'btc' && row.outpoint.startsWith(`${txid}:`) &&
    !row.damaged && !row.verification_pending && row.assets?.some(item => item.asset === asset.asset && item.amount === amount)
  // Remember the real carrier from the credited child view. After
  // reload, inspect that same point even if it is unhealthy or unattributed.
  const lockReasons = ['rgb', 'pending-rgb', 'manual', 'broadcasted', 'contract deposit',
    'rgb11-contract-withdrawal', 'closed-channel-topup']
  const safeCode = value => typeof value === 'string' && value.length <= 48 &&
    /^[A-Z][A-Z0-9]{0,15}(?:_[A-Z0-9]{1,16}){1,4}$/.test(value) ? value : value ? 'other' : null
  const safeLabel = (value, known) => known.includes(value) ? value : value ? 'other' : null
  const safeBool = value => typeof value === 'boolean' ? value : null
  const safeAmount = value => typeof value === 'string' && /^\d{1,40}(?:\.\d{1,40})?$/.test(value) ? value : null
  let lastChildCredit, creditedCarrierPoint
  let checkingAfterReload = false
  const checkChild = async () => {
    const child = await view(receiver)
    assert.equal(child.lock_scope.account_index, 1)
    const received = child.receives.find(row => row.id === request.id)
    const balance = qty(child)
    const protectedLocks = child.locks.filter(carrier)
    if (!checkingAfterReload) creditedCarrierPoint = protectedLocks.length === 1 ? protectedLocks[0].outpoint : null
    const vout = creditedCarrierPoint?.slice(txid.length + 1)
    const lock = child.locks.find(row => row.chain === 'btc' && row.outpoint === creditedCarrierPoint)
    const walletMatches = child.lock_scope.wallet_id === rootBefore.lock_scope.wallet_id
    const networkMatches = child.lock_scope.network === rootBefore.lock_scope.network
    lastChildCredit = {
      account_index: child.lock_scope.account_index,
      wallet_matches: walletMatches,
      network_matches: networkMatches,
      available: safeAmount(balance[0]), pending: safeAmount(balance[1]),
      same_invoice: received?.invoice === request.invoice,
      same_transaction: received?.tx_id === txid,
      completed: received?.status === 'completed',
      receive_error_code: safeCode(received?.error_code),
      syncing: safeBool(child.syncing), can_write: safeBool(child.can_write),
      view_error_code: safeCode(child.error_code),
      carrier_vout: /^\d{1,10}$/.test(vout ?? '') ? Number(vout) : null,
      carrier_lock: lock ? {
        scope: safeLabel(lock.scope, ['current', 'unknown']),
        reason: safeLabel(lock.reason, lockReasons),
        damaged: lock.damaged === true, verification_pending: lock.verification_pending === true,
        amount_matches: lock.assets?.some(row => row.asset === asset.asset && row.amount === amount) === true,
      } : null,
    }
    return { qty: balance, status: received?.status, invoice: received?.invoice, txid: received?.tx_id,
      sameScope: walletMatches && networkMatches, protected: Boolean(lock && carrier(lock)) }
  }
  const credited = { qty: [amount, '0'], status: 'completed', invoice: request.invoice, txid, sameScope: true, protected: true }
  await expect.poll(checkChild, poll).toEqual(credited)
  const lastCreditedBeforeReload = lastChildCredit
  await expect.poll(async () => qty(await view(sender)), poll).toEqual(['75', '0'])
  await button(receipt, 'Close').last().click()
  await expect(receipt).toBeHidden(timeout)
  await expect(card(receiver, asset).getByText(`${transferUI.availableAmount}: ${amount}`, { exact: true })).toBeVisible(timeout)
  await switchAccount(0)
  await copyAddress(rootAddress)
  const rootAfter = await view(receiver)
  assert.equal(rootAfter.lock_scope.account_index, 0)
  assert.deepEqual(qty(rootAfter), qty(rootBefore))
  assert.ok(!rootAfter.receives.some(row => row.id === request.id || row.tx_id === txid))
  assert.ok(!rootAfter.locks.some(carrier), 'the root must not claim the independent witness carrier')

  // Sample readiness only on the existing gates; they do not sample the RGB balance.
  const observeAccount = record => async (...args) => {
    const account = await accountCall(...args)
    const rgb = Array.isArray(account.modules) ? account.modules.find(row => row?.name === 'rgb11') : null
    record({
      state: safeLabel(account.state, ['local', 'activating', 'ready', 'syncing', 'error']),
      backup_state: safeLabel(account.backup_state, ['none', 'backed_up', 'pending', 'uploading', 'cleanup', 'restoring', 'conflict', 'error']),
      discovery_status: safeLabel(account.discovery_status, ['inactive', 'active', 'active-waiting-backup', 'unknown']),
      error_code: safeCode(account.error_code),
      rgb11: rgb ? { can_write: safeBool(rgb.can_write), error_code: safeCode(rgb.error_code) } : null,
    })
    return account
  }
  let accountAfterReselect = null
  await switchAccount(1, observeAccount(value => { accountAfterReselect = value }))
  await receiver.reload()
  await ready(receiver)
  const password = receiver.locator('form input[type="password"]')
  await expect(password).toBeVisible(timeout)
  await password.fill(actors.recipient.password)
  await receiver.locator('form button[type="submit"]').click()
  let accountAfterUnlock = null
  await selected(1, observeAccount(value => { accountAfterUnlock = value }))
  await copyAddress(childAddress)
  checkingAfterReload = true
  lastChildCredit = null
  try {
    await expect.poll(checkChild, poll).toEqual(credited)
  } catch (error) {
    if (error instanceof Error) {
      // Reuse the terminal receipt and the existing read samples only.
      error.metrics = { ...error.metrics, child_invoice_reload: {
        last_credited_before_reload: lastCreditedBeforeReload,
        account_readiness_after_reselect: accountAfterReselect,
        rgb_balance_after_reselect: 'not_sampled',
        account_readiness_after_unlock: accountAfterUnlock,
        last_after_unlock: lastChildCredit,
      } }
    }
    throw error
  }
  return { metrics: { issued: '100', sender: '75', receiverChild: amount, receiverRoot: '0',
    sameInvoiceConfirmedAfterReload: true, submit_result_ms: submitResult, chain_controller_ms: confirmation } }
}

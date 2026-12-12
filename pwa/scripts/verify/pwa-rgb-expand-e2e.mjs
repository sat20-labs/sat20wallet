import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

export const pwaRgbExpandEnv = 'SAT20_REAL_PWA_RGB_EXPAND_PAGE'
export const pwaRgbExpandCase = 'RGB PWA: Add to channel expands exactly one confirmed unmanaged RGB carrier'

const txid = /^[0-9a-f]{64}$/
const point = /^[0-9a-f]{64}:\d+$/
const poll = { timeout: 120000, intervals: [250, 500, 1000, 2000] }
const assetKey = name => `${name.Protocol}:${name.Type}:${name.Ticker}`
const amountOf = (rows, key) => (rows ?? []).filter(row => assetKey(row.Name) === key)
  .reduce((sum, row) => sum + BigInt(row.Amount), 0n)
const otherBalances = (rows, key) => (rows ?? []).filter(row => assetKey(row.Name) !== key)
  .map(row => [assetKey(row.Name), String(row.Amount), row.BindingSat]).sort()
const inputs = tx => tx?.TxIn?.map(row => `${row.PreviousOutPoint.Hash}:${row.PreviousOutPoint.Index}`) ?? []

// Same-device handoff only: seed the owned blank context with the actual
// flushed native SDK records. It is not a network (DKVS) recovery, and
// never overwrites an existing profile or mocks any chain response.
async function seedDevice(page, record) {
  const result = await page.evaluate(async rows => {
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('sat20-wallet-sdk', 1)
      req.onsuccess = () => resolve(req.result)
      req.onerror = () => reject(new Error('RGB expand device database open failed'))
    })
    try {
      return await new Promise((resolve, reject) => {
        const tx = db.transaction('kv', 'readwrite')
        const store = tx.objectStore('kv')
        // The just-started Manager may have initialized empty status rows.
        // It must never have a profile before this synthetic device handoff.
        const keys = store.getAllKeys()
        let hadIdentity = false
        keys.onsuccess = () => {
          hadIdentity = keys.result.some(key => typeof key === 'string' && key.startsWith('wallet-id-'))
          if (hadIdentity) { tx.abort(); return }
          store.clear()
          for (const [key, value] of Object.entries(rows)) store.put(value, key)
        }
        tx.oncomplete = () => resolve(true)
        tx.onabort = () => hadIdentity ? resolve(false) : reject(new Error('RGB expand device handoff failed'))
      })
    } finally { db.close() }
  }, record)
  assert.equal(result, true, 'RGB Expand may only hydrate a blank browser fixture')
}

export async function runPwaRgbExpand(t, fixture) {
  const { check, device, ready, unlock, catalog, walletCall, accountCall } = t
  const seed = fixture.rgbExpandPage
  assert.equal(process.env[pwaRgbExpandEnv], '1', 'requires the exact owner-issued RGB Expand marker')
  assert.equal(fixture.config.Chain, 'regtest')
  assert.equal(fixture.realBitcoinControl, true)
  assert.equal(fixture.activation_height, 1)
  assert.equal(fixture.node_count, 2)
  assert.equal(fixture.pos_v2_active, true)
  assert.equal(fixture.existingPwaURL, undefined)
  assert.ok(seed && /^bcrt1p[0-9a-z]+$/.test(seed.address) && /^bcrt1q[0-9a-z]+$/.test(seed.channel) &&
    /^\d+$/.test(seed.walletId) && point.test(seed.source) && point.test(seed.chanPoint) &&
    Number.isSafeInteger(seed.commitHeight) && seed.commitHeight >= 0 &&
    /^rgb11:f:xpnd@[0-9a-f]{4}$/.test(seed.asset) && seed.amount === '10')
  assert.ok(seed.device && Object.keys(seed.device).length > 0 && Object.keys(seed.device).length <= 10000 &&
    Object.entries(seed.device).every(([key, value]) =>
      (key === 'wallet-status' || key.startsWith('wallet-id-') || key.startsWith('rgb11-') || key.startsWith('dev-regtest-')) &&
      typeof value === 'string' && /^[A-Za-z0-9+/]*={0,2}$/.test(value)),
  'only the owned SDK fixture records may be handed off')
  assert.ok(seed.device[`dev-regtest-stp-accepted-funding:${seed.source}`])
  assert.equal(typeof fixture.expandPassword, 'string')
  const controller = new URL(fixture.control_url)
  assert.ok(controller.protocol === 'http:' && controller.hostname === '127.0.0.1' && controller.port &&
    controller.pathname === '/' && !controller.username && !controller.password && !controller.search && !controller.hash)
  const snapshot = async () => {
    const response = await fetch(new URL('/snapshot', controller), {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
      redirect: 'error', signal: AbortSignal.timeout(30000),
    })
    assert.ok(response.ok, `owned Expand snapshot returned HTTP ${response.status}`)
    const state = await response.json()
    assert.equal(state.error, undefined)
    assert.ok(Number.isSafeInteger(state.height) && txid.test(state.hash) &&
      Array.isArray(state.l1?.pending_txids) && Array.isArray(state.l1?.confirmed_txids) &&
      txid.test(state.l1.hash) && Number.isSafeInteger(state.l1.height) &&
      Array.isArray(state.anchors) && Array.isArray(state.mempool_txids))
    assert.deepEqual(state.nodes.map(node => node.role).sort(), ['bootstrap', 'core'])
    assert.ok(state.nodes.every(node => node.height === state.height &&
      node.hash === state.hash && node.api_height === state.height))
    return state
  }

  await check(pwaRgbExpandCase, async () => {
    const page = await device()
    try {
      assert.equal((await catalog(page)).length, 0, 'Expand opens an empty, owned browser context')
      await walletCall(page, 'release')
      await seedDevice(page, seed.device)
      await page.reload()
      await ready(page)
      await unlock(page, fixture.expandPassword)
      await waitForAccountWrite(page, accountCall)
      await page.evaluate(() => { location.hash = '#/wallet' })
      const identity = await page.evaluate(() => {
        const w = window.__SAT20_PWA_VERIFY__.useWalletStore()
        return { address: w.address, network: w.network, locked: w.locked }
      })
      assert.deepEqual(identity, { address: seed.address, network: 'regtest', locked: false })
      const wallets = await catalog(page)
      assert.equal(wallets.length, 1)
      assert.equal(String(wallets[0].id), seed.walletId)
      const read = () => page.evaluate(async () => {
        const stp = (await import('/utils/stp.ts')).default
        const [error, data] = await stp.getCurrentChannel()
        if (error) return null
        return JSON.parse(data.json)
      })
      let current
      await expect.poll(async () => {
        current = await read()
        return current?.assetActionsReady === true
      }, poll).toBe(true)
      const beforeChannel = current
      assert.equal(beforeChannel.channelId, seed.channel)
      assert.equal(beforeChannel.chanPoint, seed.chanPoint)
      assert.equal(beforeChannel.commitHeight, seed.commitHeight)
      assert.equal(beforeChannel.initiator, true)
      assert.equal(beforeChannel.status, 16)
      assert.ok(!beforeChannel.fundingUtxos.includes(seed.source), 'seed must be unmanaged before the page submits')
      assert.equal(amountOf(beforeChannel.localbalanceL1, seed.asset), 0n)
      assert.equal(amountOf(beforeChannel.remotebalanceL1, seed.asset), 0n)

      const channelTab = page.getByRole('tab', { name: 'Private Channel', exact: true })
      await channelTab.click()
      await expect(channelTab).toHaveAttribute('aria-selected', 'true')
      const panel = page.locator('[role=tabpanel][data-state=active]')
      await expect(panel.getByTestId('channel-overview').locator(`a[aria-label="${seed.channel}"]`)).toBeVisible()
      await panel.getByRole('navigation', { name: 'Asset protocols', exact: true })
        .getByRole('button', { name: 'RGB', exact: true }).click()
      const unmanaged = panel.getByRole('region', { name: 'Unmanaged assets', exact: true })
      const managed = panel.getByRole('region', { name: 'Managed assets', exact: true })
      const row = `[data-asset-key="${seed.asset}"]`
      await expect(unmanaged.locator(row)).toHaveCount(1)
      await expect(unmanaged.locator(row).locator('div.text-sm.font-semibold')).toHaveText(seed.amount)
      await expect(managed.locator(row)).toHaveCount(0)
      const before = await snapshot()
      assert.deepEqual(before.l1.pending_txids, [])
      assert.deepEqual(before.mempool_txids, [])
      assert.ok(!before.anchors.some(anchor => anchor.funding_outpoint === seed.source))

      await unmanaged.getByRole('button', { name: 'Add to channel', exact: true }).click()
      const dialog = page.getByRole('dialog', { name: 'Add to channel', exact: true })
      await expect(dialog.getByText('Add all eligible assets at this Bitcoin address to the channel.', { exact: true })).toBeVisible()
      assert.deepEqual(await snapshot(), before, 'opening the review must not submit anything')
      const submit = dialog.getByRole('button', { name: 'Add to channel', exact: true })
      await expect(submit).toBeEnabled()
      await submit.click()
      await expect(dialog.getByText('Submitted transactions', { exact: true })).toBeVisible({ timeout: 150000 })
      await expect(dialog.getByRole('alert')).toHaveCount(0)
      const links = dialog.locator('ul a')
      await expect(links).toHaveCount(1)
      await expect(links).toBeVisible()
      const anchorID = (await links.innerText()).trim()
      assert.match(anchorID, txid, 'the visible result must name the original submitted transaction')
      const href = await links.getAttribute('href')
      // Regtest can omit its explorer; the result still shows the exact txid.
      if (href || process.env.VITE_SAT20_REGTEST_L2_MEMPOOL_URL) {
        assert.ok(href && new URL(href, page.url()).pathname.endsWith(`/tx/${anchorID}`))
      }
      await dialog.locator('.DialogFooter').getByRole('button', { name: 'Close', exact: true }).click()

      const after = await snapshot()
      assert.deepEqual(after.l1, before.l1, 'Expand must not broadcast or mine a Bitcoin transaction')
      assert.deepEqual(after.mempool_txids, [])
      const added = after.anchors.filter(anchor => !before.anchors.some(prior => prior.txid === anchor.txid))
      assert.equal(added.length, 1, 'the page must cause exactly one confirmed Anchor')
      const [anchor] = added
      assert.equal(anchor.txid, anchorID)
      assert.equal(anchor.funding_outpoint, seed.source)
      assert.ok(anchor.height > before.height && anchor.height <= after.height)
      assert.equal(anchor.native_proof, true)
      assert.equal(BigInt(anchor.value), 0n)
      assert.equal(BigInt(anchor.outputs[0].value), 0n)
      assert.equal(anchor.outputs[0].assets.length, 1)
      const [asset] = anchor.outputs[0].assets
      assert.equal(assetKey(asset.Name), seed.asset)
      assert.equal(asset.BindingSat, 0)
      assert.equal(BigInt(asset.Amount.Value), BigInt(seed.amount))
      assert.equal(asset.Amount.Precision, 0)

      await expect.poll(async () => {
        current = await read()
        return current?.assetActionsReady === true && current.commitHeight === seed.commitHeight + 1 &&
          current?.UtxosL2?.some(output => output.OutPointStr === `${anchorID}:0`)
      }, poll).toBe(true)
      assert.equal(current.channelId, seed.channel)
      assert.equal(current.chanPoint, seed.chanPoint, 'Expand must not replace the existing Bitcoin channel point')
      assert.equal(current.capacity, beforeChannel.capacity)
      assert.ok(!current.pendingSplicing)
      assert.ok(current.fundingUtxos.includes(seed.source))
      assert.equal(amountOf(current.localbalanceL1, seed.asset), BigInt(seed.amount))
      assert.equal(amountOf(current.remotebalanceL1, seed.asset), 0n)
      for (const side of ['localbalanceL1', 'remotebalanceL1']) {
        assert.deepEqual(otherBalances(current[side], seed.asset), otherBalances(beforeChannel[side], seed.asset))
      }
      for (const side of ['localDeAnchorTx', 'remoteDeAnchorTx']) {
        assert.ok(inputs(current[side]).includes(`${anchorID}:0`), `${side} must bind the exact expansion Anchor`)
      }
      await expect(unmanaged.locator(row)).toHaveCount(0)
      await expect(managed.locator(row)).toHaveCount(1)
      await expect(managed.locator(row).locator('div.text-sm.font-semibold')).toHaveText(`${seed.amount} / ${seed.amount}`)
      console.log(JSON.stringify({ event: 'pwa-rgb-expand-confirmed', anchor: anchorID }))
    } finally { await page.context().close() }
  })
}

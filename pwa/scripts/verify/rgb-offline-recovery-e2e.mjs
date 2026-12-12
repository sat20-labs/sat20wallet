import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { Transaction } from 'bitcoinjs-lib'

export const rgbOfflineCloseCase =
  'RGB PWA: recover the exact asset after an offline client misses Core force close'

const hash = /^[0-9a-f]{64}$/
const poll = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const l1Set = ({ l1 }) => new Set([...l1.confirmed_txids, ...l1.pending_txids])
const txinID = input => Buffer.from(input.hash).reverse().toString('hex')
const cleanURL = value => {
  const url = new URL(value)
  assert.ok(url.protocol === 'http:' && /^127\.0\.0\.1:\d+$/.test(url.host) &&
    !url.username && !url.password && !url.search && !url.hash, 'requires this owned loopback fixture')
  return url
}
const amountOf = value => {
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value))
  assert.match(String(value), /^\d+$/)
  return BigInt(value)
}
const txFor = text => {
  assert.ok(typeof text === 'string' && text.length <= (8 << 20) && /^(?:[0-9a-f]{2})+$/i.test(text))
  return Transaction.fromHex(text)
}

// Observe only the real L1 package endpoint used by ClosedChannelRecovery.
// These bytes are inspected in memory and must never be printed.
export function offlineBroadcastIDs(body) {
  if (typeof body !== 'string' || body.length > (8 << 20)) throw new Error('invalid L1 broadcast package')
  const request = JSON.parse(body)
  if (!request || !Array.isArray(request.signedTxsHex) || !request.signedTxsHex.length || request.signedTxsHex.length > 25 ||
    Object.keys(request).some(key => key !== 'signedTxsHex' && key !== 'maxfeerate') ||
    ('maxfeerate' in request && (!Number.isFinite(request.maxfeerate) || request.maxfeerate < 0))) {
    throw new Error('invalid L1 broadcast package')
  }
  const ids = request.signedTxsHex.map(raw => txFor(raw).getId())
  if (new Set(ids).size !== ids.length) throw new Error('duplicate transaction in L1 broadcast package')
  return ids
}

// The original PWA controls have already issued and spliced the RGB asset on
// this sole owned channel. No SDK writes, storage import or callbacks below.
export async function runRgbOfflineClose({
  fixture, page, channel, anchor, key, amount, baselineAvailable, walletScript,
  safety, control, reopenPage, showPrivate, assertRGBProofs, rgbState,
}) {
  let phase = 'bind-original-channel'
  let detach = () => {}
  try {
    const context = page.context()
    const config = fixture.config
    const scoped = fixture.rgbOfflineClose
    assert.ok(scoped && config.Chain === 'regtest' && fixture.node_count === 2 &&
      fixture.realBitcoinControl === true && fixture.realSatoshiNetFunds === true &&
      fixture.pos_v2_active === true && fixture.rgbPrivateCoreReady === true)
    const coordinator = cleanURL(scoped.url)
    const core = cleanURL(scoped.corePeer)
    const indexer = cleanURL(`${config.IndexerL1.Scheme}://${config.IndexerL1.Host}/${config.IndexerL1.Proxy}`)
    const indexerL2 = cleanURL(`${config.IndexerL2.Scheme}://${config.IndexerL2.Host}/${config.IndexerL2.Proxy}`)
    assert.equal(coordinator.pathname, '/')
    assert.equal(core.pathname, '/regtest')
    assert.equal(indexer.pathname, '/btc/regtest')
    assert.notEqual(core.host, indexer.host)
    assert.notEqual(core.host, indexerL2.host)
    const corePeers = config.Peers.filter(peer => peer.startsWith('s@'))
    assert.equal(corePeers.length, 1)
    assert.equal(corePeers[0].split('@')[2], core.href)
    assert.equal(channel.peer, corePeers[0].split('@')[1])
    assert.match(scoped.token, hash)
    assert.ok(channel.initiator === true && channel.status === 16 && channel.channelId === fixture.privateChannelID)
    assert.equal(safety.channel_id, channel.channelId)
    assert.equal(safety.commit_height, channel.commitHeight)
    assert.equal(safety.raw_status, 16)
    const parent = safety.remote_commitment_txid
    const burn = safety.remote_deanchor_txid
    assert.ok(hash.test(parent) && hash.test(burn) && hash.test(anchor.txid))
    const endpoint = async (path, data) => {
      const response = await fetch(new URL(path, coordinator), {
        method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Sat20-Offline-Token': scoped.token },
        body: JSON.stringify(data), redirect: 'error', signal: AbortSignal.timeout(70000),
      })
      assert.ok(response.ok, 'owned Core recovery controller rejected this operation')
      return response.json()
    }
    const getRaw = async id => {
      const response = await fetch(new URL(indexer.pathname + '/btc/rawtx/' + id, indexer), {
        redirect: 'error', signal: AbortSignal.timeout(15000),
      })
      assert.ok(response.ok, 'owned Bitcoin indexer response failed')
      const result = await response.json()
      assert.equal(result.code, 0)
      const tx = txFor(result.data)
      assert.equal(tx.getId(), id)
      return tx
    }
    const initial = await control('snapshot')
    assert.deepEqual(initial.l1.pending_txids, [], 'close starts from a clean Bitcoin mempool after original RGB SpliceIn')
    assert.ok(!l1Set(initial).has(parent))

    // Preserve the same profile, but no wallet page or service worker is
    // running while the real serving Core closes the channel.
    phase = 'client-offline-during-core-close'
    assert.deepEqual(context.pages(), [page])
    assert.equal(context.serviceWorkers().length, 0)
    await page.close()
    assert.equal(context.pages().length, 0)
    assert.equal(context.serviceWorkers().length, 0)
    assert.deepEqual(await endpoint('/force-close', { channel: channel.channelId, anchor: anchor.txid, parent, burn }), { exact: true })
    await expect.poll(async () => l1Set(await control('snapshot')).has(parent), poll).toBe(true)
    const submitted = await control('snapshot')
    if (!submitted.l1.confirmed_txids.includes(parent)) await control('confirm-l1', { wait_anchors: false })
    assert.ok((await control('snapshot')).l1.confirmed_txids.includes(parent), 'parent must confirm before the offline wallet returns')
    assert.equal(context.pages().length, 0)
    assert.equal(context.serviceWorkers().length, 0)
    const parentTx = await getRaw(parent)

    phase = 'cold-reopen-with-core-peer-fenced'
    let healthFences = 0
    // STP communicates by browser HTTP fetch. Fence this exact Core origin;
    // other real chain RPC and indexer hosts remain available.
    await context.route(url => url.origin === core.origin, route => {
      if (new URL(route.request().url()).pathname === '/health') healthFences++
      return route.abort('blockedbyclient')
    })
    const packagesByID = new Map()
    let malformedPosts = 0
    const batchURL = new URL(indexer.pathname + '/btc/txs', indexer).href
    const onRequest = request => {
      if (request.method() !== 'POST' || request.url() !== batchURL) return
      try {
        const ids = offlineBroadcastIDs(request.postData())
        for (const id of ids) {
          const observed = packagesByID.get(id)
          if (!observed && packagesByID.size >= 256) throw new Error('unexpected broadcasts')
          packagesByID.set(id, { count: (observed?.count ?? 0) + 1, size: ids.length })
        }
      } catch { malformedPosts++ }
    }
    context.on('request', onRequest)
    detach = () => context.off('request', onRequest)
    let live = await reopenPage()
    assert.equal(live.context(), context)
    assert.deepEqual(context.pages(), [live])
    assert.equal(context.serviceWorkers().length, 0)
    await showPrivate()
    // Verify that the browser can't reach the actual serving peer. This
    // one read is inert even if the fence is unexpectedly ineffective.
    const probesBefore = healthFences
    const blocksPeer = await live.evaluate(async address => {
      try { await fetch(address, { signal: AbortSignal.timeout(5000) }); return false }
      catch { return true }
    }, core.origin + '/health')
    assert.ok(blocksPeer && healthFences > probesBefore, 'the Core service is not fenced from the returning wallet')
    await expect.poll(async () => {
      const result = await endpoint('/release-evidence', {})
      return result.confirmed && result.exact_input
    }, poll).toBe(true)
    const preview = () => live.evaluate(async id => {
      const stp = (await import('/utils/stp.ts')).default
      const [error, raw] = await stp.previewClosedChannelRecovery(id)
      if (error || !raw) throw new Error('closed recovery preview unavailable')
      const value = JSON.parse(raw)
      const correctID = Number.isSafeInteger(value.walletId) && value.walletId >= 0 &&
        String(value.walletId) === String(window.__SAT20_PWA_VERIFY__.useWalletStore().walletId)
      return {
        correctID, account: value.accountIndex, channel: value.channelId, parent: value.oldParentId,
        local: value.hasLocalClosedState, allowed: value.canWithdraw,
        count: value.withdrawTxCount, ids: value.withdrawTxIds, pending: value.withdrawPending,
        complete: value.withdrawComplete,
      }
    }, channel.channelId)
    const card = live.getByTestId('closed-recovery-card')
    await expect(card).toBeVisible({ timeout: 180000 })
    const recovery = await preview()
    assert.ok(recovery.correctID && recovery.local && recovery.allowed && !recovery.pending && !recovery.complete)
    assert.equal(recovery.account, 0)
    assert.equal(recovery.channel, channel.channelId)
    assert.equal(recovery.parent, parent)
    assert.equal(recovery.count, 1)
    assert.equal(recovery.ids.length, 1)
    const child = recovery.ids[0]
    assert.ok(hash.test(child) && child !== parent && child !== burn)
    assert.ok(!l1Set(await control('snapshot')).has(child), 'the original recovery child must remain dormant before approval')

    phase = 'explicit-review-and-broadcast'
    await card.getByTestId('recovery-choices-open').click()
    const dialog = live.getByRole('dialog').filter({ has: live.getByTestId('recovery-cancel') })
    await expect(dialog.getByTestId('withdraw-choice')).toBeEnabled()
    await dialog.getByTestId('withdraw-choice').click()
    const review = dialog.getByTestId('withdraw-review')
    await expect(review).toBeVisible()
    await expect(review).toContainText(parent)
    assert.equal(packagesByID.has(child), false)
    assert.equal(malformedPosts, 0)
    assert.ok(!l1Set(await control('snapshot')).has(child), 'review is read-only until final approval')
    await dialog.getByTestId('withdraw-confirm').click()
    await expect.poll(async () => l1Set(await control('snapshot')).has(child), poll).toBe(true)
    const pending = await control('snapshot')
    if (!pending.l1.confirmed_txids.includes(child)) await control('confirm-l1', { wait_anchors: false })
    await expect.poll(async () => (await control('snapshot')).l1.confirmed_txids.includes(child), poll).toBe(true)
    const payout = await getRaw(child)
    assert.ok(payout.ins.length > 0 && payout.ins.every(input =>
      txinID(input) === parent && input.index < parentTx.outs.length && input.witness.length > 0),
    'the actual signed child may spend only the exact confirmed original parent outputs')
    const recovered = baselineAvailable + amount
    const readAmount = async () => (await rgbState()).assets
      .filter(item => item.asset === key).reduce((total, item) => total + amountOf(item.available), 0n)
    await expect.poll(readAmount, poll).toBe(recovered)
    const state = await assertRGBProofs(key, recovered)
    let returned = 0n
    for (const lock of state.locks || []) {
      if (lock.chain !== 'btc' || lock.scope !== 'current' || lock.reason !== 'rgb' || !lock.outpoint?.startsWith(child + ':')) continue
      const index = Number(lock.outpoint.split(':')[1])
      assert.ok(Number.isSafeInteger(index) && payout.outs[index]?.script.toString('hex') === walletScript)
      for (const asset of lock.assets || []) {
        assert.equal(asset.asset, key)
        assert.equal(asset.precision, 0)
        returned += amountOf(asset.amount)
      }
    }
    assert.equal(returned, amount, 'the recovered RGB must be on the approved child, not only in a displayed total')

    phase = 'no-replay-after-cold-reopen'
    assert.deepEqual(packagesByID.get(child), { count: 1, size: 1 })
    assert.equal(malformedPosts, 0)
    live = await reopenPage()
    assert.equal(live.context(), context)
    await showPrivate()
    // Withdrawal completion and RGB carrier verification are independent.
    // Keep one original deadline; never poll the balance until it matches.
    let withdrawn = false, readyView
    phase = 'replay-withdrawal-complete'
    await expect.poll(async () => {
      if (!withdrawn) {
        if ((await preview()).complete !== true) return false
        withdrawn = true
      }
      phase = 'replay-rgb-view'
      const view = await rgbState()
      phase = 'replay-rgb-scope'
      const original = state.lock_scope, selected = view.lock_scope
      assert.ok(original && selected && original.network === config.Chain &&
        original.account_index === recovery.account && Number.isSafeInteger(original.wallet_id) &&
        selected.network === original.network && selected.account_index === original.account_index &&
        selected.wallet_id === original.wallet_id, 'cold RGB proof must use the original wallet scope')
      phase = 'replay-rgb-health'
      assert.equal(view.error_code, '')
      assert.equal(typeof view.syncing, 'boolean')
      phase = 'replay-rgb-syncing'
      if (view.syncing) return false
      readyView = view
      return true
    }, poll).toBe(true)
    phase = 'replay-wallet-proof'
    await assertRGBProofs(key, recovered, readyView)
    phase = 'no-replay-after-cold-reopen'
    assert.deepEqual(packagesByID.get(child), { count: 1, size: 1 }, 'cold reopen must not publish the original child a second time')
    assert.equal(malformedPosts, 0)
    console.log(JSON.stringify({ event: 'private-rgb-offline-recovery', exact: true, core_peer_fenced: true, withdrawn: true, no_replay: true }))
    return live
  } catch {
    // Preserve the exact phase, never browser Call Logs or fixture secrets.
    throw new Error('owned private RGB offline recovery failed at ' + phase)
  } finally {
    detach()
  }
}

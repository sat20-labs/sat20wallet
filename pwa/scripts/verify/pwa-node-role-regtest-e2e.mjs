import assert from 'node:assert/strict'
import { expect } from '@playwright/test'
import { address as bitcoinAddress, networks, Transaction } from 'bitcoinjs-lib'
import { waitForAccountWrite } from './account-management-usage-e2e.mjs'

export const pwaNodeRoleEnv = 'SAT20_REAL_PWA_NODE_ROLE'
export const pwaNodeRoleCases = Object.freeze([
  'Settings PWA: Core STAKE confirms on owned H1 Regtest',
  'Settings PWA: Core UNSTAKE confirms and returns collateral on owned H1 Regtest',
  'Settings PWA: Miner STAKE confirms on owned H1 Regtest',
  'Settings PWA: Miner UNSTAKE confirms and returns collateral on owned H1 Regtest',
])

const hash = /^[0-9a-f]{64}$/
const pub = /^(02|03)[0-9a-f]{64}$/
const outpoint = /^[0-9a-f]{64}:\d+$/
const poll = { timeout: 180000, intervals: [250, 500, 1000, 2000] }
const settle = { ...poll, timeout: 360000 }
const asset = 'ordx:f:dogcoin'
const amount = 1000
const amountStr = String(amount)
const elapsed = from => Math.round(performance.now() - from)

function ownedURL(value, path) {
  const url = new URL(value)
  assert.ok(url.protocol === 'http:' && ['127.0.0.1', '[::1]'].includes(url.hostname) &&
    url.port && url.pathname === path && !url.search && !url.hash && !url.username && !url.password)
  return url
}

async function secretFill(locator, value) {
  try { await locator.fill(value) }
  catch { throw new Error('owned role test wallet credential input failed') }
}

const goNode = page => page.evaluate(() => { location.hash = '#/wallet/setting/node' })
const button = (page, name) => page.getByRole('button', { name, exact: true })
const stakeButton = isCore => isCore ? 'Become Core Node' : 'Become Mining Node'
const spendInputs = tx => tx.ins.map(input => Buffer.from(input.hash).reverse().toString('hex') + ':' + input.index)
const tokenName = a => `${a.Name.Protocol}:${a.Name.Type}:${a.Name.Ticker}`

// A failed owned context is a hard teardown error, not another business failure.
export async function withNodeRoleContext(getPage, run) {
  let primary = false
  try {
    return await run()
  } catch (error) {
    primary = true
    throw error
  } finally {
    try {
      await getPage()?.context().close()
    } catch {
      console.error(JSON.stringify({ event: 'runner-cleanup-errors', count: 1,
        primary_preserved: primary, scope: 'owned-node-role-context' }))
      if (!primary) throw new Error('owned Settings node role context cleanup failed')
    }
  }
}

export async function runPwaNodeRoles(t, fixture) {
  const { check, device, catalog, walletCall, accountCall } = t
  const f = fixture.nodeRoleRegtest
  assert.equal(process.env[pwaNodeRoleEnv], '1')
  assert.equal(fixture.config.Chain, 'regtest')
  assert.equal(fixture.activation_height, 1)
  assert.equal(fixture.pos_v2_active, true)
  assert.equal(fixture.node_count, 2)
  assert.equal(fixture.realBitcoinControl, true)
  assert.ok(!fixture.existingPwaURL && !fixture.marketRoot && !fixture.dappRoot)
  assert.equal(f.asset, asset)
  assert.equal(f.amount, amount)
  assert.deepEqual(f.actors.map(actor => actor.role), ['core', 'miner'])
  for (const key of ['address', 'pubkey', 'peer', 'channel', 'mintUtxo']) {
    assert.equal(new Set(f.actors.map(actor => actor[key])).size, 2)
  }
  assert.equal(f.l2.length, 2)
  const l2 = f.l2.map(url => ownedURL(url, '/regtest'))
  assert.notEqual(l2[0].origin, l2[1].origin)
  const conf = fixture.config.IndexerL1
  assert.equal(conf.Proxy, 'btc/regtest')
  const l1 = ownedURL(`${conf.Scheme}://${conf.Host}/${conf.Proxy}`, '/btc/regtest')
  const control = ownedURL(fixture.control_url, '/')
  const proof = ownedURL(fixture.nodeRoleProof, '/')
  assert.notEqual(control.origin, proof.origin)
  const request = async (base, path, body) => {
    const result = await fetch(new URL(base.pathname.replace(/\/$/, '') + path, base), {
      ...(body === undefined ? {} : {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
      }),
      redirect: 'error', signal: AbortSignal.timeout(body === undefined ? 15000 : 180000),
    })
    if (base === proof && result.status === 404) return null
    assert.ok(result.ok, `owned node-role service returned HTTP ${result.status} for ${path}`)
    return result.json()
  }
  const snapshot = async () => {
    const state = await request(control, '/snapshot', {})
    assert.ok(!state.error && hash.test(state.hash) && hash.test(state.l1?.hash))
    assert.ok(Array.isArray(state.l1.pending_txids))
    assert.deepEqual(state.nodes.map(node => node.role).sort(), ['bootstrap', 'core'])
    assert.ok(state.nodes.every(node => node.hash === state.hash && node.height === state.height &&
      node.api_height === state.height))
    return state
  }
  const confirmL1 = async (id, waitAnchors) => {
    const state = await request(control, '/confirm-l1', { wait_anchors: waitAnchors })
    assert.ok(!state.error)
    assert.ok(state.l1.confirmed_txids.includes(id), 'Bitcoin Core must confirm the exact submitted transaction')
    return state
  }
  const raw = async id => {
    assert.match(id, hash)
    const result = await request(l1, '/btc/rawtx/' + id)
    if (result.code !== 0) return null
    const tx = Transaction.fromHex(result.data)
    assert.equal(tx.getId(), id)
    return tx
  }
  const txInfo = (base, id) => request(base, '/btc/tx/simpleinfo/' + id)
  const confirmed = async (base, id) => {
    let result
    await expect.poll(async () => {
      result = await txInfo(base, id)
      return result.code === 0 && result.data?.txid === id &&
        result.data.confirmations > 0 && hash.test(result.data.block_hash)
    }, poll).toBe(true)
    return result.data
  }
  const bothConfirmed = async id => {
    assert.match(id, hash)
    let result
    await expect.poll(async () => {
      result = await request(proof, '/transaction/' + id)
      return result?.txid === id && hash.test(result.block) && Number.isSafeInteger(result.height)
    }, poll).toBe(true)
    return result
  }
  const descend = async (actor, payout) => {
    let pair
    await expect.poll(async () => {
      pair = await Promise.all(l2.map(async node => {
        const result = await request(node, '/v3/channel/ledger/' + actor.channel)
        if (result.code !== 0) return []
        return (result.data ?? []).filter(row => row.direction === 'descending' && row.l1TxId === payout)
      }))
      return pair.every(rows => rows.length === 1)
    }, poll).toBe(true)
    const [first, second] = pair.map(rows => rows[0])
    assert.deepEqual(first, second, 'both live indexers must agree on the payout-to-deAnchor mapping')
    assert.equal(first.channel, actor.channel)
    assert.match(first.nullDataUtxo, outpoint)
    const tx = await bothConfirmed(first.l2TxId)
    assert.equal(tx.height, first.l2Height)
    assert.equal(tx.redeemed, payout, 'the exact confirmed deAnchor must carry the UNSTAKE instruction')
    return tx
  }
  const roles = actor => Promise.all(l2.map(node => request(node, '/v3/miner/info/' + actor.pubkey)))
  const roleAbsent = result => result.code === -1 && result.msg === 'not found' && result.data === null
  const absent = async actor => {
    await expect.poll(async () => (await roles(actor)).every(roleAbsent), poll).toBe(true)
  }
  const present = async (actor, collateral, isCore) => {
    let pair
    await expect.poll(async () => {
      pair = await roles(actor)
      return pair.every(({ code, data }) => code === 0 && data?.AscendUtxo === collateral)
    }, poll).toBe(true)
    const [entry, peerEntry] = pair.map(result => result.data)
    assert.deepEqual(entry, peerEntry)
    assert.equal(entry.isCoreNode, isCore)
    assert.equal(entry.ServerNode, actor.peer)
    assert.equal(entry.ChannelAddr, actor.channel)
    assert.equal(entry.AssetName, asset)
    assert.equal(entry.AssetAmt, amountStr)
    assert.equal(entry.childCount, 0)
    assert.match(entry.AnchorTxId, hash)
    assert.ok(entry.AscendHeight >= 1)
    return entry
  }
  const checkCarrier = async (utxo, script) => {
    let data
    await expect.poll(async () => {
      const result = await request(l1, '/v3/utxo/info/' + utxo)
      if (result.code !== 0 || result.data?.Outpoint !== utxo) return false
      data = result.data
      return true
    }, poll).toBe(true)
    assert.equal(Buffer.from(data.PkScript, 'base64').toString('hex'), script)
    const matches = data.Assets.filter(a => tokenName(a) === asset)
    assert.equal(matches.length, 1)
    assert.equal(matches[0].Amount, amountStr)
    assert.equal(matches[0].BindingSat, 1)
  }
  const stakeLog = (page, actor) => page.evaluate(async key =>
    (await import('/lib/nodeStakeStorage.ts')).nodeStakeStorage.getNodeStakeData(key), actor.pubkey)
  const unstakeLogs = page => page.evaluate(async () =>
    (await import('/utils/operationLog.ts')).getOperationLogs()).then(items =>
    items.filter(item => item.kind === 'miner_unstake'))
  const walletAmount = async (page, actor) => {
    const result = await walletCall(page, 'getAssetAmount', actor.address, asset)
    return BigInt(result.availableAmt) + BigInt(result.lockedAmt)
  }
  const importActor = async (page, actor) => {
    assert.equal((await catalog(page)).length, 0, 'node role starts in an independent empty owned context')
    const secret = fixture.nodeRoleActors[actor.role]
    assert.ok(secret?.mnemonic && secret?.password && secret.address === actor.address)
    await page.evaluate(() => { location.hash = '#/import' })
    await secretFill(page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }), secret.mnemonic)
    await secretFill(page.getByLabel('New Wallet Password', { exact: true }), secret.password)
    await secretFill(page.getByLabel('Confirm Password', { exact: true }), secret.password)
    await button(page, 'Import Wallet').click()
    await expect.poll(() => page.evaluate(() => Boolean(window.__observedRootRecovery)), poll).toBe(true)
    assert.equal(await page.evaluate(() => window.__observedRootRecovery?.success === true &&
      !window.__observedRootRecovery?.error), true, 'owned role wallet root import must succeed')
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
    assert.equal((await walletCall(page, 'getWalletAddress', 0)).address, actor.address)
    const who = await page.evaluate(() => {
      const store = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return { network: store.network, address: store.address, pubkey: store.publicKey, index: store.accountIndex }
    })
    assert.deepEqual(who, { network: 'regtest', address: actor.address, pubkey: actor.pubkey, index: 0 })
    await waitForAccountWrite(page, accountCall)
    // Keep the normal lock implementation active, but select a user-facing
    // interval suitable for the chain settlement portions of this test.
    await page.evaluate(() => { location.hash = '#/wallet/setting' })
    await page.getByRole('button', { name: /Security Options/ }).click()
    const security = page.getByRole('heading', { name: 'Security Options', exact: true }).locator('../..').locator('..')
    await security.getByRole('combobox').click()
    await page.getByRole('option', { name: '15 minutes', exact: true }).click()
  }
  const roleCheck = (name, op) => check(name, async () => {
    let phase = 'preflight'
    try { return await op(step => { phase = step }) }
    catch { throw Object.assign(new Error('owned Settings node role case failed'), { rolePhase: phase }) }
  })
  const confirmDialog = async (page, label, description, result) => {
    await button(page, label).click()
    const dialog = page.getByRole('dialog')
    await expect(dialog).toContainText(description)
    const at = performance.now()
    await button(dialog, 'Confirm').click()
    await expect(dialog).toBeHidden()
    const feedback_ms = elapsed(at)
    await expect(page.getByText(result, { exact: true })).toBeVisible({ timeout: 120000 })
    return { feedback_ms, acknowledged_ms: elapsed(at) }
  }

  for (const [i, actor] of f.actors.entries()) {
    assert.match(actor.pubkey, pub)
    assert.match(actor.peer, pub)
    assert.match(actor.address, /^bcrt1p[0-9a-z]+$/)
    assert.match(actor.channel, /^bcrt1q[0-9a-z]+$/)
    assert.match(actor.mintUtxo, outpoint)
    assert.equal(fixture.config.Peers.filter(entry => entry.startsWith(i === 0 ? 'b@' : 's@') &&
      entry.split('@')[1] === actor.peer).length, 1)
    const isCore = i === 0
    const script = Buffer.from(bitcoinAddress.toOutputScript(actor.channel, networks.regtest)).toString('hex')
    assert.equal(Buffer.from(bitcoinAddress.toOutputScript(actor.address, networks.regtest)).toString('hex'), actor.payScript)
    let page, stake
    await withNodeRoleContext(() => page, async () => {
      await roleCheck(pwaNodeRoleCases[2 * i], async phase => {
        phase('wallet')
        page = await device()
        await importActor(page, actor)
        phase('starting-collateral')
        await absent(actor)
        await checkCarrier(actor.mintUtxo, actor.payScript)
        await expect.poll(() => walletAmount(page, actor), poll).toBe(BigInt(amount))
        assert.deepEqual((await snapshot()).l1.pending_txids, [])
        assert.equal(await stakeLog(page, actor), null)
        phase('stake-confirm')
        await goNode(page)
        const timings = await confirmDialog(page, stakeButton(isCore),
          isCore ? 'become a core node' : 'become a regular mining node', 'Node staking submitted successfully!')
        phase('stake-receipt')
        let receipt
        await expect.poll(async () => Boolean(receipt = await stakeLog(page, actor)), poll).toBe(true)
        assert.match(receipt.txId, hash)
        assert.match(String(receipt.resvId), /^\d+$/)
        assert.equal(receipt.isCore, isCore)
        assert.equal(receipt.assetName, asset)
        assert.equal(String(receipt.amt), amountStr)
        phase('stake-l1')
        const at = performance.now()
        await expect.poll(async () => (await snapshot()).l1.pending_txids, poll).toEqual([receipt.txId])
        const tx = await raw(receipt.txId)
        assert.ok(tx, 'Bitcoin Core relayed the exact UI receipt')
        assert.ok(tx.ins.every(input => input.witness.length > 0), 'the exact Bitcoin stake must be signed')
        assert.ok(spendInputs(tx).includes(actor.mintUtxo))
        const outs = tx.outs.map((output, vout) => ({ output, vout }))
          .filter(({ output }) => Buffer.from(output.script).toString('hex') === script)
        assert.equal(outs.length, 1, 'one L1 output must pay the exact node-role collateral channel')
        assert.equal(BigInt(outs[0].output.value), BigInt(amount))
        const collateral = `${receipt.txId}:${outs[0].vout}`
        const state = await confirmL1(receipt.txId, true)
        const l1Proof = await confirmed(l1, receipt.txId)
        await checkCarrier(collateral, script)
        phase('stake-anchor')
        const role = await present(actor, collateral, isCore)
        const anchors = state.anchors.filter(entry => entry.funding_outpoint === collateral)
        assert.equal(anchors.length, 1)
        assert.equal(anchors[0].txid, role.AnchorTxId)
        assert.equal(anchors[0].height, role.AscendHeight)
        assert.ok(anchors[0].outputs.some(output => output.pk_script === script), 'the Anchor must carry the verified collateral destination')
        const l2Proof = await bothConfirmed(role.AnchorTxId)
        assert.equal(l2Proof.height, role.AscendHeight)
        phase('stake-indexed-role')
        await expect.poll(() => walletAmount(page, actor), poll).toBe(0n)
        // Remount Settings: a receipt alone must not masquerade as an indexed role.
        await page.evaluate(() => { location.hash = '#/wallet' })
        await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
        await goNode(page)
        await expect(button(page, 'Unstake')).toBeEnabled({ timeout: 60000 })
        stake = { collateral, txid: receipt.txId, anchor: role.AnchorTxId }
        return { metrics: { ...timings, settlement_ms: elapsed(at), l1Tx: stake.txid,
          l1Block: l1Proof.block_hash, l2Tx: stake.anchor, l2Block: l2Proof.block,
          collateral, role: actor.role, amount } }
      })
      assert.ok(page && stake, 'UNSTAKE depends on a proved successful Settings STAKE in this same context')
      await roleCheck(pwaNodeRoleCases[2 * i + 1], async phase => {
        phase('unstake-confirm')
        assert.deepEqual((await snapshot()).l1.pending_txids, [])
        const before = new Set((await unstakeLogs(page)).map(row => row.id))
        const timings = await confirmDialog(page, 'Unstake', 'Confirm unstaking',
          'Unstaking submitted. Check the operation logs for the final result.')
        const uiTx = await page.locator('[role="alert"] span.font-mono').innerText()
        assert.match(uiTx, hash, 'Settings must show the first transaction of the submitted unstake')
        phase('unstake-l1')
        const at = performance.now()
        let payout
        await expect.poll(async () => {
          const state = await snapshot()
          assert.ok(state.l1.pending_txids.length <= 1,
            'only this confirmed operation may introduce a Bitcoin transaction')
          const [id] = state.l1.pending_txids
          if (!id) return false
          const tx = await raw(id)
          if (!tx) return false
          assert.ok(tx.ins.every(input => input.witness.length > 0), 'the exact Bitcoin payout must be signed')
          assert.ok(spendInputs(tx).includes(stake.collateral),
            'the actual Bitcoin payout must spend the exact STAKE collateral')
          payout = { id, tx }
          return true
        }, settle).toBe(true)
        if (uiTx !== payout.id) {
          // An unstake may first pay accumulated SatoshiNet fees. Do not count
          // that first transaction or a local log alone as the L1 redemption.
          await bothConfirmed(uiTx)
        }
        await confirmL1(payout.id, false)
        const paid = await confirmed(l1, payout.id)
        const candidates = payout.tx.outs.map((output, vout) => ({ output, vout }))
          .filter(({ output }) => Buffer.from(output.script).toString('hex') === actor.payScript &&
            BigInt(output.value) === BigInt(amount))
        assert.equal(candidates.length, 1, 'one actual Bitcoin output returns the stake to the original wallet')
        const payoutUtxo = `${payout.id}:${candidates[0].vout}`
        await checkCarrier(payoutUtxo, actor.payScript)
        phase('unstake-deanchor')
        const l2Proof = await descend(actor, payout.id)
        phase('unstake-indexed-role')
        await absent(actor)
        await expect.poll(() => walletAmount(page, actor), poll).toBe(BigInt(amount))
        await expect.poll(async () => {
          const added = (await unstakeLogs(page)).filter(row => !before.has(row.id))
          assert.ok(added.length <= 1)
          assert.notEqual(added[0]?.status, 'failed')
          return added[0]?.status
        }, poll).toBe('succeeded')
        await page.evaluate(() => { location.hash = '#/wallet' })
        await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible()
        await goNode(page)
        await expect(button(page, stakeButton(isCore))).toBeEnabled({ timeout: 60000 })
        return { metrics: { ...timings, settlement_ms: elapsed(at), l1Tx: payout.id,
          l1Block: paid.block_hash, l2Tx: l2Proof.txid, l2Block: l2Proof.block, firstTx: uiTx,
          payoutUtxo, collateralSpent: stake.collateral,
          role: actor.role, amount } }
      })
    })
    // If check ever changes to swallow failures, a contaminated role or L1
    // mempool still cannot leak into the next independently funded actor.
    await absent(actor)
    assert.deepEqual((await snapshot()).l1.pending_txids, [])
  }
}

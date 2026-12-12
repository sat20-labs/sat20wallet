import assert from 'node:assert/strict'
import test from 'node:test'
import { createHash } from 'node:crypto'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { finalizeFullWalletShared, fullWalletInventory, planFullWalletShared, readWalletLeafCases, runFullWalletShared,
  sharedRuntimeHash, verifyFullWalletSharedShape, verifySharedL2Witness } from './full-wallet-shared-e2e.mjs'

import { runSharedSmoke, sharedSmokePlan } from './full-wallet-shared-owner.mjs'

const hash = c => c.repeat(64)
const expected = Object.freeze({ hostId: '103', sourceHash: hash('a'), artifactHash: hash('c'), runNonce: hash('d'),
  evidenceRoot: '/data1/path-that-must-not-be-created/pwa-test-fixture' })
const unexpected = async () => assert.fail('The pure test cannot start/probe/fund/participate in a real round')
const unused = { expected, startRound: unexpected, validateEpoch: unexpected, prepareJourney: unexpected,
  validateActors: unexpected, runStep: unexpected }

test('all unbound stages are inventoried explicitly and cannot start a round', async () => {
  const r = await runFullWalletShared(unused)
  assert.equal(r.status, 'incomplete')
  assert.equal(r.counts.PASS, 0)
  assert.equal(r.stages.guardian, 'BLOCKED')
  assert.equal(r.rows.find(row => row.stage === 'guardian').required, false)
  assert.equal(fullWalletInventory.length, r.stageCounts.BLOCKED)
})

test('cannot attach arbitrary Go/browser names; known joint stages never omit a sibling', () => {
  assert.throws(() => planFullWalletShared({ 'btc-send': { goTest: 'TestSynthetic' } }), /unknown-exact/)
  assert.throws(() => planFullWalletShared(['unknown']), /unknown-exact/)
  assert.throws(() => planFullWalletShared(['rgb-expand']), /unknown-exact/)
  const stages = planFullWalletShared(['channel-coop', 'rgb-priority', 'rgb-address'])
  const priority = stages.find(s => s.id === 'rgb-priority')
  assert.deepEqual(priority.leaves.map(l => l.coverage), ['rgb-l2-ordinary-send', 'rgb-spendable-backup-restore'])
  assert.deepEqual(stages.find(s => s.id === 'rgb-address').leaves.map(l => l.coverage), ['rgb-uda-direct'])
  const coop = stages.find(s => s.id === 'channel-coop')
  assert.equal(coop.env.SAT20_PWA_CLOSE_AFTER_SPLICE, '1')
  assert.equal(coop.leaves.length, 2)
  assert.ok(stages.find(s => s.id === 'tools').blocked.startsWith('existing-page'))
  assert.ok(stages.find(s => s.id === 'rgb-expand').blocked.startsWith('needs-pwa-'))
})

test('Go scope accepts only exactly framed named terminal, not parent/other/unframed output', () => {
  const name = 'Real named browser leaf'
  const string = JSON.stringify({ case: name, status: 'pass', duration_ms: 19, unexpected: 'private' })
  const out = [JSON.stringify({ Action: 'pass', Test: 'TestScoped' }),
    JSON.stringify({ Action: 'output', Test: 'TestOther', Output: string }),
    JSON.stringify({ Action: 'output', Test: 'TestScoped/Run', Output: `\t${string}\n` }),
    JSON.stringify({ Action: 'output', Test: 'TestScopedExtra', Output: string }),
    JSON.stringify({ Action: 'output', Test: 'TestScoped', Output: `irrelevant message ${string}` }),
  ].join('\n')
  assert.deepEqual(readWalletLeafCases(out, 'TestScoped'), [{ name, status: 'pass', durationMs: 19 }])
  assert.deepEqual(readWalletLeafCases(JSON.stringify({ case: name, status: 'running' })), [])
})

test('an enabled exact selector cannot certify a fixture without the 103 private owner scope', async () => {
  const r = await runFullWalletShared({ ...unused, enabled: ['btc-send'] })
  assert.equal(r.status, 'fail')
  assert.equal(r.stopped, 'round-readiness-unverified')
  assert.equal(r.stages['btc-send'], 'NOT_RUN')
  assert.equal(r.counts.PASS, 0)
})

test('missing services do not get a runtime fingerprint and a free-form final receipt never certifies', () => {
  assert.throws(() => sharedRuntimeHash({}), /services-unverified/)
  const asOf = { status: 'awaiting-owner-exit', workloadStatus: 'pass',
    fixed: { ...expected, evidenceRoot: '/data1/this-file-does-not-exist', ownerId: 'owner', roundId: 'round',
      btcAnchor: hash('1'), satsAnchor: hash('2'), btcAnchorHeight: 1, satsAnchorHeight: 1, runtimeHash: hash('3') }, cleanup: { closed: true } }
  assert.equal(finalizeFullWalletShared(asOf, { ...asOf.fixed, expected: asOf.fixed,
    ownedDone: { started: true, sealed: true, error: null, signal: null, exitCode: 0 },
    startedMs: Date.now(), interrupted: false }).status, 'fail')
})

test('one durable L2 pair survives transient process restarts, but different stores/config cannot', () => {
  const services = {
    bitcoind: { ownedProcess: hash('1') }, indexer: { ownedProcess: hash('2') }, electrs: { ownedProcess: hash('3') },
    core: { durableScope: hash('4'), configHash: hash('5'), roleIdentity: hash('6'), ownedProcess: hash('a') },
    bootstrap: { durableScope: hash('7'), configHash: hash('8'), roleIdentity: hash('9'), ownedProcess: hash('b') },
  }
  const restart = { ...services, core: { ...services.core, ownedProcess: hash('c') } }
  assert.equal(sharedRuntimeHash(restart), sharedRuntimeHash(services))
  assert.notEqual(sharedRuntimeHash({ ...restart, core: { ...restart.core, configHash: hash('d') } }), sharedRuntimeHash(services))
  assert.notEqual(sharedRuntimeHash({ ...restart, core: { ...restart.core, durableScope: hash('e') } }), sharedRuntimeHash(services))
})

test('matching privately written empty summary cannot sign off a frozen complete matrix', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pwa-summary-negative-'))
  try {
    const fixed = { ...expected, ownerId: 'owner', roundId: 'round', btcAnchor: hash('1'), satsAnchor: hash('2'),
      btcAnchorHeight: 1, satsAnchorHeight: 1, runtimeHash: hash('3') }
    const shared = { status: 'awaiting-owner-exit', workloadStatus: 'pass', fixed,
      enabled: [], rows: [], stages: {}, counts: {}, stageCounts: {},
      runFingerprint: createHash('sha256').update(JSON.stringify(fixed)).digest('hex'),
      cleanup: { closed: true, ownerId: fixed.ownerId, roundId: fixed.roundId, runNonce: fixed.runNonce } }
    const tmpSummary = join(dir, 'summary.json')
    writeFileSync(tmpSummary, JSON.stringify({ runDir: fixed.evidenceRoot, status: 'awaiting-owner-exit',
      workloadStatus: 'pass', fullWalletShared: shared }), { mode: 0o600 })
    const mirror = JSON.parse(readFileSync(tmpSummary, 'utf8'))
    assert.deepEqual(mirror.fullWalletShared, shared)
    assert.equal(verifyFullWalletSharedShape(mirror.fullWalletShared), false)
    const finalized = finalizeFullWalletShared(mirror.fullWalletShared, { ...fixed, expected: fixed,
      ownedDone: { started: true, sealed: true, error: null, signal: null, exitCode: 0 },
      startedMs: Date.now(), interrupted: false })
    assert.equal(finalized.finalizationIssue, 'summary-inventory-mismatch')
  } finally {
    rmSync(dir, { recursive: true })
  }
})

test('real indexer DTOs prove an exact asset UTXO without reporting a block hash', () => {
  const txid = hash('1')
  const output = { outpoint: txid + ':0', sats: 12000, script: '5120' + 'aa'.repeat(32),
    assets: [{ name: 'ordx:f:witness', amount: '5', precision: 0, bindingSat: 1 }] }
  const sats = { height: 8, hash: hash('2'),
    criticalIndexed: { height: 7, hash: hash('3'), txid, txIndex: 1, vout: 0, blockOutput: output } }
  const role = () => ({ witnessBlockHash: hash('3'),
    indexed: { height: 7, output: { ...output, utxoId: ((7n << 35n) | (1n << 18n)).toString() } },
    nativeOutput: { ...output, confirmations: 2, bestBlock: hash('2') } })
  const services = { core: role(), bootstrap: role() }
  assert.equal(verifySharedL2Witness(sats, services, 1), true)
  services.bootstrap.indexed.output.utxoId = '0'
  assert.equal(verifySharedL2Witness(sats, services, 1), false)
  services.bootstrap = role()
  services.bootstrap.nativeOutput.assets = [{ ...output.assets[0], amount: '6' }]
  assert.equal(verifySharedL2Witness(sats, services, 1), false)
})

test('native Boot/Prepare marker alone never enables the two existing browser wrappers', () => {
  const nonexistent = join(tmpdir(), 'pwa-shared-native-proof-does-not-exist')
  const plan = sharedSmokePlan(nonexistent)
  assert.equal(plan.native.status, 'blocked')
  assert.equal(plan.startTopology, false)
  assert.deepEqual(plan.tests.map(c => [c.id, c.browserLeaves.length, c.status]),
    [['account', 2, 'BLOCKED'], ['btc-send', 4, 'BLOCKED']])
})

// Synthetic marker text only. Nothing is compiled or executed from this
// directory; the production workspace is neither written nor copied.
function smokeMarkerFixture(t, { nativeRune = true, browserRune = true, runeWrapper = true } = {}) {
  const walletRoot = mkdtempSync(join(tmpdir(), 'pwa-smoke-markers-'))
  t.after(() => rmSync(walletRoot, { recursive: true, force: true }))
  const sdkRoot = join(walletRoot, 'sdk')
  const e2e = join(sdkRoot, 'e2e')
  mkdirSync(sdkRoot, { mode: 0o700 })
  mkdirSync(e2e, { mode: 0o700 })
  const writeMarker = (file, lines) =>
    writeFileSync(join(e2e, file), lines.join('\n'), { mode: 0o600, flag: 'wx' })
  writeMarker('pwa_shared_smoke_test.go', [
    'const pwaSharedSmokeReceiptVersion = 1',
    'const fixtureOnly = "SAT20_REAL_PWA_SHARED_REQUEST"',
    'func TestPWARegtestSharedSmokeBoot(',
    'func TestPWARegtestSharedSmokePrepare(',
  ])
  writeMarker('pwa_regtest_ui_test.go', [
    'const pwaSharedSmokeBrowserHooksV1 = true',
    ...(browserRune ? ['const pwaSharedRuneBrowserHookV1 = true'] : []),
    ...(runeWrapper ? ['func TestPWARegtestRuneOpenBrowser('] : ['func TestPWARegtestRunesEtchMintBrowser(']),
  ])
  if (nativeRune) writeMarker('pwa_runes_shared_test.go', ['const pwaSharedRuneNativeV1 = true'])
  return { walletRoot, sdkRoot }
}

test('Runes extends the same two-stage six-leaf plan by one exact leaf only when selected', t => {
  const { sdkRoot } = smokeMarkerFixture(t)
  const base = sharedSmokePlan(sdkRoot)
  const extended = sharedSmokePlan(sdkRoot, { includeRunes: true })
  assert.equal(base.native.status, 'available')
  assert.equal(extended.native.status, 'available')
  assert.deepEqual(base.tests.map(({ id, browserLeaves }) => [id, browserLeaves.length]), [
    ['account', 2], ['btc-send', 4],
  ])
  assert.deepEqual(extended.tests, [...base.tests, {
    id: 'runes-etch-mint',
    goTest: 'TestPWARegtestRuneOpenBrowser',
    browserLeaves: ['Mint PWA: Runes open terms etch and mint confirm on Bitcoin and survive reload'],
    status: 'NOT_RUN',
  }])
  assert.equal(base.startTopology, false)
  assert.equal(extended.startTopology, false)
  assert.deepEqual(extended.sharedTopology, base.sharedTopology)
  assert.deepEqual(extended.prerequisites, base.prerequisites)
})

test('the explicit Runes run fails closed before invoking any callback if either marker or the exact wrapper is missing', async t => {
  for (const incompleteness of [{ nativeRune: false }, { browserRune: false }, { runeWrapper: false }]) {
    const { walletRoot, sdkRoot } = smokeMarkerFixture(t, incompleteness)
    const base = sharedSmokePlan(sdkRoot)
    assert.deepEqual(base.tests.map(stage => stage.status), ['NOT_RUN', 'NOT_RUN'])
    const plan = sharedSmokePlan(sdkRoot, { includeRunes: true })
    assert.equal(plan.native.status, 'blocked')
    assert.equal(plan.native.reason, 'missing-native-shared-runes-owned-proof-v1')
    assert.deepEqual(plan.tests.map(stage => stage.status), ['BLOCKED', 'BLOCKED', 'BLOCKED'])
    const blocked = await runSharedSmoke({ walletRoot, includeRunes: true, ownedRunDir: '',
      startLocal: unexpected, runBuild: unexpected, beforeNative: unexpected, runNative: unexpected })
    assert.equal(blocked.status, 'blocked')
    assert.equal(blocked.startTopology, false)
    assert.equal(blocked.closeConfirmed, false)
  }
})

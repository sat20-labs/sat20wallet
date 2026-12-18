#!/usr/bin/env node
import assert from 'node:assert/strict'
import { spawn, spawnSync } from 'node:child_process'
import { createHash, randomBytes, randomUUID } from 'node:crypto'
import { chmodSync, closeSync, constants, existsSync, fstatSync, lstatSync, mkdtempSync, openSync, readFileSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { open } from 'node:fs/promises'
import { createServer, isIP } from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, isAbsolute, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { performance } from 'node:perf_hooks'
import { startLinuxOwned, startLocalRealRegtest, checkLocalRealDependencies, regtestCorePubKey } from './local-real-regtest.mjs'

const scriptDir = dirname(fileURLToPath(import.meta.url))
export const pwaRoot = resolve(scriptDir, '../..')
export const workspaceRoot = resolve(pwaRoot, '../..')

const fixedAccountUsageTests = ['TestSDKPWARealRegtestFixedAccountManagementBrowser']
const forceCloseCSVCase = 'TestSDKPWARealRegtestForceCloseCSVBrowser'
const rgbCrossLayer = 'TestSDKPWARealRegtestRGBCrossLayerBrowser'
const rgbExpand = 'TestSDKPWARealRegtestRGBExpand'
const rgbExpandPageStage = 'pwa-rgb-expand-page'
const rgbExpandPageTest = 'TestPWARegtestRGBExpandBrowser'
const rgbExpandPageEnv = 'SAT20_REAL_PWA_RGB_EXPAND_PAGE'
const rgbOfflineCloseStage = 'pwa-rgb-offline-force-close'
const rgbOfflineCloseTest = 'TestPWARegtestRGBOfflineCloseBrowser'
const rgbOfflineCloseEnv = 'SAT20_REAL_PWA_RGB_OFFLINE_CLOSE'
const guardianCase = 'TestSDKPWARealRegtestGuardianRecoveryBrowser'
const rgbMarketLimitStage = 'pwa-rgb-market-limit'
const rgbMarketLimitTest = 'TestSDKPWARealRegtestRGBLimitOrderTradeBrowser'
const rgbMarketLaunchStage = 'pwa-rgb-market-launchpool'
const rgbMarketLaunchTest = 'TestPWARegtestRGBLaunchBrowser'
const rgbMarketAmmStage = 'pwa-rgb-market-amm'
const rgbMarketAmmTest = 'TestSDKPWARealRegtestAMMBrowser'
const rgbMarketSharedStage = 'pwa-rgb-market-shared'
const rgbMarketSharedTest = 'TestPWARegtestRGBMarketBrowser'
const rgbPriorityStage = 'pwa-rgb-priority-new'
const rgbPriorityTest = 'TestPWARegtestRGBPriorityBrowser'
const rgbBackupStage = 'pwa-rgb-priority-backup'
const rgbBackupTest = 'TestPWARegtestRGBBackupBrowser'
const officialOutStage = 'pwa-rgb-official-invoice-out'
const officialOutTest = 'TestSDKPWARealRegtestRGBOfficialInvoiceOutNoExpiry'
const officialOutAcceptStage = 'pwa-rgb-official-invoice-out-accept'
const officialOutAcceptTest = 'TestSDKPWARealRegtestRGBOfficialInvoiceOutAccept'
const officialRoundTripStage = 'pwa-rgb-official-round-trip'
const officialRoundTripTest = 'TestSDKPWARealRegtestRGBOfficialRoundTrip'
const officialBlindStage = 'pwa-rgb-official-blind-prepare'
const officialBlindTest = 'TestSDKPWARealRegtestRGBOfficialBlindPrepare'
const officialOutStages = new Map([
  [officialOutStage, officialOutTest],
  [officialOutAcceptStage, officialOutAcceptTest],
  [officialRoundTripStage, officialRoundTripTest],
  [officialBlindStage, officialBlindTest],
])
const officialOutTests = [...officialOutStages.values()]
const officialInvoiceStage = 'pwa-rgb-official-invoice-in'
const officialInvoiceTest = 'TestSDKPWARealRegtestRGBOfficialInvoiceIn'
const miningCase = 'TestSDKPWARealRegtestMiningBrowser'
const miningFixtureEnv = 'SAT20_PWA_MINING_FIXTURE'
const rgbFullCase = 'TestSDKPWARealRegtestRGBBrowser'
const rgbChildInvoiceStage = 'pwa-rgb-child-invoice'
const rgbChildInvoiceTest = 'TestPWARegtestRGBChildBrowser'
const nodeRoleStage = 'pwa-node-role-regtest'
const nodeRoleTest = 'TestPWARegtestNodeRoleBrowser'
const nodeRoleEnv = 'SAT20_REAL_PWA_NODE_ROLE'
const faucetStage = 'pwa-faucet-regtest'
const faucetTest = 'TestPWARegtestFaucetBrowser'
const faucetEnv = 'SAT20_REAL_PWA_FAUCET'
const dappSatsStage = 'pwa-dapp-l2-signing'
const dappSatsTest = 'TestPWARegtestDappSatsBrowser'
const dappSatsEnv = 'SAT20_REAL_PWA_DAPP_SATS'
const fundedReleaseStage = 'pwa-release-funded'
const fundedReleaseTest = 'TestPWAFundedReleaseBrowser'
const fundedReleaseEnv = 'SAT20_REAL_PWA_FUNDED_RELEASE'
const fundedReleaseNodeBase = 30350
const fundedReleaseProxyPorts = [30143, 30253, 30262, 30263]
const mainWalletStage = 'pwa-main-wallet-funds'
const mainWalletTest = 'TestPWARegtestMainWalletBrowser'
const mainWalletEnv = 'SAT20_REAL_PWA_MAIN_WALLET'
const mainWalletCases = Object.freeze([
  'POS PWA: v2 asset splicing-in preserves quantities and signed outpoints',
  'Funds PWA: private ORDX unlock and lock restore the channel balance',
  'Funds PWA: private ORDX splicing-out returns confirmed Bitcoin assets',
  'POS PWA: v2 BTC deposit reaches the wallet through the public channel',
  'Funds PWA: public BTC withdrawal returns confirmed Bitcoin funds',
  'POS PWA: v2 asset deposit reaches the wallet through the public channel',
  'Funds PWA: public ORDX withdrawal returns confirmed Bitcoin assets',
  'Funds PWA: ordinary SatoshiNet ORDX Send confirms the payout and survives reload',
])
const rgbOrdinarySendStage = 'pwa-rgb-ordinary-send'
const rgbOrdinarySendTest = 'TestPWARegtestRGBOrdinarySendsBrowser'
const rgbOrdinarySendCases = Object.freeze([
  'RGB PWA: ordinary IFA Direct sends 10 and preserves inflation control',
  'RGB PWA: ordinary IFA manual Witness sends 10 and preserves inflation control',
  'RGB PWA: first ordinary UDA Direct sends its single allocation',
  'RGB PWA: first ordinary UDA manual Witness sends its single allocation',
])

const rgbColdProbeStage = 'pwa-rgb-cold-probe'
const rgbColdProbeTest = 'TestPWARegtestRGBColdProbe'
const rgbColdProbeEnv = 'SAT20_REAL_PWA_RGB_COLD_PROBE'
const rgbColdProbeCases = Object.freeze([
  'RGB PWA: first Witness receive settles after a same-backup cold reopen without a prior checkpoint',
  'RGB PWA: two independently relayed Witness invoices survive one sender cold reopen and each broadcast once',
])
const coldCheckpointCase = 'RGB PWA: first Witness receive settles after a same-backup cold reopen with a canonical local checkpoint'
const coldCheckpointMode = 'checkpoint-only'
const coldFlags = new Map([
  ['--rgb-cold-existing-checkpoint', coldCheckpointMode],
  ['--rgb-cold-no-checkpoint', 'no-checkpoint-only'],
  ['--rgb-cold-two-relayed', 'two-relayed-only'],
])
const coldLeavesByMode = new Map([
  [coldCheckpointMode, coldCheckpointCase],
  ['no-checkpoint-only', rgbColdProbeCases[0]],
  ['two-relayed-only', rgbColdProbeCases[1]],
])
const coldSelection = options => options.coldProbe ? options.coldMode ?? true : false
const coldCases = mode => coldLeavesByMode.has(mode) ? [coldLeavesByMode.get(mode)] : rgbColdProbeCases
const coldRelayReasons = new Set([
  'fixture-or-cleanup', 'fixture-not-ready', 'traffic-observer-unverified', 'cold-cohort-not-established',
  'both-real-acks-not-proven', 'broadcast-count-or-order', 'post-ack-window-unverified', 'settlement-unverified',
  'chain-or-custody-unverified', 'both-acks-zero-broadcast-locks-held', 'zero-broadcast-locks-changed',
  'one-of-two-broadcast', 'broadcast-chain-observations-disagree',
])
const coldNotRunReasons = new Set([
  'owned-browser-unavailable', 'owned-bitcoin-state-unavailable-or-pending', 'phase-did-not-reach-case',
])
const rgbAccountProxyStage = 'pwa-rgb-account-proxy'
const rgbAccountProxyTest = 'TestPWARegtestRGBAccountProxyBrowser'
const rgbAccountProxyLeaves = Object.freeze([
  'RGB PWA: two devices converge root and child RGB data on reconnect and sync the original child spend',
  'RGB PWA: Witness Proxy Invoice cold-reopens before ACK and broadcasts the original once',
  'RGB PWA: Witness Proxy Invoice receiver rejection releases the original inputs without broadcast',
  'RGB PWA: Blind Proxy Invoice cold-reopens before ACK and broadcasts the original once',
  'RGB PWA: prepared Blind Proxy Invoice can continue after reopening from the pending list',
  'RGB PWA: one Witness Proxy batch cold-reopens and broadcasts once after both original recipients acknowledge',
  'RGB PWA: another confirmed asset sends while original Proxy intents remain protected',
])
const rgbProxyIsoPhases = Object.freeze(['isolation-prepared', 'isolation-relayed', 'isolation-batch'])
const rgbProxyLeafFailures = [
  ['BLIND_COLD_REAL_ACK_ZERO_BROADCAST'],
  ['PROXY_PREPARED_CONTINUE_UNAVAILABLE', 'PROXY_PREPARED_CONFIRM_REFUSED', 'PROXY_PREPARED_ACK_ZERO_BROADCAST'],
  ['PROXY_WITNESS_BATCH_ACK_ZERO_BROADCAST'],
  ['PROXY_OTHER_CONFIRMED_ASSET_READ_ONLY'],
]
const rgbProxyNotRun = ['owned-browser-unavailable', 'owned-bitcoin-state-unavailable-or-pending', 'phase-did-not-reach-case']
const rgbProxyPhaseStatuses = ['pass', 'fail', 'not-hit', 'invalid', 'not-run']

export const rgbAccountProxyContract = Object.freeze({
  required: rgbAccountProxyLeaves, exact: true, ordered: true, isolationPhases: rgbProxyIsoPhases,
})

export function rgbProxyExecutionProved(row) {
  const exit = row?.processExit
  const evidence = row?.browserEvidence
  if (row?.test !== rgbAccountProxyTest || row.status !== 'pass' || row.exitCode !== 0 ||
      row.timedOut !== false || row.error != null || !row.tests?.passed?.includes(rgbAccountProxyTest) ||
      exit?.childStarted !== true || exit.state !== 'exited' || exit.exitCode !== 0 || exit.signal !== null ||
      exit.descendantCleanup !== 'confirmed' || exit.inspectionFailure != null ||
      evidence?.state !== 'recorded' || evidence.logicalBrowserClose !== true || evidence.cleanupWarning !== false) return false
  const { required, isolationPhases } = rgbAccountProxyContract
  const { leaves } = evidence
  if (!Array.isArray(leaves) || leaves.length !== required.length ||
      !leaves.every((leaf, i) => leaf?.name === required[i] && leaf.status === 'PASS')) return false
  const phases = leaves.at(-1).isolationPhases
  return Array.isArray(phases) && phases.length === isolationPhases.length &&
    phases.every((row, i) => row?.phase === isolationPhases[i] && row.status === 'pass')
}
const rgbAccountProxyRecheckStage = 'pwa-rgb-account-proxy-recheck'
const rgbManualColdStage = 'pwa-rgb-manual-cold'
const rgbManualFullColdStage = 'pwa-rgb-manual-cold-full'
const rgbManualFullColdCase = 'RGB PWA: full manual Witness Invoice without RGB change survives a same-revision cold reopen'
const rgbManualOfficialStage = 'pwa-rgb-manual-cold-official'
const rgbManualOfficialCase = 'RGB PWA: official no-expiry manual Witness Invoice survives a same-revision cold reopen'
const rgbManualColdBlindStage = 'pwa-rgb-manual-cold-blind'
const rgbManualColdBlindCase = 'RGB PWA: manual Blinded Invoice on an existing seal survives a same-revision cold reopen'
const isManualColdRecheck = mode => mode === 3 || mode === 4 || mode === 5 || mode === 6
const rgbRecheckEnv = 'SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK'
export const rgbManualColdContract = Object.freeze({ stage: rgbManualColdStage, exact: true, ordered: true,
  required: Object.freeze(['RGB PWA: manual Invoice survives a same-revision cold reopen',
    'RGB PWA: relayed Proxy and manual Invoice survive one same-account cold reopen']) })
export const rgbManualColdScopes = Object.freeze([
  Object.freeze({ mode: 'manual-cold', ...rgbManualColdContract }),
  Object.freeze({ mode: 'manual-cold-full', stage: rgbManualFullColdStage, exact: true, ordered: true,
    required: Object.freeze([rgbManualFullColdCase]) }),
  Object.freeze({ mode: 'manual-cold-official', stage: rgbManualOfficialStage, exact: true, ordered: true,
    official: true, required: Object.freeze([rgbManualOfficialCase]) }),
  Object.freeze({ mode: 'manual-cold-blind', stage: rgbManualColdBlindStage, exact: true, ordered: true,
    required: Object.freeze([rgbManualColdBlindCase]) }),
])
const rgbAccountSyncStage = 'pwa-rgb-account-sync-recheck'
const rgbSharedStage = 'pwa-rgb-shared-real'
const rgbSharedTest = 'TestPWARegtestRGBSharedBrowser'
const rgbSharedSpliceStage = 'pwa-rgb-shared-splice-recheck'
const rgbSharedSpliceTest = 'TestPWARegtestRGBSpliceBrowser'
const rgbOfflineBalanceCase = 'TestSDKPWARealRegtestRGBOfflineBalanceBrowser'
const v2SpliceCase = 'TestSDKPWARealRegtestChannelV2AssetSplicingBrowser'
const runeSendCase = 'TestSDKPWARealRegtestRunesDecimalSendBrowser'
const runeReturnCase = 'TestSDKPWARealRegtestRunesPremineReturnBrowser'
const channelCases = [
  'TestSDKPWARealRegtestChannelOpeningOrReadyBrowser',
  'TestSDKPWARealRegtestChannelSplicingBrowser',
  'TestSDKPWARealRegtestChannelSafetyBrowser',
  'TestSDKPWARealRegtestPrivateBTCRoundTripBrowser',
  'TestSDKPWARealRegtestPrivateBTCSplicingOutBrowser',
]
const [openingCase, spliceCase] = channelCases

// Each functional group owns fresh chains and runs its cases in this order.
const pwaGroups = [
  { id: 'wallet-and-dapp', cases: [
    'TestSDKPWARealRegtestWalletBasicAndBiometricBrowser',
    'TestSDKPWARealRegtestAssetContextStabilityBrowser',
    'TestSDKPWARealRegtestDappPermissionsBrowser',
  ] },
  { id: 'account-recovery-and-renewal', cases: fixedAccountUsageTests },
  { id: 'bitcoin-assets', cases: [
    'TestSDKPWARealRegtestBitcoinFundsSendBrowser',
    'TestSDKPWARealRegtestMintBrowser',
    'TestSDKPWARealRegtestBRC20ExistingTransferSendBrowser',
    'TestSDKPWARealRegtestBRC20BalanceSendBrowser',
    runeSendCase,
    runeReturnCase,
    'TestSDKPWARealRegtestRunesOpenMintSendBrowser',
    'TestSDKPWARealRegtestSPBrowser',
  ] },
  { id: 'rgb11-onchain', cases: [
    rgbFullCase,
    'TestSDKPWARealRegtestRGBIFAInflationBrowser',
    'TestSDKPWARealRegtestRGBAddressTransferBrowser',
    rgbChildInvoiceTest,
  ] },
  { id: 'rgb11-offline-display', cases: [rgbOfflineBalanceCase] },
  { id: 'satoshinet-and-btc-channel', cases: [
    'TestSDKPWARealRegtestSatoshiNetPlainSendBrowser', ...channelCases, forceCloseCSVCase,
  ] },
  { id: 'pos-v2', cases: [v2SpliceCase] },
  { id: 'rgb11-cross-layer', cases: [rgbCrossLayer, rgbExpand, rgbMarketLimitTest, rgbMarketLaunchTest, rgbMarketAmmTest, rgbMarketSharedTest, rgbPriorityTest, rgbBackupTest, rgbSharedTest, rgbSharedSpliceTest] },
  { id: 'btc-mining', cases: [miningCase] },
  { id: 'guardian-2of3', cases: [guardianCase], blockedReason: 'Guardian 2-of-3 is disabled in the SDK and PWA' },
]
const pwaTests = pwaGroups.flatMap(group => group.cases)
const separatePwaTests = [forceCloseCSVCase, rgbCrossLayer, rgbExpand, rgbMarketLimitTest, rgbMarketLaunchTest, rgbMarketAmmTest, rgbMarketSharedTest, rgbPriorityTest, rgbBackupTest, rgbChildInvoiceTest, rgbSharedTest, rgbSharedSpliceTest, rgbOfflineBalanceCase, guardianCase, ...fixedAccountUsageTests]
const pwaCanonicalTests = pwaTests.filter(test => !separatePwaTests.includes(test))
const sdkRequiredEnv = [
  'SAT20_REAL_BITCOIN_CLI',
  'SAT20_REAL_BITCOIN_DATADIR',
  'SAT20_REAL_BITCOIN_RPC_PORT',
  'SAT20_REAL_TEST_WALLETS',
  'SAT20_REAL_L1_INDEXER',
  'SAT20_REAL_ESPLORA',
  'SAT20_REAL_REGTEST_RUNTIME',
]
const exactSelector = names => `^(${names.join('|')})$`
const goFlags = ['-mod=readonly', '-p=1', '-parallel=1', '-failfast', '-json', '-count=1']
const coreBundleEnv = 'SAT20WALLET_E2E_ARTIFACTS'
const coreOutputEnv = 'SAT20_REAL_PWA_CORE_BUNDLE'
const firstBlockPOSEnv = 'SAT20_PWA_POS_V2_FROM_FIRST'

function goStage(id, repo, packageName, tests, timeout) {
  return {
    id, repo, cwd: resolve(workspaceRoot, repo), packageName, tests, timeout,
    timeoutMs: Number.parseInt(timeout, 10) * (timeout.endsWith('m') ? 60_000 : 1000),
    requires: repo === 'sat20wallet/sdk' ? sdkRequiredEnv : [],
  }
}

export function buildCommand(stage, env = process.env) {
  const tags = []
  if (stage.sharedSmokeNative) tags.push('-tags=pwa')
  else if (stage.tests.some(name => name === officialInvoiceTest || officialOutTests.includes(name))) tags.push('-tags=pwa,rgbinterop')
  else if (stage.tests.some(name => name.endsWith('Browser') || name === rgbExpand || name === rgbColdProbeTest)) {
    const guardian = stage.tests.includes(guardianCase)
    tags.push(guardian ? '-tags=pwa,guardian' : '-tags=pwa')
  }
  // Only shared journeys report a second native preparation after a sibling fails.
  const shared = stage.tests.includes(rgbMarketSharedTest) || stage.tests.includes(rgbPriorityTest)
  const flags = shared ? goFlags.filter(flag => flag !== '-failfast') : goFlags
  return [env.GO || 'go', 'test', ...tags, ...flags, `-timeout=${stage.timeout}`,
    '-run', exactSelector(stage.tests), stage.packageName]
}

// These selectors all use real Bitcoin Core and the real L1 indexer.
// Fake-L1/component suites remain available through their direct Go commands.
export const stageCatalog = [
  goStage('sdk-node-readiness', 'sat20wallet/sdk', './e2e', ['TestSDKPWARealRegtestNodeReadiness'], '60m'),
  goStage('sdk-rgb-closed-loop', 'sat20wallet/sdk', './e2e', ['TestSDKPWARealRegtestRGB11StandardRecoveryDirectReturn'], '60m'),
  goStage('sdk-assets', 'sat20wallet/sdk', './e2e', ['TestSDKPWARealRegtestL1AssetPreparation'], '60m'),
  goStage('sdk-wasm-real', 'sat20wallet/sdk', './e2e', ['TestSDKPWARealRegtestSDKWASMInterfacesBrowser'], '60m'),
  goStage('pwa-canonical', 'sat20wallet/sdk', './e2e', pwaCanonicalTests, '60m'),
  goStage('pwa-rgb-cross-layer', 'sat20wallet/sdk', './e2e', [rgbCrossLayer, rgbExpand], '60m'),
  goStage('pwa-force-close-csv', 'sat20wallet/sdk', './e2e', [forceCloseCSVCase], '60m'),
  goStage('pwa-fixed-account-usage', 'sat20wallet/sdk', './e2e', fixedAccountUsageTests, '60m'),
  goStage('sdk-rgb-derived-splice', 'sat20wallet/sdk', './e2e', ['TestSDKPWARealRegtestRGBDerivedSpliceAndSiblingRecipient'], '60m'),
  goStage('pwa-rgb-offline-balance', 'sat20wallet/sdk', './e2e', [rgbOfflineBalanceCase], '60m'),
  goStage('pwa-guardian-2of3', 'sat20wallet/sdk', './e2e', [guardianCase], '60m'),
]

const readiness = stageCatalog[0].tests[0]
const artifactFingerprintGuard = 'TestSDKPWARealRegtestArtifactFingerprintGuard'
const rgbPreparation = stageCatalog[1].tests[0]
const assetPreparation = stageCatalog[2].tests[0]
const accountPreparation = 'TestSDKPWARealRegtestFreshAccountPreparation'
const sdkWasmCase = stageCatalog[3].tests[0]

export function shouldStopBatchAfterGroup(result) {
  if (result?.error || result?.cleanupError) return true
  return Array.isArray(result?.executed) && result.executed.some(event =>
    event.status === 'fail' && [readiness, accountPreparation, assetPreparation].includes(event.test))
}

function crossExpandEdge(group, index) {
  return group.id === 'rgb11-cross-layer' && group.selectedTests.includes(rgbCrossLayer) &&
    group.selectedTests.includes(rgbExpand) && group.steps[index]?.id === rgbCrossLayer &&
    group.steps[index + 1]?.id === rgbExpand && group.steps[index + 1]?.purpose === 'case'
}

function crossExpandReceipt(output, token) {
  const pkg = 'github.com/sat20-labs/sat20wallet/sdk/e2e'
  let events
  try { events = output.split(/\r?\n/).filter(Boolean).map(line => JSON.parse(line)) }
  catch { return null }
  if (!events.every(event => event?.Action === 'build-output'
    ? typeof event.ImportPath === 'string' && typeof event.Output === 'string'
    : event?.Package === pkg && [undefined, artifactFingerprintGuard, rgbCrossLayer].includes(event.Test) &&
      (event.Action !== 'output' || typeof event.Output === 'string') &&
      ['start', 'run', 'output', 'pass', 'fail'].includes(event.Action))) return null
  const terminal = events.filter(event => ['run', 'pass', 'fail'].includes(event.Action))
  const expected = [['run', artifactFingerprintGuard], ['pass', artifactFingerprintGuard],
    ['run', rgbCrossLayer], ['fail', rgbCrossLayer], ['fail', undefined]]
  if (terminal.length !== expected.length || !terminal.every((e, i) => e.Action === expected[i][0] && e.Test === expected[i][1])) return null
  const cross = events.filter(e => e.Action === 'output' && e.Test === rgbCrossLayer)
  const receipts = cross.filter(e => /\bcross_expand_ready:/.test(e.Output))
  if (receipts.length !== 1) return null
  const receipt = /\bcross_expand_ready: ([0-9a-f-]{36}) ([0-9a-f]{64})\s*$/.exec(receipts[0].Output)
  if (!receipt || receipt[1] !== token || events.indexOf(receipts[0]) >= events.indexOf(terminal[3])) return null
  for (const role of ['core', 'bootstrap']) {
    const stops = cross.filter(e => e.Output.includes(`cross_expand_node_stopped: ${role}\n`))
    if (stops.length !== 1 || events.indexOf(stops[0]) >= events.indexOf(receipts[0])) return null
  }
  const cleanup = events.filter(e => e.Action === 'output' && !e.Test &&
    /^e2e-phase: name=runtime_cleanup elapsed_seconds=\d+(?:\.\d+)?\s*$/.test(e.Output))
  if (cleanup.length !== 1 || events.indexOf(cleanup[0]) <= events.indexOf(terminal[3]) ||
      events.indexOf(cleanup[0]) >= events.indexOf(terminal[4]) ||
      events.some(e => e.Action === 'output' && /clean owned E2E runtime:|panic:|test timed out/.test(e.Output))) return null
  return receipt[2]
}

export async function continueCrossExpand({ group, result, index, execution, token, output,
  idle, checkOwned, checkBaseline, runStep }) {
  const prior = result.executed.slice(0, -1)
  const exit = execution.processExit
  if (!token || !crossExpandEdge(group, index) || !idle() || result.status !== 'fail' || result.error || result.cleanupError ||
      prior.length !== index || !prior.every((e, i) => e.status === 'pass' && e.test === group.steps[i].id) ||
      execution.test !== rgbCrossLayer || execution.status !== 'fail' || execution.exitCode !== 1 || execution.timedOut !== false ||
      execution.error || exit?.childStarted !== true || exit.state !== 'exited' || exit.exitCode !== 1 ||
      exit.signal !== null || exit.descendantCleanup !== 'confirmed' || exit.inspectionFailure !== null) return false
  const hash = crossExpandReceipt(output(), token)
  if (!hash || !checkBaseline(hash) || !idle()) return false
  checkOwned()
  const resumed = await runStep(group.steps[index + 1], `resume:${token}:${hash}`)
  result.executed.push(resumed)
  return true
}
const dependentJourneys = [
  [runeSendCase, runeReturnCase],
  channelCases,
  [openingCase, spliceCase, forceCloseCSVCase],
  [openingCase, 'TestSDKPWARealRegtestV2AssetPreparation', v2SpliceCase],
  [openingCase, rgbCrossLayer],
  [openingCase, rgbExpand],
  [openingCase, rgbMarketLimitTest],
  [openingCase, rgbMarketLaunchTest],
  [openingCase, rgbMarketAmmTest],
  [openingCase, rgbMarketSharedTest],
  [openingCase, rgbPriorityTest],
  [openingCase, rgbBackupTest],
  [openingCase, rgbSharedTest],
  [openingCase, rgbSharedSpliceTest],
  [openingCase, sdkWasmCase],
]

export function buildGroups(stages, { reuseCore = true, coldMode } = {}) {
  const selected = stages.flatMap(stage => stage.tests)
  if (selected.includes(fundedReleaseTest)) {
    assert.deepEqual(selected, [fundedReleaseTest], 'funded release requires its exact owned bundle')
    return [{ id: fundedReleaseStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      satoshinetPortBase: fundedReleaseNodeBase,
      steps: [readiness, accountPreparation, assetPreparation, fundedReleaseTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === fundedReleaseTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest shared by both same-origin funded release builds',
    }]
  }
  if (selected.includes(rgbOfflineCloseTest)) {
    assert.deepEqual(selected, [rgbOfflineCloseTest], 'offline RGB recovery requires its exact owned bundle')
    return [{ id: rgbOfflineCloseStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, openingCase, rgbOfflineCloseTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === rgbOfflineCloseTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest for offline client and independently managed Core force close',
    }]
  }
  if (selected.includes(nodeRoleTest)) {
    assert.deepEqual(selected, [nodeRoleTest], 'Settings node roles require one exact owned browser bundle')
    return [{ id: nodeRoleStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, nodeRoleTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === nodeRoleTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest, two original nodes, and two independently funded Settings role actors',
    }]
  }
  if (selected.includes(faucetTest)) {
    assert.deepEqual(selected, [faucetTest], 'Faucet requires one exact owned browser bundle')
    return [{ id: faucetStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, faucetTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === faucetTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest with two nodes and an exclusive Faucet channel',
    }]
  }
  if (selected.includes(rgbExpandPageTest)) {
    assert.deepEqual(selected, [rgbExpandPageTest], 'RGB Expand requires one exact owned browser bundle')
    return [{ id: rgbExpandPageStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, rgbExpandPageTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === rgbExpandPageTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest with the original unexpanded RGB P2WSH input',
    }]
  }
  if (selected.includes(dappSatsTest)) {
    assert.deepEqual(selected, [dappSatsTest], 'SatoshiNet DApp signing is an exact bundle')
    return [{ id: dappSatsStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, dappSatsTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === dappSatsTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest with the original funded SatoshiNet owner and a signing-only browser',
    }]
  }
  if (selected.includes(mainWalletTest)) {
    assert.deepEqual(selected, [mainWalletTest], 'main-wallet funds is an exact owned bundle')
    return [{ id: mainWalletStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, openingCase, mainWalletTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === mainWalletTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest shared by private ORDX and both public asset lanes',
    }]
  }
  if (selected.includes(rgbOrdinarySendTest)) {
    assert.deepEqual(selected, [rgbOrdinarySendTest], 'ordinary RGB sends require their exact Go bundle')
    return [{ id: rgbOrdinarySendStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, rgbOrdinarySendTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === rgbOrdinarySendTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned H1 Regtest, four ordinary RGB sends across two funded root pairs',
    }]
  }
  if (selected.includes(rgbColdProbeTest)) {
    assert.deepEqual(selected, [rgbColdProbeTest], 'the two RGB cold probes require their exact Go bundle')
    return [{ id: rgbColdProbeStage, selectedTests: selected, reuseCore: true, regtestPOSV2Height: 1,
      steps: [readiness, accountPreparation, assetPreparation, rgbColdProbeTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === rgbColdProbeTest ? 'case' : 'prerequisite',
      })),
      isolation: coldMode ? 'one owned H1 Regtest, one exact cold probe'
        : 'one owned H1 Regtest, two exact cold probes with distinct actor pairs',
    }]
  }
  if (selected.length === 1 && selected[0] === rgbAccountProxyTest) {
    return [{ id: rgbAccountProxyStage, selectedTests: selected, reuseCore,
      steps: [readiness, accountPreparation, assetPreparation, rgbAccountProxyTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === rgbAccountProxyTest ? 'case' : 'prerequisite',
      })),
      isolation: 'one owned Regtest with separate account sync and Proxy Invoice wallets and funding',
    }]
  }
  if (selected.length === 1 && officialOutTests.includes(selected[0])) {
    const [invoiceTest] = selected
    const [id] = [...officialOutStages].find(([, test]) => test === invoiceTest)
    return [{ id, selectedTests: selected, reuseCore,
      steps: [readiness, accountPreparation, assetPreparation, invoiceTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === invoiceTest ? 'case' : 'prerequisite',
      })),
      isolation: id === officialRoundTripStage || id === officialBlindStage ? 'fresh local Regtest, one dedicated CLI signer, and fresh PWA browser storage' :
        'fresh local Regtest, private official CLI receiver, and fresh PWA browser storage',
    }]
  }
  if (selected.length === 1 && selected[0] === officialInvoiceTest) {
    return [{ id: officialInvoiceStage, selectedTests: selected, reuseCore,
      steps: [readiness, accountPreparation, assetPreparation, officialInvoiceTest].map(test => ({
        ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'),
        purpose: test === officialInvoiceTest ? 'case' : 'prerequisite',
      })),
      isolation: 'fresh local Regtest, dedicated descriptor signer, and fresh PWA browser storage',
    }]
  }
  const sdkGroups = selected.filter(test => !pwaTests.includes(test))
    .map(test => ({ id: test.replace(/^TestSDKPWARealRegtest/, ''), cases: [test] }))
  const groups = []
  for (const { id, cases, blockedReason } of [...sdkGroups, ...pwaGroups]) {
    const selectedTests = cases.filter(test => selected.includes(test))
    if (!selectedTests.length) continue
    if (blockedReason) {
      groups.push({ id, selectedTests, blockedReason, steps: [] })
      continue
    }

    const [first] = selectedTests
    let prerequisites = [readiness, accountPreparation, assetPreparation]
    if (selectedTests.some(test => [rgbFullCase, ...fixedAccountUsageTests].includes(test))) {
      prerequisites = [readiness, rgbPreparation, assetPreparation]
    }
    if (first === rgbOfflineBalanceCase) prerequisites = [readiness, accountPreparation]
    if (first === readiness) prerequisites = []
    else if (first === rgbPreparation) prerequisites = [readiness]
    else if (first === assetPreparation) prerequisites = [readiness, accountPreparation]

    const ordered = selectedTests.flatMap(test => {
      const journey = dependentJourneys.find(names => names.indexOf(test) > 0)
      return journey ? journey.slice(0, journey.indexOf(test) + 1) : [test]
    })
    const tests = [...new Set([...prerequisites, ...ordered])]
    const freshCore = id === 'rgb11-cross-layer'
    groups.push({ id, selectedTests,
      reuseCore: reuseCore && pwaTests.includes(first) && !freshCore,
      ...(id === 'pos-v2' ? { regtestPOSV2Height: 1 } : {}),
      steps: tests.map(test => {
        // The cross-layer guard validates each fresh pair before native preparation.
        // Shared journeys check the same guard as a fail-closed subtest
        // before any native preparation in their Go process.
        const testNames = freshCore && ![rgbMarketSharedTest, rgbPriorityTest, rgbBackupTest].includes(test)
          ? [artifactFingerprintGuard, test]
          : [test]
        return { ...goStage(test, 'sat20wallet/sdk', './e2e', testNames, '60m'),
          purpose: selectedTests.includes(test) ? 'case' : 'prerequisite' }
      }),
      isolation: 'fresh local Bitcoin Core, L1 indexer, Electrs, SatoshiNet/STP, wallets and browser storage',
    })
  }
  return groups
}

export function parsePort(value, fallback = 5189) {
  const text = value === undefined || value === null || value === '' ? String(fallback) : String(value)
  assert.match(text, /^\d+$/, 'PWA E2E port must be an integer')
  const port = Number(text)
  assert.ok(Number.isSafeInteger(port) && port >= 1 && port <= 65535, 'PWA E2E port must be from 1 to 65535')
  return port
}

export function sdkNodePorts(env = {}) {
  const raw = env.SAT20_REAL_SATOSHINET_PORT_BASE
  const text = raw === undefined || raw === '' ? '30250' : String(raw)
  assert.match(text, /^[+-]?\d+$/, 'SAT20_REAL_SATOSHINET_PORT_BASE must be an integer')
  const base = Number(text)
  assert.ok(Number.isSafeInteger(base) && base >= 1024 && base <= 65511,
    'SAT20_REAL_SATOSHINET_PORT_BASE must leave room for all node ports (1024..65511)')
  if (env.SAT20_REAL_SATOSHINET_ATTACH) {
    assert.equal(base, 30250, 'the existing SSH attach fixture requires the default SatoshiNet ports')
  }
  return [0, 1, 2, 3, 4, 10, 11, 12, 13, 14].map(offset => base + offset)
}

export function selectStages(ids, catalog = stageCatalog) {
  if (ids === null) return catalog.filter(stage => stage.id !== 'pwa-guardian-2of3')
  assert.ok(ids.length > 0, '--only needs at least one exact stage ID')
  assert.equal(new Set(ids).size, ids.length, '--only cannot repeat a stage ID')
  if (catalog === stageCatalog && ids.includes(fundedReleaseStage)) {
    assert.deepEqual(ids, [fundedReleaseStage], 'funded release cannot be mixed with another stage')
    return [goStage(fundedReleaseStage, 'sat20wallet/sdk', './e2e', [fundedReleaseTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbOfflineCloseStage)) {
    assert.deepEqual(ids, [rgbOfflineCloseStage], 'offline RGB recovery cannot be mixed with another stage')
    return [goStage(rgbOfflineCloseStage, 'sat20wallet/sdk', './e2e', [rgbOfflineCloseTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(nodeRoleStage)) {
    assert.deepEqual(ids, [nodeRoleStage], 'Settings node roles cannot be mixed with another stage')
    return [goStage(nodeRoleStage, 'sat20wallet/sdk', './e2e', [nodeRoleTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(faucetStage)) {
    assert.deepEqual(ids, [faucetStage], 'Faucet cannot be mixed with another stage')
    return [goStage(faucetStage, 'sat20wallet/sdk', './e2e', [faucetTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbExpandPageStage)) {
    assert.deepEqual(ids, [rgbExpandPageStage], 'RGB Expand cannot be mixed with another stage')
    return [goStage(rgbExpandPageStage, 'sat20wallet/sdk', './e2e', [rgbExpandPageTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(dappSatsStage)) {
    assert.deepEqual(ids, [dappSatsStage], 'SatoshiNet DApp signing cannot be mixed with another stage')
    return [goStage(dappSatsStage, 'sat20wallet/sdk', './e2e', [dappSatsTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(mainWalletStage)) {
    assert.deepEqual(ids, [mainWalletStage], 'main-wallet funds cannot be mixed with another stage')
    return [goStage(mainWalletStage, 'sat20wallet/sdk', './e2e', [mainWalletTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbOrdinarySendStage)) {
    assert.deepEqual(ids, [rgbOrdinarySendStage], 'ordinary RGB sends cannot be mixed with another stage')
    return [goStage(rgbOrdinarySendStage, 'sat20wallet/sdk', './e2e', [rgbOrdinarySendTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbColdProbeStage)) {
    assert.deepEqual(ids, [rgbColdProbeStage], 'the two RGB cold probes cannot be mixed with another stage')
    return [goStage(rgbColdProbeStage, 'sat20wallet/sdk', './e2e', [rgbColdProbeTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbAccountProxyStage)) {
    assert.deepEqual(ids, [rgbAccountProxyStage], 'the RGB account and Proxy stage must run on its own')
    return [goStage(rgbAccountProxyStage, 'sat20wallet/sdk', './e2e', [rgbAccountProxyTest], '60m')]
  }
  if (catalog === stageCatalog && ids.some(id => officialOutStages.has(id))) {
    assert.equal(ids.length, 1, 'the official RGB invoice-out stage must run on its own')
    const [id] = ids
    const test = officialOutStages.get(id)
    return [goStage(id, 'sat20wallet/sdk', './e2e', [test], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(officialInvoiceStage)) {
    assert.equal(ids.length, 1, 'the official RGB invoice stage must run on its own')
    return [goStage(officialInvoiceStage, 'sat20wallet/sdk', './e2e', [officialInvoiceTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbMarketLimitStage)) {
    assert.equal(ids.length, 1, 'the RGB Market Limit stage must run on its own')
    return [goStage(rgbMarketLimitStage, 'sat20wallet/sdk', './e2e', [rgbMarketLimitTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbMarketLaunchStage)) {
    assert.equal(ids.length, 1, 'the RGB Market Launchpool stage must run on its own')
    return [goStage(rgbMarketLaunchStage, 'sat20wallet/sdk', './e2e', [rgbMarketLaunchTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbChildInvoiceStage)) {
    assert.equal(ids.length, 1, 'the RGB child invoice stage must run on its own')
    return [goStage(rgbChildInvoiceStage, 'sat20wallet/sdk', './e2e', [rgbChildInvoiceTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbMarketAmmStage)) {
    assert.equal(ids.length, 1, 'the RGB Market AMM stage must run on its own')
    return [goStage(rgbMarketAmmStage, 'sat20wallet/sdk', './e2e', [rgbMarketAmmTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbMarketSharedStage)) {
    assert.equal(ids.length, 1, 'the RGB Market shared stage must run as one journey')
    return [goStage(rgbMarketSharedStage, 'sat20wallet/sdk', './e2e', [rgbMarketSharedTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbBackupStage)) {
    assert.equal(ids.length, 1, 'the RGB priority backup recheck must run on its own')
    return [goStage(rgbBackupStage, 'sat20wallet/sdk', './e2e', [rgbBackupTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbPriorityStage)) {
    assert.equal(ids.length, 1, 'new RGB priority leaves must run as one journey')
    return [goStage(rgbPriorityStage, 'sat20wallet/sdk', './e2e', [rgbPriorityTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbSharedSpliceStage)) {
    assert.equal(ids.length, 1, 'the shared RGB splice recheck must run as one journey')
    return [goStage(rgbSharedSpliceStage, 'sat20wallet/sdk', './e2e', [rgbSharedSpliceTest], '60m')]
  }
  if (catalog === stageCatalog && ids.includes(rgbSharedStage)) {
    assert.equal(ids.length, 1, 'the shared RGB stage must run as one journey')
    return [goStage(rgbSharedStage, 'sat20wallet/sdk', './e2e', [rgbSharedTest], '60m')]
  }
  const byId = new Map(catalog.map(stage => [stage.id, stage]))
  for (const id of ids) assert.ok(byId.has(id), `unknown stage ID: ${id}`)
  return catalog.filter(stage => ids.includes(stage.id))
}

export function configureStages(stages, env) {
  for (const key of ['SAT20_REAL_SATOSHINET_ATTACH', 'SAT20_REAL_RECOVERY_FIXTURES',
    'SAT20_REAL_SDK_WALLET_DIR', 'SAT20_REAL_PWA_EXISTING_URL', 'SAT20_REAL_REGTEST_RUNTIME',
    'SAT20_REAL_L1_INDEXER', 'SAT20_REAL_ESPLORA', 'SAT20_REAL_BITCOIN_DATADIR',
    coreBundleEnv, coreOutputEnv, firstBlockPOSEnv]) {
    assert.ok(!env[key], `${key} supplies external or retained state; local E2E creates its own environment`)
  }
  return stages
}

export function selectTests(stages, names) {
  if (names === null || names === undefined) return stages
  assert.ok(names.length > 0, '--tests needs at least one exact test name')
  assert.equal(new Set(names).size, names.length, '--tests cannot repeat a test name')
  const known = new Set(stages.flatMap(stage => stage.tests))
  for (const name of names) assert.ok(known.has(name), `unknown test in selected stages: ${name}`)
  return stages.map(stage => ({ ...stage, tests: stage.tests.filter(name => names.includes(name)) }))
    .filter(stage => stage.tests.length > 0)
}

export function parseGoJSON(text) {
  const events = []
  for (const line of text.split(/\r?\n/)) {
    if (!line) continue
    try {
      const item = JSON.parse(line)
      if (item && typeof item === 'object') events.push(item)
    } catch {
      // go test -json should be machine-readable; preserve malformed lines in
      // the private log and let expected-leaf validation fail closed.
    }
  }
  return events
}

export function summarizeGoJSON(text, expectedTests) {
  const events = parseGoJSON(text)
  const matching = events.filter(event => typeof event.Test === 'string' &&
    expectedTests.some(name => event.Test === name || event.Test.startsWith(`${name}/`)))
  const skipped = [...new Set(matching.filter(event => event.Action === 'skip').map(event => event.Test))]
  const failed = [...new Set(matching.filter(event => event.Action === 'fail').map(event => event.Test))]
  const passed = expectedTests.filter(name => matching.some(event => event.Test === name && event.Action === 'pass'))
  const missing = expectedTests.filter(name => !passed.includes(name))
  return { expected: expectedTests.length, passed, failed, skipped, missing, testEventCount: matching.length }
}

export function summarizeGoPhases(text) {
  const phases = new Map()
  let waitingForLock = false
  for (const { Output: output } of parseGoJSON(text)) {
    if (typeof output !== 'string') continue
    if (output.includes('waiting for the previous SatoshiNet E2E run and its nodes to exit')) waitingForLock = true
    const match = output.match(/\be2e-phase: name=([a-z_]+) elapsed_seconds=(\d+(?:\.\d+)?)(?:\s|$)/)
    if (!match) continue
    const [, name, seconds] = match
    const timing = phases.get(name) ?? { count: 0, durationMs: 0 }
    timing.count++
    timing.durationMs += Math.round(Number(seconds) * 1000)
    phases.set(name, timing)
    if (name === 'runtime_lock_wait') waitingForLock = false
  }
  return { phases: Object.fromEntries(phases), waitingForLock }
}

export function parseArguments(argv) {
  const options = { mode: 'run', only: null, tests: null, envFile: null, reuseCore: true }
  const flags = new Set()
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]
    if (arg === '--help' || arg === '-h') { options.mode = 'help'; continue }
    if (arg === '--rebuild-core') {
      assert.ok(options.reuseCore, '--rebuild-core may be provided once')
      options.reuseCore = false
      continue
    }
    if (arg === '--pwa-shared-smoke') {
      assert.ok(!options.sharedSmoke, '--pwa-shared-smoke may be provided once')
      options.sharedSmoke = true
      continue
    }
    if (arg === '--runes-only') {
      assert.ok(!options.runeOnly, '--runes-only may be provided once')
      options.runeOnly = true
      continue
    }
    if (arg === '--include-runes') {
      assert.ok(!options.includeRunes, '--include-runes may be provided once')
      options.includeRunes = true
      continue
    }
    if (arg === '--cross-expand-failure-probe') {
      assert.ok(!options.crossExpandProbe, '--cross-expand-failure-probe may be provided once')
      options.crossExpandProbe = true
      continue
    }
    if (arg === '--darwin-artifact-only') {
      assert.ok(!options.artifactOnly, '--darwin-artifact-only may be provided once')
      options.artifactOnly = true
      continue
    }
    if (arg === '--darwin-readiness-only') {
      assert.ok(!options.readinessOnly, '--darwin-readiness-only may be provided once')
      options.readinessOnly = true
      continue
    }
    if (coldFlags.has(arg)) {
      assert.ok(!options.coldMode, 'choose exactly one optional RGB cold leaf selector')
      options.coldMode = coldFlags.get(arg)
      continue
    }
    if (arg === '--darwin-iab') {
      assert.ok(!options.iab, '--darwin-iab may be provided once')
      options.iab = true
      continue
    }
    if (arg === '--darwin-fresh-account-only') {
      assert.ok(!options.freshAccountOnly, '--darwin-fresh-account-only may be provided once')
      options.freshAccountOnly = true
      continue
    }
    if (arg === '--plan' || arg === '--check') {
      assert.equal(options.mode, 'run', `${arg} cannot be combined with another mode`)
      options.mode = arg.slice(2)
      continue
    }
    if (arg === '--only' || arg === '--tests') {
      assert.ok(!flags.has(arg), `${arg} may be provided once`)
      flags.add(arg)
      const values = []
      while (argv[i + 1] && !argv[i + 1].startsWith('--')) values.push(...argv[++i].split(',').filter(Boolean))
      options[arg === '--only' ? 'only' : 'tests'] = values
      continue
    }
    if (arg === '--env-file' || arg === '--rgb-interop-config') {
      assert.ok(!flags.has(arg), `${arg} may be provided once`)
      flags.add(arg)
      assert.ok(argv[i + 1] && !argv[i + 1].startsWith('--'), `${arg} requires a path`)
      options[arg === '--env-file' ? 'envFile' : 'rgbInteropConfig'] = argv[++i]
      continue
    }
    throw new Error(`unknown option: ${arg}`)
  }
  assert.ok(!options.runeOnly || (options.sharedSmoke && !options.includeRunes),
    '--runes-only requires --pwa-shared-smoke without --include-runes')
  assert.ok(!options.includeRunes || options.sharedSmoke, '--include-runes requires --pwa-shared-smoke')
  if (options.mode === 'help') return options
  assert.ok(!options.coldMode || options.only?.includes(rgbColdProbeStage) && !options.sharedSmoke,
    'an RGB cold leaf selector needs its exact cold-probe stage and Go selector')
  if (options.sharedSmoke) {
    assert.ok(options.reuseCore && !options.only && !options.tests && !options.rgbInteropConfig &&
      !options.crossExpandProbe && !options.artifactOnly && !options.readinessOnly && !options.freshAccountOnly && !options.iab,
      '--pwa-shared-smoke has exactly two fixed cases and uses the original owned Core build')
    return options
  }
  if (options.crossExpandProbe) {
    assert.ok(options.mode === 'run' && !options.artifactOnly && !options.readinessOnly && !options.freshAccountOnly && !options.iab,
      'the CrossLayer failure probe requires a normal owned run')
    assert.deepEqual(options.only, ['pwa-rgb-cross-layer'])
    assert.deepEqual(options.tests, [rgbCrossLayer, rgbExpand])
  }
  if (options.artifactOnly) {
    assert.equal(process.platform, 'darwin', '--darwin-artifact-only requires Darwin')
    assert.ok(options.mode === 'run' && options.reuseCore, '--darwin-artifact-only requires the default Core build plan')
    assert.deepEqual(options.tests, [rgbOfflineBalanceCase], '--darwin-artifact-only requires exactly the offline RGB browser selector')
  }
  if (options.readinessOnly || options.freshAccountOnly) {
    const flag = options.freshAccountOnly ? '--darwin-fresh-account-only' : '--darwin-readiness-only'
    assert.equal(process.platform, 'darwin', `${flag} requires Darwin`)
    assert.ok(options.mode === 'run' && options.reuseCore && !options.artifactOnly &&
      !(options.readinessOnly && options.freshAccountOnly), `${flag} requires its own run with the default Core build plan`)
    assert.deepEqual(options.only, ['pwa-rgb-offline-balance'], `${flag} requires exactly the offline RGB stage`)
    assert.deepEqual(options.tests, [rgbOfflineBalanceCase], `${flag} requires exactly the offline RGB browser selector`)
  }
  if (options.iab) {
    assert.equal(process.platform, 'darwin', '--darwin-iab requires the Office Mac')
    assert.ok(options.reuseCore && !options.artifactOnly && !options.readinessOnly && !options.freshAccountOnly &&
      !options.rgbInteropConfig && !options.only && !options.tests, '--darwin-iab uses the original core and fixed shared preparation')
    options.only = ['pwa-rgb-offline-balance']
    options.tests = [rgbOfflineBalanceCase]
  }
  if (options.only?.includes(fundedReleaseStage)) {
    assert.deepEqual(options.only, [fundedReleaseStage], 'funded release cannot be mixed with another stage')
    assert.deepEqual(options.tests, [fundedReleaseTest], 'funded release requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'funded release requires its original owned fixture')
  }
  if (options.only?.includes(rgbOfflineCloseStage)) {
    assert.deepEqual(options.only, [rgbOfflineCloseStage], 'offline RGB recovery cannot be mixed with another stage')
    assert.deepEqual(options.tests, [rgbOfflineCloseTest], 'offline RGB recovery requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'offline RGB recovery requires its original owned fixture')
  }
  if (options.only?.includes(nodeRoleStage) || options.tests?.includes(nodeRoleTest)) {
    assert.deepEqual(options.only, [nodeRoleStage], 'Settings node roles require the exact standalone owned stage')
    assert.deepEqual(options.tests, [nodeRoleTest], 'Settings node roles require their exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab && !options.sharedSmoke, 'Settings node roles require the original owned fixture')
  }
  if (options.only?.includes(faucetStage) || options.tests?.includes(faucetTest)) {
    assert.deepEqual(options.only, [faucetStage], 'Faucet requires the exact standalone owned stage')
    assert.deepEqual(options.tests, [faucetTest], 'Faucet requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab && !options.sharedSmoke, 'Faucet requires the original owned fixture')
  }
  if (options.only?.includes(rgbExpandPageStage)) {
    assert.deepEqual(options.only, [rgbExpandPageStage], 'RGB Expand cannot be mixed with another stage')
    assert.deepEqual(options.tests, [rgbExpandPageTest], 'RGB Expand requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'RGB Expand requires its original owned fixture')
  }
  if (options.only?.includes(dappSatsStage)) {
    assert.deepEqual(options.only, [dappSatsStage], 'SatoshiNet DApp signing cannot be mixed with another stage')
    assert.deepEqual(options.tests, [dappSatsTest], 'SatoshiNet DApp signing requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'SatoshiNet DApp signing requires the original owned fixture')
  }
  if (options.only?.includes(mainWalletStage)) {
    assert.deepEqual(options.only, [mainWalletStage], 'main-wallet funds cannot be mixed with another stage')
    assert.deepEqual(options.tests, [mainWalletTest], 'main-wallet funds requires its exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'main-wallet funds needs its original owned run')
    options.mainWalletFunds = true
  }
  if (options.only?.includes(rgbOrdinarySendStage) || options.tests?.includes(rgbOrdinarySendTest)) {
    assert.deepEqual(options.only, [rgbOrdinarySendStage], 'ordinary RGB sends require the standalone owned stage')
    assert.deepEqual(options.tests, [rgbOrdinarySendTest], 'ordinary RGB sends require the exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'ordinary RGB sends require the original owned Regtest fixture')
  }
  if (options.only?.includes(rgbColdProbeStage)) {
    assert.deepEqual(options.only, [rgbColdProbeStage], 'the two RGB cold probes cannot be mixed with another stage')
    assert.deepEqual(options.tests, [rgbColdProbeTest], 'cold probe requires the exact Go selector')
    assert.ok((options.mode === 'run' || options.mode === 'plan') && options.reuseCore &&
      !options.crossExpandProbe && !options.rgbInteropConfig && !options.artifactOnly && !options.readinessOnly &&
      !options.freshAccountOnly && !options.iab, 'cold probe is only a scoped plan or original owned run')
    options.coldProbe = true
  }
  options.stages = selectStages(options.only)
  assert.ok(!options.rgbInteropConfig || options.stages[0]?.id === officialInvoiceStage || officialOutStages.has(options.stages[0]?.id) ||
    options.only?.length === 1 && options.only[0] === rgbAccountProxyStage &&
    options.tests?.length === 1 && options.tests[0] === rgbAccountProxyTest,
  '--rgb-interop-config requires an exact official RGB invoice test')
  return options
}

function readEnvFile(path) {
  if (!path) return {}
  const fullPath = resolve(path)
  const mode = statSync(fullPath).mode & 0o777
  assert.equal(mode & 0o077, 0, 'environment file must be private (0600 or stricter)')
  const values = {}
  for (const [lineNumber, rawLine] of readFileSync(fullPath, 'utf8').split(/\r?\n/).entries()) {
    const line = rawLine.trim()
    if (!line || line.startsWith('#')) continue
    const match = line.match(/^([A-Z][A-Z0-9_]*)=(.*)$/)
    assert.ok(match, `invalid env-file line ${lineNumber + 1}`)
    const [, key] = match
    assert.ok(/^(?:SAT20_REAL_|SATOSHINET_|SAT20_PWA_E2E_PORT$|SAT20_TRANSCEND_E2E_MODFILE$|GOFLAGS$|GOCACHE$|GOMODCACHE$|GOTOOLCHAIN$|GO$)/.test(key),
      `unsupported env-file key ${key}`)
    let value = match[2]
    if ((value.startsWith('"') && value.endsWith('"')) || (value.startsWith("'") && value.endsWith("'"))) value = value.slice(1, -1)
    values[key] = value
  }
  return values
}

// Freeze any source overlay for the whole RGB group, including the later
// WASM build after the Core/plugin guard has finished.
export function captureGoOverlayInputs(env) {
  const flags = (env.GOFLAGS || '').trim().split(/\s+/).map(flag => flag.replace(/^["']|["']$/g, ''))
  let overlay
  for (let i = 0; i < flags.length; i++) {
    if (flags[i].startsWith('-overlay=')) overlay = flags[i].slice('-overlay='.length)
    else if (flags[i] === '-overlay') overlay = flags[++i] ?? ''
  }
  if (overlay === undefined) return null
  assert.ok(isAbsolute(overlay), 'RGB cross-layer GOFLAGS overlay path must be absolute')
  const data = readFileSync(overlay)
  const replacements = JSON.parse(data).Replace
  assert.ok(replacements && Object.keys(replacements).length, 'RGB overlay must contain source replacements')
  const hash = bytes => createHash('sha256').update(bytes).digest('hex')
  const inputs = { [`overlay:${overlay}`]: hash(data) }
  for (const [original, replacement] of Object.entries(replacements)) {
    assert.ok(isAbsolute(original), 'overlay source path must be absolute')
    if (replacement === '') continue
    assert.ok(isAbsolute(replacement), 'overlay replacement path must be absolute')
    inputs[`overlay:${original}->${replacement}`] = hash(readFileSync(replacement))
  }
  return inputs
}

function rgbAccountProxyRecheck(options, env) {
  if (options.only?.[0] === rgbAccountProxyStage && options.rgbInteropConfig)
    assert.equal(env[rgbRecheckEnv], 'manual-cold-official', 'only the official manual cold recheck can receive the CLI fixture')
  if (!Object.hasOwn(env, rgbRecheckEnv)) return 0
  const value = env[rgbRecheckEnv]
  assert.ok(['1', 'account-only', 'manual-cold', 'manual-cold-full', 'manual-cold-official', 'manual-cold-blind'].includes(value),
    'unsupported RGB account/Proxy recheck selection')
  if (value === 'manual-cold-official') assert.ok(options.rgbInteropConfig, 'requires the original official out configuration')
  assert.deepEqual(options.only, [rgbAccountProxyStage], 'scoped recheck is never part of a normal full run')
  assert.deepEqual(options.tests, [rgbAccountProxyTest], 'scoped recheck requires the explicit account/Proxy Go test')
  // Unlike --plan, --check invokes local binaries and creates a temporary datadir.
  assert.ok(options.mode === 'run' || options.mode === 'plan', 'scoped recheck only supports a read-only plan or an owned run')
  if (options.mode === 'run') assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch', 'scoped recheck requires the original 103 workspace and scratch')
  // Only these fixed numbers cross the outer-owner/worker boundary.
  return value === '1' ? 1 : value === 'account-only' ? 2 : value === 'manual-cold' ? 3
    : value === 'manual-cold-full' ? 4 : value === 'manual-cold-official' ? 5 : 6
}

function rgbRecheckReport(mode) {
  if (mode === 0) return {}
  if (mode === 1) return { scope: rgbAccountProxyRecheckStage, fullGroupSelected: false }
  if (mode === 3) return { scope: rgbManualColdStage, fullGroupSelected: false,
    leafSelection: { selected: ['manual-cold', 'mixed-cold'], notSelected: ['existing-account-proxy-leaves'] } }
  if (mode === 4) return { scope: rgbManualFullColdStage, fullGroupSelected: false,
    leafSelection: { selected: ['manual-cold-full'], notSelected: ['manual-cold', 'mixed-cold', 'existing-account-proxy-leaves'] } }
  if (mode === 5) return { scope: rgbManualOfficialStage, fullGroupSelected: false,
    leafSelection: { selected: ['manual-cold-official'], notSelected: ['manual-cold', 'mixed-cold', 'manual-cold-full', 'existing-account-proxy-leaves'] } }
  if (mode === 6) return { scope: rgbManualColdBlindStage, fullGroupSelected: false,
    leafSelection: { selected: ['manual-cold-blind'],
      notSelected: ['manual-cold', 'mixed-cold', 'manual-cold-full', 'manual-cold-official', 'existing-account-proxy-leaves'] } }
  assert.equal(mode, 2)
  return { scope: rgbAccountSyncStage, fullGroupSelected: false,
    leafSelection: { selected: ['account-sync'], notSelected: ['proxy-positive', 'proxy-nack'] } }
}

function checkMainWalletOwner(options, env) {
  if (!options.mainWalletFunds || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG,
  'main-wallet funds must use the original owned 103 Regtest')
}

function checkDappSatsOwner(options, env) {
  if (options.only?.[0] !== dappSatsStage || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR,
  'SatoshiNet DApp signing requires the original owned 103 Regtest')
}

function checkNodeRoleOwner(options, env) {
  assert.equal(env[nodeRoleEnv], undefined, 'Settings node roles marker cannot be inherited')
  if (options.only?.[0] !== nodeRoleStage || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR &&
    !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG && !env.SAT20_REAL_PWA_SHARED_REQUEST &&
    !env.SAT20_PWA_IAB_REGTEST && !env.SAT20_PWA_DARWIN_RGB_OWNER,
  'Settings node roles require the original owned 103 Regtest')
}

function checkFaucetOwner(options, env) {
  assert.equal(env[faucetEnv], undefined, 'Faucet marker cannot be inherited')
  if (options.only?.[0] !== faucetStage || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR &&
    !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG && !env.SAT20_REAL_PWA_SHARED_REQUEST,
  'Faucet must use the original owned Linux 103 Regtest')
}

function checkRGBExpandPageOwner(options, env) {
  assert.equal(env[rgbExpandPageEnv], undefined, 'RGB Expand marker cannot be supplied by the caller')
  if (options.only?.[0] !== rgbExpandPageStage || options.mode !== 'run') return
  const onLinux = process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch'
  const onMac = process.platform === 'darwin' && pwaRoot === '/Users/yingfeng/github/sat20wallet/pwa'
  assert.ok((onLinux || onMac) && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR &&
    !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG &&
    !env.SAT20_REAL_PWA_SHARED_REQUEST,
  'RGB Expand must use the original owned 103 or Office Mac Regtest')
}

function checkRGBOfflineCloseOwner(options, env) {
  assert.equal(env[rgbOfflineCloseEnv], undefined, 'offline RGB recovery marker cannot be inherited')
  if (options.only?.[0] !== rgbOfflineCloseStage || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' &&
    !env.SAT20_REAL_SATOSHINET_ATTACH && !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR &&
    !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG && !env.SAT20_REAL_PWA_SHARED_REQUEST,
  'offline RGB recovery may run only in the original owned 103 Regtest')
}

function checkFundedReleaseOwner(options, env) {
  if (options.only?.[0] !== fundedReleaseStage || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch' && !env.SAT20_REAL_SATOSHINET_ATTACH &&
    !env.SAT20_REAL_PWA_EXISTING_URL && !env.SAT20_REAL_SDK_WALLET_DIR && !env.SAT20_PWA_PREVIOUS_DIST &&
    !env.SAT20_PWA_FUNDED_RELEASE_FIXTURE && !env.SAT20_PWA_RELEASE_CONTINUE,
  'funded release needs a fresh owned 103 Regtest and a same-source A/B build')
}

function mainWalletScope() {
  return { scope: mainWalletStage, fullGroupSelected: false, selectedCases: [...mainWalletCases] }
}

function checkColdOwner(options, env) {
  if (!options.coldProbe || options.mode !== 'run') return
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch',
  'cold probes require the original Linux 103 workspace and scratch')
  assert.ok(!env.SAT20_REAL_SATOSHINET_ATTACH && !env.SAT20_REAL_PWA_EXISTING_URL &&
    !env.SAT20_REAL_RGB_CROSS_LAYER && !env.SAT20_REAL_RGB_REORG,
  'cold probes cannot attach to another service or enable an unrelated RGB mode')
}

function coldProbeScope(mode) {
  return { scope: rgbColdProbeStage, fullGroupSelected: false, selectedCases: [...coldCases(mode)] }
}

function readColdOwnedLog(file, parent) {
  assert.equal(dirname(file), parent)
  assert.equal(realpathSync(file), file)
  assert.equal(realpathSync(parent), parent)
  const fd = openSync(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const st = fstatSync(fd)
    assert.ok(st.isFile() && st.nlink === 1 && st.uid === process.getuid() &&
      (st.mode & 0o777) === 0o600 && st.size > 0 && st.size <= 16 * 1024 * 1024)
    const data = readFileSync(fd, 'utf8')
    const end = fstatSync(fd)
    assert.ok(end.ctimeMs === st.ctimeMs && end.mtimeMs === st.mtimeMs && end.size === st.size &&
      end.nlink === 1 && Buffer.byteLength(data) === st.size)
    return data
  } finally { closeSync(fd) }
}

function rgbOrdinarySendProved(row) {
  const evidence = row?.browserEvidence
  return row?.test === rgbOrdinarySendTest && row.status === 'pass' && row.exitCode === 0 &&
    row.processExit?.descendantCleanup === 'confirmed' && row.tests?.passed?.length === 1 &&
    row.tests.passed[0] === rgbOrdinarySendTest && row.tests.skipped.length === 0 &&
    evidence?.state === 'recorded' && evidence.logicalBrowserClose === true && evidence.cleanupWarning === false &&
    evidence.leaves?.length === rgbOrdinarySendCases.length &&
    evidence.leaves.every((leaf, index) => leaf.name === rgbOrdinarySendCases[index] && leaf.status === 'PASS' &&
      leaf.metrics?.broadcast_count === 1)
}

function capturePwaBrowserLedger(execution, directory, exactProxy = false, manualCold = false, ordinarySend = false) {
  const exact = exactProxy || manualCold || ordinarySend
  // Capture the original private child output before a successful Regtest
  // group discards its runtime. Logs are evidence, never control instructions.
  if (!execution.test.endsWith('Browser') && ![rgbColdProbeTest, officialInvoiceTest, ...officialOutTests].includes(execution.test)) return
  try {
    assert.equal(execution.log, resolve(directory, execution.test + '.jsonl'))
    const raw = readColdOwnedLog(execution.log, directory)
    const browserDir = resolve(directory, 'runtime', 'pwa-browser-evidence')
    const native = parseGoJSON(raw)
    if (manualCold || ordinarySend) {
      const main = native.filter(event => event.Test === execution.test)
      assert.equal(main.filter(event => event.Action === 'run').length, 1)
      const done = main.filter(event => ['pass', 'fail', 'skip'].includes(event.Action)); assert.equal(done.length, 1)
      assert.equal(done[0].Action, execution.status === 'pass' ? 'pass' : 'fail')
    }
    const logs = new Set()
    let pointers = 0
    for (const event of native) {
      if (!(event.Test === execution.test || (!exact && event.Test?.startsWith(execution.test + '/'))) ||
          event.Action !== 'output' || typeof event.Output !== 'string') continue
      const ref = /private JSON log: ([^\r\n]+)\r?\n?$/.exec(event.Output)
      if (ref) { logs.add(ref[1]); pointers++ }
    }
    if (!logs.size) {
      execution.browserEvidence = { state: /\be2e-phase: name=pwa_browser\b/.test(raw)
        ? 'browser-log-missing-after-launch' : 'no-original-log-pointer' }
      return
    }
    assert.ok(exact ? logs.size === 1 : logs.size <= 8, 'unexpected browser log count')
    if (manualCold || ordinarySend) assert.equal(pointers, 1, 'exact browser cases need one owned log pointer')
    const leaves = new Map()
    let cleanupWarning = false
    let cleanLogs = 0
    for (const file of logs) {
      let closes = 0
      assert.match(file.split('/').at(-1), /^pwa-[a-zA-Z0-9-]+\.jsonl$/)
      for (const line of readColdOwnedLog(file, browserDir).split('\n')) {
        let item
        try { item = JSON.parse(line) } catch { continue }
        if (item?.event === 'runner-cleanup-errors') cleanupWarning = true
        if (item?.event === 'runner-cleanup-confirmed' && item.scope === 'owned-runner-resources') closes++
        if (!['pass', 'fail', 'not-run', 'not-hit', 'invalid'].includes(item?.status) ||
            typeof item.case !== 'string') continue
        assert.ok(item.case.length > 0 && item.case.length <= 240 && !/[\x00-\x1f\x7f]/.test(item.case))
        assert.ok(!leaves.has(item.case) && leaves.size < 200, 'duplicate or excessive browser terminals')
        if (exact) assert.equal(closes, 0, 'browser terminal after logical browser close')
        const duration = Number.isFinite(item.duration_ms) && item.duration_ms >= 0 ? { duration_ms: item.duration_ms } : {}
        let proof = {}
        if (manualCold && ['fail', 'not-hit', 'invalid'].includes(item.status)) {
          const codes = { fail: 'RGB_MANUAL_COLD_REPRODUCED', 'not-hit': 'RGB_MANUAL_COLD_PREIMAGE_NOT_HIT',
            invalid: 'RGB_MANUAL_COLD_UNVERIFIED' }
          assert.equal(item.error_code, codes[item.status])
          proof.reason = item.error_code
        }
        if (ordinarySend && item.status === 'pass') {
          const { txid, recipient_outpoint, sender_available, recipient_available, broadcast_count, core_electrs_same_block,
            submit_first_feedback_ms, submit_ui_actionable_ms, chain_confirmation_ms, sender_control, recipient_control } = item.metrics ?? {}
          const index = rgbOrdinarySendCases.indexOf(item.case)
          assert.ok(index >= 0 && /^[0-9a-f]{64}$/.test(txid) && /^[0-9a-f]{64}:\d+$/.test(recipient_outpoint) &&
            recipient_outpoint.startsWith(txid + ':') && broadcast_count === 1 && core_electrs_same_block === true)
          assert.deepEqual([sender_available, recipient_available, sender_control, recipient_control],
            index < 2 ? ['90', '10', '20', '0'] : ['0', '1', undefined, undefined])
          assert.ok([submit_first_feedback_ms, submit_ui_actionable_ms, chain_confirmation_ms].every(
            millis => Number.isSafeInteger(millis) && millis >= 0) && submit_ui_actionable_ms >= submit_first_feedback_ms)
          proof.metrics = { txid, recipient_outpoint, sender_available, recipient_available, broadcast_count, core_electrs_same_block,
            submit_first_feedback_ms, submit_ui_actionable_ms, chain_confirmation_ms,
            ...(index < 2 ? { sender_control, recipient_control } : {}) }
        }
        const proxyIndex = exactProxy ? rgbAccountProxyLeaves.indexOf(item.case) - 3 : -1
        if (proxyIndex >= 0) {
          const allowed = item.status === 'fail' ? rgbProxyLeafFailures[proxyIndex] :
            item.status === 'not-hit' ? ['BLIND_COLD_NOT_HIT'] :
              item.status === 'invalid' ? ['BLIND_COLD_UNVERIFIED'] : item.status === 'not-run' ? rgbProxyNotRun : []
          const reason = item.status === 'not-run' ? item.reason : item.error_code
          if (allowed.length) {
            assert.ok(allowed.includes(reason), 'unrecognized Proxy case reason')
            proof.reason = reason
          }
          const direct = Object.hasOwn(item, 'isolationPhases')
          const metric = item.metrics && Object.hasOwn(item.metrics, 'isolationPhases')
          if (proxyIndex !== 3 || item.status === 'not-run') {
            assert.ok(!direct && !metric)
          } else {
            assert.ok(item.status === 'pass' ? !direct && metric : !metric)
            if (direct || metric) {
              const rows = direct ? item.isolationPhases : item.metrics.isolationPhases
              assert.ok(Array.isArray(rows) && rows.length === rgbProxyIsoPhases.length &&
                rows.every((row, i) => row?.phase === rgbProxyIsoPhases[i] && rgbProxyPhaseStatuses.includes(row.status)))
              proof.isolationPhases = rows.map(({ phase, status }) => ({ phase, status }))
            }
          }
        }
        leaves.set(item.case, { name: item.case, status: item.status.toUpperCase().replace('-', '_'), ...duration, ...proof })
      }
      if (closes === 1) cleanLogs++
    }
    execution.browserEvidence = { state: leaves.size > 0 ? 'recorded' : 'no-terminal-record',
      cleanupWarning, logicalBrowserClose: cleanLogs === logs.size && !cleanupWarning, leaves: [...leaves.values()] }
  } catch {
    execution.browserEvidence = { state: 'private-browser-evidence-unavailable' }
  }
}

function coldBrowserLedger(execution, directory, runtime, mode) {
  const cases = coldCases(mode)
  const unverified = () => ({ evidence: 'unverified', leaves: cases.map(name => ({ name, status: 'UNVERIFIED' })) })
  try {
    const exit = execution?.processExit
    assert.ok(execution.test === rgbColdProbeTest && execution.timedOut === false && !execution.error &&
      exit?.childStarted === true && exit.state === 'exited' && exit.signal === null &&
      exit.descendantCleanup === 'confirmed' && !exit.inspectionFailure && [0, 1].includes(execution.exitCode) &&
      execution.exitCode === exit.exitCode)
    assert.equal(execution.log, resolve(directory, rgbColdProbeTest + '.jsonl'))
    const goLog = readColdOwnedLog(execution.log, directory)
    const native = parseGoJSON(goLog).filter(event => event.Test === rgbColdProbeTest)
    assert.equal(native.filter(event => event.Action === 'run').length, 1)
    const terminal = native.filter(event => ['pass', 'fail', 'skip'].includes(event.Action))
    assert.equal(terminal.length, 1)
    assert.equal(terminal[0].Action, execution.exitCode === 0 ? 'pass' : 'fail')
    const paths = new Set(native.filter(event => event.Action === 'output').flatMap(({ Output }) => {
      const m = typeof Output === 'string' && /private JSON log: ([^\r\n]+)\r?\n?$/.exec(Output)
      return m ? [m[1]] : []
    }))
    assert.equal(paths.size, 1)
    const [log] = paths
    assert.ok(/^pwa-wallet-rgb-[a-zA-Z0-9]+\.jsonl$/.test(log.split('/').at(-1)))
    const root = resolve(directory, 'runtime')
    assert.equal(runtime, root)
    const raw = readColdOwnedLog(log, resolve(root, 'pwa-browser-evidence'))
    const rows = new Map()
    const started = new Set()
    let summary
    const statusMap = { pass: 'PASS', fail: 'FAIL', 'not-hit': 'NOT_HIT', 'not-run': 'NOT_RUN', invalid: 'INVALID' }
    for (const line of raw.split('\n')) {
      let entry
      try { entry = JSON.parse(line) } catch { continue }
      if (entry?.scope === rgbColdProbeStage && entry.caseSummary) {
        assert.equal(summary, undefined)
        summary = entry
      }
      if (!entry || !Object.hasOwn(entry, 'case')) continue
      assert.ok(cases.includes(entry.case))
      if (entry.status === 'running') {
        assert.ok(!started.has(entry.case) && !rows.has(entry.case))
        started.add(entry.case)
        continue
      }
      assert.ok(Object.hasOwn(statusMap, entry.status) && !rows.has(entry.case))
      assert.equal(started.has(entry.case), entry.status !== 'not-run')
      if (entry.status !== 'not-run') assert.ok(Number.isFinite(entry.duration_ms) && entry.duration_ms >= 0)
      const expectedCode = { fail: 'RGB_COLD_REPLICATED_FAILURE', 'not-hit': 'RGB_COLD_PREIMAGE_NOT_HIT',
        invalid: 'RGB_COLD_OBSERVATION_INVALID' }[entry.status]
      if (expectedCode) assert.equal(entry.error_code, expectedCode)
      if (entry.case === coldCheckpointCase && entry.status === 'pass') {
        assert.ok(['prior_checkpoint_canonical', 'reopen_checkpoint_canonical', 'same_backup_at_reopen',
          'original_confirmed', 'original_carrier', 'checkpoint', 'write', 'available',
          'pre_broadcast_available_zero', 'pre_broadcast_receive_exact', 'pre_broadcast_pending_zero',
          'pre_broadcast_carrier_absent'].every(key => entry.metrics?.[key] === true) &&
          entry.metrics?.pre_broadcast_can_send === false && entry.metrics?.original_broadcast_posts === 1 &&
          !Object.hasOwn(entry.metrics, 'no_prior_checkpoint'), 'missing exact canonical-checkpoint Witness proof')
      }
      rows.set(entry.case, entry)
    }
    assert.ok(summary && rows.size === cases.length)
    const count = status => [...rows.values()].filter(entry => entry.status === status).length
    assert.deepEqual(summary.caseSummary, { required: cases.length, pass: count('pass'),
      fail: count('fail'), not_run: count('not-run'), not_hit: count('not-hit'), invalid: count('invalid') })
    assert.deepEqual(Object.keys(summary.coldProbeCleanups), cases)
    const leaves = cases.map(name => {
      const entry = rows.get(name)
      const drained = summary.coldProbeCleanups[name]
      assert.equal(typeof drained, 'boolean')
      const observed = statusMap[entry.status]
      const reason = observed === 'NOT_RUN' && coldNotRunReasons.has(entry.reason) ||
        name === rgbColdProbeCases[1] && coldRelayReasons.has(entry.reason) ? entry.reason : undefined
      return { name, status: drained || observed === 'NOT_RUN' ? observed : 'UNVERIFIED', ...(reason ? { reason } : {}) }
    })
    const allPass = leaves.every(leaf => leaf.status === 'PASS')
    assert.equal(execution.exitCode === 0, allPass)
    return { evidence: 'owned-browser-log', log, leaves }
  } catch { return unverified() }
}

function effectiveEnv(envFile) {
  return { ...readEnvFile(envFile), ...process.env }
}

async function assertPortFree(port, label) {
  await new Promise((resolvePromise, reject) => {
    const server = createServer()
    server.once('error', error => reject(new Error(`${label} port ${port} is unavailable: ${error.code}`)))
    server.listen(port, '127.0.0.1', () => server.close(error => error ? reject(error) : resolvePromise()))
  })
}

export async function checkSDKNodePorts(env) {
  const ports = sdkNodePorts(env)
  for (const port of ports) await assertPortFree(port, 'SDK-owned SatoshiNet test node')
  return `${ports[0]}-${ports[4]}, ${ports[5]}-${ports[9]} free`
}

function parseLoopbackURL(value, label, expectedPath) {
  const url = new URL(value)
  assert.equal(url.protocol, 'http:', `${label} must use HTTP on loopback`)
  assert.equal(url.hostname, '127.0.0.1', `${label} must use 127.0.0.1`)
  assert.ok(url.port, `${label} must specify a forwarded/local port`)
  assert.equal(url.username, '', `${label} cannot contain credentials`)
  assert.equal(url.password, '', `${label} cannot contain credentials`)
  if (expectedPath) assert.equal(url.pathname.replace(/\/+$/, ''), expectedPath)
  return url
}

export function isLoopbackPeerAddr(value) {
  if (typeof value !== 'string') return false
  let host
  if (value.startsWith('[')) {
    const end = value.indexOf(']')
    if (end < 0 || !/^:\d+$/.test(value.slice(end + 1))) return false
    host = value.slice(1, end)
  } else {
    const separator = value.lastIndexOf(':')
    if (separator <= 0 || !/^\d+$/.test(value.slice(separator + 1))) return false
    host = value.slice(0, separator)
  }
  const version = isIP(host)
  if (version === 4) return Number(host.split('.')[0]) === 127
  return version === 6 && host.toLowerCase() === '::1'
}

function checkedBitcoinJSON(env, method) {
  const result = spawnSync(env.SAT20_REAL_BITCOIN_CLI, [
    `-datadir=${env.SAT20_REAL_BITCOIN_DATADIR}`, '-regtest',
    `-rpcport=${env.SAT20_REAL_BITCOIN_RPC_PORT}`, method,
  ], { encoding: 'utf8', timeout: 15000, stdio: ['ignore', 'pipe', 'pipe'] })
  assert.equal(result.error, undefined, `${method} could not start`)
  assert.equal(result.status, 0, `${method} failed`)
  return JSON.parse(result.stdout)
}

async function checkSDKEnvironment(env, port) {
  const missing = sdkRequiredEnv.filter(key => !env[key])
  assert.deepEqual(missing, [], `missing required environment variables: ${missing.join(', ')}`)
  for (const key of ['SAT20_REAL_BITCOIN_CLI', 'SAT20_REAL_BITCOIN_DATADIR', 'SAT20_REAL_TEST_WALLETS', 'SAT20_REAL_REGTEST_RUNTIME']) {
    assert.ok(resolve(env[key]) === env[key], `${key} must be an absolute path`)
  }
  assert.ok(existsSync(env.SAT20_REAL_BITCOIN_CLI), 'configured bitcoin-cli does not exist')
  if (!env.SAT20_REAL_SATOSHINET_ATTACH) {
    assert.ok(existsSync(env.SAT20_REAL_BITCOIN_DATADIR), 'configured Bitcoin regtest datadir does not exist')
  }
  assert.ok(existsSync(env.SAT20_REAL_TEST_WALLETS), 'private fixed-wallet fixture does not exist')
  const fixtureMode = statSync(env.SAT20_REAL_TEST_WALLETS).mode & 0o777
  assert.equal(fixtureMode & 0o077, 0, 'fixed-wallet fixture must be private (0600 or stricter)')
  const wallets = JSON.parse(readFileSync(env.SAT20_REAL_TEST_WALLETS, 'utf8'))
  const roles = new Set(Array.isArray(wallets) ? wallets.map(wallet => wallet.Role ?? wallet.role) : [])
  for (const role of ['bootstrap', 'core', 'ordinary-1', 'ordinary-2']) assert.ok(roles.has(role), `fixed-wallet fixture is missing ${role}`)
  assert.ok(Number.isInteger(Number(env.SAT20_REAL_BITCOIN_RPC_PORT)) && Number(env.SAT20_REAL_BITCOIN_RPC_PORT) > 0,
    'SAT20_REAL_BITCOIN_RPC_PORT must be a positive integer')
  assert.ok(resolve(env.SAT20_REAL_REGTEST_RUNTIME) === env.SAT20_REAL_REGTEST_RUNTIME,
    'SAT20_REAL_REGTEST_RUNTIME must be absolute')
  parseLoopbackURL(env.SAT20_REAL_L1_INDEXER, 'L1 indexer', '/btc/regtest')
  parseLoopbackURL(env.SAT20_REAL_ESPLORA, 'Electrs/Esplora')
  const chain = checkedBitcoinJSON(env, 'getblockchaininfo')
  const network = checkedBitcoinJSON(env, 'getnetworkinfo')
  assert.equal(chain.chain, 'regtest', 'configured Bitcoin Core is not regtest')
  assert.equal(network.version, 310300, 'configured Bitcoin Core is not version 31.3')
  const peers = checkedBitcoinJSON(env, 'getpeerinfo')
  assert.ok(Array.isArray(peers), 'Bitcoin Core getpeerinfo did not return a peer list')
  assert.equal(peers.every(peer => isLoopbackPeerAddr(peer?.addr)), true,
    'configured Bitcoin Core must have loopback peers only')
  const healthURL = `${env.SAT20_REAL_L1_INDEXER.replace(/\/+$/, '')}/health`
  const health = await fetch(healthURL, { signal: AbortSignal.timeout(10000) })
  assert.equal(health.status, 200, 'L1 indexer health endpoint must return HTTP 200')
  const healthBody = await health.json()
  assert.equal(healthBody.status, 'ok', 'L1 indexer must report healthy')
  if (env.SAT20_REAL_PWA_EXISTING_URL) {
    assert.ok(env.SAT20_REAL_SATOSHINET_ATTACH, 'reusing the PWA requires the explicit regtest node attach configuration')
    assert.equal(env.SAT20_REAL_PWA_EXISTING_URL, `http://127.0.0.1:${port}/`)
    const response = await fetch(`${env.SAT20_REAL_PWA_EXISTING_URL}generated/wasm-integrity.ts`, { signal: AbortSignal.timeout(10000) })
    assert.equal(response.status, 200, 'existing PWA integrity module must be available')
    assert.match(await response.text(), /"releaseId"\s*:\s*"[^"]+"/, 'existing PWA must declare its actual release ID')
  } else if (port !== null) {
    await assertPortFree(port, 'PWA browser')
  }
  let sdkNodePortState = 'existing loopback forwards; test does not own node processes'
  if (env.SAT20_REAL_SATOSHINET_ATTACH) {
    assert.equal(resolve(env.SAT20_REAL_SATOSHINET_ATTACH), env.SAT20_REAL_SATOSHINET_ATTACH)
    assert.equal(statSync(env.SAT20_REAL_SATOSHINET_ATTACH).mode & 0o777, 0o600,
      'node attach configuration must be private')
  } else {
    sdkNodePortState = await checkSDKNodePorts(env)
  }
  return { core: `Bitcoin Core 31.3 regtest; ${peers.length} loopback peer(s)`, l1: 'loopback /btc/regtest healthy',
    walletFixture: 'private and required roles present', pwaPort: port,
    pwaService: port === null ? 'notRun' : env.SAT20_REAL_PWA_EXISTING_URL ? 'existing service; isolated browser context' : 'test-owned Vite',
    sdkNodePorts: sdkNodePortState }
}

export function buildPlan(stages, port, env = process.env) {
  return stages.map((stage, index) => ({
    order: index + 1, stage: stage.id, repository: stage.repo, package: stage.packageName,
    command: buildCommand(stage, env),
    expectedTopLevelTests: stage.tests, timeout: stage.timeoutMs,
    pwaBrowserPort: stage.repo === 'sat20wallet/sdk' ? port : undefined,
    requires: stage.requires,
    boundary: stage.boundary ?? (stage.id === 'satoshinet-contract-e2e' ? 'local Core + fake L1 fixtures' : undefined),
  }))
}

async function spawnLinuxStage(stage, env, logPath, command, graceMs, killGraceMs, linuxOwner) {
  const started = performance.now()
  const logFD = openSync(logPath, 'wx', 0o600)
  let owned
  try {
    owned = startLinuxOwned(command, { cwd: stage.cwd, env, stdio: ['ignore', logFD, logFD],
      mode: 'stage', graceMs: killGraceMs, onUnconfirmed: linuxOwner?.fail })
  } finally { closeSync(logFD) }
  let timedOut = false, interrupted
  const stop = () => owned.stop()
  const onSigint = () => { interrupted = 'SIGINT'; stop() }
  const onSigterm = () => { interrupted = 'SIGTERM'; stop() }
  const timer = setTimeout(() => { timedOut = true; stop() }, stage.timeoutMs + graceMs)
  timer.unref()
  process.on('SIGINT', onSigint)
  process.on('SIGTERM', onSigterm)
  linuxOwner?.signal.addEventListener('abort', stop, { once: true })
  if (linuxOwner?.signal.aborted) stop()
  try {
    const result = await owned.done
    if (timedOut || result.error) linuxOwner?.fail(timedOut ? 'Go stage timed out' : result.error)
    const { exitCode, signal } = result
    const state = !result.started ? 'not-started' : signal !== null ? 'signaled' :
      exitCode !== null ? 'exited' : 'not-observed'
    const descendantCleanup = result.sealed ? result.started ? 'confirmed' : 'not-applicable' : 'unconfirmed'
    const error = interrupted ? `interrupted by ${interrupted}` : result.error ?? undefined
    return { exitCode: result.sealed && !timedOut && !interrupted ? exitCode : null, timedOut, error,
      durationMs: Math.round(performance.now() - started),
      processExit: { childStarted: result.started, state, exitCode, signal, descendantCleanup, inspectionFailure: null } }
  } finally {
    clearTimeout(timer)
    process.off('SIGINT', onSigint)
    process.off('SIGTERM', onSigterm)
    linuxOwner?.signal.removeEventListener('abort', stop)
  }
}

export function spawnStage(stage, env, logPath, { command = buildCommand(stage, env), graceMs = 30_000, killGraceMs = 10_000, linuxOwner } = {}) {
  if (process.platform === 'linux') return spawnLinuxStage(stage, env, logPath, command, graceMs, killGraceMs, linuxOwner)
  return new Promise(resolvePromise => {
    const logFD = openSync(logPath, 'wx', 0o600)
    const started = performance.now()
    let settled = false
    let timedOut = false
    let timer
    const grouped = process.platform !== 'win32'
    const ownershipKey = 'SAT20_WORKSPACE_E2E_STAGE'
    const ownership = randomUUID()
    let child
    let childStarted = false
    let cleanup
    let interrupted
    let inspectionFailure = null
    const signals = ['SIGTERM', 'SIGKILL', 'SIGINT', 'SIGHUP', 'SIGABRT', 'SIGPIPE']
    const safeSignal = signal => signal == null ? null : signals.includes(signal) ? signal : 'OTHER'
    const ownedProcesses = () => {
      // Go tests, Node runners and Playwright inherit this per-stage marker,
      // including browsers that create a separate process group or get orphaned.
      // Inspect only this user's processes; never log commands or environments.
      const inspection = spawnSync('ps', ['eww', '-U', String(process.getuid()), '-o', 'pid=,pgid=,stat=,command='], {
        encoding: 'utf8', timeout: 5000, maxBuffer: 64 * 1024 * 1024,
      })
      if (inspection.error || inspection.status !== 0) {
        const code = inspection.error?.code
        const { status, signal } = inspection
        const codes = ['EPERM', 'EACCES', 'ENOENT', 'ETIMEDOUT', 'ENOBUFS', 'EAGAIN', 'EMFILE', 'ENFILE', 'ENOMEM']
        inspectionFailure = {
          code: code == null ? null : codes.includes(code) ? code : 'OTHER',
          status: Number.isInteger(status) && status >= 0 && status <= 255 ? status : null,
          signal: safeSignal(signal),
        }
        throw new Error('Unable to inspect stage-owned processes')
      }
      const marker = new RegExp(`(?:^|\\s)${ownershipKey}=${ownership}(?:\\s|$)`)
      return inspection.stdout.split('\n').flatMap(line => {
        const entry = /^\s*(\d+)\s+(\d+)\s+(\S+)\s+(.*)$/.exec(line)
        return entry && !entry[3].startsWith('Z') && (Number(entry[2]) === child?.pid || marker.test(entry[4]))
          ? [{ pid: Number(entry[1]), group: Number(entry[2]) }] : []
      })
    }
    const signalOwned = (pid, signal) => {
      try { process.kill(pid, signal) }
      catch (error) {
        if (error.code === 'ESRCH') return
        // On macOS a process can become a zombie between inspection and kill,
        // causing EPERM. Confirm it cannot run before ignoring that error.
        if (error.code === 'EPERM' && !ownedProcesses().some(entry => pid < 0 ? entry.group === -pid : entry.pid === pid)) return
        throw error
      }
    }
    const signalTree = signal => {
      if (!child?.pid) return
      if (grouped) {
        signalOwned(-child.pid, signal)
        for (const { pid } of ownedProcesses()) signalOwned(pid, signal)
      } else {
        try { child.kill(signal) }
        catch (error) { if (error.code !== 'ESRCH') throw error }
      }
    }
    const treeAlive = () => {
      if (!child?.pid) return false
      if (!grouped) return child.exitCode === null && child.signalCode === null
      return ownedProcesses().length > 0
    }
    const waitForTree = async (deadline, signal) => {
      while (treeAlive()) {
        if (performance.now() >= deadline) return false
        if (signal) signalTree(signal)
        await new Promise(resolve => setTimeout(resolve, 25))
      }
      return true
    }
    const stopTree = () => cleanup ??= (async () => {
      if (!treeAlive()) return
      signalTree('SIGTERM')
      if (await waitForTree(performance.now() + killGraceMs)) return
      signalTree('SIGKILL')
      if (!await waitForTree(performance.now() + 2000, 'SIGKILL')) throw new Error('Stage-owned processes did not stop after SIGKILL')
    })()
    const onInterrupt = signal => {
      interrupted = signal
      void finish({ exitCode: null, timedOut, error: `interrupted by ${signal}` })
    }
    const onSigint = () => onInterrupt('SIGINT')
    const onSigterm = () => onInterrupt('SIGTERM')
    const finish = async result => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      let descendantCleanup = 'not-applicable'
      try {
        await stopTree()
        if (grouped && childStarted) descendantCleanup = 'confirmed'
      } catch (error) {
        if (grouped && childStarted) descendantCleanup = 'unconfirmed'
        // Inspection can fail in restricted environments. The process group
        // created by this spawn is still ours; stop it before returning the
        // inspection error, otherwise Node keeps waiting on the live child.
        if (grouped && child?.pid) {
          try { process.kill(-child.pid, 'SIGKILL') }
          catch (killError) {
            if (killError.code !== 'ESRCH') error = new AggregateError([error, killError], `${error.message}; owned process group cleanup failed`)
          }
        } else if (child?.pid) child.kill('SIGKILL')
        result = { ...result, exitCode: null, error: error.message }
      }
      if (interrupted) result = { ...result, exitCode: null, error: `interrupted by ${interrupted}` }
      process.off('SIGINT', onSigint)
      process.off('SIGTERM', onSigterm)
      closeSync(logFD)
      const exitCode = Number.isSafeInteger(child?.exitCode) ? child.exitCode : null
      const signal = safeSignal(child?.signalCode)
      let state = 'not-started'
      if (childStarted) state = signal !== null ? 'signaled' : exitCode !== null ? 'exited' : 'not-observed'
      const processExit = { childStarted, state, exitCode, signal, descendantCleanup, inspectionFailure }
      resolvePromise({ ...result, durationMs: Math.round(performance.now() - started), processExit })
    }
    try {
      child = spawn(command[0], command.slice(1), {
        cwd: stage.cwd, env: { ...env, [ownershipKey]: ownership }, stdio: ['ignore', logFD, logFD], detached: grouped,
      })
      childStarted = Boolean(child.pid)
    } catch (error) {
      finish({ exitCode: null, timedOut, error: error.message })
      return
    }
    timer = setTimeout(() => {
      timedOut = true
      void finish({ exitCode: null, timedOut })
    }, stage.timeoutMs + graceMs)
    timer.unref()
    process.on('SIGINT', onSigint)
    process.on('SIGTERM', onSigterm)
    child.once('error', error => {
      clearTimeout(timer)
      finish({ exitCode: null, timedOut, error: error.message })
    })
    child.once('close', code => {
      clearTimeout(timer)
      finish({ exitCode: code, timedOut })
    })
  })
}

function helpText() {
  return [
    'Usage: node workspace-e2e.mjs [--plan|--check] [--only STAGE... ] [--tests EXACT_TEST... ] [--env-file PRIVATE_FILE] [--rebuild-core]',
    '',
    'Modes: --plan prints independent groups and ordered prerequisites; --check validates local binaries; default creates fresh real chains.',
    '--only selects exact stages. PWA cases run in functional group order on fresh chains.',
    '--tests selects exact cases within those stages; omitted cases remain recorded as not selected, never as PASS.',
    '--rebuild-core builds Core and stpd.so in each Go step for a comparison run.',
    'Office interactive acceptance: --darwin-iab runs one shared Regtest fixture; use the built-in browser.',
    `Opt-in on Darwin: --darwin-artifact-only --tests ${rgbOfflineBalanceCase} runs only the Core/plugin artifact guard.`,
    `Opt-in on Darwin: --darwin-readiness-only --only pwa-rgb-offline-balance --tests ${rgbOfflineBalanceCase} stops after NodeReadiness.`,
    `Opt-in on Darwin: --darwin-fresh-account-only --only pwa-rgb-offline-balance --tests ${rgbOfflineBalanceCase} stops after FreshAccountPreparation.`,
    `Opt-in: --cross-expand-failure-probe --only pwa-rgb-cross-layer --tests ${rgbCrossLayer} ${rgbExpand} verifies a retained business failure and authenticated Expand continuation.`,
    'External services, SSH forwards, retained wallets and recovery files are rejected. Only immutable binaries and public test vectors are reused.',
    `Stages: ${stageCatalog.map(stage => stage.id).join(', ')}`,
    `Opt-in: --only ${rgbMarketLimitStage} --tests ${rgbMarketLimitTest}`,
    `Opt-in: --only ${rgbMarketLaunchStage} --tests ${rgbMarketLaunchTest}`,
    `Opt-in: --only ${rgbChildInvoiceStage} --tests ${rgbChildInvoiceTest}`,
    `Opt-in: --only ${rgbAccountProxyStage} --tests ${rgbAccountProxyTest}`,
    `Opt-in: --only ${fundedReleaseStage} --tests ${fundedReleaseTest} (funded same-source release update)`,
    `Opt-in: --only ${dappSatsStage} --tests ${dappSatsTest} (SatoshiNet DApp signing without broadcast)`,
    `Opt-in: --only ${nodeRoleStage} --tests ${nodeRoleTest} (real Settings Core and Miner stake and unstake)`,
    `Opt-in: --only ${faucetStage} --tests ${faucetTest} (real Faucet cancel and confirmed payout)`,
    `Opt-in: --only ${rgbExpandPageStage} --tests ${rgbExpandPageTest} (real browser RGB Add to channel)`,
    `Opt-in: --only ${mainWalletStage} --tests ${mainWalletTest} (private ORDX and public BTC/ORDX only)`,
    `Opt-in: --only ${rgbColdProbeStage} --tests ${rgbColdProbeTest} (two cold-reopen probes; not full acceptance)`,
    'Add --rgb-cold-existing-checkpoint or --rgb-cold-two-relayed to select the corresponding acceptance leaf.',
    'Add --rgb-cold-no-checkpoint to run only the independent first-receive timing diagnostic.',
    'SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK=1 with that exact selector runs only account sync and positive Proxy, not NACK.',
    'SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK=account-only with that exact selector runs only account sync, neither Proxy leaf.',
    `Opt-in: --only ${rgbMarketAmmStage} --tests ${rgbMarketAmmTest}`,
    `Opt-in: --only ${rgbMarketSharedStage} --tests ${rgbMarketSharedTest}`,
    `Opt-in: --only ${rgbPriorityStage} --tests ${rgbPriorityTest}`,
    `Opt-in: --only ${rgbBackupStage} --tests ${rgbBackupTest}`,
    `Opt-in: --only ${rgbSharedStage} --tests ${rgbSharedTest}`,
    `Opt-in: --only ${rgbSharedSpliceStage} --tests ${rgbSharedSpliceTest}`,
    `Opt-in: --only ${officialOutStage} --rgb-interop-config PRIVATE_JSON (historical no-expiry rejection)`,
    `Opt-in: --only ${officialOutAcceptStage} --rgb-interop-config PRIVATE_JSON (cli, schema, receiptTool paths)`,
    `Opt-in: --only ${officialRoundTripStage} --rgb-interop-config PRIVATE_JSON (NIA round trip)`,
    `Opt-in: --only ${officialBlindStage} --rgb-interop-config PRIVATE_JSON (clean CLI Blind invoice, prepare only)`,
    `Opt-in: --only ${officialInvoiceStage} --rgb-interop-config PRIVATE_JSON (absolute cli and schema paths)`,
    'Opt-in: --pwa-shared-smoke [--plan|--check] (103, account and ordinary BTC, one owned Regtest; no legacy fallback)',
    'Add --include-runes to the shared smoke for its one exact Runes etch-and-mint leaf in that same round.',
    'Use --pwa-shared-smoke --runes-only for that exact Rune leaf on its own owned Regtest.',
    'The browser runner defaults to SAT20_PWA_E2E_PORT=5189. Standalone PWA commands keep their existing 5179 default.',
  ].join('\n')
}

async function runGoStep(step, env, log, linuxOwner, handoff) {
  linuxOwner?.check()
  const command = handoff ? [...buildCommand(step, env), '-args', `-sat20-cross-expand=${handoff}`] : undefined
  const execution = await spawnStage(step, env, log, { linuxOwner, command })
  const output = readFileSync(log, 'utf8')
  const tests = summarizeGoJSON(output, step.tests)
  const reopen = handoff?.startsWith('resume:')
    ? parseGoJSON(output).filter(event => event.Test === rgbExpand && event.Action === 'output' &&
      /\bcross_expand_baseline_reopened\s*$/.test(event.Output)).length === 1
    : undefined
  const passed = execution.exitCode === 0 && !execution.timedOut && reopen !== false &&
    tests.failed.length === 0 && tests.skipped.length === 0 && tests.missing.length === 0
  return { test: step.id, purpose: step.purpose, status: passed ? 'pass' : 'fail',
    ...execution, ...(reopen === undefined ? {} : { continuationBaseline: reopen ? 'matched' : 'unconfirmed' }),
    tests, ...summarizeGoPhases(output), log }
}

// This receipt covers only the directly spawned Go command. Its failure
// preserves the private directory even when descendant exit is unknown.
function spawnDarwinGo(stage, env, log) {
  return new Promise(resolvePromise => {
    const fd = openSync(log, 'wx', 0o600)
    const [go, ...args] = buildCommand(stage, env)
    let child
    try {
      child = spawn(go, args, { cwd: stage.cwd, env, stdio: ['ignore', fd, fd], detached: false })
    } finally { closeSync(fd) }

    let spawned = false, closed = false, settled = false, error, cutoff
    const stop = reason => {
      if (settled || error) return
      error = reason
      if (child.pid && child.exitCode === null && child.signalCode === null) {
        try { child.kill('SIGTERM') } catch { error += '; direct child stop failed' }
      }
      cutoff = setTimeout(() => finish(null, null), 10_000)
    }
    const interrupt = () => stop('interrupted')
    const deadline = setTimeout(() => stop('timed out'), stage.timeoutMs + 30_000)
    const finish = (exitCode, signal) => {
      if (settled) return
      settled = true
      clearTimeout(deadline)
      clearTimeout(cutoff)
      process.off('SIGINT', interrupt)
      process.off('SIGTERM', interrupt)
      if (!closed) child.unref()
      resolvePromise({ spawned, closed, exitCode, signal, error, descendantExit: 'unverified' })
    }
    process.on('SIGINT', interrupt)
    process.on('SIGTERM', interrupt)
    child.once('spawn', () => { spawned = true })
    child.on('error', () => stop('direct Go child error'))
    child.once('close', (code, signal) => { closed = true; finish(code, signal) })
  })
}

export function darwinGoReceipt(log, root, outcome = 'pass') {
  const pkg = 'github.com/sat20-labs/sat20wallet/sdk/e2e'
  const events = [], testLines = []
  for (const line of readFileSync(log, 'utf8').split(/\r?\n/).filter(Boolean)) {
    const event = JSON.parse(line)
    if (event?.Action === 'build-output') {
      // Keep toolchain diagnostics in the original log, out of test receipts.
      assert.ok(Object.keys(event).length === 3 && typeof event.ImportPath === 'string' &&
        typeof event.Output === 'string' && event.Output.length > 0, 'invalid Go build-output event')
      continue
    }
    events.push(event)
    testLines.push(line)
  }
  assert.ok(events.every(event => event?.Package === pkg && event.ImportPath === undefined &&
    (event.Test === undefined || event.Test === root) &&
    (event.Action !== 'output' || typeof event.Output === 'string') &&
    ['start', 'run', 'output', outcome].includes(event.Action)), 'unexpected Darwin Go test events')
  const terminal = events.filter(event => ['run', outcome].includes(event.Action))
  assert.deepEqual(terminal.map(({ Action, Test }) => [Action, Test]),
    [['run', root], [outcome, root], [outcome, undefined]])
  return { events, terminal, ...summarizeGoPhases(testLines.join('\n')) }
}

export function checkTestMainCleanup({ events, terminal }) {
  const cleanup = events.filter(event => event.Action === 'output' &&
    /^e2e-phase: name=runtime_cleanup elapsed_seconds=\d+(?:\.\d+)?\r?\n?$/.test(event.Output))
  assert.ok(cleanup.length === 1 && events.indexOf(cleanup[0]) > events.indexOf(terminal[0]) &&
    events.indexOf(cleanup[0]) < events.indexOf(terminal[2]), 'expected one TestMain runtime cleanup receipt')
}

async function artifactReceipt(coreDir, log, goVersion) {
  const receipt = darwinGoReceipt(log, artifactFingerprintGuard)
  checkTestMainCleanup(receipt)
  const { events, phases, waitingForLock } = receipt
  const fingerprints = events.filter(event => event.Action === 'output' && event.Test === artifactFingerprintGuard)
    .map(event => /artifact fingerprint guard passed: shared_packages=[1-9]\d* build_input_files=[1-9]\d* build_input_sha256=([a-f0-9]{64})(?:\s|$)/.exec(event.Output))
    .filter(Boolean)
  assert.equal(fingerprints.length, 1, 'expected one original build-input fingerprint')

  const directory = lstatSync(coreDir)
  assert.ok(directory.isDirectory() && (directory.mode & 0o777) === 0o700 && directory.uid === process.getuid(),
    'artifact directory must be private and owned by this user')
  const regular = async (name, read) => {
    const file = await open(resolve(coreDir, name), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
    try {
      const info = await file.stat()
      assert.ok(info.isFile() && info.nlink === 1 && info.uid === process.getuid() && info.size > 0,
        'artifact must be a regular file created for this run')
      return await read(file, info)
    } finally { await file.close() }
  }
  const manifest = await regular('manifest.json', async (file, info) => {
    assert.ok((info.mode & 0o077) === 0 && info.size <= 64 * 1024, 'artifact manifest must be private and bounded')
    return JSON.parse(await file.readFile('utf8'))
  })
  const arch = { arm64: 'arm64', x64: 'amd64' }[process.arch]
  assert.ok(arch && manifest.goarch === arch && manifest.goos === 'darwin' && manifest.go_version === goVersion,
    'artifact toolchain or architecture differs from the local Go installation')
  assert.equal(manifest.core_build_inputs_sha256, fingerprints[0][1], 'manifest build-input fingerprint differs')
  const files = ['satoshinet-core-rpctest', 'stpd-normal.so']
  assert.deepEqual(Object.keys(manifest.files).sort(), files)
  for (const name of files) {
    const digest = await regular(name, async (file, info) => {
      const hash = createHash('sha256')
      const chunk = Buffer.allocUnsafe(64 * 1024)
      for (let offset = 0; offset < info.size;) {
        const { bytesRead } = await file.read(chunk, 0, Math.min(chunk.length, info.size - offset), offset)
        assert.ok(bytesRead > 0, `artifact shortened during read: ${name}`)
        hash.update(chunk.subarray(0, bytesRead))
        offset += bytesRead
      }
      assert.equal((await file.stat()).size, info.size, `artifact size changed: ${name}`)
      return hash.digest('hex')
    })
    assert.equal(digest, manifest.files[name], `artifact hash differs: ${name}`)
  }
  return { manifest, phases, waitingForLock }
}

function readinessExitReceipts({ events, terminal }, root) {
  const prefix = 'readiness_node_exit: '
  const matches = events.filter(event => event.Action === 'output' && event.Test === root && event.Output.includes(prefix))
  assert.ok(matches.every(event => events.indexOf(event) > events.indexOf(terminal[0]) &&
    events.indexOf(event) < events.indexOf(terminal[2]) && Number.isFinite(Date.parse(event.Time))),
  'readiness exits must belong to this Go run')
  const observed = matches.map(event => JSON.parse(event.Output.slice(event.Output.indexOf(prefix) + prefix.length)))
  const expected = [
    { role: 'core', stage: 'final', exit_code: 0 },
    { role: 'bootstrap', stage: 'final', exit_code: 0 },
  ]
  if (root === readiness) expected.unshift({ role: 'core', stage: 'restart', exit_code: 0 })
  assert.deepEqual(observed, expected, 'expected exact normal Go-owned node exits')
  return observed.map((entry, index) => ({ ...entry, observedAt: matches[index].Time }))
}

async function runDarwinReadiness({ group, env, port, coreDir, signal, report, save, freshAccount, iab }) {
  const expected = freshAccount ? [[readiness], [accountPreparation]] : [[readiness]]
  const steps = group.steps.slice(0, expected.length)
  assert.deepEqual(steps.map(step => step.tests), expected, 'expected the original offline RGB steps')
  const directory = resolve(report.runDir, group.id)
  let result = report.nodeReadiness
  const resources = report.resources
  let environment
  try {
    resources.l1 = 'unverified'
    environment = await startLocalRealRegtest({ directory, workspaceRoot, env,
      artifactsDirectory: resolve(report.runDir, 'artifacts'), readinessSignal: signal })
    signal.throwIfAborted()
    const groupEnv = { ...env, ...environment.env, SAT20_E2E_LOCAL_REAL: '1', [coreBundleEnv]: coreDir }
    result.prerequisites = await checkSDKEnvironment(groupEnv, freshAccount && !iab ? null : port)
    for (const step of steps) {
      const [root] = step.tests
      const accountStep = root === accountPreparation
      const live = iab && accountStep
      const resource = accountStep ? 'freshAccountL2' : 'l2'
      result = accountStep ? report.freshAccount : report.nodeReadiness
      signal.throwIfAborted()
      result.status = 'running'
      resources[resource] = 'unverified'
      if (live) report.iabSession.status = 'preparing'
      save()
      const execution = await spawnDarwinGo(live ? { ...step, timeout: '180m', timeoutMs: 180 * 60_000 } : step,
        live ? { ...groupEnv, SAT20_PWA_IAB_REGTEST: '1' } : groupEnv, result.log)
      Object.assign(result, execution)
      assert.ok(execution.spawned && execution.closed && execution.exitCode === 0 && execution.signal === null &&
        !execution.error && !signal.aborted, `${root} Go command did not close normally`)
      const receipt = darwinGoReceipt(result.log, root)
      result.phases = receipt.phases
      checkTestMainCleanup(receipt)
      resources[`${resource}Exits`] = readinessExitReceipts(receipt, root)
      resources[resource] = 'confirmed'
      if (live) {
        const matches = receipt.events.filter(event => event.Action === 'output' && event.Test === root &&
          /iab_regtest_session_closed\r?\n$/.test(event.Output))
        assert.ok(matches.length === 1 && receipt.events.indexOf(matches[0]) < receipt.events.indexOf(receipt.terminal[1]),
          'expected normal end of the one interactive session')
        report.iabSession.status = 'closed'
      }
      result.status = 'pass'
    }
  } catch (error) {
    if (result.status === 'running') result.status = 'fail'
    if (iab && report.iabSession.status === 'preparing') report.iabSession.status = 'unconfirmed'
    result.error = error.message
  } finally {
    if (environment) {
      try {
        await environment.close()
        const entries = environment.manifest.processes
        assert.deepEqual(entries.map(entry => entry.role), ['bitcoin', 'indexer', 'electrs'])
        assert.ok(entries.every(entry => entry.spawned && entry.ready && entry.stopRequested &&
          entry.close?.code === 0 && entry.close.signal === null && !entry.error && !entry.timedOut && !entry.forced),
        'expected three ready L1 services with normal direct close receipts')
        resources.l1 = 'confirmed'
      } catch (error) { resources.cleanupError = error.message }
      resources.l1Exits = environment.manifest.processes
    }
  }
  if (result.status === 'pass' && !result.error && resources.l1 === 'confirmed' &&
      resources.l2 === 'confirmed' && (!freshAccount || resources.freshAccountL2 === 'confirmed') &&
      (!iab || report.iabSession.status === 'closed') &&
      !signal.aborted) {
    resources.dataRemoved = await environment.discardData()
    assert.equal(resources.dataRemoved, true, 'readiness data cleanup was not confirmed')
    return
  }
  const phase = iab ? 'IAB Regtest session' : freshAccount ? 'FreshAccountPreparation' : 'NodeReadiness'
  throw new Error(`${phase} or owned process cleanup was not confirmed; private run retained`)
}

const macOfflineEnv = 'SAT20_PWA_DARWIN_OFFLINE_GROUP'
const macOfflineMode = 'macos-offline-force-close'
const macBrowserCases = new Map([
  [openingCase, ['POS PWA: opening confirms the signed Anchor after pending reload',
    'POS PWA: existing READY channel survives page reload without a new funding']],
  [rgbOfflineCloseTest, ['RGB PWA: recover the exact asset after an offline client misses Core force close']],
])

function macSystemTemp(env) {
  const query = spawnSync('/usr/bin/getconf', ['DARWIN_USER_TEMP_DIR'],
    { encoding: 'utf8', timeout: 5000, stdio: ['ignore', 'pipe', 'ignore'] })
  assert.ok(!query.error && query.status === 0 && isAbsolute(query.stdout.trim()), 'Mac system test temp is unavailable')
  const canonical = realpathSync(query.stdout.trim())
  assert.equal(realpathSync(tmpdir()), canonical, 'Mac runner must use the original per-user system TMPDIR')
  if (Object.hasOwn(env, 'TMPDIR')) assert.equal(realpathSync(env.TMPDIR), canonical,
    'Mac TMPDIR override would split the original E2E lock')
  const info = lstatSync(canonical)
  assert.ok(info.isDirectory() && info.uid === process.getuid() && (info.mode & 0o077) === 0)
  return canonical
}

function macOfflineLockFree(systemTmp) {
  // Check only the existing shared test lock, never enumerate processes.
  // This probe does not reserve the lock. If another run takes it afterward,
  // TestMain uses its original nonblocking lock and refuses before Go resources start.
  // If L1 is already up, only the L1 resources owned by this run are closed.
  const probe = spawnSync('/usr/bin/python3', ['-I', '-B', '-c', [
    'import fcntl, os, stat, sys',
    'try: fd = os.open(sys.argv[1], os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)',
    'except FileNotFoundError: sys.exit(0)',
    'info = os.fstat(fd)',
    'if not (stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o600): sys.exit(2)',
    'fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)',
    'entry = os.stat(sys.argv[1], follow_symlinks=False)',
    'if not (info.st_dev == entry.st_dev and info.st_ino == entry.st_ino and info.st_nlink == 1): sys.exit(2)',
    'os.close(fd)',
  ].join('\n'), resolve(systemTmp, 'sat20wallet-satoshinet-rpctest.lock')],
  { timeout: 5000, stdio: 'ignore' })
  assert.ok(!probe.error && probe.status === 0, 'original Mac E2E lock is busy or cannot be verified')
}

function macBrowserReceipt(receipt, directory, root, outcome) {
  const parent = resolve(directory, 'runtime', 'pwa-browser-evidence')
  const paths = new Set(receipt.events.filter(event => event.Action === 'output' && event.Test === root)
    .flatMap(({ Output }) => /private JSON log: ([^\r\n]+)\r?\n?$/.exec(Output)?.[1] ?? []))
  assert.equal(paths.size, 1, 'Mac browser stage must identify its one private browser log')
  const [log] = paths
  const browser = root === openingCase ? 'channel-open' : 'rgb-offline-force-close'
  assert.ok(new RegExp('^pwa-' + browser + '-[a-zA-Z0-9]+[.]jsonl$').test(log.split('/').at(-1)))
  const json = readColdOwnedLog(log, parent).split('\n').flatMap(line => {
    try { return [JSON.parse(line)] } catch { return [] }
  })
  const close = json.filter(event => event?.event === 'darwin-owned-rgb-close')
  assert.ok(close.length === 1 && close[0].resources === 'confirmed' &&
    close[0].business === (outcome === 'pass' ? 'pass' : 'unconfirmed'), 'Mac browser direct close was not confirmed')
  const leaves = json.filter(event => event && Object.hasOwn(event, 'case'))
  assert.ok(leaves.length === 2 && leaves[0].status === 'running' && leaves[1].status === outcome &&
    leaves[0].case === leaves[1].case && macBrowserCases.get(root).includes(leaves[1].case),
  'Mac browser did not report the exact selected leaf terminal')
  return { log, leaf: leaves[1].case, status: outcome, directBrowserAndVite: 'confirmed', descendants: 'not-attested' }
}

async function runDarwinOfflineGroup({ group, env, port, coreDir, signal, report, save }) {
  const expected = [readiness, accountPreparation, assetPreparation, openingCase, rgbOfflineCloseTest]
  assert.deepEqual(group.steps.map(step => step.tests), expected.map(root => [root]))
  assert.deepEqual(group.steps.map(step => step.purpose), [...expected.slice(0, -1).map(() => 'prerequisite'), 'case'])
  const directory = resolve(report.runDir, group.id)
  const result = { id: group.id, directory, selectedTests: group.selectedTests, executed: [], notRun: [...expected], status: 'running' }
  report.groups.push(result)
  save()
  let environment, ownedClose = false
  let evidenceStep = 'preflight'
  try {
    macOfflineLockFree(env.TMPDIR)
    await checkSDKNodePorts(env)
    await assertPortFree(port, 'PWA browser')
    signal.throwIfAborted()
    evidenceStep = 'l1-start'
    environment = await startLocalRealRegtest({ directory, workspaceRoot, env,
      artifactsDirectory: resolve(report.runDir, 'artifacts'), readinessSignal: signal })
    const groupEnv = { ...env, ...environment.env, SAT20_E2E_LOCAL_REAL: '1', [coreBundleEnv]: coreDir,
      [firstBlockPOSEnv]: '1', SATOSHINET_RPCTEST_POS_V2_HEIGHT: '1', [macOfflineEnv]: '1' }
    evidenceStep = 'prerequisites'
    result.prerequisites = await checkSDKEnvironment(groupEnv, port)
    for (const step of group.steps) {
      evidenceStep = 'preflight'
      signal.throwIfAborted()
      macOfflineLockFree(groupEnv.TMPDIR)
      await checkSDKNodePorts(groupEnv)
      const root = step.tests[0]
      const browser = macBrowserCases.has(root)
      if (browser) await assertPortFree(port, 'PWA browser')
      // A signal while the asynchronous port guards were pending must not
      // start a new one-shot Go process or mark this case as started.
      signal.throwIfAborted()
      const log = resolve(directory, root + '.jsonl')
      const stepEnv = { ...groupEnv,
        ...(browser ? { SAT20_PWA_DARWIN_RGB_OWNER: '1' } : {}),
        ...(root === rgbOfflineCloseTest ? { [rgbOfflineCloseEnv]: '1' } : {}) }
      const row = { test: root, purpose: step.purpose, status: 'running', log }
      result.notRun.shift()
      result.executed.push(row)
      save()
      process.stdout.write(`Running ${group.id}/${root}; private log saved.\n`)
      evidenceStep = 'go-direct-exit'
      const execution = await spawnDarwinGo(step, stepEnv, log)
      row.go = execution
      assert.ok(execution.spawned && execution.closed && [0, 1].includes(execution.exitCode) &&
        execution.signal === null && !execution.error && !signal.aborted, 'Mac Go direct close was not confirmed')
      const outcome = execution.exitCode === 0 ? 'pass' : 'fail'
      evidenceStep = 'go-json'
      const receipt = darwinGoReceipt(log, root, outcome)
      evidenceStep = 'testmain-cleanup'
      checkTestMainCleanup(receipt)
      row.phases = receipt.phases
      evidenceStep = 'node-cleanup'
      row.directNodeExits = readinessExitReceipts(receipt, root)
      if (browser) {
        evidenceStep = 'browser-cleanup'
        row.browserEvidence = macBrowserReceipt(receipt, directory, root, outcome)
      }
      row.status = outcome
      save()
      if (outcome === 'fail') break
    }
    ownedClose = true
    result.status = result.notRun.length === 0 && result.executed.every(row => row.status === 'pass') ? 'pass' : 'fail'
  } catch {
    result.status = 'unverified'
    result.error = 'Mac stage evidence was not verified'
    result.evidenceStep = evidenceStep
    if (result.executed.at(-1)?.status === 'running') {
      result.executed.at(-1).status = 'unverified'
      result.executed.at(-1).evidenceStep = evidenceStep
    }
  } finally {
    if (environment) {
      try {
        await environment.close()
        const children = environment.manifest.processes
        assert.deepEqual(children.map(child => child.role), ['bitcoin', 'indexer', 'electrs'])
        assert.ok(children.every(child => child.spawned && child.ready && child.stopRequested &&
          child.close?.code === 0 && child.close.signal === null && !child.error && !child.timedOut && !child.forced))
        result.directL1Exits = children
        result.knownDirectResourcesClosed = ownedClose
      } catch {
        result.status = 'unverified'
        result.cleanupError = 'Mac L1 direct cleanup was not confirmed'
        if (result.executed.at(-1)?.test === rgbOfflineCloseTest && result.executed.at(-1).status === 'pass') {
          result.executed.at(-1).status = 'unverified'
          result.executed.at(-1).evidenceStep = 'l1-cleanup'
        }
      }
    }
    result.descendants = 'not-attested'
    // A signal or timeout of the direct Go driver does not attest descendants.
    // Keep private evidence even on normal close. Do not use unseen children
    // as permission to erase a profile or runtime database.
    save()
  }
  assert.ok(result.status === 'pass' && result.knownDirectResourcesClosed === true,
    'Mac offline force close did not pass; inspect the private scoped receipt')
}

export async function runDarwinOfflineOnly(argv) {
  assert.ok(process.platform === 'darwin' && process.arch === 'x64' &&
    pwaRoot === '/Users/yingfeng/github/sat20wallet/pwa' && realpathSync(process.cwd()) === resolve(pwaRoot, '..'),
  'requires the original Office Mac workspace')
  const exact = ['--only', rgbOfflineCloseStage, '--tests', rgbOfflineCloseTest]
  const plan = argv[0] === '--plan'
  const selected = plan ? argv.slice(1) : argv
  assert.ok(selected.length === exact.length && selected.every((arg, i) => arg === exact[i]),
    'Mac runner currently supports only the exact offline force-close stage')
  const options = parseArguments(argv)
  const [group, ...others] = buildGroups(selectTests(options.stages, options.tests), options)
  assert.ok(!others.length && group.id === rgbOfflineCloseStage && group.regtestPOSV2Height === 1)
  if (plan) {
    process.stdout.write(`${JSON.stringify({ mode: macOfflineMode, startsNetwork: false, groups: [group] }, null, 2)}\n`)
    return 0
  }
  const env = { ...process.env }
  const allowed = new Set(['SAT20_REAL_BITCOIND', 'SAT20_REAL_BITCOIN_CLI', 'SAT20_REAL_ELECTRS', 'SAT20_REGTEST_P2P_IPV6'])
  for (const key of Object.keys(env)) {
    assert.ok(!/^(?:SAT20(?:WALLET)?_|SATOSHINET_|VITE_)/.test(key) || allowed.has(key),
      `remove inherited Mac test scope override ${key}`)
  }
  for (const key of ['NODE_OPTIONS', 'NODE_PATH', 'DEBUG', 'PWDEBUG', 'ESBUILD_BINARY_PATH', 'GOWORK'])
    assert.ok(!Object.hasOwn(env, key), `remove inherited Mac test scope override ${key}`)
  assert.ok(process.versions.node === '22.22.3' && !process.execArgv.length, 'Mac direct owner requires the pinned unmodified Node')
  assert.ok(!env.GOFLAGS || env.GOFLAGS === '-mod=readonly', 'Mac Go flags must remain read-only')
  assert.ok(!env.SAT20_REGTEST_P2P_IPV6 || env.SAT20_REGTEST_P2P_IPV6 === '1', 'invalid owned Regtest IPv6 option')
  const port = parsePort(undefined)
  env.SAT20_PWA_E2E_PORT = String(port)
  env.TMPDIR = macSystemTemp(env)
  env.PATH = [dirname(process.execPath), env.PATH].filter(Boolean).join(':')
  macOfflineLockFree(env.TMPDIR)
  await checkSDKNodePorts(env)
  await assertPortFree(port, 'PWA browser')
  const dependencies = checkLocalRealDependencies({ env, workspaceRoot })
  const stage = { ...goStage('pwa-core-build', 'sat20wallet/sdk', './e2e', [artifactFingerprintGuard], '60m'),
    purpose: 'artifact', requires: [] }
  return runDarwinArtifacts(stage, env, dependencies, group, port, false, false, true)
}

async function runDarwinArtifacts(stage, env, dependencies, readinessGroup, port, freshAccount, iab = false, offline = false) {
  const started = performance.now()
  const mode = offline ? macOfflineMode : iab ? 'iab-regtest-session' : freshAccount ? 'fresh-account-only' : readinessGroup ? 'readiness-only' : 'artifact-only'
  const runDir = mkdtempSync(resolve(offline ? env.TMPDIR : tmpdir(), `sat20-pwa-${mode}-`))
  chmodSync(runDir, 0o700)
  const coreDir = resolve(runDir, 'pwa-core')
  const reportPath = resolve(runDir, 'summary.json')
  const log = resolve(runDir, 'pwa-core-build.jsonl')
  const report = { mode, runDir, groups: [], notRun: [rgbOfflineBalanceCase],
    status: 'running', coreBuild: { test: stage.id, purpose: stage.purpose, status: 'running', log } }
  if (offline) report.notRun = []
  if (readinessGroup && !offline) {
    if (!iab) report.notRun = readinessGroup.steps.slice(freshAccount ? 2 : 1).map(step => step.id)
    report.nodeReadiness = { test: readiness, status: 'notRun', log: resolve(runDir, 'node-readiness.jsonl') }
    report.resources = { l1: 'notRun', l2: 'notRun', dataRemoved: false, descendantExit: 'unverified' }
    if (freshAccount) {
      report.freshAccount = { test: accountPreparation, status: 'notRun', log: resolve(runDir, 'fresh-account.jsonl') }
      report.resources.freshAccountL2 = 'notRun'
    }
    if (iab) {
      const receipts = resolve(runDir, readinessGroup.id, 'iab-session')
      report.iabSession = { status: 'notRun', ready: resolve(receipts, 'ready.json'), stop: resolve(receipts, 'stop') }
    }
  }
  const save = () => writeFileSync(reportPath, `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
  save()
  process.stdout.write(`Full logs: ${runDir}\n`)
  let interrupted = false
  const abort = readinessGroup && new AbortController()
  const interrupt = () => { interrupted = true; abort?.abort() }
  process.on('SIGINT', interrupt)
  process.on('SIGTERM', interrupt)
  try {
    const goDir = dirname(dependencies.go)
    const goVersion = readFileSync(resolve(goDir, '../VERSION'), 'utf8').split(/\r?\n/, 1)[0]
    const toolchain = /^toolchain (go\d+\.\d+\.\d+)$/m.exec(readFileSync(resolve(stage.cwd, 'go.mod'), 'utf8'))
    assert.ok(toolchain && goVersion === toolchain[1], 'local Go installation must match the SDK toolchain')
    assert.ok(!env.SAT20_TEST_OWNED_PROCESS_HELPER && !env.SAT20_TEST_OWNED_PROCESS_GROUP_HELPER,
      'artifact guard requires the normal TestMain runtime lock')
    assert.ok(!env.GOFLAGS?.trim() || env.GOFLAGS.trim() === '-mod=readonly',
      'artifact-only requires the original Go build flags')
    const buildEnv = { ...env, GO: dependencies.go, GOTOOLCHAIN: 'local', GOFLAGS: '-mod=readonly',
      PATH: [goDir, env.PATH].filter(Boolean).join(':') }
    delete buildEnv.SAT20_REAL_RGB_CROSS_LAYER
    const execution = await spawnDarwinGo(stage, { ...buildEnv, [coreOutputEnv]: coreDir,
      ...(offline ? { [macOfflineEnv]: '1' } : {}) }, log)
    Object.assign(report.coreBuild, execution)
    assert.ok(execution.spawned && execution.closed && execution.exitCode === 0 && execution.signal === null &&
      !execution.error && !interrupted, 'artifact guard did not close normally')
    Object.assign(report.coreBuild, await artifactReceipt(coreDir, log, goVersion))
    assert.ok(!interrupted, 'artifact receipt interrupted')
    report.coreBuild.status = 'pass'
    if (offline) {
      await runDarwinOfflineGroup({ group: readinessGroup, env: buildEnv, port, coreDir, signal: abort.signal, report, save })
      abort.signal.throwIfAborted()
    } else if (readinessGroup) {
      await runDarwinReadiness({ group: readinessGroup, env: buildEnv, port, coreDir, signal: abort.signal,
        report, save, freshAccount, iab })
      abort.signal.throwIfAborted()
    }
    report.status = mode
  } catch (error) {
    report.error = error.message
    report.status = 'fail'
    if (report.coreBuild.status === 'running') report.coreBuild.status = 'fail'
  } finally {
    process.off('SIGINT', interrupt)
    process.off('SIGTERM', interrupt)
  }
  report.durationMs = Math.round(performance.now() - started)
  save()
  process.stdout.write(`${JSON.stringify({ mode: report.mode, status: report.status, summary: reportPath })}\n`)
  return report.status === mode ? 0 : 1
}

function linuxProcessOwner() {
  const controller = new AbortController()
  return {
    signal: controller.signal,
    fail: reason => controller.abort(new Error(`Linux supervision stopped the batch: ${reason}`)),
    check: () => controller.signal.throwIfAborted(),
  }
}

function privateRunDirectory(sharedSmoke = false) {
  const tmp = resolve(tmpdir())
  if (sharedSmoke) assert.ok(tmp.startsWith('/data1/'), 'set TMPDIR to the existing private test location under /data1')
  const directory = mkdtempSync(resolve(tmp, 'sat20-workspace-e2e-'))
  chmodSync(directory, 0o700)
  return directory
}

async function runSharedWorkspace(options, ownedRunDir, linuxOwner, runNonce) {
  const { sharedSmokePlan, runSharedSmoke } = await import('./full-wallet-shared-owner.mjs')
  const root = resolve(pwaRoot, '..')
  const includeRunes = options.includeRunes === true
  const runeOnly = options.runeOnly === true
  const plan = sharedSmokePlan(resolve(root, 'sdk'), { includeRunes, runeOnly })
  if (options.mode === 'plan' || options.mode === 'check' || plan.native.status !== 'available') {
    const status = options.mode === 'plan' ? 'plan' : plan.native.status === 'available' ? 'native-hooks-present' : 'blocked'
    process.stdout.write(`${JSON.stringify({ ...plan, status }, null, 2)}\n`)
    return status === 'blocked' ? 1 : 0
  }
  assert.ok(process.platform === 'linux' && ownedRunDir && linuxOwner && runNonce,
    'shared smoke has no non-owned execution path')
  const env = effectiveEnv(options.envFile)
  delete env.SAT20_REAL_PWA_SHARED_REQUEST
  delete env.SAT20WALLET_E2E_ARTIFACTS
  const reportPath = resolve(ownedRunDir, 'summary.json')
  const report = { mode: 'pwa-shared-smoke', runDir: ownedRunDir,
    status: 'awaiting-owner-exit', workloadStatus: 'fail', groups: [] }
  if (includeRunes || runeOnly) report.smokeSelection = plan.tests.map(({ id, goTest, browserLeaves }) => ({ id, goTest, browserLeaves }))
  try {
    assert.ok(!env.SAT20_REAL_SATOSHINET_ATTACH && !env.SAT20_REAL_PWA_EXISTING_URL,
      'shared smoke does not use existing node or browser services')
    const port = parsePort(env.SAT20_PWA_E2E_PORT)
    env.SAT20_PWA_E2E_PORT = String(port)
    assert.ok(!sdkNodePorts(env).includes(port), 'shared smoke PWA port overlaps a native node port')
    // The original owner binds only its configured loopback ports. Do not
    // inspect or stop other owners; refuse even the build if already occupied.
    await checkSDKNodePorts(env)
    await assertPortFree(port, 'PWA browser')
    linuxOwner.check()
    const result = await runSharedSmoke({ env, ownedRunDir, workspaceRoot, walletRoot: root, linuxOwner, runNonce, includeRunes, runeOnly,
      startLocal: startLocalRealRegtest,
      beforeNative: async nativeEnv => {
        linuxOwner.check()
        assert.ok(!nativeEnv.SAT20_REAL_SATOSHINET_ATTACH && !nativeEnv.SAT20_REAL_PWA_EXISTING_URL,
          'shared smoke became an attach run')
        await checkSDKEnvironment(nativeEnv, port)
        linuxOwner.check()
      },
      runBuild: coreDir => {
        const stage = goStage('pwa-core-build', 'sat20wallet/sdk', './e2e', [artifactFingerprintGuard], '60m')
        const buildEnv = { ...env, [coreOutputEnv]: coreDir }
        delete buildEnv.SAT20_REAL_RGB_CROSS_LAYER
        return runGoStep(stage, buildEnv, resolve(ownedRunDir, 'pwa-core-build.jsonl'), linuxOwner)
      },
      runNative: (test, nativeEnv, log) => {
        const stage = { ...goStage(test, 'sat20wallet/sdk', './e2e', [test], '60m'), sharedSmokeNative: true }
        return runGoStep(stage, nativeEnv, log, linuxOwner)
      },
    })
    report.workloadStatus = result.status
    report.fullWalletShared = result.fullWalletShared
    report.smokeProvisional = result.smoke
    report.native = result.native
  } catch (error) {
    const collision = /^(?:SDK-owned SatoshiNet test node|PWA browser) port (\d+) is unavailable: ([A-Z0-9_]+)$/.exec(error?.message)
    report.error = collision ? `shared-smoke-port-unavailable:${collision[1]}:${collision[2]}`
      : 'shared-smoke-owned-prerequisite-failed'
  }
  writeFileSync(reportPath, `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
  return report.workloadStatus === 'pass' ? 0 : 1
}

async function main(argv, ownedRunDir, runNonce, expectedPairRecheck, expectedRunes, expectedColdProbe, expectedRuneOnly, expectedMainWallet) {
  const batchStarted = performance.now()
  const linuxOwner = ownedRunDir ? linuxProcessOwner() : null
  const options = parseArguments(argv)
  if (options.mode === 'help') {
    process.stdout.write(`${helpText()}\n`)
    return 0
  }
  const env = effectiveEnv(options.envFile)
  checkDappSatsOwner(options, env)
  delete env[dappSatsEnv]
  const pairRecheck = rgbAccountProxyRecheck(options, env)
  const coldProbe = coldSelection(options)
  const mainWallet = options.mainWalletFunds === true
  const ordinarySend = options.only?.[0] === rgbOrdinarySendStage
  if (ordinarySend && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner,
    'ordinary RGB sends have no execution path outside the original Linux owner')
  const fundedRelease = options.only?.[0] === fundedReleaseStage
  const dappSats = options.only?.[0] === dappSatsStage
  if (dappSats && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner, 'SatoshiNet DApp signing has no non-owned execution path')
  checkMainWalletOwner(options, env)
  checkColdOwner(options, env)
  checkFundedReleaseOwner(options, env)
  checkFaucetOwner(options, env)
  checkNodeRoleOwner(options, env)
  checkRGBExpandPageOwner(options, env)
  checkRGBOfflineCloseOwner(options, env)
  delete env[mainWalletEnv]
  delete env[fundedReleaseEnv]
  delete env[rgbExpandPageEnv]
  const nodeRoleSelected = options.only?.[0] === nodeRoleStage
  if (nodeRoleSelected && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner,
    'Settings node roles have no non-owned execution path')
  const faucetSelected = options.only?.[0] === faucetStage
  if (faucetSelected && options.mode === 'run') {
    assert.ok(ownedRunDir && linuxOwner, 'Faucet has no non-owned Linux execution path')
  }
  const offlineCloseSelected = options.only?.[0] === rgbOfflineCloseStage
  if (offlineCloseSelected && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner,
    'offline RGB recovery has no non-owned execution path')
  if (options.only?.[0] === rgbExpandPageStage && options.mode === 'run' && process.platform === 'linux') {
    assert.ok(ownedRunDir && linuxOwner, 'RGB Expand has no non-owned Linux execution path')
  }
  if (fundedRelease && options.mode === 'run') {
    assert.ok(ownedRunDir && linuxOwner, 'funded release has no non-owned execution path')
  }
  delete env[miningFixtureEnv] // Only the owned BTC-mining asset step can bind this.
  if (ownedRunDir) assert.equal(mainWallet, expectedMainWallet === true, 'main-wallet scope changed after parent admission')
  if (mainWallet && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner, 'main-wallet funds has no non-owned path')
  delete env[rgbColdProbeEnv]
  if (ownedRunDir) assert.equal(coldProbe, expectedColdProbe ?? false, 'cold-probe scope changed after parent admission')
  if (coldProbe && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner, 'cold probe has no non-owned execution path')
  if (ownedRunDir) assert.equal(pairRecheck, expectedPairRecheck, 'account/Proxy recheck selection changed after parent admission')
  if (isManualColdRecheck(pairRecheck)) delete env[rgbRecheckEnv] // No chain, builder or prerequisite selects these leaves.
  if (pairRecheck && options.mode === 'run') assert.ok(ownedRunDir && linuxOwner &&
    dirname(ownedRunDir) === resolve(tmpdir()), 'scoped recheck requires the original Linux batch owner')
  if (options.sharedSmoke) {
    if (ownedRunDir) {
      assert.equal(options.includeRunes === true, expectedRunes, 'shared smoke scope changed after parent admission')
      assert.equal(options.runeOnly === true, expectedRuneOnly === true, 'Runes-only scope changed after parent admission')
    }
    return runSharedWorkspace(options, ownedRunDir, linuxOwner, runNonce)
  }
  delete env.SAT20_PWA_DARWIN_RGB_OWNER
  delete env.SAT20_PWA_IAB_REGTEST // Set only for the one FreshAccount child.
  const configured = configureStages(options.stages, env)
  const stages = selectTests(configured, options.tests)
  const groups = buildGroups(stages, options)
  if (pairRecheck) {
    assert.ok(groups.length === 1 && groups[0].id === rgbAccountProxyStage)
    groups[0].id = rgbRecheckReport(pairRecheck).scope
    groups[0].isolation = pairRecheck === 6 ? 'same owned Regtest; manual Blinded cold reopen only'
      : pairRecheck === 5 ? 'same owned Regtest; official no-expiry manual cold reopen only'
      : pairRecheck === 4 ? 'same owned Regtest; full manual cold reopen only'
      : pairRecheck === 3 ? 'same owned Regtest; manual and mixed cold reopen only'
      : pairRecheck === 2 ? 'same owned Regtest; account sync only; positive Proxy and NACK not selected'
      : 'same owned Regtest; scoped pair only: account sync and positive Proxy; NACK not selected'
  }
  const standardProxy = groups.find(group => group.id === rgbAccountProxyStage)
  if (standardProxy) {
    if (options.mode === 'run') assert.ok(ownedRunDir && linuxOwner, 'standard Proxy requires its Linux batch owner')
    standardProxy.browserContract = rgbAccountProxyContract
  }
  if (options.iab) groups[0].steps = groups[0].steps.slice(0, 2)
  let officialConfig, startOfficialSigner
  if (groups[0]?.id === officialInvoiceStage && options.mode !== 'plan') {
    try {
      const { readOfficialConfig, startOfficialInvoiceSigner } = await import('./rgb-official-invoice-e2e.mjs')
      officialConfig = readOfficialConfig(options.rgbInteropConfig)
      startOfficialSigner = startOfficialInvoiceSigner
    } catch (error) { groups[0].blockedReason = error.message }
  }
  let officialOutConfig, writeOfficialOut, startReturnSigner
  if ((officialOutStages.has(groups[0]?.id) || groups[0]?.id === rgbManualOfficialStage) && options.mode !== 'plan') {
    try {
      const { readOfficialOutConfig, writeOfficialOutFixture } = await import('./rgb-official-invoice-out-e2e.mjs')
      officialOutConfig = readOfficialOutConfig(options.rgbInteropConfig, groups[0].id)
      writeOfficialOut = writeOfficialOutFixture
      if (groups[0].id === officialRoundTripStage || groups[0].id === officialBlindStage) {
        const { startOfficialReturnSigner } = await import('./rgb-official-invoice-e2e.mjs')
        startReturnSigner = startOfficialReturnSigner
      }
    } catch (error) {
      groups[0].blockedReason = groups[0].id === rgbManualOfficialStage
        ? 'private-official-out-config-unavailable' : error.message
    }
  }
  if (fundedRelease && options.mode === 'run') {
    assert.ok(groups.length === 1 && groups[0].id === fundedReleaseStage)
    const release = groups[0]
    env.SAT20_REAL_SATOSHINET_PORT_BASE = String(release.satoshinetPortBase)
    try {
      const browserPort = parsePort(env.SAT20_PWA_E2E_PORT)
      const ports = [browserPort, ...fundedReleaseProxyPorts, ...sdkNodePorts(env)]
      assert.equal(new Set(ports).size, ports.length, 'funded release closed-loop ports overlap')
      for (const port of ports) await assertPortFree(port, 'funded release loopback')
    } catch (error) { release.blockedReason = error.message }
  }
  const coreBuild = groups.some(group => group.reuseCore && !group.blockedReason)
    ? { ...goStage('pwa-core-build', 'sat20wallet/sdk', './e2e', [artifactFingerprintGuard], '60m'),
      purpose: 'artifact', requires: [] }
    : null
  const port = parsePort(env.SAT20_PWA_E2E_PORT)
  env.SAT20_PWA_E2E_PORT = String(port)
  sdkNodePorts(env) // Validate the same base as the Go runner, including --check.
  if (options.mode === 'plan') {
    process.stdout.write(`${JSON.stringify({ mode: 'plan', coreBuild, groups, sharedHistoricalState: false,
      ...(options.coldMode ? { coldProbe: coldProbeScope(coldProbe) } : {}) }, null, 2)}\n`)
    return 0
  }
  if (options.mode === 'check' && (groups[0]?.id === officialInvoiceStage || officialOutStages.has(groups[0]?.id)) && groups[0].blockedReason) {
    process.stdout.write(`${JSON.stringify({ mode: 'check', status: 'blocked', reason: groups[0].blockedReason })}\n`)
    return 1
  }
  const dependencies = options.mode === 'check' || groups.some(group => !group.blockedReason)
    ? await checkLocalRealDependencies({ env, workspaceRoot })
    : null
  if (options.mode === 'check') {
    process.stdout.write(`${JSON.stringify({ mode: 'check', dependencies, groups: groups.map(g => g.id) })}\n`)
    return 0
  }
  if (options.artifactOnly || options.readinessOnly || options.freshAccountOnly || options.iab) {
    assert.ok(coreBuild && dependencies, 'Darwin phase requires the original artifact stage and dependency checks')
    return runDarwinArtifacts(coreBuild, env, dependencies, options.artifactOnly ? undefined : groups[0],
      port, options.freshAccountOnly || options.iab, options.iab)
  }
  const runDir = ownedRunDir ?? privateRunDirectory()
  const coreDir = resolve(runDir, 'pwa-core')
  const reportPath = resolve(runDir, 'summary.json')
  const report = { mode: 'local-real', runDir, dependencies, status: 'running', groups: [],
    ...rgbRecheckReport(pairRecheck), ...(coldProbe ? { coldProbe: coldProbeScope(coldProbe) } : {}),
    ...(mainWallet ? { mainWalletFunds: mainWalletScope() } : {}) }
  const save = () => writeFileSync(reportPath, `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
  save()
  process.stdout.write(`Full logs: ${runDir}\n`)
  let interrupted = false
  const interrupt = () => { interrupted = true }
  process.on('SIGINT', interrupt)
  process.on('SIGTERM', interrupt)
  try {
    if (coreBuild) {
      const buildEnv = { ...env, [coreOutputEnv]: coreDir }
      delete buildEnv.SAT20_REAL_RGB_CROSS_LAYER
      process.stdout.write('Building Core and stpd.so for this PWA run; full output saved.\n')
      report.coreBuild = await runGoStep(coreBuild, buildEnv, resolve(runDir, 'pwa-core-build.jsonl'), linuxOwner)
      linuxOwner?.check()
      if (report.coreBuild.status === 'pass') {
        report.coreBuild.manifest = JSON.parse(readFileSync(resolve(coreDir, 'manifest.json'), 'utf8'))
      }
      save()
    }
    for (const group of groups) {
      if (interrupted || report.coreBuild?.status === 'fail') break
      const started = performance.now()
      const directory = resolve(runDir, group.id)
      const result = { id: group.id, selectedTests: group.selectedTests, isolation: group.isolation,
        directory, reuseCore: Boolean(group.reuseCore), status: 'running', executed: [], notRun: [] }
      report.groups.push(result)
      if (group.blockedReason) {
        result.status = 'blocked'
        result.blockedReason = group.blockedReason
        result.notRun = group.selectedTests
        result.durationMs = 0
        save()
        continue
      }
      save()
      let environment, groupEnv, closeOfficialSigner
      try {
        // Ordinary Lucky miners pay a 2-of-2 with their serving core.
        const minesBitcoin = group.selectedTests.includes(miningCase)
        environment = await startLocalRealRegtest({ directory, workspaceRoot, env, linuxOwner,
          indexerPubKey: minesBitcoin ? regtestCorePubKey : undefined,
          artifactsDirectory: resolve(runDir, 'artifacts') })
        result.environment = environment.manifest
        groupEnv = { ...env, ...environment.env, SAT20_E2E_LOCAL_REAL: '1' }
        delete groupEnv.SAT20_REAL_RGB_CROSS_LAYER
        if (group.regtestPOSV2Height === 1) {
          groupEnv[firstBlockPOSEnv] = '1'
          groupEnv.SATOSHINET_RPCTEST_POS_V2_HEIGHT = String(group.regtestPOSV2Height)
        }
        if (group.reuseCore) groupEnv[coreBundleEnv] = coreDir
        if (group.id === 'rgb11-cross-layer') {
          groupEnv.SAT20_REAL_RGB_CROSS_LAYER = '1'
          result.overlayInputs = { before: captureGoOverlayInputs(groupEnv) }
          save()
        }
        result.prerequisites = await checkSDKEnvironment(groupEnv, port)
        result.setupMs = Math.round(performance.now() - started)
        for (const [index, step] of group.steps.entries()) {
          if (interrupted) {
            result.notRun.push(...group.steps.slice(index).map(s => s.id))
            break
          }
          if (officialOutTests.includes(step.id))
            writeOfficialOut(environment.manifest, officialOutConfig, group.id)
          if (pairRecheck === 5 && group.id === rgbManualOfficialStage && step.id === rgbAccountProxyTest) {
            try { writeOfficialOut(environment.manifest, officialOutConfig, group.id) }
            catch { throw new Error('private-official-out-fixture-unavailable') }
          }
          if (step.id === officialInvoiceTest || step.id === officialRoundTripTest || step.id === officialBlindTest) {
            try {
              const startSigner = step.id === officialInvoiceTest ? startOfficialSigner : startReturnSigner
              const config = step.id === officialInvoiceTest ? officialConfig : officialOutConfig
              await startSigner(environment.manifest, config, cleanup => { closeOfficialSigner = cleanup })
            }
            catch (error) {
              if (error.name !== 'OfficialSignerBlocked') throw error
              result.status = 'blocked'
              result.blockedReason = error.message
              result.notRun.push(step.id)
              break
            }
          }
          const runStep = (current, handoff) => {
            const log = resolve(directory, `${current.id}.jsonl`)
            process.stdout.write(`Running ${group.id}/${current.id}; full output saved.\n`)
            const miningFixture = current.id === assetPreparation && current.tests.length === 1 &&
              current.tests[0] === assetPreparation && group.id === 'btc-mining' &&
              group.selectedTests.length === 1 && minesBitcoin && process.platform === 'linux' &&
              linuxOwner && ownedRunDir === runDir && pwaRoot === '/data1/github/sat20wallet/pwa' &&
              dirname(runDir) === '/data1/dev-tmp/sat20-tests/scratch' &&
              !groupEnv.SAT20_REAL_SATOSHINET_ATTACH && !groupEnv.SAT20_REAL_PWA_EXISTING_URL &&
              !groupEnv.SAT20_REAL_SDK_WALLET_DIR && environment.manifest.runDirectory === directory &&
              environment.manifest.network === 'regtest' && environment.manifest.remoteServices === false &&
              environment.manifest.fakeL1 === false
            if (miningFixture) environment.checkLive()
            const dappSatsStep = current.id === dappSatsTest && dappSats && group.id === dappSatsStage
            const expandPage = current.id === rgbExpandPageTest && group.id === rgbExpandPageStage
            const offlineClose = offlineCloseSelected && current.id === rgbOfflineCloseTest && group.id === rgbOfflineCloseStage
            const roleStep = nodeRoleSelected && group.id === nodeRoleStage &&
              [readiness, accountPreparation, nodeRoleTest].includes(current.id)
            if (roleStep) {
              assert.deepEqual(current.tests, [current.id])
              assert.equal(environment.manifest.network, 'regtest')
              assert.equal(environment.manifest.remoteServices, false)
              assert.equal(environment.manifest.fakeL1, false)
              environment.checkLive()
            }
            const faucetStep = faucetSelected && current.id === faucetTest && group.id === faucetStage
            if (faucetStep) {
              assert.equal(environment.manifest.network, 'regtest')
              assert.equal(environment.manifest.remoteServices, false)
              assert.equal(environment.manifest.fakeL1, false)
              environment.checkLive()
            }
            const manualStep = isManualColdRecheck(pairRecheck) && group.id === rgbRecheckReport(pairRecheck).scope &&
              current.id === rgbAccountProxyTest
            const ordinaryBrowserStep = ordinarySend && group.id === rgbOrdinarySendStage && current.id === rgbOrdinarySendTest
            const stepEnv = ordinaryBrowserStep ? { ...groupEnv, SAT20_PWA_ACCEPTANCE_CAPTURE: '1' }
              : manualStep ? { ...groupEnv, [rgbRecheckEnv]: pairRecheck === 6 ? 'manual-cold-blind'
              : pairRecheck === 5 ? 'manual-cold-official' : pairRecheck === 4 ? 'manual-cold-full' : 'manual-cold',
              SAT20_PWA_ACCEPTANCE_CAPTURE: '1' }
              : roleStep ? { ...groupEnv, [nodeRoleEnv]: '1' }
              : faucetStep ? { ...groupEnv, [faucetEnv]: '1' }
              : offlineClose ? { ...groupEnv, [rgbOfflineCloseEnv]: '1' }
              : expandPage ? { ...groupEnv, [rgbExpandPageEnv]: '1' }
              : current.id === mainWalletTest ? { ...groupEnv, [mainWalletEnv]: '1' }
              : current.id === rgbColdProbeTest ? { ...groupEnv, [rgbColdProbeEnv]: typeof coldProbe === 'string' ? coldProbe : '1' }
                : current.id === fundedReleaseTest ? { ...groupEnv, [fundedReleaseEnv]: '1' }
                  : dappSatsStep ? { ...groupEnv, [dappSatsEnv]: '1' }
                    : miningFixture ? { ...groupEnv, [miningFixtureEnv]: directory }
                      : group === standardProxy && current.id === rgbAccountProxyTest
                        ? { ...groupEnv, SAT20_PWA_ACCEPTANCE_CAPTURE: '1' } : groupEnv
            if (dappSatsStep) {
              // Playwright call-log/debug modes can record filled values.
              delete stepEnv.DEBUG
              delete stepEnv.PWDEBUG
            }
            if (ordinaryBrowserStep) {
              delete stepEnv.DEBUG
              delete stepEnv.PWDEBUG
              delete stepEnv.SAT20_PWA_DIAGNOSTIC
            }
            if (expandPage || offlineClose || faucetStep || roleStep || isManualColdRecheck(pairRecheck)) {
              // Never print a filled password for the owned device fixture.
              delete stepEnv.DEBUG
              delete stepEnv.PWDEBUG
            }
            return runGoStep(current, stepEnv, log, linuxOwner, handoff)
          }
          const token = crossExpandEdge(group, index) ? randomUUID() : null
          const execution = await runStep(step, token && `${options.crossExpandProbe ? 'probe' : 'observe'}:${token}`)
          result.executed.push(execution)
          if (group.id === nodeRoleStage && step.id === nodeRoleTest && execution.status === 'pass') {
            assert.ok(execution.tests?.passed?.includes(nodeRoleTest), 'Settings node roles did not execute their browser bundle')
          }
          if (group.id === faucetStage && step.id === faucetTest && execution.status === 'pass') {
            assert.ok(execution.tests?.passed?.includes(faucetTest), 'Faucet did not execute its browser bundle')
          }
          if (group.id === rgbExpandPageStage && step.id === rgbExpandPageTest && execution.status === 'pass') {
            assert.ok(execution.tests?.passed?.includes(rgbExpandPageTest), 'RGB Expand did not execute its browser bundle')
          }
          const exactProxy = group === standardProxy && step.id === rgbAccountProxyTest
          const manualColdStep = isManualColdRecheck(pairRecheck) && step.id === rgbAccountProxyTest
          const ordinarySendStep = ordinarySend && step.id === rgbOrdinarySendTest
          if (exactProxy || manualColdStep || ordinarySendStep || process.env.SAT20_PWA_ACCEPTANCE_CAPTURE === '1') {
            capturePwaBrowserLedger(execution, directory, exactProxy, manualColdStep, ordinarySendStep)
          }
          const ordinarySendUnproved = ordinarySendStep && execution.status === 'pass' && !rgbOrdinarySendProved(execution)
          if (ordinarySendUnproved) result.rgbOrdinarySendProof = 'exact-browser-proof-unverified'
          const proxyUnproved = exactProxy && execution.status === 'pass' && !rgbProxyExecutionProved(execution)
          const coldLeaves = pairRecheck === 6 ? [rgbManualColdBlindCase] : pairRecheck === 5 ? [rgbManualOfficialCase]
            : pairRecheck === 4 ? [rgbManualFullColdCase] : rgbManualColdContract.required
          const manualUnproved = manualColdStep && execution.status === 'pass' &&
            (execution.browserEvidence?.logicalBrowserClose !== true || execution.browserEvidence.cleanupWarning !== false ||
              execution.browserEvidence.leaves?.length !== coldLeaves.length ||
              !execution.browserEvidence.leaves.every((leaf, i) => leaf.name === coldLeaves[i] && leaf.status === 'PASS'))
          if (manualUnproved) result.manualColdProof = 'exact-browser-proof-unverified'
          if (proxyUnproved) result.proxyProof = 'original-browser-proof-unverified'
          if (coldProbe && step.id === rgbColdProbeTest) {
            result.coldProbe = coldBrowserLedger(execution, directory, groupEnv.SAT20_REAL_REGTEST_RUNTIME, coldProbe)
            const verdicts = result.coldProbe.leaves.map(leaf => leaf.status)
            if (execution.status !== 'pass' || verdicts.some(status => status !== 'PASS')) {
              result.status = verdicts.includes('NOT_HIT') && verdicts.every(status => ['NOT_HIT', 'PASS'].includes(status))
                ? 'blocked' : 'fail'
            }
            save()
            linuxOwner?.check()
            break
          }
          save()
          linuxOwner?.check()
          if (execution.status !== 'pass' || proxyUnproved || manualUnproved || ordinarySendUnproved) {
            result.status = 'fail'
            const continued = await continueCrossExpand({ group, result, index, execution, token,
              idle: () => !interrupted, checkOwned: () => {
                environment.checkLive()
                assert.deepEqual(captureGoOverlayInputs(groupEnv), result.overlayInputs.before,
                  'RGB overlay inputs changed before Expand continuation')
              },
              output: () => readFileSync(execution.log, 'utf8'),
              checkBaseline: hash => crossExpandBaseline(groupEnv.SAT20_REAL_REGTEST_RUNTIME, token, hash), runStep })
            result.notRun.push(...group.steps.slice(index + 1 + Number(continued)).map(s => s.id))
            if (continued) {
              if (process.env.SAT20_PWA_ACCEPTANCE_CAPTURE === '1') capturePwaBrowserLedger(result.executed.at(-1), directory)
              save()
            }
            break
          }
        }
        if (result.status === 'running') result.status = interrupted ? 'interrupted' : 'pass'
      } catch (error) {
        result.status = 'fail'
        result.error = error.message
        result.notRun = group.steps.filter(s => !result.executed.some(e => e.test === s.id)).map(s => s.id)
      } finally {
        const cleanupStarted = performance.now()
        result.setupMs ??= Math.round(cleanupStarted - started)
        if (result.overlayInputs) {
          try {
            result.overlayInputs.after = captureGoOverlayInputs(groupEnv)
            assert.deepEqual(result.overlayInputs.after, result.overlayInputs.before,
              'RGB overlay inputs changed during the Go steps, including WASM compilation')
          } catch (error) { result.status = 'fail'; result.error ??= error.message }
        }
        let signerCleanupPending = false
        if (closeOfficialSigner) {
          try { signerCleanupPending = !await closeOfficialSigner() }
          catch { signerCleanupPending = true }
        }
        try {
          if (environment) {
            await environment.close()
            result.environmentClosed = true
          }
        } catch (error) { result.status = 'fail'; result.cleanupError ??= error.message }
        if (signerCleanupPending) {
          try { await closeOfficialSigner(true) }
          catch (error) {
            result.status = 'fail'
            result.cleanupError = [result.cleanupError, error.message].filter(Boolean).join(' and ')
          }
        }
        if (result.status === 'pass' && !coldProbe && !mainWallet) {
          try { await environment.discardData(); result.dataRemoved = true }
          catch (error) { result.status = 'fail'; result.cleanupError = error.message }
        }
        result.cleanupMs = Math.round(performance.now() - cleanupStarted)
        result.durationMs = Math.round(performance.now() - started)
        save()
      }
      // Shared preparation and environment errors affect every fresh group;
      // a failed business prerequisite remains local to this group's journey.
      if (shouldStopBatchAfterGroup(result)) break
    }
  } catch (error) {
    report.error = error.message
  } finally {
    process.off('SIGINT', interrupt)
    process.off('SIGTERM', interrupt)
    if (coreBuild && !ownedRunDir) {
      try { rmSync(coreDir, { recursive: true, force: true }) }
      catch (error) { report.cleanupError = error.message }
    }
  }
  report.notRun = groups.filter(g => !report.groups.some(r => r.id === g.id)).map(g => g.id)
  report.status = 'fail'
  if (!interrupted && !report.error && !report.cleanupError && report.notRun.length === 0 &&
      report.groups.every(g => ['pass', 'blocked'].includes(g.status))) {
    report.status = report.groups.some(g => g.status === 'blocked') ? 'blocked' : 'pass'
  }
  report.durationMs = Math.round(performance.now() - batchStarted)
  const code = report.status === 'pass' ? 0 : 1
  if (ownedRunDir) {
    report.workloadStatus = report.status
    report.removeCoreBuild = Boolean(coreBuild) && !linuxOwner.signal.aborted
    report.status = 'awaiting-owner-exit'
    save()
  } else {
    save()
    process.stdout.write(`${JSON.stringify({ status: report.status, summary: reportPath })}\n`)
  }
  return code
}

function crossExpandBaseline(runtime, token, hash) {
  try {
    const file = resolve(runtime, `cross-expand-${token}.json`)
    const fd = openSync(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
    try {
      const meta = fstatSync(fd)
      if (!meta.isFile() || meta.nlink !== 1 || meta.uid !== process.getuid() || (meta.mode & 0o777) !== 0o600 ||
          meta.size === 0 || meta.size > 4096) return false
      return createHash('sha256').update(readFileSync(fd)).digest('hex') === hash
    } finally { closeSync(fd) }
  } catch { return false }
}

// Only the public entry below publishes a final Linux status. The worker can
// report its workload outcome, but its parent still has to reap the batch.
export async function runOwnedWorkspace(argv, runDir, runNonce, expectedPairRecheck, expectedRunes, expectedColdProbe, expectedRuneOnly, expectedMainWallet) {
  process.exitCode = await main(argv, runDir, runNonce, expectedPairRecheck, expectedRunes, expectedColdProbe, expectedRuneOnly, expectedMainWallet)
}

async function entry(argv, onOwnedExit, coop = false, signal, manualCold = false) {
  const scope = manualCold ? rgbManualColdScopes.find(item => item.mode === manualCold) : undefined
  if (manualCold) {
    const selector = ['--only', rgbAccountProxyStage, '--tests', rgbAccountProxyTest]
    assert.ok(scope && argv.length === (scope.official ? 6 : 4) && selector.every((arg, i) => argv[i] === arg) &&
      (!scope.official || argv[4] === '--rgb-interop-config' && isAbsolute(argv[5] ?? '')),
    'invalid exact manual cold acceptance arguments')
  }
  const options = parseArguments(argv)
  if (scope) {
    assert.ok(onOwnedExit && !coop && options.mode === 'run' && process.platform === 'linux' &&
      pwaRoot === '/data1/github/sat20wallet/pwa' && resolve(tmpdir()) === '/data1/dev-tmp/sat20-tests/scratch',
    'manual cold acceptance requires its exact Linux 103 owner')
    assert.ok(options.rgbInteropConfig === (scope.official ? argv[5] : undefined),
      'invalid exact manual cold acceptance arguments')
  }
  if (coop) {
    assert.deepEqual(options.only, ['pwa-canonical'])
    assert.deepEqual(options.tests, [v2SpliceCase])
  }
  if (process.platform !== 'linux' || options.mode !== 'run') return main(argv)
  const env = effectiveEnv(options.envFile)
  if (manualCold) {
    assert.ok(!Object.hasOwn(env, rgbRecheckEnv), 'external account/Proxy override conflicts with acceptance unit')
    env[rgbRecheckEnv] = manualCold
  }
  checkDappSatsOwner(options, env)
  delete env[dappSatsEnv]
  const pairRecheck = rgbAccountProxyRecheck(options, env)
  const coldProbe = coldSelection(options)
  const mainWallet = options.mainWalletFunds === true
  checkMainWalletOwner(options, env)
  checkColdOwner(options, env)
  checkFundedReleaseOwner(options, env)
  checkFaucetOwner(options, env)
  checkNodeRoleOwner(options, env)
  checkRGBExpandPageOwner(options, env)
  checkRGBOfflineCloseOwner(options, env)
  const includeRunes = options.includeRunes === true
  const runeOnly = options.runeOnly === true
  let smokeSelection
  if (options.sharedSmoke) {
    const { sharedSmokePlan } = await import('./full-wallet-shared-owner.mjs')
    const plan = sharedSmokePlan(resolve(pwaRoot, '..', 'sdk'), { includeRunes, runeOnly })
    if (plan.native.status !== 'available') return main(argv)
    smokeSelection = plan.tests.map(({ id, goTest, browserLeaves }) => ({ id, goTest, browserLeaves }))
  }
  const runDir = privateRunDirectory(options.sharedSmoke)
  const startedMs = Date.now()
  const runNonce = options.sharedSmoke ? randomBytes(32).toString('hex') : undefined
  const worker = `import { runOwnedWorkspace } from ${JSON.stringify(import.meta.url)}\n` +
    (options.sharedSmoke ? `await runOwnedWorkspace(process.argv.slice(3), process.argv[1], process.argv[2], ${pairRecheck}, ${includeRunes}, undefined, ${runeOnly}, undefined)`
      : `await runOwnedWorkspace(process.argv.slice(2), process.argv[1], undefined, ${pairRecheck}, undefined, ${JSON.stringify(coldProbe)}, undefined, ${mainWallet})`)
  assert.ok(!signal?.aborted, 'acceptance sequence cancelled before owner launch')
  const owned = startLinuxOwned([process.execPath, '--input-type=module', '-e', worker, '--', runDir,
    ...(runNonce ? [runNonce] : []), ...argv], {
    stdio: ['inherit', 'inherit', 'inherit'], mode: 'batch', graceMs: 100_000,
    ...(onOwnedExit ? { env: { ...process.env, SAT20_PWA_ACCEPTANCE_CAPTURE: '1',
      ...(manualCold ? { [rgbRecheckEnv]: manualCold } : {}),
      ...(coop ? { SAT20_PWA_CLOSE_AFTER_SPLICE: '1' } : {}) } } : {}),
  })
  let interrupted = false
  const stop = () => { interrupted = true; owned.stop() }
  process.on('SIGINT', stop)
  process.on('SIGTERM', stop)
  signal?.addEventListener('abort', stop, { once: true })
  if (signal?.aborted) stop()
  let result
  try { result = await owned.done }
  finally {
    process.off('SIGINT', stop)
    process.off('SIGTERM', stop)
    signal?.removeEventListener('abort', stop)
  }
  if (!result.sealed || result.error || result.exitCode === null) {
    throw new Error(`Linux batch exit unconfirmed; retained run directory: ${runDir}; ${result.error ?? 'missing wait result'}`)
  }
  const reportPath = resolve(runDir, 'summary.json')
  const report = options.sharedSmoke
    ? (await import('./full-wallet-shared-owner.mjs')).readSharedSmokeResult(runDir, startedMs)
    : JSON.parse(readFileSync(reportPath, 'utf8'))
  assert.equal(report.runDir, runDir, 'workspace summary does not match this run')
  assert.equal(report.status, 'awaiting-owner-exit', 'workspace did not report a terminal workload outcome')
  const { workloadStatus } = report
  assert.ok(Array.isArray(report.groups), 'workspace summary has no group ledger')
  if (options.only?.[0] === rgbOrdinarySendStage && workloadStatus === 'pass') {
    const [group] = report.groups
    assert.ok(report.groups.length === 1 && group.id === rgbOrdinarySendStage && group.status === 'pass' &&
      group.environmentClosed === true && group.executed.length === 4 &&
      group.executed.slice(0, 3).every((row, i) => row?.test === [readiness, accountPreparation, assetPreparation][i] &&
        row.status === 'pass' && row.exitCode === 0) && rgbOrdinarySendProved(group.executed[3]),
    'ordinary RGB sends require the three original prerequisites, four exact browser PASS records and owned close')
  }
  if (!pairRecheck && options.only?.length === 1 && options.only[0] === rgbAccountProxyStage && workloadStatus === 'pass') {
    const [group] = report.groups
    assert.ok(report.groups.length === 1 && group.id === rgbAccountProxyStage && group.status === 'pass' &&
      group.environmentClosed === true && group.executed.length === 4 &&
      group.executed.slice(0, 3).every((row, i) => row?.test === [readiness, accountPreparation, assetPreparation][i] &&
        row.status === 'pass' && row.exitCode === 0) && rgbProxyExecutionProved(group.executed[3]),
    'standard Proxy cannot pass without three prerequisites, exact browser proof and original Regtest close')
  }
  if (mainWallet) {
    assert.deepEqual(report.mainWalletFunds, mainWalletScope())
    assert.ok(report.groups.length <= 1 && report.groups.every(group => group.id === mainWalletStage),
      'main-wallet funds summary contains an unrelated group')
    if (workloadStatus === 'pass') assert.ok(report.groups.length === 1 &&
      report.groups[0].status === 'pass' && report.groups[0].executed.some(step => step.test === mainWalletTest &&
        step.status === 'pass' && step.tests?.passed?.includes(mainWalletTest)),
    'main-wallet funds cannot pass without the exact real Go browser bundle')
  } else assert.equal(report.mainWalletFunds, undefined, 'unexpected main-wallet scope')
  if (coldProbe) {
    assert.deepEqual(report.coldProbe, coldProbeScope(coldProbe))
    assert.ok(report.groups.length <= 1 && report.groups.every(group => group.id === rgbColdProbeStage),
      'cold-probe summary contains an unrelated group')
    const group = report.groups[0]
    const leafResult = group?.coldProbe
    if (leafResult) assert.deepEqual(leafResult.leaves.map(leaf => leaf.name), coldCases(coldProbe))
    if (workloadStatus === 'pass') assert.ok(group?.status === 'pass' && leafResult?.evidence === 'owned-browser-log' &&
      leafResult.leaves.every(leaf => leaf.status === 'PASS'), 'cold probe cannot pass without all selected independently witnessed leaves')
  } else assert.equal(report.coldProbe, undefined, 'unexpected cold-probe scope')
  if (pairRecheck) {
    const expected = rgbRecheckReport(pairRecheck)
    assert.equal(report.scope, expected.scope)
    assert.equal(report.fullGroupSelected, false)
    assert.deepEqual(report.leafSelection, expected.leafSelection)
    assert.ok(report.groups.length <= 1 && report.groups.every(group => group.id === expected.scope),
      'account/Proxy recheck summary contains a different group')
    if (workloadStatus === 'pass') assert.ok(report.groups.length === 1 && report.groups[0].status === 'pass',
      'account/Proxy recheck cannot pass without its scoped group')
  } else {
    const scoped = [rgbAccountProxyRecheckStage, rgbAccountSyncStage, rgbManualColdStage,
      rgbManualFullColdStage, rgbManualOfficialStage, rgbManualColdBlindStage]
    assert.ok(!scoped.includes(report.scope) && report.fullGroupSelected !== false &&
      !report.groups.some(group => scoped.includes(group.id)), 'unexpected account/Proxy recheck summary')
  }
  assert.ok(['pass', 'blocked', 'fail'].includes(workloadStatus), 'invalid workspace workload status')
  assert.equal(result.exitCode, workloadStatus === 'pass' ? 0 : 1, 'workload wait does not match summary')
  if (options.sharedSmoke && report.fullWalletShared) {
    const { finalizeFullWalletShared } = await import('./full-wallet-shared-e2e.mjs')
    const { sharedSmokeInputs } = await import('./full-wallet-shared-owner.mjs')
    try {
      assert.deepEqual(report.fullWalletShared.enabled, smokeSelection.map(stage => stage.id),
        'worker did not report the exact smoke scope admitted by the parent')
      if (includeRunes || runeOnly) assert.deepEqual(report.smokeSelection, smokeSelection,
        'worker did not report the admitted Runes leaf')
      else assert.equal(report.smokeSelection, undefined, 'unexpected smoke extension')
      const inputs = await sharedSmokeInputs(resolve(runDir, 'pwa-core'), resolve(pwaRoot, '..'))
      const fixed = report.fullWalletShared.fixed
      report.fullWalletShared = finalizeFullWalletShared(report.fullWalletShared, {
        ownedDone: result, interrupted, startedMs, runNonce, roundId: `smoke-${runNonce.slice(0, 16)}`,
        ownerId: `owned-${runNonce.slice(16, 32)}`,
        expected: { hostId: '103', sourceHash: inputs.sourceHash, artifactHash: inputs.artifactHash, runNonce, evidenceRoot: runDir },
      })
      assert.ok(fixed && report.fullWalletShared.ownerExited, 'shared owner exit lacks the same staged evidence')
    } catch {
      report.error = 'shared-smoke-original-owner-proof-unverified'
    }
  }
  if (options.sharedSmoke && report.smokeProvisional) {
    report.smoke = report.fullWalletShared?.ownerExited && !report.error
      ? report.smokeProvisional : Object.fromEntries(Object.keys(report.smokeProvisional).map(id => [id, 'UNVERIFIED']))
    delete report.smokeProvisional
  }
  delete report.workloadStatus
  report.status = interrupted || (options.sharedSmoke && report.error) ? 'fail' : workloadStatus
  if (report.removeCoreBuild) {
    try { rmSync(resolve(runDir, 'pwa-core'), { recursive: true, force: true }) }
    catch (error) { report.status = 'fail'; report.cleanupError = error.message }
  }
  delete report.removeCoreBuild
  writeFileSync(reportPath, `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600 })
  onOwnedExit?.({ report, reportPath, exit: result, interrupted, startedMs })
  process.stdout.write(`${JSON.stringify({ status: report.status, summary: reportPath,
    ...rgbRecheckReport(pairRecheck),
    ...(coldProbe ? { scope: rgbColdProbeStage, fullGroupSelected: false } : {}),
    ...(mainWallet ? { scope: mainWalletStage, fullGroupSelected: false } : {}) })}\n`)
  return report.status === 'pass' ? 0 : 1
}

// Called only by the sequential acceptance entry. Reports are delivered from
// the original owner after its actual exit wait, not parsed from child stdout.
export async function runOwnedPwaGroup(argv, { coop = false, signal, manualCold = false } = {}) {
  let proof
  const code = await entry(argv, value => { proof = value }, coop, signal, manualCold)
  assert.ok(proof, 'original workspace did not finish with an owned receipt')
  return { ...proof, code }
}

const invokedPath = process.argv[1] ? resolve(process.argv[1]) : ''
if (invokedPath && import.meta.url === pathToFileURL(invokedPath).href) {
  entry(process.argv.slice(2)).then(code => { process.exitCode = code }).catch(error => {
    process.stderr.write(`workspace-e2e: ${error.message}\n`)
    process.exitCode = 1
  })
}

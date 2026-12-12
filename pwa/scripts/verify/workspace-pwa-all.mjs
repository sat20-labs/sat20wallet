// Sequential 103 PWA acceptance. Every unit invokes the unmodified business
// selectors of the original Linux workspace owner, on one real Regtest per
// group. This file does not start, stop, or replace any network on its own.
import assert from 'node:assert/strict'
import { closeSync, constants, fstatSync, lstatSync, openSync, readdirSync, readFileSync, readSync, realpathSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, isAbsolute, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { buildCommand, buildGroups, parseArguments, pwaRoot, rgbAccountProxyContract, rgbManualColdScopes, rgbProxyExecutionProved,
  runOwnedPwaGroup, selectTests } from './workspace-e2e.mjs'
import { sharedSmokePlan } from './full-wallet-shared-owner.mjs'

const scratch = '/data1/dev-tmp/sat20-tests/scratch'
const baseStages = ['pwa-canonical', 'pwa-fixed-account-usage', 'pwa-rgb-offline-balance', 'sdk-wasm-real']
const accountTest = 'TestSDKPWARealRegtestFixedAccountManagementBrowser'
const btcTest = 'TestSDKPWARealRegtestBitcoinFundsSendBrowser'
const dappTest = 'TestSDKPWARealRegtestDappPermissionsBrowser'
const dappSatsTest = 'TestPWARegtestDappSatsBrowser'
const fundedReleaseTest = 'TestPWAFundedReleaseBrowser'
const marketTest = 'TestPWARegtestRGBMarketBrowser'
const rgbExpandTest = 'TestPWARegtestRGBExpandBrowser'
const rgbExpandLeaf = 'RGB PWA: Add to channel expands exactly one confirmed unmanaged RGB carrier'
const coldStage = 'pwa-rgb-cold-probe'
const coldTest = 'TestPWARegtestRGBColdProbe'
const checkpointUnit = 'pwa-rgb-cold-existing-checkpoint'
const checkpointFlag = '--rgb-cold-existing-checkpoint'
const relayUnit = 'pwa-rgb-cold-two-relayed'
const relayFlag = '--rgb-cold-two-relayed'
const relayLeaves = [
  'RGB PWA: two independently relayed Witness invoices survive one sender cold reopen and each broadcast once',
]
const checkpointLeaves = [
  'RGB PWA: first Witness receive settles after a same-backup cold reopen with a canonical local checkpoint',
]
const coldArgs = ['--only', coldStage, '--tests', coldTest]
const diagnostics = [{
  id: 'pwa-rgb-cold-no-checkpoint',
  status: 'NOT_RUN',
  reason: 'independent-timing-diagnostic-not-part-of-default-acceptance',
  entry: 'pwa/scripts/verify/workspace-e2e.mjs',
  args: ['--rgb-cold-no-checkpoint', ...coldArgs],
  selectedCases: [
    'RGB PWA: first Witness receive settles after a same-backup cold reopen without a prior checkpoint',
  ],
}]
const marketCoverage = [
  { id: 'limit-partial-cancel', scope: 'same-owned-RGB-Market-group',
    leaf: 'RGB PWA: Partial Limit fill and seller cancellation release the confirmed remainder' },
  { id: 'amm-lp', scope: 'same-owned-RGB-Market-group',
    leaf: 'RGB PWA: Add and remove Market AMM liquidity and verify the confirmed LP payout' },
]
const marketLeaves = [
  'RGB PWA: Match two Limit orders through Market and verify confirmed settlement',
  marketCoverage[0].leaf,
  'RGB PWA: Buy and sell the same RGB through Market AMM and verify both confirmed payouts',
  marketCoverage[1].leaf,
]
const dappSatsLeaf = 'DApp PWA: authorized SatoshiNet PSBT signing preserves exact outputs without broadcasting'
const fundedReleaseLeaves = [
  'Release PWA: current production WASM passes the ordinary typechecked release build',
  'Release PWA: all emitted release assets match size hash MIME and release metadata',
  'Release PWA: regtest onboarding boots without development hooks',
  'Release PWA: real service worker installs a complete verified release cache',
  'Release PWA: offline cold page boots the same release and persisted local catalog',
  'Release PWA: update preserves the running page then switches and retires the old cache after READY',
  'Release PWA: corrupted WASM rejects startup and cannot activate an incomplete release',
  'Release PWA: production online offline and update flows have no unhandled page errors',
  'Release PWA: current release CSS keeps Tools Confirm reachable at 375x564',
  'Release PWA: funded child and its spendable output survive a same-source A/B update',
]
const twoRootWitness = {
  id: 'two-root-witness-invoice', scope: 'two-independent-PWA-wallet-roots-via-Witness-Proxy',
  leaf: 'RGB PWA: Witness Proxy Invoice cold-reopens before ACK and broadcasts the original once',
}
const l2Test = 'TestSDKPWARealRegtestSatoshiNetPlainSendBrowser'
const channelSplice = 'TestSDKPWARealRegtestChannelV2AssetSplicingBrowser'
const rgbFullTest = 'TestSDKPWARealRegtestRGBBrowser'
const rgbSharedTest = 'TestPWARegtestRGBSharedBrowser'
const supportOutsidePwa = [
  { id: 'sdk-rgb-derived-splice', scope: 'native-sdk-support-not-browser-acceptance',
    selector: ['--only', 'sdk-rgb-derived-splice', '--tests', 'TestSDKPWARealRegtestRGBDerivedSpliceAndSiblingRecipient'] },
]
const mainWalletTest = 'TestPWARegtestMainWalletBrowser'
const mainWalletArgs = ['--only', 'pwa-main-wallet-funds', '--tests', mainWalletTest]
const nativeL2ORDX = {
  id: 'native-l2-ordx', scope: 'ordinary-PWA-SatoshiNet-ORDX-Send',
  leaf: 'Funds PWA: ordinary SatoshiNet ORDX Send confirms the payout and survives reload',
}
const mainWalletLeaves = [
  'POS PWA: v2 asset splicing-in preserves quantities and signed outpoints',
  'Funds PWA: private ORDX unlock and lock restore the channel balance',
  'Funds PWA: private ORDX splicing-out returns confirmed Bitcoin assets',
  'POS PWA: v2 BTC deposit reaches the wallet through the public channel',
  'Funds PWA: public BTC withdrawal returns confirmed Bitcoin funds',
  'POS PWA: v2 asset deposit reaches the wallet through the public channel',
  'Funds PWA: public ORDX withdrawal returns confirmed Bitcoin assets',
  nativeL2ORDX.leaf,
]
const nodeRoleStage = 'pwa-node-role-regtest'
const nodeRoleTest = 'TestPWARegtestNodeRoleBrowser'
const nodeRoleLeaves = [
  'Settings PWA: Core STAKE confirms on owned H1 Regtest',
  'Settings PWA: Core UNSTAKE confirms and returns collateral on owned H1 Regtest',
  'Settings PWA: Miner STAKE confirms on owned H1 Regtest',
  'Settings PWA: Miner UNSTAKE confirms and returns collateral on owned H1 Regtest',
]

function options(argv) {
  const settings = { plan: false }
  const seen = new Set()
  for (let i = 0; i < argv.length; i++) {
    const flag = argv[i]
    assert.ok(!seen.has(flag), 'acceptance flag cannot repeat')
    seen.add(flag)
    if (flag === '--plan') settings.plan = true
    else if (flag === '--group') {
      const id = argv[++i]
      assert.ok(/^[A-Za-z0-9][A-Za-z0-9-]*$/.test(id ?? ''), '--group requires one exact PWA group ID')
      settings.group = id
    } else if (flag !== checkpointFlag) {
      const key = new Map([['--official-in-config', 'officialIn'], ['--official-out-config', 'officialOut']]).get(flag)
      assert.ok(key && isAbsolute(argv[i + 1] ?? ''), 'unknown flag or missing absolute official signer config')
      settings[key] = argv[++i]
    }
  }
  return settings
}

function workspaceGroups(argv) {
  const opt = parseArguments(argv)
  return buildGroups(selectTests(opt.stages, opt.tests), opt)
}

export function pwaSequencePlan(argv = []) {
  const config = options(argv)
  const queue = []
  const gaps = []
  const exact = (id, args, coop = false) => {
    let groups
    try { groups = workspaceGroups(args) }
    catch {
      gaps.push({ id, status: 'BLOCKED', reason: 'exact-original-workspace-selector-unavailable' })
      return false
    }
    assert.equal(groups.length, 1, 'acceptance unit would operate more than one Regtest group')
    const [group] = groups
    assert.ok(group.selectedTests.length && !group.blockedReason)
    queue.push({ id, args, group: group.id, selectedTests: group.selectedTests, reuseCore: group.reuseCore,
      prerequisites: group.steps.filter(step => step.purpose === 'prerequisite').map(step => step.id),
      exactCommands: group.steps.map(step => ({ id: step.id, purpose: step.purpose, goArgs: buildCommand(step, { GO: 'go' }).slice(1) })),
      ...(coop ? { coop } : {}) })
    return true
  }
  const runePlan = sharedSmokePlan(resolve(pwaRoot, '..', 'sdk'), { runeOnly: true })
  const nativeRune = runePlan.native
  let mainWalletReady = false
  try {
    const dir = resolve(pwaRoot, '..', 'sdk', 'e2e')
    const source = readFileSync(join(dir, 'pwa_regtest_ui_test.go'), 'utf8')
    const fixture = readFileSync(join(dir, 'pwa_main_wallet_fixtures_test.go'), 'utf8')
    mainWalletReady = source.includes('func TestPWARegtestMainWalletBrowser(') &&
      fixture.includes('func prepareMainWalletFixtures(') && workspaceGroups(mainWalletArgs).length === 1
  } catch {}
  const baseArgs = ['--only', baseStages.join(',')]
  for (const group of workspaceGroups(baseArgs)) {
    const cases = group.selectedTests
    if (group.id === 'bitcoin-assets') {
      const known = [
        ['btc-send-ui', [btcTest]],
        ['mint-ui', ['TestSDKPWARealRegtestMintBrowser']],
        ['brc20-existing-transfer-send', ['TestSDKPWARealRegtestBRC20ExistingTransferSendBrowser']],
        ['brc20-balance-send', ['TestSDKPWARealRegtestBRC20BalanceSendBrowser']],
        ['runes-transfer-return', ['TestSDKPWARealRegtestRunesDecimalSendBrowser', 'TestSDKPWARealRegtestRunesPremineReturnBrowser']],
        ['runes-existing-mint-send', ['TestSDKPWARealRegtestRunesOpenMintSendBrowser']],
        ['silent-payment', ['TestSDKPWARealRegtestSPBrowser']],
      ]
      const used = new Set()
      for (const [name, scope] of known) {
        const selected = cases.filter(test => scope.includes(test))
        if (selected.length) {
          exact(name, [...baseArgs, '--tests', selected.join(',')])
          for (const test of selected) used.add(test)
        }
      }
      const newCases = cases.filter(test => !used.has(test))
      if (newCases.length) exact('bitcoin-assets-other', [...baseArgs, '--tests', newCases.join(',')])
      continue
    }
    if (group.id === 'wallet-and-dapp') {
      for (const name of cases) {
        const id = new Map([
          ['TestSDKPWARealRegtestWalletBasicAndBiometricBrowser', 'wallet-basic-biometric'],
          ['TestSDKPWARealRegtestAssetContextStabilityBrowser', 'wallet-asset-context'],
          [dappTest, 'dapp-btc-legacy'],
        ]).get(name) ?? name
        exact(id, [...baseArgs, '--tests', name])
      }
      continue
    }
    if (group.id === 'rgb11-onchain') {
      if (cases.includes(rgbFullTest)) exact('rgb11-onchain', [...baseArgs, '--tests', rgbFullTest])
      const isolated = new Map([
        ['TestSDKPWARealRegtestRGBIFAInflationBrowser', ['rgb11-ifa-inflation', 'RGB PWA: IFA issue and inflation through actual forms']],
        ['TestSDKPWARealRegtestRGBAddressTransferBrowser', ['rgb11-address-direct', 'RGB PWA: UDA direct transfer pending status and confirmed receipt']],
      ])
      for (const name of cases.filter(test => test !== rgbFullTest)) {
        const [id, leaf] = isolated.get(name) ?? [name]
        if (exact(id, [...baseArgs, '--tests', name]) && leaf && cases.includes(rgbFullTest)) {
          // These selectors re-run precisely one omitted terminal, not all
          // of the earlier multi-leaf browser case. Each owns its own chain.
          queue.at(-1).fallback = { after: 'rgb11-onchain', goRoot: rgbFullTest, leaf }
        }
      }
      continue
    }
    if (!cases.length) continue
    const split = cases.filter(name => [dappTest, l2Test].includes(name))
    const rest = cases.filter(name => !split.includes(name))
    if (rest.includes(channelSplice)) exact('pos-v2-splice-coop-close',
      ['--only', 'pwa-canonical', '--tests', channelSplice], true)
    else if (rest.length) exact(group.id, [...baseArgs, '--tests', rest.join(',')])
    for (const name of split) exact(name === dappTest ? 'dapp-btc-legacy' : 'ordinary-l2-btc', [...baseArgs, '--tests', name])
  }
  for (const [id, stage, name, leaves] of [
    ['dapp-l2-signing', 'pwa-dapp-l2-signing', dappSatsTest, [dappSatsLeaf]],
    ['release-funded-preview', 'pwa-release-funded', fundedReleaseTest, fundedReleaseLeaves],
    ['rgb-expansion-page', 'pwa-rgb-expand-page', rgbExpandTest, [rgbExpandLeaf]],
    ['offline-rgb-force-close', 'pwa-rgb-offline-force-close', 'TestPWARegtestRGBOfflineCloseBrowser',
      ['RGB PWA: recover the exact asset after an offline client misses Core force close']],
    ['pwa-faucet-regtest', 'pwa-faucet-regtest', 'TestPWARegtestFaucetBrowser',
      ['Tools PWA: Faucet cancels without broadcast and settles one confirmed Regtest GAS payout']],
    ['node-role-stake-unstake', nodeRoleStage, nodeRoleTest, nodeRoleLeaves],
  ]) {
    if (exact(id, ['--only', stage, '--tests', name])) {
      assert.deepEqual(queue.at(-1).selectedTests, [name])
      queue.at(-1).browserContract = { required: leaves, exact: true }
    }
  }
  exact('rgb-cross-layer-expand', ['--only', 'pwa-rgb-cross-layer', '--tests',
    'TestSDKPWARealRegtestRGBCrossLayerBrowser,TestSDKPWARealRegtestRGBExpand'])
  if (mainWalletReady && exact('main-wallet-funds', mainWalletArgs)) {
    assert.deepEqual(queue.at(-1).selectedTests, [mainWalletTest])
    queue.at(-1).covers = [nativeL2ORDX]
    queue.at(-1).browserContract = { required: mainWalletLeaves, exact: true }
  } else {
    if (!mainWalletReady) gaps.push({ id: 'main-wallet-funds', status: 'BLOCKED', reason: 'main-wallet-owned-selector-not-installed' })
    gaps.push({ id: nativeL2ORDX.id, status: 'BLOCKED', reason: 'original-main-wallet-selector-unavailable' })
  }
  for (const [stage, name] of [
    ['pwa-force-close-csv', 'TestSDKPWARealRegtestForceCloseCSVBrowser'],
    ['pwa-rgb-shared-real', rgbSharedTest],
    ['pwa-rgb-priority-new', 'TestPWARegtestRGBPriorityBrowser'],
  ]) exact(stage, ['--only', stage, '--tests', name])
  const marketStage = 'pwa-rgb-market-shared'
  if (exact(marketStage, ['--only', marketStage, '--tests', marketTest])) {
    assert.deepEqual(queue.at(-1).selectedTests, [marketTest])
    queue.at(-1).covers = marketCoverage
    queue.at(-1).browserContract = { required: marketLeaves, exact: true }
  } else for (const { id } of marketCoverage) {
    gaps.push({ id, status: 'BLOCKED', reason: 'original-RGB-Market-selector-unavailable' })
  }
  exact('pwa-rgb-market-launchpool', ['--only', 'pwa-rgb-market-launchpool', '--tests', 'TestPWARegtestRGBLaunchBrowser'])
  const proxyTest = 'TestPWARegtestRGBAccountProxyBrowser'
  const proxyArgs = ['--only', 'pwa-rgb-account-proxy', '--tests', proxyTest]
  if (exact('pwa-rgb-account-proxy', proxyArgs)) {
    assert.deepEqual(queue.at(-1).selectedTests, [proxyTest])
    // The old two-root leaf remains an alias of this one Regtest run.
    queue.at(-1).covers = [twoRootWitness]
    queue.at(-1).browserContract = rgbAccountProxyContract
  } else gaps.push({ id: twoRootWitness.id, status: 'BLOCKED', reason: 'original-two-root-Proxy-witness-selector-unavailable' })
  for (const scope of rgbManualColdScopes) {
    if (scope.official && !config.officialOut) {
      gaps.push({ id: scope.stage, status: 'BLOCKED', reason: 'original-official-cli-config-not-supplied' })
      continue
    }
    const args = scope.official ? [...proxyArgs, '--rgb-interop-config', config.officialOut] : proxyArgs
    if (exact(scope.stage, args)) {
      const unit = queue.at(-1)
      assert.equal(unit.group, 'pwa-rgb-account-proxy')
      assert.deepEqual(unit.selectedTests, [proxyTest])
      unit.group = scope.stage
      unit.browserContract = scope
    }
  }
  if (exact('pwa-rgb-child-invoice-fallback',
    ['--only', 'pwa-rgb-child-invoice', '--tests', 'TestPWARegtestRGBChildBrowser'])) {
    queue.at(-1).fallback = { after: 'pwa-rgb-shared-real', goRoot: rgbSharedTest,
      leaf: 'RGB PWA: a real child account receives NIA by witness invoice without crediting the root' }
  }
  for (const [stage, name, settings] of [
    ['pwa-rgb-official-invoice-in', 'TestSDKPWARealRegtestRGBOfficialInvoiceIn', config.officialIn],
    ['pwa-rgb-official-invoice-out-accept', 'TestSDKPWARealRegtestRGBOfficialInvoiceOutAccept', config.officialOut],
  ]) {
    if (settings) exact(stage, ['--only', stage, '--tests', name, '--rgb-interop-config', settings])
    else gaps.push({ id: stage, status: 'BLOCKED', reason: 'original-official-cli-config-not-supplied' })
  }
  // The legacy checkpoint flag remains accepted; this business case is now mandatory.
  for (const [id, flag, leaves] of [
    [relayUnit, relayFlag, relayLeaves],
    [checkpointUnit, checkpointFlag, checkpointLeaves],
  ]) {
    if (exact(id, [flag, ...coldArgs])) queue.at(-1).expectedColdLeaves = leaves
  }
  if (nativeRune.status === 'available') queue.push({ id: 'runes-open-mint', args: ['--pwa-shared-smoke', '--runes-only'],
    expectedShared: ['runes-etch-mint'], exactBrowserLeaves: runePlan.tests[0].browserLeaves,
    prerequisites: runePlan.prerequisites })
  else gaps.push({ id: 'runes-etch-mint', status: 'BLOCKED', reason: nativeRune.reason })
  assert.equal(new Set(queue.map(g => g.id)).size, queue.length)
  const selected = new Map()
  const proxyLeaves = new Set()
  for (const unit of queue) {
    for (const name of unit.selectedTests ?? ['TestPWARegtestRuneOpenBrowser']) {
      const prior = selected.get(name)
      if (name === proxyTest) {
        const contract = unit.browserContract
        if (unit.id === 'pwa-rgb-account-proxy') {
          assert.equal(contract, rgbAccountProxyContract)
          assert.equal(unit.group, unit.id)
          assert.deepEqual(unit.args, proxyArgs)
        } else {
          assert.ok(rgbManualColdScopes.includes(contract) && contract.stage === unit.id && unit.group === unit.id,
            'only fixed acceptance scopes may share the Proxy Go root')
          assert.deepEqual(unit.args, contract.official ? [...proxyArgs, '--rgb-interop-config', config.officialOut] : proxyArgs)
        }
        assert.deepEqual(unit.selectedTests, [proxyTest])
        assert.ok(contract.required.length, 'empty Proxy browser contract')
        for (const leaf of contract.required) {
          assert.ok(!proxyLeaves.has(leaf), 'Proxy browser cases must be disjoint across all scopes')
          proxyLeaves.add(leaf)
        }
      } else if (prior) {
        assert.ok(name === coldTest && prior.id === relayUnit &&
          unit.id === checkpointUnit && prior.group === coldStage && unit.group === coldStage,
        'an exact case bundle would run twice')
        assert.deepEqual(prior.selectedTests, [coldTest])
        assert.deepEqual(unit.selectedTests, [coldTest])
        assert.deepEqual(prior.args, [relayFlag, ...coldArgs])
        assert.deepEqual(unit.args, [checkpointFlag, ...coldArgs])
        assert.deepEqual(prior.expectedColdLeaves, relayLeaves)
        assert.deepEqual(unit.expectedColdLeaves, checkpointLeaves)
        assert.equal(new Set([...prior.expectedColdLeaves, ...unit.expectedColdLeaves]).size,
          prior.expectedColdLeaves.length + unit.expectedColdLeaves.length, 'cold browser cases would repeat')
      }
      selected.set(name, unit)
    }
  }
  const result = { plan: config.plan, queue, gaps, diagnostics, supportOutsidePwa }
  if (config.group === undefined) return result
  const selectedGroup = config.group
  const scope = { ...result, selectedGroup, queue: [], gaps: [] }
  const blocked = (reason, parentGroup) => ({ ...scope, gaps: [
    { id: selectedGroup, status: 'BLOCKED', reason, ...(parentGroup ? { parentGroup } : {}) },
  ] })
  const unit = queue.find(item => item.id === selectedGroup)
  if (!unit) {
    const gapOwners = new Map([
      ['runes-etch-mint', 'runes-open-mint'],
      ...marketCoverage.map(item => [item.id, 'pwa-rgb-market-shared']),
    ])
    const owner = queue.find(item => item.covers?.some(leaf => leaf.id === selectedGroup))?.id ??
      gapOwners.get(selectedGroup)
    if (owner) return blocked('coverage-alias-requires-original-group', owner)
    const gap = gaps.find(item => item.id === selectedGroup) ??
      gaps.find(item => gapOwners.get(item.id) === selectedGroup)
    if (gap) return blocked(gap.reason)
    if (diagnostics.some(item => item.id === selectedGroup)) return blocked('use-the-independent-diagnostic-selector')
    return blocked('unknown-pwa-group-use-plan-to-list-ids')
  }
  if (unit.fallback) return blocked('conditional-fallback-requires-original-group', unit.fallback.after)
  // A single-group run cannot defer a missing browser leaf to a later fallback.
  return { ...scope, queue: [unit] }
}

function privateRead(path, parent, max, since) {
  assert.ok(isAbsolute(path) && dirname(path) === parent && realpathSync(path) === path &&
    realpathSync(parent) === parent, 'owned evidence path differs')
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const st = fstatSync(fd)
    assert.ok(st.isFile() && st.nlink === 1 && st.uid === process.getuid() && (st.mode & 0o777) === 0o600 &&
      st.size > 0 && st.size <= max && st.mtimeMs >= since, 'owned evidence file has no bounded fresh private proof')
    const data = Buffer.alloc(st.size)
    for (let offset = 0; offset < st.size;) {
      const n = readSync(fd, data, offset, st.size - offset, offset)
      assert.ok(n > 0, 'owned evidence was shortened')
      offset += n
    }
    const final = fstatSync(fd)
    assert.ok(final.size === st.size && final.ctimeMs === st.ctimeMs && final.mtimeMs === st.mtimeMs &&
      final.ino === st.ino && final.nlink === 1, 'owned evidence changed while reading')
    return data.toString('utf8')
  } finally { closeSync(fd) }
}

// A child may be sealed by the native owner even if browser JS stopped
// before its logical close marker. Its recorded error is still a hard stop.
function browserLogicalClose(log) {
  let closed = 0
  for (const line of log.split('\n')) {
    // The original child merges stdout and stderr. Error-only cleanup
    // paths throw before producing a JSON close record.
    assert.ok(!/^(?:AggregateError: runner cleanup failed|Error: (?:(?:Runes|RGB cold probe|Main-wallet) browser cleanup failed|two-relay observer cleanup failed))\r?$/.test(line),
      'browser reported a cleanup exception')
    let row
    try { row = JSON.parse(line) } catch { continue }
    assert.notEqual(row?.event, 'runner-cleanup-errors', 'browser reported a cleanup error')
    if (row?.event === 'runner-cleanup-confirmed' && row.scope === 'owned-runner-resources') closed++
  }
  assert.ok(closed <= 1, 'duplicate browser logical cleanup receipt')
  return closed === 1
}

function browserPathsFromGo(raw, exactTest) {
  const paths = new Set()
  const aborted = new Map()
  const errorHead = new Map()
  let index = 0
  for (const line of raw.split('\n')) {
    let row
    try { row = JSON.parse(line) } catch { continue }
    const exact = row.Test === exactTest || row.Test?.startsWith(exactTest + '/')
    if (!exact || row.Action !== 'output' || typeof row.Output !== 'string') continue
    // A sealed Go parent can still have timed out or killed its browser, or
    // reported failure to stop its own persistent SatoshiNet child normally.
    for (const part of row.Output.split('\n')) {
      if (!part.trim()) continue
      index++
      assert.ok(!/\breal_regtest_environment_test\.go:\d+: normally stop persistent (?:core|bootstrap|Miner) node:/.test(part),
        'original Go test reported a node stop failure')
      assert.ok(!/\bregtest [\w-]+ PWA runner failed: (?:signal: [^;\r\n]+|context (?:deadline exceeded|canceled)); private JSON log:/.test(part),
        'original Go test reported an interrupted browser')
      const headedAt = errorHead.get(row.Test)
      errorHead.delete(row.Test)
      if (/^[ \t]*Error:/.test(part)) {
        aborted.delete(row.Test)
        if (/^[ \t]*Error:[ \t]+Received unexpected error:\r?$/.test(part)) {
          errorHead.set(row.Test, index)
        } else if (/^[ \t]*Error:[ \t]+(?:signal: [^;\r\n]+|context (?:deadline exceeded|canceled))\r?$/.test(part)) {
          aborted.set(row.Test, index)
        }
      } else if (index - (headedAt ?? -Infinity) <= 4 &&
          /^[ \t]+(?:signal: [^;\r\n]+|context (?:deadline exceeded|canceled))\r?$/.test(part)) {
        // Testify require.NoError emits the error on an indented detail
        // line following its exact header. It must belong to the same Test.
        aborted.set(row.Test, index)
      }
      const funded = row.Test === fundedReleaseTest || row.Test?.startsWith(fundedReleaseTest + '/')
      if (funded) assert.ok(!/^[ \t]*Messages:[ \t]+could not close funded release evidence; private JSON log:/.test(part),
        'original Go test could not close funded release evidence')
      if (/^[ \t]*Messages:[ \t]+regtest [\w-]+ PWA runner failed; private JSON log:/.test(part) ||
          (funded && /^[ \t]*Messages:[ \t]+funded Regtest release runner failed; private JSON log:/.test(part))) {
        assert.ok(index - (aborted.get(row.Test) ?? -Infinity) > 4,
          'original Go test reported an interrupted browser')
        aborted.delete(row.Test)
      }
    }
    const found = /private JSON log: ([^\r\n]+)\r?\n?$/.exec(row.Output)
    if (found) paths.add(found[1])
  }
  return paths
}

function assertNoBrowserCleanupError(raw, browserDir, since, exactTest) {
  for (const path of browserPathsFromGo(raw, exactTest)) {
    browserLogicalClose(privateRead(path, browserDir, 16 * 1024 * 1024, since))
  }
}
function goCleanupProved(step, raw) {
  if (raw && /\bclean owned E2E runtime:/.test(raw)) return false
  if (step.phases?.runtime_cleanup?.count === 1) return true
  if (!raw || step.tests?.testEventCount) return false
  // Go's machine-readable build failure occurs before entering TestMain.
  // A generic CLI exit or a missing cleanup event is never "not started."
  let buildFailed = false
  for (const line of raw.split('\n')) {
    let event
    try { event = JSON.parse(line) } catch { continue }
    if (event.Test && event.Action === 'run') return false
    if (event.Action === 'build-fail' && typeof event.ImportPath === 'string') buildFailed = true
  }
  return buildFailed
}

function ownedBatchesClean(group, dir, since) {
  assert.equal(group.directory, join(dir, group.id))
  for (const step of group.executed) {
    const exit = step.processExit
    assert.ok(exit?.childStarted === true && exit.state === 'exited' && exit.descendantCleanup === 'confirmed' &&
      exit.inspectionFailure == null && exit.signal === null && step.error == null && step.timedOut === false &&
      step.exitCode === exit.exitCode && step.browserEvidence?.cleanupWarning !== true,
      'original test or browser process cleanup is uncertain')
    if (step.status !== 'fail') {
      if (!goCleanupProved(step)) return false
      assert.notEqual(step.browserEvidence?.state, 'private-browser-evidence-unavailable',
        'recorded browser cleanup evidence could not be read')
      continue
    }
    assert.equal(step.log, join(group.directory, step.test + '.jsonl'))
    const raw = privateRead(step.log, group.directory, 32 * 1024 * 1024, since)
    if (!goCleanupProved(step, raw)) return false
    assertNoBrowserCleanupError(raw, join(group.directory, 'runtime', 'pwa-browser-evidence'), since, step.test)
  }
  return true
}

// Only inspect a current failed shared case's single exact owned Go/browser
// artifact. Shared bootstrap and preparation cannot be mistaken for a case.
function sharedBrowserClosed(dir, summary, since) {
  const stage = 'runes-etch-mint'
  const succeeded = summary.stages[stage] === 'PASS'
  const test = 'TestPWARegtestRuneOpenBrowser'
  const directories = readdirSync(dir, { withFileTypes: true }).filter(item => item.isDirectory() &&
    /^runes-etch-mint-[0-9a-f]{32}$/.test(item.name))
  if (!succeeded && directories.length === 0) return false
  assert.equal(directories.length, 1)
  const stepDir = join(dir, directories[0].name)
  const stepNonce = directories[0].name.slice(stage.length + 1)
  const read = name => JSON.parse(privateRead(join(stepDir, name), stepDir, 64 * 1024, since))
  const goLog = privateRead(join(stepDir, 'go.jsonl'), stepDir, 32 * 1024 * 1024, since)
  assert.ok(!/\bclean owned E2E runtime:/.test(goLog), 'native Rune cleanup reported an error')
  browserPathsFromGo(goLog, test)
  let admission
  try { admission = read('browser-admission.json') }
  catch (error) {
    // Admission precedes exec of the browser. A missing record can only be
    // nonattendance when this exact Go case has no actual browser phase.
    if (!succeeded && error?.code === 'ENOENT' && !/\be2e-phase: name=pwa_browser\b/.test(goLog)) return false
    throw error
  }
  const { roundId, ownerId, runNonce, artifactHash, sourceHash } = summary.fixed
  const expected = { roundId, ownerId, runNonce, artifactHash, sourceHash, stageId: stage, stepNonce, goTest: test }
  assert.ok(Object.entries(expected).every(([key, value]) => admission[key] === value) &&
    admission.actorStoreScope === summary.actorProofs?.[stage]?.storeScope &&
    /^pwa-wallet-mint-[a-zA-Z0-9]+\.jsonl$/.test(admission.browserLogName), 'native Rune browser admission differs')
  const request = read('request.json')
  assert.ok(request.header?.mode === 'case' && request.browserLogGroup === 'wallet-mint' &&
    request.evidenceDir === stepDir && Object.entries(expected).every(([key, value]) => request.header[key] === value) &&
    request.actor?.storeScope === admission.actorStoreScope, 'native Rune browser request differs')
  if (succeeded) {
    const final = read('native-final.json')
    assert.ok(Object.entries(expected).every(([key, value]) => final[key] === value) &&
      final.lifecycle?.stageResources === 'confirmed', 'native Rune case was not sealed')
  }
  return browserLogicalClose(privateRead(join(stepDir, admission.browserLogName), stepDir, 16 * 1024 * 1024, since))
}

function browserCaseProved(row, unit, queue) {
  if (unit.browserContract === rgbAccountProxyContract) return rgbProxyExecutionProved(row)
  const evidence = row.browserEvidence
  if (!evidence) return !row.test.endsWith('Browser') && ![
    'TestSDKPWARealRegtestRGBOfficialInvoiceIn', 'TestSDKPWARealRegtestRGBOfficialInvoiceOutAccept',
  ].includes(row.test)
  const deferred = new Set(queue.filter(item => item.fallback?.after === unit.id && item.fallback.goRoot === row.test)
    .map(item => item.fallback.leaf))
  if (evidence.state !== 'recorded' || evidence.logicalBrowserClose !== true || !Array.isArray(evidence.leaves)) return false
  const contract = unit.browserContract
  if (contract && ((contract.exact && evidence.leaves.length !== contract.required.length) ||
      !contract.required.every(name => evidence.leaves.some(leaf => leaf.name === name && leaf.status === 'PASS')))) return false
  return evidence.leaves.some(leaf => leaf.status === 'PASS') &&
    evidence.leaves.every(leaf => leaf.status === 'PASS' || (leaf.status === 'NOT_RUN' && deferred.has(leaf.name)))
}

// Each fixed scope must prove its own ordered leaves in a fresh group.
// A Go failure alone is not a reproduced bug.
function manualColdVerdict(unit, group, report, clean, beforeStart, summary) {
  const { required, stage } = unit.browserContract
  const environment = !clean ? 'native-cleanup-not-confirmed' : beforeStart ? 'not-started' : 'closed'
  const result = (status, reason, cases) => ({ status, environment, summary,
    ...(reason ? { reason } : {}), cases: cases ?? required.map(name => ({ name, status: 'UNVERIFIED' })) })
  if (!clean) return result('UNVERIFIED', 'original-group-browser-or-native-cleanup-unverified')
  if (report.scope !== stage || report.fullGroupSelected !== false || group.id !== stage ||
      !rgbManualColdScopes.includes(unit.browserContract)) return result('UNVERIFIED', 'manual-cold-scope-mismatch')
  const [test] = unit.selectedTests
  const rows = group.executed
  if (!rows.some(row => row.test === test)) {
    if (beforeStart || group.notRun.includes(test)) return result('BLOCKED', 'manual-cold-target-not-run',
      required.map(name => ({ name, status: 'NOT_RUN' })))
    return result('UNVERIFIED', 'manual-cold-target-missing')
  }
  const goPass = (row, id) => row?.test === id && row.status === 'pass' && row.exitCode === 0 &&
    row.tests?.passed?.includes(id)
  if (rows.length !== 4 || unit.prerequisites.length !== 3 ||
      !unit.prerequisites.every((id, i) => goPass(rows[i], id))) return result('UNVERIFIED', 'manual-cold-prerequisites-unverified')
  const row = rows[3], proof = row?.browserEvidence
  const goOK = goPass(row, test)
  const goFailed = row?.test === test && row.status === 'fail' && row.exitCode === 1 && row.tests?.failed?.includes(test)
  if ((!goOK && !goFailed) || proof?.state !== 'recorded' || proof.logicalBrowserClose !== true ||
      proof.cleanupWarning !== false || proof.leaves?.length !== required.length ||
      !required.every((name, i) => proof.leaves[i]?.name === name)) return result('UNVERIFIED', 'manual-cold-exact-ledger-missing')
  const reasons = { FAIL: 'RGB_MANUAL_COLD_REPRODUCED', INVALID: 'RGB_MANUAL_COLD_UNVERIFIED',
    NOT_HIT: 'RGB_MANUAL_COLD_PREIMAGE_NOT_HIT' }
  if (!proof.leaves.every(leaf => ['PASS', 'NOT_RUN'].includes(leaf.status) ||
      (Object.hasOwn(reasons, leaf.status) && reasons[leaf.status] === leaf.reason))) return result('UNVERIFIED', 'manual-cold-untyped-outcome')
  const cases = proof.leaves.map(({ name, status, reason }) => ({ name, status, ...(reason ? { reason } : {}) }))
  if (cases.every(leaf => leaf.status === 'PASS')) return goOK && group.status === 'pass' && report.status === 'pass'
    ? result('PASS', null, cases) : result('UNVERIFIED', 'manual-cold-go-browser-disagreement', cases)
  if (goFailed && group.status === 'fail' && report.status === 'fail') return result(
    cases.some(leaf => leaf.status === 'FAIL') ? 'FAIL' : 'BLOCKED', null, cases)
  return result('UNVERIFIED', 'manual-cold-go-browser-disagreement', cases)
}

function verdict(unit, receipt, queue) {
  const { report, reportPath, exit, code, interrupted, startedMs } = receipt
  const dir = report.runDir
  const st = lstatSync(dir)
  assert.ok(Number.isSafeInteger(startedMs) && interrupted === false && exit?.sealed === true && exit.started === true && exit.error == null &&
    exit.signal === null && (exit.exitCode === 0 || exit.exitCode === 1) && code === exit.exitCode &&
    dirname(dir) === scratch && /^sat20-workspace-e2e-[a-zA-Z0-9]+$/.test(dir.split(sep).at(-1)) &&
    realpathSync(dir) === dir && st.isDirectory() && st.uid === process.getuid() && (st.mode & 0o777) === 0o700 &&
    reportPath === join(dir, 'summary.json') && ['pass', 'fail', 'blocked'].includes(report.status) &&
    (code === 0) === (report.status === 'pass'), 'workspace owner completion is unverified')
  assert.deepEqual(JSON.parse(privateRead(reportPath, dir, 4 * 1024 * 1024, startedMs)), report)
  if (unit.expectedShared) {
    const shared = report.fullWalletShared
    assert.ok(shared && Array.isArray(shared.rows), 'shared group has no original evidence ledger')
    assert.deepEqual(shared.enabled, unit.expectedShared)
    const cases = shared.rows.filter(row => unit.expectedShared.includes(row.stage)).map(({ name, status }) => ({ name, status }))
    assert.deepEqual(cases.map(c => c.name), unit.exactBrowserLeaves)
    let logicalClose
    try {
      assert.ok(shared?.ownerExited === true && shared.cleanup?.closed === true && !report.error &&
        !report.cleanupError, 'shared stage did not provide a positive native close seal')
      logicalClose = sharedBrowserClosed(dir, shared, startedMs)
    } catch {
      return { status: 'UNVERIFIED', environment: 'cleanup-not-confirmed',
        reason: 'original-shared-browser-or-native-cleanup-unverified', cases, summary: reportPath }
    }
    return { status: cases.some(c => c.status === 'FAIL') || shared.workloadStatus === 'fail' ? 'FAIL'
      : cases.every(c => c.status === 'PASS') && cases.length === unit.exactBrowserLeaves.length &&
      !shared.stopped && !shared.firstFailure && ['incomplete', 'pass'].includes(shared.workloadStatus)
        ? (logicalClose ? 'PASS' : 'UNVERIFIED') : 'BLOCKED',
    ...(!logicalClose ? { browserClose: 'unverified' } : {}),
    environment: 'closed', cases, summary: reportPath }
  }
  if (!report.error && report.groups.length === 0 && report.coreBuild?.status === 'fail') {
    const { processExit: buildExit, timedOut } = report.coreBuild
    assert.ok(buildExit?.state === 'exited' && buildExit.descendantCleanup === 'confirmed' &&
      buildExit.inspectionFailure == null && buildExit.signal === null && timedOut === false)
    const cases = (rgbManualColdScopes.includes(unit.browserContract) ? unit.browserContract.required : unit.selectedTests)
      .map(name => ({ name, status: 'NOT_RUN' }))
    assert.equal(report.coreBuild.log, join(dir, 'pwa-core-build.jsonl'))
    const raw = privateRead(report.coreBuild.log, dir, 32 * 1024 * 1024, startedMs)
    if (!goCleanupProved(report.coreBuild, raw) || report.cleanupError) return {
      status: 'UNVERIFIED', environment: 'not-started', reason: 'shared-core-build-cleanup-unverified', cases, summary: reportPath,
    }
    return { status: 'BLOCKED', environment: 'not-started', reason: 'shared-core-build-failed', cases, summary: reportPath }
  }
  assert.ok(!report.error && report.groups.length === 1 && !report.notRun.length)
  const [group] = report.groups
  assert.equal(group.id, unit.group)
  assert.deepEqual(group.selectedTests, unit.selectedTests)
  const blockedBeforeStart = group.status === 'blocked' && typeof group.blockedReason === 'string' &&
    group.executed.length === 0 && !group.environment
  let nativeClean = !group.cleanupError && !report.cleanupError
  if (!blockedBeforeStart) {
    try {
      assert.equal(group.environmentClosed, true, 'original Regtest did not confirm its close')
      nativeClean = ownedBatchesClean(group, dir, startedMs) && nativeClean
    } catch { nativeClean = false }
  }
  if (rgbManualColdScopes.includes(unit.browserContract))
    return manualColdVerdict(unit, group, report, nativeClean, blockedBeforeStart, reportPath)
  const cases = unit.selectedTests.map(name => {
    const row = group.executed.find(e => e.test === name)
    return { name, status: row?.status === 'pass' && row.tests?.passed?.includes(name) && browserCaseProved(row, unit, queue)
      ? 'PASS' : row?.tests?.failed?.includes(name) ? 'FAIL' : row ? 'UNVERIFIED' : 'NOT_RUN',
    ...(!row && group.notRun.includes(name) && nativeClean && !blockedBeforeStart ? { notRunProven: true } : {}),
    ...(row?.tests?.passed?.includes(name) ? { goRoot: 'pass' } : {}),
    ...(row?.browserEvidence ? { browserEvidence: row.browserEvidence } : {}) }
  })
  const cold = unit.expectedColdLeaves ? group.coldProbe : undefined
  if (unit.expectedColdLeaves) {
    assert.deepEqual(report.coldProbe, {
      scope: coldStage, fullGroupSelected: false, selectedCases: unit.expectedColdLeaves,
    }, 'cold-probe result did not select the exact planned browser cases')
  }
  if (cold) {
    assert.deepEqual(cold.leaves.map(row => row.name), unit.expectedColdLeaves)
    assert.ok(cold.leaves.every(row => ['PASS','FAIL','NOT_HIT','INVALID','NOT_RUN','UNVERIFIED'].includes(row.status)))
  }
  if (!nativeClean) return { status: 'UNVERIFIED', environment: 'native-cleanup-not-confirmed',
    reason: 'original-group-browser-or-native-cleanup-unverified', cases, ...(cold ? { cold } : {}), summary: reportPath }
  if (cold) return { status: cold.leaves.some(row => row.status === 'FAIL') ? 'FAIL'
    : group.status === 'pass' && cold.leaves.every(row => row.status === 'PASS') ? 'PASS' : 'BLOCKED',
  environment: 'closed', cases, cold, summary: reportPath }
  if (unit.expectedColdLeaves && group.status === 'pass') return { status: 'UNVERIFIED',
    reason: 'exact-cold-browser-ledger-missing', environment: 'closed', cases, summary: reportPath }
  const first = group.executed.find(step => step.status !== 'pass')
  const firstIssue = first ? { test: first.test, phase: first.purpose } :
    group.error ? { phase: 'fixture-or-runtime', source: 'original-group-summary' } : undefined
  return { ...(firstIssue ? { firstIssue } : {}), status: cases.some(c => c.status === 'FAIL') ? 'FAIL'
    : cases.some(c => c.status === 'UNVERIFIED') ? 'UNVERIFIED'
      : group.status === 'pass' && cases.every(c => c.status === 'PASS') ? 'PASS' : 'BLOCKED',
  environment: blockedBeforeStart ? 'not-started' : 'closed', cases, summary: reportPath }
}

const overrides = ['SAT20_REAL_PWA_SDK_CASES', 'SAT20_REAL_PWA_USAGE_CASE', 'SAT20_PWA_CLOSE_AFTER_SPLICE',
  'SAT20_PWA_RGB_ACCOUNT_SCOPE', 'SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK', 'SAT20_REAL_PWA_RGB_COLD_PROBE',
  'SAT20_REAL_PWA_MAIN_WALLET', 'SAT20_REAL_RGB_CROSS_LAYER', 'SAT20_REAL_RGB_REORG',
  'SAT20_REAL_PWA_SHARED_REQUEST', 'SAT20_PWA_POS_V2_FROM_FIRST', 'SATOSHINET_RPCTEST_POS_V2_HEIGHT',
  'SAT20_E2E_LOCAL_REAL', 'SAT20_SDK_UI_E2E', 'SAT20_PWA_DIAGNOSTIC', 'SAT20_BROWSER_EXECUTABLE',
  'NODE_OPTIONS', 'DEBUG', 'PWDEBUG']

async function main(argv) {
  const plan = pwaSequencePlan(argv)
  const scope = plan.selectedGroup ? { selectedGroup: plan.selectedGroup } : {}
  const mode = plan.selectedGroup ? 'pwa-acceptance-group' : 'pwa-acceptance'
  const blocked = Boolean(plan.selectedGroup && plan.gaps.length)
  if (plan.plan || blocked) {
    const queue = plan.queue.map(({ args, ...unit }) => ({
      ...unit, args: args.map((arg, i) => args[i - 1] === '--rgb-interop-config' ? '<provided-private-config>' : arg),
    }))
    process.stdout.write(`${JSON.stringify({ ...scope, ...(plan.plan ? { queue } : { mode, status: 'incomplete', groups: [] }),
      gaps: plan.gaps, diagnostics: plan.diagnostics, supportOutsidePwa: plan.supportOutsidePwa, startsNetwork: false }, null, 2)}\n`)
    return blocked ? 1 : 0
  }
  assert.ok(process.platform === 'linux' && pwaRoot === '/data1/github/sat20wallet/pwa' &&
    resolve(tmpdir()) === scratch && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
    !process.env.SAT20_REAL_PWA_EXISTING_URL && !process.env.SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK &&
    !process.env.SAT20_PWA_CLOSE_AFTER_SPLICE,
  'acceptance sequence requires the original 103 and unscoped owned Regtest settings')
  for (const key of overrides) assert.ok(!Object.hasOwn(process.env, key), `unset the external scope override ${key}`)
  assert.ok(!process.env.GOFLAGS || process.env.GOFLAGS === '-mod=readonly', 'unset custom GOFLAGS for a full acceptance sequence')
  const groups = []
  const seen = new Set()
  let stopped = false
  let coreBlocked = false
  const cancel = new AbortController()
  const interrupt = () => { cancel.abort() }
  process.on('SIGINT', interrupt)
  process.on('SIGTERM', interrupt)
  try {
  for (const unit of plan.queue) {
    await new Promise(resolve => setImmediate(resolve))
    if (stopped || cancel.signal.aborted) {
      groups.push({ id: unit.id, status: 'NOT_RUN', reason: cancel.signal.aborted ? 'sequence-interrupted' : 'previous-owner-cleanup-not-proven' })
      continue
    }
    if (unit.fallback) {
      const original = groups.find(result => result.id === unit.fallback.after)
      const root = original?.cases?.find(item => item.name === unit.fallback.goRoot)
      const leaf = root?.browserEvidence?.leaves?.find(item => item.name === unit.fallback.leaf)
      const closed = original?.environment === 'closed'
      if (!(closed && (leaf?.status === 'NOT_RUN' || (!leaf && root?.status === 'NOT_RUN' && root.notRunProven === true)))) {
        const terminal = closed && ['PASS', 'FAIL', 'NOT_HIT', 'INVALID'].includes(leaf?.status)
        groups.push({ id: unit.id, status: terminal ? 'NOT_RUN' : 'BLOCKED',
          reason: terminal ? 'covered-by-original-shared-scenario' : 'fallback-needs-exact-not-run-evidence',
          ...(terminal ? { originalStatus: leaf.status } : {}) })
        continue
      }
    }
    if (coreBlocked && (unit.reuseCore || unit.expectedShared)) {
      groups.push({ id: unit.id, status: 'BLOCKED', reason: 'same-shared-core-build-failed', environment: 'not-started' })
      continue
    }
    process.stdout.write(`PWA acceptance: ${unit.id}\n`)
    try {
      const receipt = await runOwnedPwaGroup(unit.args, { coop: unit.coop === true, signal: cancel.signal,
        manualCold: rgbManualColdScopes.includes(unit.browserContract) ? unit.browserContract.mode : false })
      const outcome = verdict(unit, receipt, plan.queue)
      assert.ok(!seen.has(outcome.summary), 'cannot reuse an older group receipt')
      seen.add(outcome.summary)
      if (outcome.reason === 'shared-core-build-failed') coreBlocked = true
      // Only uncertainty about release of the original resources stops
      // further independent groups. Missing business evidence stays nonzero.
      if (outcome.status === 'UNVERIFIED' && outcome.environment !== 'closed') stopped = true
      groups.push({ id: unit.id, ...(unit.covers ? { covers: unit.covers } : {}), ...outcome })
    } catch {
      groups.push({ id: unit.id, status: 'UNVERIFIED', reason: 'original-group-or-cleanup-receipt-unverified' })
      stopped = true
    }
  }
  } finally {
    process.off('SIGINT', interrupt)
    process.off('SIGTERM', interrupt)
  }
  const status = stopped || cancel.signal.aborted || groups.some(group => group.status === 'FAIL') ? 'fail'
    : plan.gaps.length || groups.some(group => group.status !== 'PASS' &&
      !(group.status === 'NOT_RUN' && group.reason === 'covered-by-original-shared-scenario' &&
        group.originalStatus === 'PASS')) ? 'incomplete' : 'pass'
  process.stdout.write(`${JSON.stringify({ mode, ...scope, status, groups, gaps: plan.gaps, diagnostics: plan.diagnostics, supportOutsidePwa: plan.supportOutsidePwa }, null, 2)}\n`)
  return status === 'pass' ? 0 : 1
}

const invoked = process.argv[1] ? resolve(process.argv[1]) : ''
if (invoked === fileURLToPath(import.meta.url)) {
  main(process.argv.slice(2)).then(code => { process.exitCode = code }).catch(error => {
    process.stderr.write(`PWA acceptance: ${error.message}\n`)
    process.exitCode = 1
  })
}

// Test-only coordinator. No processes are started by importing this module.
import { createHash, randomBytes } from 'node:crypto'
import { closeSync, constants, fstatSync, lstatSync, openSync, readSync, realpathSync } from 'node:fs'
import { isAbsolute, join, resolve, sep } from 'node:path'
// Bindings must be reviewed at the original runner's ownership and test boundary.
const sdk = name => `TestSDKPWARealRegtest${name}Browser`
const stage = (id, journey, goTest, coverage, depends = [], why) => ({ id, journey, goTest, coverage, depends, why })
const pos = 'needs-fixed-h1-and-shared-satoshinet-fixture'
const missing = 'needs-real-browser-case-and-fixture'

const inventory = [
  stage('wasm', 'wasm', sdk('SDKWASMInterfaces'), ['sdk-wasm']),
  stage('wallet', 'wallet', sdk('WalletBasicAndBiometric'), ['wallet-basic', 'wallet-biometric']),
  stage('wallet-context', 'wallet-context', sdk('AssetContextStability'), ['asset-context']),
  stage('account', 'account', sdk('FixedAccountManagement'), ['account-management']),
  stage('rgb-account-proxy', 'rgb-account-proxy', 'TestPWARegtestRGBAccountProxyBrowser', ['account-sync-reconnect', 'proxy-invoice-and-rejections']),
  stage('root-account-backup', 'root-account-backup', null, ['root-account-backup-restore'], [], missing),
  stage('dapp-btc', 'dapp-btc', sdk('DappPermissions'), ['dapp-permissions-btc']),
  stage('dapp-l2', 'dapp-l2', sdk('DappPermissions'), ['dapp-satoshinet-psbt'], [], pos),
  stage('btc-send', 'btc-send', sdk('BitcoinFundsSend'), ['btc-send-and-utxo']),
  stage('mint', 'mint', sdk('Mint'), ['btc-protocol-mint-and-review']),
  stage('brc-transfer', 'brc-transfer', sdk('BRC20ExistingTransferSend'), ['brc20-existing-transfer']),
  stage('brc-balance', 'brc-balance', sdk('BRC20BalanceSend'), ['brc20-balance-send']),
  stage('runes-decimal', 'runes-premine', sdk('RunesDecimalSend'), ['runes-decimal-send']),
  stage('runes-return', 'runes-premine', sdk('RunesPremineReturn'), ['runes-premine-return'], ['runes-decimal']),
  stage('runes-mint-send', 'runes-mint-send', sdk('RunesOpenMintSend'), ['runes-send-preexisting-open-mint']),
  stage('runes-etch-mint', 'runes-etch-mint', 'TestPWARegtestRuneOpenBrowser',
    ['runes-open-etch-and-mint'], [], 'needs-owned-shared-runes-opt-in'),
  stage('silent-pay', 'silent-pay', sdk('SP'), ['silent-payment']),
  stage('rgb-issue', 'rgb-issue', sdk('RGB'), ['rgb-nia-issuance-flow', 'rgb-ifa-issue-inflate', 'rgb-uda-direct']),
  stage('rgb-ifa', 'rgb-ifa', sdk('RGBIFAInflation'), ['rgb-ifa-issue-inflate']),
  stage('rgb-address', 'rgb-address', sdk('RGBAddressTransfer'), ['rgb-uda-direct']),
  stage('rgb-child', 'rgb-child', 'TestPWARegtestRGBChildBrowser', ['rgb-invoice-child-isolation']),
  stage('rgb-offline', 'rgb-offline', sdk('RGBOfflineBalance'), ['rgb-offline-balance']),
  stage('rgb-priority', 'rgb-priority', 'TestPWARegtestRGBPriorityBrowser', ['rgb-l2-ordinary-send', 'rgb-spendable-backup-restore'], [], pos),
  stage('rgb-shared', 'rgb-shared', 'TestPWARegtestRGBSharedBrowser', ['rgb-public-ingress-egress',
    'rgb-private-ingress-egress', 'rgb-nia-direct', 'rgb-invoice-child-isolation'], [], pos),
  stage('rgb-invoice-pair', 'rgb-invoice-pair', null, ['rgb-pwa-invoice-paired-distinct-roots'], [], 'needs-exact-owned-pwa-invoice-pair-wrapper'),
  stage('rgb-expand', 'rgb-expand', null, ['rgb-private-expansion'], [], 'needs-pwa-expansion-not-manager-only'),
  stage('l2-send', 'l2-send', sdk('SatoshiNetPlainSend'), ['l2-btc-send'], [], pos),
  stage('l2-ordx', 'l2-ordx', null, ['l2-ordx-send-and-reload'], [], missing),
  stage('channel-open', 'channel-ordinary', sdk('ChannelOpeningOrReady'), ['channel-open-ready'], [], pos),
  stage('channel-splice', 'channel-ordinary', sdk('ChannelSplicing'), ['channel-splice'], ['channel-open'], pos),
  stage('channel-safety', 'channel-ordinary', sdk('ChannelSafety'), ['channel-safety'], ['channel-splice'], pos),
  stage('channel-btc', 'channel-ordinary', sdk('PrivateBTCRoundTrip'), ['channel-private-btc-roundtrip'], ['channel-safety'], pos),
  stage('channel-btc-out', 'channel-ordinary', sdk('PrivateBTCSplicingOut'), ['channel-private-btc-spliceout'], ['channel-btc'], pos),
  stage('channel-v2', 'channel-v2', sdk('ChannelV2AssetSplicing'), ['channel-v2-asset-splice'], [], pos),
  stage('channel-coop', 'channel-coop', sdk('ChannelV2AssetSplicing'), ['channel-v2-asset-splice', 'channel-coop-close-return'], [], pos),
  stage('channel-force', 'channel-force', sdk('ForceCloseCSV'), ['channel-force-close-csv-recovery'], [], pos),
  stage('channel-offline-rgb', 'channel-offline-rgb', null, ['channel-core-force-close-offline-rgb-recovery'], [], missing),
  stage('public-btc-ordx', 'public-btc-ordx', null, ['public-btc-ordx-deposit-withdraw'], [], missing),
  stage('market-limit', 'market-limit', sdk('RGBLimitOrderTrade'), ['limit-list-buy-history-settlement'], [], pos),
  stage('market-limit-cancel', 'market-limit-cancel', null, ['limit-partial-fill-cancel-and-release'], [], missing),
  stage('market-amm', 'market-amm', sdk('AMM'), ['amm-quote-buy-sell'], [], pos),
  stage('market-amm-lp', 'market-amm-lp', null, ['amm-add-remove-liquidity'], [], missing),
  stage('market-launch', 'market-launch', 'TestPWARegtestRGBLaunchBrowser', ['launchpool-participation-distribution'], [], pos),
  stage('official-in', 'official-in', 'TestSDKPWARealRegtestRGBOfficialInvoiceIn', ['official-invoice-cli-to-pwa'], [], 'needs-verified-official-cli-and-signer'),
  stage('official-out', 'official-out', 'TestSDKPWARealRegtestRGBOfficialInvoiceOutAccept', ['official-invoice-pwa-to-cli'], [], 'needs-verified-official-cli-and-receiver'),
  stage('release', 'release', 'TestPWARegtestReleaseE2E', ['funded-compiled-release-same-context-reload'], [], 'needs-owned-funding-and-release-port-fixture'),
  stage('tools', 'tools', null, ['wallet-tools'], [], 'existing-page-needs-shared-owned-fixture'),
  stage('faucet', 'faucet', null, ['owned-regtest-faucet'], [], 'existing-page-needs-shared-owned-fixture'),
  stage('mining', 'mining', sdk('Mining'), ['lucky-mining-and-pos-stake-unstake'], [], pos),
  stage('node', 'node', null, ['node-stake-and-recovery'], [], 'existing-page-needs-shared-owned-fixture'),
  stage('guardian', 'guardian', null, ['guardian-recovery-ui'], [], 'product-feature-not-enabled'),
]

const freezeStage = s => Object.freeze({ ...s, required: s.id !== 'guardian', coverage: Object.freeze([...s.coverage]), depends: Object.freeze([...s.depends]) })
export const fullWalletInventory = Object.freeze(inventory.map(freezeStage))

const label = value => typeof value === 'string' && value.length > 0 && value.length < 300 && !/[\x00-\x1f\x7f]/.test(value)
const slug = value => typeof value === 'string' && /^[a-z0-9][a-z0-9-]{0,80}$/.test(value)
const hex = value => typeof value === 'string' && /^[0-9a-f]{64}$/.test(value) && !/^0{64}$/.test(value)
const token = value => typeof value === 'string' && /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(value)
const ok = (condition, reason) => { if (!condition) throw new Error(reason) }
const object = value => value !== null && typeof value === 'object' && !Array.isArray(value)

const testName = n => typeof n === 'string' && /^Test[A-Za-z0-9_]+(?:\/[A-Za-z0-9_]+)*$/.test(n)
const ancestry = (before, current, anchor) =>
  object(current) && Number.isSafeInteger(current.height) && current.height >= 0 && hex(current.hash) &&
  current.anchor === anchor &&
  (!before || (current.height >= before.height && current.priorHash === before.hash &&
    (current.height !== before.height || current.hash === before.hash)))

// Sources of the exact case names below: sdk/e2e/pwa_regtest_ui_test.go,
// execSDKPWARegtestBrowserGroup and the feature switch preceding it.
// Keep the selected Go test and emitted sibling leaves indivisible. Never
// infer a new binding from a guessed name, a previous run, or caller metadata.
function binding(group, leaves, env = {}) {
  return Object.freeze({ group, leaves: Object.freeze(leaves.map(([coverage, name]) =>
    Object.freeze({ coverage, name }))), env: Object.freeze(env) })
}
const rgb = 'RGB PWA: '
const v2Splice = 'POS PWA: v2 asset splicing-in preserves quantities and signed outpoints'
const manifest = Object.freeze({
  'wallet-context': binding('asset-context', [['asset-context', 'Wallet PWA: late asset response cannot overwrite the selected account']]),
  account: binding('fixed-account-management', [
    ['account-management', 'usage: fixed regtest ordinary-1 adds selects renames subaccount and preserves root identity'],
    ['account-management', 'usage: fixed regtest ordinary-1 renews paid storage through current AUTOPAY'],
  ], { SAT20_REAL_PWA_USAGE_CASE: '' }),
  'rgb-account-proxy': binding('wallet-rgb', [
    ['account-sync-reconnect', rgb + 'two devices converge root and child RGB data on reconnect and sync the original child spend'],
    ['proxy-invoice-and-rejections', rgb + 'Witness Proxy Invoice cold-reopens before ACK and broadcasts the original once'],
    ['proxy-invoice-and-rejections', rgb + 'Witness Proxy Invoice receiver rejection releases the original inputs without broadcast'],
  ]),
  'btc-send': binding('bitcoin-funds', [
    ['btc-send-and-utxo', 'Funds PWA: Bitcoin Send confirms the requested BTC at the recipient'],
    ['btc-send-and-utxo', 'Funds PWA: Bitcoin Send confirms the requested ORDX at the recipient'],
    ['btc-send-and-utxo', 'Funds PWA: Bitcoin advanced Send creates two reviewed BTC outputs'],
    ['btc-send-and-utxo', 'Funds PWA: Bitcoin advanced ORDX Send creates two reviewed asset outputs'],
  ]),
  'runes-etch-mint': binding('wallet-mint', [['runes-open-etch-and-mint',
    'Mint PWA: Runes open terms etch and mint confirm on Bitcoin and survive reload']]),
  'silent-pay': binding('silentpay', [
    ['silent-payment', 'SP PWA: home receive exposes the private receiving method'],
    ['silent-payment', 'SP PWA: reviewed BTC send confirms once and receiver refresh discovers exact funds'],
    ['silent-payment', 'SP PWA: two wallets pay the same shared address and both outputs are found'],
  ]),
  'rgb-issue': binding('wallet-rgb', [
    ['rgb-nia-issuance-flow', rgb + 'NIA manual batch review receipt cancellation and pending resume'],
    ['rgb-ifa-issue-inflate', rgb + 'IFA issue and inflation through actual forms'],
    ['rgb-uda-direct', rgb + 'UDA direct transfer pending status and confirmed receipt'],
  ]),
  'rgb-ifa': binding('wallet-rgb', [['rgb-ifa-issue-inflate', rgb + 'IFA issue and inflation through actual forms']]),
  'rgb-address': binding('wallet-rgb', [['rgb-uda-direct', rgb + 'UDA direct transfer pending status and confirmed receipt']],
    { SAT20_PWA_RGB_ACCOUNT_SCOPE: '0' }),
  'rgb-child': binding('wallet-rgb', [['rgb-invoice-child-isolation',
    rgb + 'a real child account receives NIA by witness invoice without crediting the root']]),
  'rgb-offline': binding('wallet-rgb', [['rgb-offline-balance', rgb + 'local NIA balance survives an unavailable public Bitcoin summary']]),
  'rgb-priority': binding('wallet-rgb', [
    ['rgb-l2-ordinary-send', rgb + 'ordinary SatoshiNet Send settles the exact RGB with no Bitcoin transfer'],
    ['rgb-spendable-backup-restore', rgb + 'account backup restores exact RGB holdings and history in a clean browser'],
  ], { SAT20_REAL_RGB_CROSS_LAYER: '1' }),
  'rgb-shared': binding('wallet-rgb', [
    ['rgb-public-ingress-egress', rgb + 'first Deposit registers and deploys Transcend after fee approval, then round trips'],
    ['rgb-private-ingress-egress', rgb + 'splice the fungible RGB asset into and out of the READY private channel'],
    ['rgb-nia-direct', rgb + 'NIA Direct between roots keeps the created subaccount separate'],
    ['rgb-invoice-child-isolation', rgb + 'a real child account receives NIA by witness invoice without crediting the root'],
  ], { SAT20_REAL_RGB_CROSS_LAYER: '1' }),
  'channel-v2': binding('channel-v2-asset-splice', [['channel-v2-asset-splice', v2Splice]],
    { SAT20_PWA_CLOSE_AFTER_SPLICE: '0' }),
  'channel-coop': binding('channel-v2-asset-splice', [['channel-v2-asset-splice', v2Splice],
    ['channel-coop-close-return', 'Escape PWA: cooperative close returns confirmed BTC and ORDX to Bitcoin']],
    { SAT20_PWA_CLOSE_AFTER_SPLICE: '1' }),
  'market-limit': binding('wallet-rgb', [['limit-list-buy-history-settlement',
    rgb + 'Match two Limit orders through Market and verify confirmed settlement']], { SAT20_REAL_RGB_CROSS_LAYER: '1' }),
  'market-amm': binding('wallet-rgb', [['amm-quote-buy-sell',
    rgb + 'Buy and sell the same RGB through Market AMM and verify both confirmed payouts']], { SAT20_REAL_RGB_CROSS_LAYER: '1' }),
  'market-launch': binding('wallet-rgb', [['launchpool-participation-distribution',
    rgb + 'Join the Market Launchpool and verify automatic distribution and AMM']], { SAT20_REAL_RGB_CROSS_LAYER: '1' }),
  'official-in': binding('rgb-official-invoice-in', [['official-invoice-cli-to-pwa',
    rgb + 'official CLI witness invoice validates before broadcast and completes on chain']]),
  'official-out': binding('wallet-rgb', [['official-invoice-pwa-to-cli',
    rgb + 'official CLI accepts the confirmed no-expiry invoice transfer']]),
})

/**
 * Only exact static manifests may be enabled. An enablement is not a safety
 * attestation: run verification still requires the original owned fixture and
 * evidence. Unknown cases/fixtures remain visibly blocked. No implicit
 * continuation is enabled in this revision.
 */
export function planFullWalletShared(enabled = []) {
  ok(Array.isArray(enabled) && new Set(enabled).size === enabled.length &&
    enabled.every(id => Object.hasOwn(manifest, id)), 'unknown-exact-stage-binding')
  return Object.freeze(fullWalletInventory.map(s => {
    const exact = Object.hasOwn(manifest, s.id) ? manifest[s.id] : undefined
    if (!enabled.includes(s.id)) return Object.freeze({ ...s, support: exact ? 'KNOWN_SELECTOR' : 'UNBOUND',
      ...(exact ?? { leaves: Object.freeze(s.coverage.map(name => Object.freeze({ coverage: name, name }))) }),
      blocked: s.why ?? 'no-owned-shared-stage-adapter' })
    return Object.freeze({ ...s, ...exact, support: 'EXACT_SELECTOR' })
  }))
}

/**
 * Converts sticky terminal records from a bounded, owned case output to receipt
 * data. In Go -json mode consumes only Output from the exact test or its children;
 * never infer a browser PASS from the parent summary or unrelated process output.
 * If a Go logger prepends context it must extract its exact framed payload before
 * invoking this function; it deliberately never searches arbitrary JSON substrings.
 */
export function readWalletLeafCases(lines, goTest) {
  ok(typeof lines === 'string' && (goTest === undefined || testName(goTest)), 'invalid-case-log')
  const result = []
  const payload = line => {
    let row
    try { row = JSON.parse(line) } catch { return }
    if (!object(row) || !label(row.case) || !['pass', 'fail', 'not-run'].includes(row.status)) return
    result.push({ name: row.case, status: row.status,
      ...(Number.isFinite(row.duration_ms) && row.duration_ms >= 0 ? { durationMs: row.duration_ms } : {}) })
  }
  for (const line of lines.split('\n')) {
    if (!goTest) { payload(line); continue }
    let record
    try { record = JSON.parse(line) } catch { continue }
    if (record?.Action === 'output' && typeof record.Test === 'string' &&
        (record.Test === goTest || record.Test.startsWith(`${goTest}/`)) && typeof record.Output === 'string') {
      for (const output of record.Output.split('\n')) payload(output.trim())
    }
  }
  return result
}

const digest = value => createHash('sha256').update(JSON.stringify(value)).digest('hex')
const l1Nodes = ['bitcoind', 'indexer', 'electrs']
const l2Nodes = ['core', 'bootstrap']
function runtimeIdentity(services) {
  const one = l1Nodes.map(n => {
    const p = services?.[n]
    ok(hex(p?.ownedProcess), 'l1-services-unverified')
    return [n, p.ownedProcess]
  })
  const two = l2Nodes.map(n => {
    const p = services?.[n]
    ok(hex(p?.durableScope) && hex(p.configHash) && hex(p.roleIdentity), 'l2-services-unverified')
    return [n, p.durableScope, p.configHash, p.roleIdentity]
  })
  ok(new Set(one.map(p => p[1])).size === one.length && new Set(two.map(p => p[1])).size === two.length &&
    new Set(two.map(p => p[3])).size === two.length, 'runtime-role-alias')
  return [...one, ...two]
}

export function sharedRuntimeHash(services) {
  return digest(runtimeIdentity(services))
}

const wInt = (value, cap) => Number.isSafeInteger(value) && value >= 0 && value <= cap
const wScript = value => typeof value === 'string' && /^(?:[0-9a-f]{2}){1,10000}$/.test(value)
function witnessOutput(out, outpoint) {
  ok(object(out) && out.outpoint === outpoint && wInt(out.sats, 2100000000000000) && wScript(out.script) &&
    Array.isArray(out.assets) && out.assets.every(a => object(a) && label(a.name) &&
      typeof a.amount === 'string' && /^\d+(?:\.\d+)?$/.test(a.amount) &&
      wInt(a.precision, 255) && wInt(a.bindingSat, Number.MAX_SAFE_INTEGER)), 'native-output-unverified')
  return [out.outpoint, out.sats, out.script, out.assets.map(a => [a.name, a.amount, a.precision, a.bindingSat])]
}

/** No L2 Indexer DTO is expected to contain a block hash. Verify the true
 * independently reported index heights and attest the same exact canonical
 * spendable output from both RPCs and both index APIs instead. */
export function verifySharedL2Witness(sats, services, minimumHeight) {
  const w = sats?.criticalIndexed
  try {
    ok(wInt(w?.height, 0x1fffffff) && w.height >= minimumHeight && w.height <= sats.height &&
      wInt(w.txIndex, 0x1ffff) && wInt(w.vout, 0x3ffff) && hex(w.hash) && hex(w.txid) &&
      (w.height !== sats.height || w.hash === sats.hash), 'unknown-canonical-l2-output')
    const point = `${w.txid}:${w.vout}`
    const expectedId = (BigInt(w.height) << 35n | BigInt(w.txIndex) << 18n | BigInt(w.vout)).toString()
    const output = digest(witnessOutput(w.blockOutput, point))
    for (const role of l2Nodes) {
      const p = services[role]
      const indexed = p.indexed
      const native = p.nativeOutput
      ok(Number.isSafeInteger(indexed?.height) && indexed.height >= w.height && indexed.height <= sats.height &&
        indexed.output?.utxoId === expectedId && digest(witnessOutput(indexed.output, point)) === output &&
        p.witnessBlockHash === w.hash && native?.bestBlock === sats.hash &&
        native.confirmations === sats.height - w.height + 1 &&
        digest(witnessOutput(native, point)) === output, 'l2-index-and-native-output-mismatch')
    }
    return true
  } catch { return false }
}

function runtimeProof(e, fixed) {
  const identity = runtimeIdentity(e.services)
  const { bitcoind, indexer, electrs, core, bootstrap } = e.services
  const indexedL1 = indexer.baseAnchor
  ok(bitcoind.tip === e.btc.hash && electrs.tip === bitcoind.tip && Number.isSafeInteger(indexedL1?.height) &&
    indexedL1.height >= fixed.btcAnchorHeight && indexedL1.height <= e.btc.height &&
    hex(indexedL1.hash) && indexedL1.hash === indexedL1.canonicalHash &&
    (indexedL1.height !== e.btc.height || indexedL1.hash === bitcoind.tip) &&
    (indexedL1.height !== fixed.btcAnchorHeight || indexedL1.hash === fixed.btcAnchor) &&
    indexer.upstream === bitcoind.ownedProcess && electrs.upstream === bitcoind.ownedProcess &&
    [core, bootstrap].every(p => p.ownerId === fixed.ownerId && p.activationHeight === 1 &&
      p.tip === e.sats.hash && p.anchor === fixed.satsAnchor && ['live', 'sealed-checkpoint'].includes(p.tipProof)) &&
    verifySharedL2Witness(e.sats, e.services, fixed.satsAnchorHeight) &&
    (e.sats.criticalIndexed.height !== fixed.satsAnchorHeight || e.sats.criticalIndexed.hash === fixed.satsAnchor) &&
    digest(identity) === fixed.runtimeHash, 'services-changed')
  ok(['btc', 'sats'].every(chain => Number.isSafeInteger(e.pending?.[chain]) && e.pending[chain] >= 0),
    'mempool-unverified')
  return Object.freeze(Object.fromEntries(identity.slice(l1Nodes.length).map(([role, durableScope, configHash, roleIdentity]) =>
    [role, Object.freeze({ durableScope, configHash, roleIdentity })])))
}

function nativeSealed(receipt, epoch, fixed, stage, nonce) {
  return receipt?.ownerId === fixed.ownerId && receipt.roundId === fixed.roundId &&
    receipt.stepNonce === nonce && receipt.stageId === stage.id && receipt.stageResources === 'confirmed' &&
    l2Nodes.every(role => {
      const child = receipt.native?.[role]
      return child?.ownerId === fixed.ownerId && child.roundId === fixed.roundId && child.stepNonce === nonce &&
        child.role === role && child.durableScope === epoch.l2[role].durableScope &&
        child.configHash === epoch.l2[role].configHash && child.roleIdentity === epoch.l2[role].roleIdentity &&
        hex(child.processIdentity) && child.started === true && child.sealed === true && child.error === null &&
        child.signal === null && child.exitCode === 0
    }) && receipt.native.core.processIdentity !== receipt.native.bootstrap.processIdentity
}

function checkEpoch(e, fixed, prior) {
  ok(object(e) && e.roundId === fixed.roundId && e.ownerId === fixed.ownerId &&
    e.hostId === fixed.hostId && e.sourceHash === fixed.sourceHash && e.artifactHash === fixed.artifactHash &&
    e.network === 'regtest' && e.activationHeight === 1 && e.ownerVerified === true &&
    ancestry(prior?.btc, e.btc, fixed.btcAnchor) && ancestry(prior?.sats, e.sats, fixed.satsAnchor) &&
    e.btc.anchorHeight === fixed.btcAnchorHeight && e.btc.height >= e.btc.anchorHeight &&
    e.sats.anchorHeight === fixed.satsAnchorHeight && e.sats.height >= e.sats.anchorHeight &&
    e.sats.bootstrapHash === e.sats.hash && e.sats.height >= e.activationHeight, 'epoch-invalid')
  const l2 = runtimeProof(e, fixed)
  return Object.freeze({ l2, btc: Object.freeze({ height: e.btc.height, hash: e.btc.hash }),
    sats: Object.freeze({ height: e.sats.height, hash: e.sats.hash }),
    pending: Object.freeze({ btc: e.pending.btc, sats: e.pending.sats }) })
}

function actorProof(p, fixed, a, prior) {
  ok(object(p) && p.roundId === fixed.roundId && p.ownerId === fixed.ownerId &&
    p.journey === a.journey && p.actorId === a.actorId && p.network === 'regtest' &&
    Array.isArray(p.wallets) && p.wallets.length > 0 &&
    p.wallets.every(w => object(w) && hex(w.identityHash) && hex(w.storeScopeHash) && hex(w.storeDigest)) &&
    new Set(p.wallets.map(w => w.storeScopeHash)).size === p.wallets.length && Array.isArray(p.originalFunding) &&
    p.originalFunding.length > 0, 'wallet-proof-unverified')
  const scoped = [...p.wallets].sort((x, y) => x.storeScopeHash.localeCompare(y.storeScopeHash))
  const identities = Object.freeze([...new Set(scoped.map(w => w.identityHash))].sort())
  const storeScopes = Object.freeze(scoped.map(w => w.storeScopeHash))
  const list = p.originalFunding.map(c => {
    ok(object(c) && ['btc', 'sats'].includes(c.chain) && hex(c.txid) && Number.isSafeInteger(c.vout) &&
      c.vout >= 0 && c.vout <= 0xffffffff && Number.isSafeInteger(c.sats) && c.sats > 0 &&
      hex(c.blockHash) && identities.includes(c.ownerIdentityHash), 'owned-funding-unverified')
    return { id: digest([c.chain, c.txid, c.vout]),
      proof: digest([c.chain, c.txid, c.vout, c.sats, c.blockHash, c.ownerIdentityHash]) }
  }).sort((x, y) => x.id.localeCompare(y.id))
  const fundIds = Object.freeze(list.map(c => c.id))
  ok(new Set(fundIds).size === fundIds.length, 'duplicate-owned-funding')
  const summary = Object.freeze({ identities: digest(identities), storeScope: digest(storeScopes),
    storeSnapshot: digest(scoped.map(w => [w.storeScopeHash, w.storeDigest])),
    originalFunding: digest(list.map(c => c.proof)), wallets: scoped.length, fundingOutputs: list.length })
  if (prior) ok(summary.identities === prior.summary.identities && summary.storeScope === prior.summary.storeScope &&
    summary.originalFunding === prior.summary.originalFunding, 'actor-identity-or-funding-changed')
  return Object.freeze({ identities, storeScopes, fundIds, summary })
}

const disjoint = (a, b) => !a.some(value => b.includes(value))

// Do not open, copy, or glob a path from another test; all bytes must come
// from a single fresh, non-linked file in the exact private step directory.
const logCap = 16 * 1024 * 1024
const inside = (file, parent) => file !== parent && file.startsWith(parent + sep)
function privateDir(path) {
  ok(isAbsolute(path) && resolve(path) === path && realpathSync(path) === path, 'noncanonical-owned-path')
  const info = lstatSync(path)
  ok(info.isDirectory() && (info.mode & 0o777) === 0o700 && info.uid === process.getuid(), 'directory-not-private-owner')
}
function privateLog(file, parent, started, seen) {
  ok(typeof file === 'string' && inside(file, parent) && resolve(file) === file && realpathSync(file) === file,
    'log-not-in-owned-scope')
  const fd = openSync(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const begin = fstatSync(fd)
    const id = `${begin.dev}:${begin.ino}`
    ok(begin.isFile() && begin.nlink === 1 && begin.uid === process.getuid() && (begin.mode & 0o777) === 0o600 &&
      begin.birthtimeMs >= started - 2 && begin.mtimeMs >= started - 2 &&
      begin.size > 0 && begin.size <= logCap && !seen.has(id), 'log-not-fresh-owned-single-file')
    const data = Buffer.alloc(begin.size)
    let offset = 0
    while (offset < data.length) {
      const size = readSync(fd, data, offset, data.length - offset, offset)
      ok(size > 0, 'log-truncated')
      offset += size
    }
    ok(readSync(fd, Buffer.alloc(1), 0, 1, offset) === 0, 'log-grew')
    const end = fstatSync(fd)
    ok(end.size === begin.size && end.mtimeMs === begin.mtimeMs && end.ctimeMs === begin.ctimeMs &&
      offset === begin.size && end.nlink === 1, 'log-changed-during-read')
    seen.add(id)
    return new TextDecoder('utf-8', { fatal: true }).decode(data)
  } finally { closeSync(fd) }
}
function browserCases(step, stage, path, started, seen) {
  privateDir(path)
  ok(step.log === join(path, 'go.jsonl'), 'unexpected-go-log-name')
  const raw = privateLog(step.log, path, started, seen)
  const references = new Set()
  const terminal = []
  let startedTests = 0
  for (const line of raw.split('\n')) {
    let rec
    try { rec = JSON.parse(line) } catch { continue }
    if (rec?.Test !== stage.goTest) continue
    if (rec.Action === 'run') startedTests++
    if (['pass', 'fail', 'skip'].includes(rec.Action)) terminal.push(rec.Action)
    if (rec.Action !== 'output' || typeof rec.Output !== 'string') continue
    const match = /private JSON log: ([^\r\n]+)\r?\n?$/.exec(rec.Output)
    if (match) references.add(match[1])
  }
  ok(startedTests === 1 && terminal.length === 1 && terminal[0] === step.status, 'current-go-log-verdict-unverified')
  ok(references.size === 1, 'missing-or-ambiguous-current-browser-log')
  const [file] = references
  ok(file !== step.log && file.split(sep).at(-1)?.startsWith(`pwa-${stage.group}-`) && file.endsWith('.jsonl'),
    'unexpected-browser-log-name')
  return readWalletLeafCases(privateLog(file, path, started, seen))
}

// Optional native admission sent before the browser runs (also available when
// Go times out and never writes its usual log reference). On a dirty exit this
// can preserve an already-flushed failure, but never certifies PASS / cleanup.
function browserFailBeforeCleanup(result, stage, scope, fixed, actor, seen) {
  try {
    privateDir(scope.path)
    const raw = privateLog(join(scope.path, 'browser-admission.json'), scope.path, scope.startedMs, seen)
    ok(createHash('sha256').update(raw).digest('hex') === result.browserAdmissionHash, 'admission-hash-mismatch')
    const admission = JSON.parse(raw)
    ok(admission.roundId === fixed.roundId && admission.ownerId === fixed.ownerId &&
      admission.runNonce === fixed.runNonce && admission.stepNonce === scope.nonce && admission.stageId === stage.id &&
      admission.goTest === stage.goTest && admission.actorStoreScope === actor.storeScope &&
      admission.sourceHash === fixed.sourceHash && admission.artifactHash === fixed.artifactHash &&
      typeof admission.browserLogName === 'string' && /^[a-zA-Z0-9_.-]+$/.test(admission.browserLogName) &&
      admission.browserLogName.startsWith(`pwa-${stage.group}-`) && admission.browserLogName.endsWith('.jsonl'),
      'admission-mismatch')
    const rows = readWalletLeafCases(privateLog(join(scope.path, admission.browserLogName), scope.path, scope.startedMs, seen))
    const cases = new Map()
    for (const r of rows) {
      if (!stage.leaves.some(l => l.name === r.name) || cases.has(r.name)) return undefined
      cases.set(r.name, r)
    }
    const failures = [...cases.values()].filter(r => r.status === 'fail')
    return failures.length > 0 ? { cases: new Map(failures.map(r => [r.name, r])), passed: false, hasFailure: true } : undefined
  } catch { /* No safely readable current exact failure record. */ }
}

const confirmedExit = p => p?.childStarted === true && p.state === 'exited' &&
  Number.isSafeInteger(p.exitCode) && p.exitCode >= 0 && p.signal === null &&
  p.descendantCleanup === 'confirmed' && (p.inspectionFailure === undefined || p.inspectionFailure === null)

function cleanStep(step) {
  return confirmedExit(step?.processExit) && step.timedOut === false && step.error == null &&
    step.exitCode === step.processExit.exitCode
}
function namedCases(step, leaves, s) {
  const go = step.tests
  ok(object(go) && go.expected === 1 && Number.isSafeInteger(go.testEventCount) && go.testEventCount > 0 &&
    ['passed', 'failed', 'skipped', 'missing'].every(k => Array.isArray(go[k])) &&
    go.skipped.length === 0, 'go-evidence-invalid')
  const exact = new Map()
  for (const r of leaves) {
    ok(object(r) && s.leaves.some(l => l.name === r.name) && !exact.has(r.name) &&
      ['pass', 'fail', 'not-run'].includes(r.status), 'browser-leaf-invalid')
    exact.set(r.name, r)
  }
  // summarizeGoJSON treats an expected Go test as missing when it did not
  // PASS; a real fail therefore appears in both missing and failed.
  const failed = step.status === 'fail' && step.exitCode === 1 &&
    go.failed.includes(s.goTest) && go.missing.length === 1 && go.missing[0] === s.goTest && go.passed.length === 0
  const passed = step.status === 'pass' && step.exitCode === 0 &&
    go.passed.length === 1 && go.passed[0] === s.goTest && go.failed.length === 0 && go.missing.length === 0
  const hasFailure = [...exact.values()].some(r => r.status === 'fail')
  ok(failed || passed, 'go-evidence-invalid')
  const complete = s.leaves.every(l => exact.get(l.name)?.status === 'pass')
  return { cases: exact, passed: passed && complete, hasFailure,
    issue: passed && !complete ? 'browser-evidence-incomplete' : undefined }
}

const validFixed = x => object(x) && token(x.roundId) && token(x.ownerId) && token(x.hostId) &&
  hex(x.sourceHash) && hex(x.artifactHash) && hex(x.btcAnchor) && hex(x.satsAnchor) && hex(x.runtimeHash) &&
  Number.isSafeInteger(x.btcAnchorHeight) && x.btcAnchorHeight >= 1 &&
  Number.isSafeInteger(x.satsAnchorHeight) && x.satsAnchorHeight >= 1 &&
  hex(x.runNonce) && typeof x.evidenceRoot === 'string' && x.evidenceRoot.startsWith('/data1/')
const row = (s, l, status, reason, extra = {}) =>
  ({ stage: s.id, journey: s.journey, required: s.required, coverage: l.coverage, name: l.name, status, ...(reason ? { reason } : {}), ...extra })
const all = (s, status, reason) => s.leaves.map(l => row(s, l, status, reason))

/**
 * Callback contract for the existing Linux workspace owner:
 * startRound(): start original owned bitcoind/indexer/electrs/backends once and
 *   bootstrap fixed H1 L2 once. Return { roundId, ownerId, hostId, sourceHash,
 *   artifactHash, btcAnchor, satsAnchor, btcAnchorHeight, satsAnchorHeight,
 *   runtimeHash, runNonce, evidenceRoot, close() }. Anchors name verified round-
 *   specific blocks; if startup throws before returning, it MUST clean its
 *   partial startup. close() returns { closed:true, ownerId, roundId, runNonce }; the
 *   outer owner remains responsible for final descendant-exit proof.
 * validateEpoch({round, prior, stage, phase}): independent chain/ownership
 *   probe. Return fixed identity plus network:'regtest', activationHeight:1,
 *   ownerVerified and btc/sats:{height,hash,anchor,anchorHeight,priorHash}; sats.bootstrapHash
 *   must match. Query live canonical ancestors, not the predecessor input.
 *   services: bitcoind/indexer/electrs hold verified stable ownedProcess and
 *   actual tip; Electrs proves Bitcoind upstream, while Bitcoin Indexer can
 *   be at a canonical baseAnchor {height,hash,canonicalHash} after the fixed
 *   root. Its canonicalHash is independently read from native Bitcoin RPC at
 *   that anchor height. Indexer still proves configured Bitcoind upstream.
 *   Each L2 role supplies
 *   verified {durableScope,configHash,roleIdentity,ownerId,activationHeight,
 *   tip,anchor,tipProof:'live'|'sealed-checkpoint',indexed,nativeOutput,
 *   witnessBlockHash}. sats.criticalIndexed names the native canonical block
 *   and one exact spendable output; separately verify both indices' height,
 *   output ID/script/value/assets and both nodes' GetTxOut/confirmations. Do not
 *   invent a block hash for the serving index DTO. Digest the stable original
 *   owned data path, effective config and role public identity, not L2 PID:
 *   the native Go steps can close/reopen the original pair on the same stores.
 *   Use actual verified readbacks from both L2 roles, not expected values. Pin
 *   sharedRuntimeHash(services) at start. pending is the {btc,sats} count from
 *   live or sealed owned observations, not guessed readiness.
 * prepareJourney({round,journey}): after verified epoch, allocate newly owned
 *   synthetic actor state and return {roundId, ownerId, journey, actorId}.
 * validateActors({round,actors,stage,epoch,phase}): independently verify owned
 *   synthetic identities and actual original funding from canonical history.
 *   Return the actor's four identifiers, network:'regtest', wallets with
 *   {identityHash,storeScopeHash,storeDigest}, and originalFunding as
 *   {chain,txid,vout,sats,blockHash,ownerIdentityHash}[]. Identity digests use
 *   non-secret public account identity; storeScopeHash denotes one owned
 *   browser/SDK store path; storeDigest is stable, canonical sanitized state.
 *   Both before and after probes must confirm the same original funding even
 *   after it was spent; dependent stages must reproduce the last store digest.
 *   The adapter owns fixture teardown. Raw actor evidence is not saved here.
 * runStep({round,stage,actors,actorProof,prior,stepScope}): create stepScope.path
 *   inside the private owned round, use original runGoStep/lock with exact stage.env,
 *   retain go.jsonl and native browser JSON logs under that scope. Return tested
 *   identity fields including stageId, stepNonce and appliedEnv, plus step and
 *   {ownerId,roundId,stepNonce,stageId,stageResources:'confirmed',native} in
 *   lifecycle. native holds clean sealed temporary Core/Bootstrap receipts
 *   each tied to owner, round, step, immutable L2 role data/config/identity and
 *   distinct process identities. Never open or probe a DB after unknown child
 *   exit or actor preparation. Optionally preserve a browser failure by safe
 *   bounded read of already-owned logs; fabricating browser-admission.json
 *   before/after timeout is not an allowed adapter implementation.
 *   A regular business failure still preserves exact failing leaves, but no
 *   continuation is enabled until stronger isolation can be independently proven.
 * report is intentionally not a final PASS before the outside owner confirms
 * closure via finalizeFullWalletShared. Callback output isn't written to logs.
 */
export async function runFullWalletShared({ enabled, expected, startRound, validateEpoch, prepareJourney, validateActors, runStep } = {}) {
  const plan = planFullWalletShared(enabled)
  ok(object(expected) && expected.hostId === '103' && hex(expected.sourceHash) && hex(expected.artifactHash) &&
    hex(expected.runNonce) && typeof expected.evidenceRoot === 'string' && expected.evidenceRoot.startsWith('/data1/'),
    'missing-approved-source-artifact-host')
  ok([startRound, validateEpoch, prepareJourney, validateActors, runStep].every(f => typeof f === 'function'), 'invalid-owned-runner')
  const results = []
  const actors = new Map()
  const actorProofs = new Map()
  const stageVerdicts = new Map()
  let round, fixed, before, stopped, cleanup, firstFailure
  const seen = new Set()
  if (plan.some(s => !s.blocked)) {
    try {
      ok(process.platform === 'linux', '103-linux-runtime-required')
      privateDir(expected.evidenceRoot)
      round = await startRound()
      ok(validFixed(round) && typeof round.close === 'function' && round.hostId === expected.hostId &&
        round.sourceHash === expected.sourceHash && round.artifactHash === expected.artifactHash &&
        round.runNonce === expected.runNonce && round.evidenceRoot === expected.evidenceRoot, 'wrong-owned-round')
      privateDir(round.evidenceRoot)
      fixed = Object.freeze(Object.fromEntries(['roundId', 'ownerId', 'hostId', 'sourceHash', 'artifactHash', 'btcAnchor', 'satsAnchor', 'btcAnchorHeight',
        'satsAnchorHeight', 'runtimeHash', 'runNonce', 'evidenceRoot']
        .map(k => [k, round[k]])))
      semanticallyOwned(round, fixed)
      before = checkEpoch(await validateEpoch({ round, phase: 'ready' }), fixed)
    } catch { stopped = 'round-readiness-unverified' }
  }
  try {
    for (const s of plan) {
      const dependency = s.depends.find(id => stageVerdicts.get(id) !== 'PASS')
      if (s.blocked || dependency || stopped) {
        const reason = s.blocked ?? (dependency ? `prerequisite-${dependency}` : stopped)
        stageVerdicts.set(s.id, s.blocked ? 'BLOCKED' : 'NOT_RUN')
        results.push(...all(s, s.blocked ? 'BLOCKED' : 'NOT_RUN', reason))
        continue
      }
      let result, observed, issue, after, a, p, stepClean = false
      const priorActors = actorProofs.get(s.journey)
      try {
        semanticallyOwned(round, fixed)
        before = checkEpoch(await validateEpoch({ round, prior: before, stage: s, phase: 'before' }), fixed, before)
        a = actors.get(s.journey)
        if (!a) {
          const newActor = await prepareJourney({ round, journey: s.journey, stage: s, prior: before })
          ok(newActor?.roundId === fixed.roundId && newActor.ownerId === fixed.ownerId && newActor.journey === s.journey &&
            slug(newActor.actorId) && ![...actors.values()].some(v => v.actorId === newActor.actorId), 'actor-scope-invalid')
          a = Object.freeze({ roundId: newActor.roundId, ownerId: newActor.ownerId, journey: newActor.journey, actorId: newActor.actorId })
          before = checkEpoch(await validateEpoch({ round, prior: before, stage: s, phase: 'prepared' }), fixed, before)
        }
        p = actorProof(await validateActors({ round, actors: a, stage: s, epoch: before, phase: 'before' }), fixed, a, priorActors)
        ok(!priorActors || priorActors.summary.storeSnapshot === p.summary.storeSnapshot, 'actor-state-changed-between-steps')
        for (const [journey, prev] of actorProofs) {
          if (journey !== s.journey) ok(disjoint(prev.identities, p.identities) && disjoint(prev.storeScopes, p.storeScopes) &&
            disjoint(prev.fundIds, p.fundIds), 'actor-shared-across-journeys')
        }
        actors.set(s.journey, a)
        actorProofs.set(s.journey, p)
        const nonce = randomBytes(16).toString('hex')
        const stepScope = Object.freeze({ nonce, path: join(fixed.evidenceRoot, `${s.id}-${nonce}`), startedMs: Date.now() })
        result = await runStep({ round, stage: s, actors: a, actorProof: p.summary, prior: before, stepScope })
        ok(result?.roundId === fixed.roundId && result.ownerId === fixed.ownerId && result.actorId === a.actorId &&
          result.actorStoreScope === p.summary.storeScope && result.artifactHash === fixed.artifactHash &&
          result.sourceHash === fixed.sourceHash && result.runNonce === fixed.runNonce && result.stepNonce === nonce &&
          result.stageId === s.id && Object.entries(s.env).every(([k, value]) => result.appliedEnv?.[k] === value),
          'foreign-step-evidence')
        const receipt = result.lifecycle
        stepClean = cleanStep(result.step) && nativeSealed(receipt, before, fixed, s, nonce)
        if (!stepClean) observed = browserFailBeforeCleanup(result, s, stepScope, fixed, p.summary, seen)
        ok(stepClean, 'step-exit-or-resources-unconfirmed')
        observed = namedCases(result.step, browserCases(result.step, s, stepScope.path, stepScope.startedMs, seen), s)
        issue = observed.issue
      } catch { issue = stepClean ? 'step-evidence-unverified' : 'preparation-or-stage-cleanup-unverified' }
      if (stepClean) {
        try {
          semanticallyOwned(round, fixed)
          after = checkEpoch(await validateEpoch({ round, prior: before, stage: s, phase: 'after' }), fixed, before)
          before = after
          const afterActors = actorProof(await validateActors({ round, actors: a, stage: s, epoch: after, phase: 'after' }), fixed, a, p)
          actorProofs.set(s.journey, afterActors)
        } catch { issue = 'epoch-or-actor-unverified-after-step' }
      }
      if (issue || !observed?.passed) {
        firstFailure ??= { stage: s.id, reason: observed?.hasFailure ?
          (stepClean ? 'browser-business-failure' : 'browser-failure-before-cleanup') : (issue ?? 'go-or-browser-unverified') }
        stageVerdicts.set(s.id, 'FAIL')
        for (const l of s.leaves) {
          const r = observed?.cases.get(l.name)
          // Keep exact named failures. Convert a prior assertion PASS into
          // unverified if it cannot be attributed to a confirmed shared epoch.
          results.push(r?.status === 'fail' ? row(s, l, 'FAIL', firstFailure.stage === s.id ? firstFailure.reason : 'browser-failure') :
            (!issue && after && r?.status === 'pass' ? row(s, l, 'PASS', undefined, timing(r)) :
              row(s, l, 'NOT_RUN', issue ?? 'no-terminal-browser-verdict')))
        }
        stopped = issue ?? 'failure-isolation-not-verified'
        continue
      }
      stageVerdicts.set(s.id, 'PASS')
      results.push(...s.leaves.map(l => row(s, l, 'PASS', undefined, timing(observed.cases.get(l.name)))))
    }
  } finally {
    if (typeof round?.close === 'function') {
      try {
        const c = await round.close()
        const closed = Boolean(c?.closed === true && fixed && c.ownerId === fixed.ownerId &&
          c.roundId === fixed.roundId && c.runNonce === fixed.runNonce)
        cleanup = closed ? { closed, ownerId: c.ownerId, roundId: c.roundId, runNonce: c.runNonce } : { closed }
      } catch { cleanup = { closed: false } }
    }
  }
  const counts = countStates(results.map(r => r.status))
  const stageCounts = countStates([...stageVerdicts.values()])
  const workloadStatus = stopped || firstFailure || cleanup?.closed === false ? 'fail' :
    plan.some(s => s.required && stageVerdicts.get(s.id) !== 'PASS') ? 'incomplete' : 'pass'
  return { status: fixed ? 'awaiting-owner-exit' : workloadStatus, workloadStatus, fixed, lastEpoch: before,
    enabled: Object.freeze(plan.filter(s => !s.blocked).map(s => s.id)), matrixHash: digest(plan),
    runFingerprint: fixed ? digest(fixed) : undefined,
    stages: Object.fromEntries(stageVerdicts), stageCounts, counts,
    actorProofs: Object.fromEntries([...actorProofs].map(([journey, p]) => [journey, p.summary])), rows: results, firstFailure,
    stopped, cleanup }
}

function timing(r) {
  return Number.isFinite(r?.durationMs) && r.durationMs >= 0 ? { durationMs: r.durationMs } : {}
}

function semanticallyOwned(round, fixed) {
  ok(Object.keys(fixed).every(k => round[k] === fixed[k]), 'owned-round-mutated')
}

const states = ['PASS', 'FAIL', 'NOT_RUN', 'BLOCKED']
function countStates(statuses) {
  return Object.fromEntries(states.map(state => [state, statuses.filter(status => status === state).length]))
}
const equal = (a, b) => digest(a) === digest(b)

/** Check report eligibility against the immutable current inventory, not a
 * runtime-produced list of arbitrary names. This never confers owner proof. */
export function verifyFullWalletSharedShape(r) {
  try {
    ok(object(r) && object(r.stages) && Array.isArray(r.rows) && validFixed(r.fixed) &&
      ['pass', 'fail', 'incomplete'].includes(r.workloadStatus) && r.runFingerprint === digest(r.fixed),
      'shape')
    const plan = planFullWalletShared(r.enabled)
    ok(Array.isArray(r.enabled) && equal(r.enabled, plan.filter(s => !s.blocked).map(s => s.id)) &&
      r.matrixHash === digest(plan) && equal(Object.keys(r.stages), plan.map(s => s.id)), 'matrix')
    const expected = plan.flatMap(s => s.leaves.map(l => [s, l]))
    ok(r.rows.length === expected.length && equal(r.counts, countStates(r.rows.map(row => row.status))) &&
      equal(r.stageCounts, countStates(Object.values(r.stages))), 'counts')
    let i = 0
    for (const s of plan) {
      const status = r.stages[s.id]
      ok(states.includes(status) && (s.blocked ? status === 'BLOCKED' : status !== 'BLOCKED'), 'stage')
      for (const l of s.leaves) {
        const row = r.rows[i++]
        ok(object(row) && row.stage === s.id && row.journey === s.journey && row.required === s.required &&
          row.coverage === l.coverage && row.name === l.name && states.includes(row.status) &&
          (status !== 'FAIL' ? row.status === status : row.status !== 'BLOCKED') &&
          (row.status === 'PASS' ? Number.isFinite(row.durationMs) && row.durationMs >= 0 && row.reason === undefined
            : typeof row.reason === 'string' && row.reason.length > 0), 'row')
      }
      if (status === 'PASS') ok(s.depends.every(id => r.stages[id] === 'PASS'), 'dependency')
    }
    const firstFailed = plan.find(s => r.stages[s.id] === 'FAIL')
    ok(firstFailed ? r.firstFailure?.stage === firstFailed.id && typeof r.firstFailure.reason === 'string' &&
      typeof r.stopped === 'string' : r.firstFailure === undefined, 'first-failure')
    const f = r.fixed
    const e = r.lastEpoch
    const closed = r.cleanup?.closed === true && r.cleanup.roundId === f.roundId &&
      r.cleanup.ownerId === f.ownerId && r.cleanup.runNonce === f.runNonce
    if (r.workloadStatus === 'pass') {
      ok(!firstFailed && !r.stopped && closed && plan.every(s => !s.required ||
        (s.support === 'EXACT_SELECTOR' && r.stages[s.id] === 'PASS')) && hex(e?.btc?.hash) && hex(e?.sats?.hash) &&
        e.btc.height >= f.btcAnchorHeight && e.sats.height >= f.satsAnchorHeight, 'pass-incomplete')
    } else if (r.workloadStatus === 'incomplete') {
      ok(!firstFailed && !r.stopped && closed && plan.some(s => s.required && r.stages[s.id] !== 'PASS'), 'incomplete')
    } else ok(firstFailed || r.stopped || !closed, 'fail-without-cause')
    return true
  } catch { return false }
}

// The original outer entry calls this only after waiting for its owned scope.
export function finalizeFullWalletShared(report, proof) {
  ok(object(report) && report.status === 'awaiting-owner-exit' && validFixed(report.fixed), 'report-not-awaiting-owner')
  if (!verifyFullWalletSharedShape(report)) {
    return { ...report, status: 'fail', ownerExited: false, finalizationIssue: 'summary-inventory-mismatch' }
  }
  const f = report.fixed
  const end = proof?.ownedDone
  let ownerExited = false
  try {
    ok(end?.sealed === true && end.started === true && end.error === null && end.signal === null &&
      end.exitCode === (report.workloadStatus === 'pass' ? 0 : 1) && proof.interrupted === false &&
      proof.roundId === f.roundId && proof.ownerId === f.ownerId && proof.runNonce === f.runNonce &&
      proof.expected?.hostId === f.hostId && proof.expected.sourceHash === f.sourceHash &&
      proof.expected.artifactHash === f.artifactHash && proof.expected.evidenceRoot === f.evidenceRoot &&
      proof.expected.runNonce === f.runNonce &&
      report.cleanup?.closed === true && Number.isFinite(proof.startedMs),
      'original-owned-finalization-unverified')
    // The outer entry reads its sealed, matching current summary; the callback
    // extracts the nested shared field because the legacy outer report wraps it.
    const file = join(f.evidenceRoot, 'summary.json')
    privateDir(f.evidenceRoot)
    const summary = JSON.parse(privateLog(file, f.evidenceRoot, proof.startedMs, new Set()))
    const outerStatus = report.workloadStatus === 'incomplete' ? 'blocked' : report.workloadStatus
    ok(summary.runDir === f.evidenceRoot && summary.status === 'awaiting-owner-exit' &&
      summary.workloadStatus === outerStatus && digest(summary.fullWalletShared) === digest(report),
      'shared-summary-mismatch')
    ownerExited = true
  } catch { /* "fail" is the only final state without sealed evidence. */ }
  return { ...report, status: ownerExited ? report.workloadStatus : 'fail', ownerExited,
    ...(ownerExited ? {} : { finalizationIssue: 'owner-exit-or-summary-unverified' }) }
}

#!/usr/bin/env node
import assert from 'node:assert/strict'
import { spawn, spawnSync } from 'node:child_process'
import { createHash, randomUUID } from 'node:crypto'
import { chmodSync, closeSync, existsSync, mkdtempSync, openSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { createServer, isIP } from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, isAbsolute, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { performance } from 'node:perf_hooks'
import { startLocalRealRegtest, checkLocalRealDependencies, regtestCorePubKey } from './local-real-regtest.mjs'

const scriptDir = dirname(fileURLToPath(import.meta.url))
export const pwaRoot = resolve(scriptDir, '../..')
export const workspaceRoot = resolve(pwaRoot, '../..')

const fixedAccountUsageTests = ['TestSDKPWARealRegtestFixedAccountManagementBrowser']
const forceCloseCSVCase = 'TestSDKPWARealRegtestForceCloseCSVBrowser'
const rgbCrossLayer = 'TestSDKPWARealRegtestRGBCrossLayerBrowser'
const rgbExpand = 'TestSDKPWARealRegtestRGBExpand'
const guardianCase = 'TestSDKPWARealRegtestGuardianRecoveryBrowser'
const miningCase = 'TestSDKPWARealRegtestMiningBrowser'
const rgbFullCase = 'TestSDKPWARealRegtestRGBBrowser'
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
  ] },
  { id: 'rgb11-offline-display', cases: [rgbOfflineBalanceCase] },
  { id: 'satoshinet-and-btc-channel', cases: [
    'TestSDKPWARealRegtestSatoshiNetPlainSendBrowser', ...channelCases, forceCloseCSVCase,
  ] },
  { id: 'pos-v2', cases: [v2SpliceCase] },
  { id: 'rgb11-cross-layer', cases: [rgbCrossLayer, rgbExpand] },
  { id: 'btc-mining', cases: [miningCase] },
  { id: 'guardian-2of3', cases: [guardianCase], blockedReason: 'Guardian 2-of-3 is disabled in the SDK and PWA' },
]
const pwaTests = pwaGroups.flatMap(group => group.cases)
const separatePwaTests = [forceCloseCSVCase, rgbCrossLayer, rgbExpand, rgbOfflineBalanceCase, guardianCase, ...fixedAccountUsageTests]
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

function goStage(id, repo, packageName, tests, timeout) {
  return {
    id, repo, cwd: resolve(workspaceRoot, repo), packageName, tests, timeout,
    timeoutMs: Number.parseInt(timeout, 10) * (timeout.endsWith('m') ? 60_000 : 1000),
    requires: repo === 'sat20wallet/sdk' ? sdkRequiredEnv : [],
  }
}

export function buildCommand(stage, env = process.env) {
  const tags = []
  if (stage.tests.some(name => name.endsWith('Browser') || name === rgbExpand)) {
    const guardian = stage.tests.includes(guardianCase)
    tags.push(guardian ? '-tags=pwa,guardian' : '-tags=pwa')
  }
  return [env.GO || 'go', 'test', ...tags, ...goFlags, `-timeout=${stage.timeout}`,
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
const activation = 'TestSDKPWARealRegtestChannelActivationBrowser'
const accountPreparation = 'TestSDKPWARealRegtestFreshAccountPreparation'
const sdkWasmCase = stageCatalog[3].tests[0]

export function shouldStopBatchAfterGroup(result) {
  if (result?.error || result?.cleanupError) return true
  return Array.isArray(result?.executed) && result.executed.some(event =>
    event.status === 'fail' && [readiness, accountPreparation, assetPreparation].includes(event.test))
}
const dependentJourneys = [
  [runeSendCase, runeReturnCase],
  channelCases,
  [openingCase, spliceCase, forceCloseCSVCase],
  [openingCase, activation, 'TestSDKPWARealRegtestV2AssetPreparation', v2SpliceCase],
  [openingCase, rgbCrossLayer],
  [openingCase, rgbExpand],
  [openingCase, sdkWasmCase],
]

export function buildGroups(stages, { reuseCore = true } = {}) {
  const selected = stages.flatMap(stage => stage.tests)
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
      steps: tests.map(test => {
        // The cross-layer gate validates a fresh pair in each Go process.
        const testNames = freshCore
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
  if (ids === null) return [...catalog]
  assert.ok(ids.length > 0, '--only needs at least one exact stage ID')
  assert.equal(new Set(ids).size, ids.length, '--only cannot repeat a stage ID')
  const byId = new Map(catalog.map(stage => [stage.id, stage]))
  for (const id of ids) assert.ok(byId.has(id), `unknown stage ID: ${id}`)
  return catalog.filter(stage => ids.includes(stage.id))
}

export function configureStages(stages, env) {
  for (const key of ['SAT20_REAL_SATOSHINET_ATTACH', 'SAT20_REAL_RECOVERY_FIXTURES',
    'SAT20_REAL_SDK_WALLET_DIR', 'SAT20_REAL_PWA_EXISTING_URL', 'SAT20_REAL_REGTEST_RUNTIME',
    'SAT20_REAL_L1_INDEXER', 'SAT20_REAL_ESPLORA', 'SAT20_REAL_BITCOIN_DATADIR',
    coreBundleEnv, coreOutputEnv]) {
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
    if (arg === '--env-file') {
      assert.ok(!flags.has(arg), '--env-file may be provided once')
      flags.add(arg)
      assert.ok(argv[i + 1] && !argv[i + 1].startsWith('--'), '--env-file requires a path')
      options.envFile = argv[++i]
      continue
    }
    throw new Error(`unknown option: ${arg}`)
  }
  if (options.mode === 'help') return options
  options.stages = selectStages(options.only)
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
  } else {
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
    pwaService: env.SAT20_REAL_PWA_EXISTING_URL ? 'existing service; isolated browser context' : 'test-owned Vite',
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

export function spawnStage(stage, env, logPath, { command = buildCommand(stage, env), graceMs = 30_000, killGraceMs = 10_000 } = {}) {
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
    let cleanup
    let interrupted
    const ownedProcesses = () => {
      // Go tests, Node runners and Playwright inherit this per-stage marker,
      // including browsers that create a separate process group or get orphaned.
      // Inspect only this user's processes; never log commands or environments.
      const inspection = spawnSync('ps', ['eww', '-U', String(process.getuid()), '-o', 'pid=,pgid=,stat=,command='], {
        encoding: 'utf8', timeout: 5000, maxBuffer: 64 * 1024 * 1024,
      })
      if (inspection.error || inspection.status !== 0) throw new Error('Unable to inspect stage-owned processes')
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
      try { await stopTree() }
      catch (error) {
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
      resolvePromise({ ...result, durationMs: Math.round(performance.now() - started) })
    }
    try {
      child = spawn(command[0], command.slice(1), {
        cwd: stage.cwd, env: { ...env, [ownershipKey]: ownership }, stdio: ['ignore', logFD, logFD], detached: grouped,
      })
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
    'External services, SSH forwards, retained wallets and recovery files are rejected. Only immutable binaries and public test vectors are reused.',
    `Stages: ${stageCatalog.map(stage => stage.id).join(', ')}`,
    'The browser runner defaults to SAT20_PWA_E2E_PORT=5189. Standalone PWA commands keep their existing 5179 default.',
  ].join('\n')
}

async function runGoStep(step, env, log) {
  const execution = await spawnStage(step, env, log)
  const output = readFileSync(log, 'utf8')
  const tests = summarizeGoJSON(output, step.tests)
  const passed = execution.exitCode === 0 && !execution.timedOut &&
    tests.failed.length === 0 && tests.skipped.length === 0 && tests.missing.length === 0
  return { test: step.id, purpose: step.purpose, status: passed ? 'pass' : 'fail',
    ...execution, tests, ...summarizeGoPhases(output), log }
}

async function main(argv) {
  const batchStarted = performance.now()
  const options = parseArguments(argv)
  if (options.mode === 'help') {
    process.stdout.write(`${helpText()}\n`)
    return 0
  }
  const env = effectiveEnv(options.envFile)
  const configured = configureStages(options.stages, env)
  const stages = selectTests(configured, options.tests)
  const groups = buildGroups(stages, options)
  const coreBuild = groups.some(group => group.reuseCore)
    ? { ...goStage('pwa-core-build', 'sat20wallet/sdk', './e2e', [artifactFingerprintGuard], '60m'),
      purpose: 'artifact', requires: [] }
    : null
  const port = parsePort(env.SAT20_PWA_E2E_PORT)
  env.SAT20_PWA_E2E_PORT = String(port)
  sdkNodePorts(env) // Validate the same base as the Go runner, including --check.
  if (options.mode === 'plan') {
    process.stdout.write(`${JSON.stringify({ mode: 'plan', coreBuild, groups, sharedHistoricalState: false }, null, 2)}\n`)
    return 0
  }
  const dependencies = options.mode === 'check' || groups.some(group => !group.blockedReason)
    ? await checkLocalRealDependencies({ env, workspaceRoot })
    : null
  if (options.mode === 'check') {
    process.stdout.write(`${JSON.stringify({ mode: 'check', dependencies, groups: groups.map(g => g.id) })}\n`)
    return 0
  }
  const runDir = mkdtempSync(resolve(tmpdir(), 'sat20-workspace-e2e-'))
  chmodSync(runDir, 0o700)
  const coreDir = resolve(runDir, 'pwa-core')
  const reportPath = resolve(runDir, 'summary.json')
  const report = { mode: 'local-real', runDir, dependencies, status: 'running', groups: [] }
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
      report.coreBuild = await runGoStep(coreBuild, buildEnv, resolve(runDir, 'pwa-core-build.jsonl'))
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
      let environment, groupEnv
      try {
        // Ordinary Lucky miners pay a 2-of-2 with their serving core.
        const minesBitcoin = group.selectedTests.includes(miningCase)
        environment = await startLocalRealRegtest({ directory, workspaceRoot, env,
          indexerPubKey: minesBitcoin ? regtestCorePubKey : undefined,
          artifactsDirectory: resolve(runDir, 'artifacts') })
        result.environment = environment.manifest
        groupEnv = { ...env, ...environment.env, SAT20_E2E_LOCAL_REAL: '1' }
        delete groupEnv.SAT20_REAL_RGB_CROSS_LAYER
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
          const log = resolve(directory, `${step.id}.jsonl`)
          process.stdout.write(`Running ${group.id}/${step.id}; full output saved.\n`)
          const execution = await runGoStep(step, groupEnv, log)
          result.executed.push(execution)
          save()
          if (execution.status !== 'pass') {
            result.status = 'fail'
            result.notRun.push(...group.steps.slice(index + 1).map(s => s.id))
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
        try { await environment?.close() }
        catch (error) { result.status = 'fail'; result.cleanupError = error.message }
        if (result.status === 'pass') {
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
    if (coreBuild) {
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
  save()
  process.stdout.write(`${JSON.stringify({ status: report.status, summary: reportPath })}\n`)
  return report.status === 'pass' ? 0 : 1
}

const invokedPath = process.argv[1] ? resolve(process.argv[1]) : ''
if (invokedPath && import.meta.url === pathToFileURL(invokedPath).href) {
  main(process.argv.slice(2)).then(code => { process.exitCode = code }).catch(error => {
    process.stderr.write(`workspace-e2e: ${error.message}\n`)
    process.exitCode = 1
  })
}

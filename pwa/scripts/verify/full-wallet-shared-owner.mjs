// Owned workspace adapter for two explicit Regtest smoke cases. This does not
// replace the default runner and cannot fall back to a fresh chain per case.
import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { createHash, randomBytes } from 'node:crypto'
import { createReadStream, closeSync, constants, fstatSync, lstatSync, mkdirSync, openSync,
  readFileSync, readSync, realpathSync, writeFileSync } from 'node:fs'
import { basename, isAbsolute, join, resolve, sep } from 'node:path'
import { planFullWalletShared, runFullWalletShared, sharedRuntimeHash } from './full-wallet-shared-e2e.mjs'

export const sharedSmokeCases = Object.freeze(['account', 'btc-send'])
export const sharedRuneStage = 'runes-etch-mint'
const sharedRuneCases = Object.freeze([...sharedSmokeCases, sharedRuneStage])
const runeNativeFile = 'pwa_runes_shared_test.go'
const runeTest = 'TestPWARegtestRuneOpenBrowser'

function smokeCases(includeRunes, runeOnly = false) {
  assert.equal(typeof includeRunes, 'boolean', 'Runes requires an explicit boolean scope selection')
  assert.ok(typeof runeOnly === 'boolean' && !(includeRunes && runeOnly), 'expected one exact unambiguous Rune scope')
  return runeOnly ? Object.freeze([sharedRuneStage]) : includeRunes ? sharedRuneCases : sharedSmokeCases
}
const nativeVersion = 1
const nativeSource = 'pwa_shared_smoke_test.go'
const bootTest = 'TestPWARegtestSharedSmokeBoot'
const prepTest = 'TestPWARegtestSharedSmokePrepare'
const requestKey = 'SAT20_REAL_PWA_SHARED_REQUEST'
const coreInput = 'core_build_inputs_sha256'
const hash = data => createHash('sha256').update(data).digest('hex')
const hex = val => typeof val === 'string' && /^[0-9a-f]{64}$/.test(val) && !/^0{64}$/.test(val)
const isBelow = (p, root) => typeof p === 'string' && p.startsWith(root + sep) && resolve(p) === p

export function sharedSmokeState(sdkRoot, { includeRunes = false, runeOnly = false } = {}) {
  smokeCases(includeRunes, runeOnly)
  const file = join(sdkRoot, 'e2e', nativeSource)
  const blocked = reason => ({ status: 'blocked', reason, source: nativeSource, interface: nativeVersion })
  let src, ui
  try {
    src = readFileSync(file, 'utf8')
    ui = readFileSync(join(sdkRoot, 'e2e', 'pwa_regtest_ui_test.go'), 'utf8')
  } catch { return blocked('missing-native-shared-smoke-owned-proof-v1') }
  if (!(src.length < 200000 && src.includes('const pwaSharedSmokeReceiptVersion = 1') &&
    src.includes(`func ${bootTest}(`) && src.includes(`func ${prepTest}(`) && src.includes(`"${requestKey}"`) &&
    ui.includes('const pwaSharedSmokeBrowserHooksV1 = true'))) return blocked('missing-native-shared-smoke-owned-proof-v1')
  if (includeRunes || runeOnly) {
    let runeNative
    try { runeNative = readFileSync(join(sdkRoot, 'e2e', runeNativeFile), 'utf8') } catch {
      return blocked('missing-native-shared-runes-owned-proof-v1')
    }
    if (!runeNative.includes('const pwaSharedRuneNativeV1 = true') ||
      !ui.includes('const pwaSharedRuneBrowserHookV1 = true') || !ui.includes(`func ${runeTest}(`)) {
      return blocked('missing-native-shared-runes-owned-proof-v1')
    }
  }
  return { status: 'available', source: nativeSource, interface: nativeVersion }
}

export function sharedSmokePlan(sdkRoot, { includeRunes = false, runeOnly = false } = {}) {
  const enabled = smokeCases(includeRunes, runeOnly)
  const native = sharedSmokeState(sdkRoot, { includeRunes, runeOnly })
  return { mode: 'pwa-shared-smoke', native, startTopology: false, tests:
    planFullWalletShared(enabled).filter(s => enabled.includes(s.id))
      .map(({ id, goTest, leaves }) => ({ id, goTest, browserLeaves: leaves.map(l => l.name),
        status: native.status === 'available' ? 'NOT_RUN' : 'BLOCKED' })),
    sharedTopology: { l1: 'one original owned Bitcoin Core/Indexer/Electrs', l2: 'one original durable Core/Bootstrap pair', posHeight: 1 },
    prerequisites: [bootTest, prepTest], purpose: runeOnly ? 'one exact Runes leaf; does not certify full PWA acceptance' : includeRunes
      ? 'original account and BTC smoke plus one Runes leaf; does not certify full PWA acceptance'
      : 'two-case smoke; does not certify full PWA acceptance' }
}

function nativeDir(path) {
  const st = lstatSync(path)
  assert.ok(isAbsolute(path) && realpathSync(path) === path && st.isDirectory() && st.uid === process.getuid() &&
    (st.mode & 0o777) === 0o700, 'expected an exact private owned 0700 directory')
}

function readProof(path, directory, started) {
  assert.ok(isBelow(path, directory) && realpathSync(path) === path, 'native evidence outside this operation')
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK)
  try {
    const info = fstatSync(fd)
    assert.ok(info.isFile() && info.nlink === 1 && (info.mode & 0o777) === 0o600 &&
      info.uid === process.getuid() && info.birthtimeMs >= started - 2 && info.mtimeMs >= started - 2 &&
      info.size > 0 && info.size <= 512 * 1024, 'native evidence is not a fresh owned file')
    const bytes = Buffer.alloc(info.size)
    for (let offset = 0; offset < bytes.length;) {
      const n = readSync(fd, bytes, offset, bytes.length - offset, offset)
      assert.ok(n > 0, 'truncated native evidence')
      offset += n
    }
    const end = fstatSync(fd)
    assert.ok(end.size === info.size && end.mtimeMs === info.mtimeMs && end.ctimeMs === info.ctimeMs && end.nlink === 1,
      'native evidence mutated while reading')
    return { data: JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(bytes)), sha: hash(bytes) }
  } finally { closeSync(fd) }
}

export function readSharedSmokeResult(dir, started) {
  nativeDir(dir)
  return readProof(join(dir, 'summary.json'), dir, started).data
}

function cli(env, ...args) {
  const result = spawnSync(env.SAT20_REAL_BITCOIN_CLI, [
    '-regtest', `-datadir=${env.SAT20_REAL_BITCOIN_DATADIR}`, `-rpcport=${env.SAT20_REAL_BITCOIN_RPC_PORT}`, ...args,
  ], { encoding: 'utf8', timeout: 15000, maxBuffer: 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'] })
  assert.ok(!result.error && result.status === 0 && result.signal === null, `owned Bitcoin Core RPC failed: ${args[0]}`)
  return result.stdout.trim()
}

function loopback(base) {
  const u = new URL(base)
  assert.ok(u.protocol === 'http:' && ['127.0.0.1', '[::1]'].includes(u.hostname) && u.port &&
    !u.username && !u.password && !u.search && !u.hash, 'expected owned loopback API')
  return u.href.replace(/\/$/, '')
}

async function getURL(base, path) {
  const cap = 64 * 1024
  const r = await fetch(loopback(base) + path, { redirect: 'error', signal: AbortSignal.timeout(10000) })
  assert.ok(r.status === 200 && r.body, 'owned API not ready')
  const reader = r.body.getReader()
  const chunks = []
  let size = 0
  let finished = false
  try {
    for (;;) {
      const { done, value } = await reader.read()
      if (done) { finished = true; break }
      size += value.byteLength
      assert.ok(size <= cap, 'owned API evidence too large')
      chunks.push(value)
    }
    assert.ok(size > 0, 'owned API evidence is empty')
    return new TextDecoder('utf-8', { fatal: true }).decode(Buffer.concat(chunks, size)).trim()
  } finally {
    if (!finished) await reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

const l1Script = /^(?:5120[0-9a-f]{64}|0020[0-9a-f]{64}|0014[0-9a-f]{40}|76a914[0-9a-f]{40}88ac|a914[0-9a-f]{40}87)$/
const l1Height = value => Number.isSafeInteger(value) && value > 0 && value <= 0x1fffffff

function btcSats(value) {
  const sats = typeof value === 'number' ? Math.round(value * 1e8) : NaN
  return Number.isSafeInteger(sats) && sats > 0 && sats <= 2100000000000000 && sats / 1e8 === value ? sats : null
}

function indexId(value) {
  if (typeof value === 'number') return Number.isSafeInteger(value) && value > 0 ? BigInt(value) : null
  return typeof value === 'string' && /^[1-9][0-9]{0,19}$/.test(value) ? BigInt(value) : null
}

async function liveL1Heads(env) {
  const [index, height, tip] = await Promise.all([
    getURL(env.SAT20_REAL_L1_INDEXER, '/bestheight'),
    getURL(env.SAT20_REAL_ESPLORA, '/blocks/tip/height'),
    getURL(env.SAT20_REAL_ESPLORA, '/blocks/tip/hash'),
  ])
  const indexed = JSON.parse(index)
  assert.ok(indexed?.code === 0 && l1Height(indexed.data?.height) &&
    /^[1-9][0-9]{0,8}$/.test(height) && l1Height(Number(height)) && hex(tip), 'ordinary live L1 tips invalid')
  return { indexHeight: indexed.data.height, electrsHeight: Number(height), electrsHash: tip }
}

function coreL1Tip(env) {
  const tip = JSON.parse(cli(env, 'getblockchaininfo'))
  assert.ok(tip.chain === 'regtest' && tip.initialblockdownload === false && l1Height(tip.blocks) &&
    hex(tip.bestblockhash), 'owned Bitcoin Core tip invalid')
  return { height: tip.blocks, hash: tip.bestblockhash }
}

function tipCoinbase(env, tip, aligned) {
  const block = JSON.parse(cli(env, 'getblock', tip.hash, '2'))
  assert.ok(hex(block.hash) && l1Height(block.height) && Number.isSafeInteger(block.confirmations),
    'Core tip block observation invalid')
  aligned(block.hash === tip.hash && block.height === tip.height && block.confirmations === 1)
  const coinbase = block.tx?.[0]
  assert.ok(hex(coinbase?.txid) && coinbase.vin?.length === 1 &&
    typeof coinbase.vin[0].coinbase === 'string' && /^[0-9a-f]+$/.test(coinbase.vin[0].coinbase) &&
    Array.isArray(coinbase.vout), 'missing canonical tip coinbase')
  const vout = coinbase.vout.findIndex((output, n) => output.n === n && n <= 0x3ffff &&
    btcSats(output.value) !== null && l1Script.test(output.scriptPubKey?.hex ?? ''))
  assert.ok(vout >= 0, 'tip coinbase has no positive standard output')
  const output = coinbase.vout[vout]
  return { txid: coinbase.txid, vout, outpoint: `${coinbase.txid}:${vout}`, sats: btcSats(output.value),
    script: output.scriptPubKey.hex }
}

async function sampleL1(environment, owner, prior, anchor, diagnostics, phase) {
  const sample = { phase, stage: 'owner', status: 'unknown', ownerProof: 'unknown' }
  const aligned = condition => {
    if (!condition) {
      sample.status = 'stale-or-mismatch'
      throw new Error('ordinary L1 readiness observations disagree')
    }
  }
  try {
    environment.checkLive()
    sample.ownerProof = 'confirmed'
    const { env, manifest } = environment
    sample.stage = 'core-tip'
    const tip = coreL1Tip(env)
    sample.coreHeight = tip.height

    sample.stage = 'live-indexer-electrs'
    const live = await liveL1Heads(env)
    sample.indexHeight = live.indexHeight
    sample.electrsHeight = live.electrsHeight
    aligned(live.indexHeight === tip.height && live.electrsHeight === tip.height && live.electrsHash === tip.hash)

    sample.stage = 'core-coinbase'
    const coin = tipCoinbase(env, tip, aligned)
    // Existence is enough for the witness. A fresh coinbase is not expected
    // to be mature, nor must it be eligible as a wallet input.
    const utxo = JSON.parse(cli(env, 'gettxout', coin.txid, String(coin.vout), 'false'))
    assert.ok(utxo && hex(utxo.bestblock) && utxo.coinbase === true &&
      Number.isSafeInteger(utxo.confirmations) && btcSats(utxo.value) !== null, 'Core tip coinbase observation invalid')
    aligned(utxo.bestblock === tip.hash && utxo.confirmations === 1 &&
      btcSats(utxo.value) === coin.sats && utxo.scriptPubKey?.hex === coin.script)

    sample.stage = 'canonical-ancestry'
    const fixed = anchor ?? manifest.initialMinedBlock
    assert.ok(l1Height(fixed?.height) && hex(fixed.hash) && fixed.height <= tip.height &&
      (!prior || (l1Height(prior.height) && hex(prior.hash) && prior.height <= tip.height)), 'L1 checkpoint coordinates invalid')
    if (!anchor) aligned(fixed.height === 1 && fixed.height === tip.height && fixed.hash === tip.hash)
    const canonical = cli(env, 'getblockhash', String(fixed.height))
    const priorHash = prior && cli(env, 'getblockhash', String(prior.height))
    assert.ok(hex(canonical) && (!prior || hex(priorHash)), 'Core ancestor observation invalid')
    aligned(canonical === fixed.hash && (!prior || priorHash === prior.hash))

    sample.stage = 'indexed-coinbase-electrs'
    const electrsHeightHash = height => getURL(env.SAT20_REAL_ESPLORA, `/block-height/${height}`)
    const nowAtHeight = electrsHeightHash(tip.height)
    const fixedAtHeight = fixed.height === tip.height ? nowAtHeight : electrsHeightHash(fixed.height)
    const priorAtHeight = !prior ? undefined : prior.height === tip.height ? nowAtHeight
      : prior.height === fixed.height ? fixedAtHeight : electrsHeightHash(prior.height)
    const [raw, sameHash, fixedHash, electrsPrior] = await Promise.all([
      getURL(env.SAT20_REAL_L1_INDEXER, `/v3/utxo/info/${coin.outpoint}`), nowAtHeight, fixedAtHeight, priorAtHeight,
    ])
    const indexed = JSON.parse(raw)
    const row = indexed?.data
    assert.ok(indexed?.code === 0 && row && typeof row.Outpoint === 'string' &&
      Number.isSafeInteger(row.Value) && typeof row.PkScript === 'string' && hex(sameHash) && hex(fixedHash) &&
      (!prior || hex(electrsPrior)), 'ordinary indexed coinbase observation invalid')
    const id = (BigInt(tip.height) << 35n) | BigInt(coin.vout)
    aligned(indexId(row.UtxoId) === id && row.Outpoint === coin.outpoint && row.Value === coin.sats &&
      row.PkScript === Buffer.from(coin.script, 'hex').toString('base64') &&
      sameHash === tip.hash && fixedHash === fixed.hash && (!prior || electrsPrior === prior.hash))

    sample.stage = 'tip-fence'
    const after = await liveL1Heads(env)
    const coreAfter = coreL1Tip(env)
    aligned(after.indexHeight === tip.height && after.electrsHeight === tip.height &&
      after.electrsHash === tip.hash && coreAfter.height === tip.height && coreAfter.hash === tip.hash)
    const mempool = JSON.parse(cli(env, 'getmempoolinfo'))
    assert.ok(Number.isSafeInteger(mempool.size) && mempool.size >= 0, 'owned Bitcoin Core mempool evidence invalid')

    sample.stage = 'owner-fence'
    const l1 = ['bitcoind', 'indexer', 'electrs'].map((role, i) => {
      const child = manifest.processes[i]
      assert.ok(manifest.processes.length === 3 && Number.isInteger(child?.pid) && child.pid > 0 && child.startedAt &&
        !child.endedAt, 'existing owner did not attest the L1 process')
      return hash(JSON.stringify([owner, role, child.pid, child.startedAt, manifest.runDirectory]))
    })
    environment.checkLive()
    sample.stage = 'complete'
    sample.status = 'confirmed'
    sample.evidenceClass = 'live-indexed-coinbase'
    return {
      btc: { ...tip, anchor: fixed.hash, anchorHeight: fixed.height, ...(prior ? { priorHash } : {}) },
      pending: mempool.size,
      services: {
        bitcoind: { ownedProcess: l1[0], tip: tip.hash },
        // Historical proof-field name: this is a validated sample of the
        // ordinary live index at the canonical tip. The hash comes from
        // the joint Core/Electrs proof, not from Indexer or a persisted SP anchor.
        indexer: { ownedProcess: l1[1], upstream: l1[0], tipProof: 'live-indexed-coinbase',
          baseAnchor: { ...tip, canonicalHash: sameHash } },
        electrs: { ownedProcess: l1[2], upstream: l1[0], tip: live.electrsHash },
      },
    }
  } catch {
    try { environment.checkLive(); sample.ownerProof = 'confirmed' } catch { sample.ownerProof = 'unknown' }
    diagnostics.firstFailure ??= { ...sample }
    throw new Error('ordinary owned L1 readiness not verified')
  } finally {
    diagnostics.latest = sample
  }
}

async function fileHash(path) {
  const sha = createHash('sha256')
  for await (const bytes of createReadStream(path)) sha.update(bytes)
  return sha.digest('hex')
}

function gitFiles(worktree, ...scope) {
  const r = spawnSync('git', ['-C', worktree, 'ls-files', '-z', '--cached', '--others', '--exclude-standard', '--', ...scope],
    { encoding: 'utf8', timeout: 15000, maxBuffer: 2 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'] })
  assert.ok(!r.error && r.status === 0 && r.signal === null, 'cannot bind current PWA/test inputs')
  return [...new Set(r.stdout.split('\0').filter(Boolean))].sort()
}

export async function sharedSmokeInputs(core, walletRoot) {
  const manifestPath = join(core, 'manifest.json')
  const raw = readFileSync(manifestPath)
  const bundle = JSON.parse(raw)
  assert.ok(bundle.goos === 'linux' && hex(bundle[coreInput]) && Object.keys(bundle.files ?? {}).length === 2,
    'original verified core artifact pair unavailable')
  const stats = []
  for (const [name, want] of Object.entries(bundle.files).sort()) {
    const path = join(core, name)
    assert.ok(basename(name) === name && name !== 'manifest.json' && isBelow(path, core) && realpathSync(path) === path &&
      hex(want) && await fileHash(path) === want, 'core artifact fingerprint mismatch')
    stats.push(path)
  }
  const src = createHash('sha256').update(bundle[coreInput])
  const paths = gitFiles(walletRoot, 'pwa', 'sdk/e2e').filter(name => !/\/node_modules\//.test(name))
  assert.ok(paths.length > 0, 'source selection empty')
  for (const name of paths) {
    const path = resolve(walletRoot, name)
    assert.ok(isBelow(path, walletRoot), 'source path escapes original worktree')
    let info
    try { info = lstatSync(path) } catch (err) {
      if (err.code !== 'ENOENT') throw err
      src.update(JSON.stringify([name, 'missing']))
      continue
    }
    assert.ok(info.isFile() && info.size <= 64 * 1024 * 1024, 'unexpected source file kind/size')
    src.update(JSON.stringify([name, await fileHash(path)]))
  }
  return { sourceHash: src.digest('hex'), artifactHash: hash(raw), artifacts: [manifestPath, ...stats] }
}

function sealedGo(record, exact) {
  const exit = record?.processExit
  return exit?.childStarted === true && exit.state === 'exited' && exit.signal === null && record.timedOut === false &&
    record.error == null && record.exitCode === exit.exitCode && exit.descendantCleanup === 'confirmed' &&
    exit.inspectionFailure == null && record.tests?.expected === 1 &&
    (record.status === 'pass' ? record.exitCode === 0 && record.tests.passed?.[0] === exact
      : record.status === 'fail' && record.exitCode === 1 && record.tests.failed?.includes(exact))
}

function optionsFor(mode, stage) {
  if (mode === 'boot') return { test: bootTest, id: 'shared-smoke-boot' }
  if (mode === 'prepare') return { test: prepTest, id: 'shared-smoke-prepare' }
  return { test: stage.goTest, id: stage.id }
}

/**
 * Handshake v1: this adapter creates private request.json before each naturally
 * owned Go invocation. Go creates a fresh native-final.json under its request
 * directory, tied to this exact header (no wallet secrets in either file).
 * Go work happens only after independently checking prior sealed epoch and
 * original L1 service endpoints; no opening a different chain or output fixture.
 * An early per-test browser-admission.json and the standard Go private JSON log
 * pointer must identify the same nonce directory's actual 0600 browser output.
 * See requestFor below for exact native record shape.
 */
export async function runSharedSmoke(opts) {
  const { env, ownedRunDir, workspaceRoot, walletRoot, linuxOwner, startLocal, runBuild, beforeNative, runNative, runNonce,
    includeRunes = false, runeOnly = false } = opts
  const enabled = smokeCases(includeRunes, runeOnly)
  const sdkRoot = join(walletRoot, 'sdk')
  const plan = sharedSmokePlan(sdkRoot, { includeRunes, runeOnly })
  if (plan.native.status !== 'available') return { ...plan, status: 'blocked', closeConfirmed: false }
  assert.ok(process.platform === 'linux' && ownedRunDir.startsWith('/data1/') && linuxOwner,
    'shared smoke must use existing Linux owner on 103 and /data1')
  nativeDir(ownedRunDir)
  assert.ok(hex(runNonce) && typeof beforeNative === 'function', 'missing original Linux owner admission')
  const roundId = `smoke-${runNonce.slice(0, 16)}`
  const ownerId = `owned-${runNonce.slice(16, 32)}`
  const coreDir = join(ownedRunDir, 'pwa-core')
  const build = await runBuild(coreDir)
  assert.ok(sealedGo(build, 'TestSDKPWARealRegtestArtifactFingerprintGuard') && build.status === 'pass',
    'original verified Core build did not pass')
  const baseline = await sharedSmokeInputs(coreDir, walletRoot)
  const artifactFence = () => baseline.artifacts.map(path => {
    const f = lstatSync(path)
    assert.ok(f.isFile() && !f.isSymbolicLink(), 'Core artifact changed kind')
    return [f.ino, f.size, f.mtimeMs, f.ctimeMs]
  })
  const artifactStats = JSON.stringify(artifactFence())
  const expected = { ...baseline, hostId: '103', runNonce, evidenceRoot: ownedRunDir }
  delete expected.artifacts
  const identity = { hostId: expected.hostId, sourceHash: expected.sourceHash, artifactHash: expected.artifactHash,
    runNonce, roundId, ownerId }
  let environment, latest, anchor, closing = false
  const l1Readiness = { latest: { phase: 'not-run', stage: 'not-run', status: 'unknown', ownerProof: 'unknown' } }
  const perJourney = new Map()
  async function requestFor(mode, stage, prior, actor, scope) {
    linuxOwner.check()
    environment.checkLive()
    assert.equal(JSON.stringify(artifactFence()), artifactStats, 'Core artifact file changed')
    const exe = optionsFor(mode, stage)
    const nonce = scope?.nonce ?? randomBytes(16).toString('hex')
    const dir = scope?.path ?? join(ownedRunDir, `${exe.id}-${nonce}`)
    assert.ok(isBelow(dir, ownedRunDir), 'shared test escaped owned scope')
    const started = scope?.startedMs ?? Date.now()
    mkdirSync(dir, { mode: 0o700 })
    nativeDir(dir)
    const header = { version: nativeVersion, ...identity, mode, stageId: stage?.id ?? 'initial', stepNonce: nonce, goTest: exe.test }
    const path = join(dir, 'request.json')
    // Native final record echoes header exactly and supplies:
    // sats (height/hash/ancestor/criticalIndexed), services (core/bootstrap proof
    // using the immutable handshake), pendingSats, lifecycle, and actor if applicable.
    // Actor contains the current round-owned wallet scopes and initial funding,
    // not plaintext keys. For case, native sealed exit is mandatory even on failure.
    const requested = { header, prior, activationHeight: 1, runtime: environment.env.SAT20_REAL_REGTEST_RUNTIME,
      evidenceDir: dir, browserLogGroup: mode === 'case' ? stage.group : undefined,
      journey: stage?.journey, actor, baseline: latest ? { runtime: latest.runtime, satsAnchorHash: latest.sats.anchor,
        satsAnchorHeight: latest.sats.anchorHeight, l2: Object.fromEntries(['core', 'bootstrap'].map(role =>
          [role, { durableScope: latest.services[role].durableScope, configHash: latest.services[role].configHash,
            roleIdentity: latest.services[role].roleIdentity }])) } : undefined }
    writeFileSync(path, JSON.stringify(requested), { mode: 0o600, flag: 'wx' })
    const cleanEnv = { ...env, ...environment.env, SAT20_E2E_LOCAL_REAL: '1', SAT20_PWA_POS_V2_FROM_FIRST: '1',
      SAT20WALLET_E2E_ARTIFACTS: coreDir, SATOSHINET_RPCTEST_POS_V2_HEIGHT: '1', ...stage?.env, [requestKey]: path }
    for (const key of ['SAT20_REAL_SATOSHINET_ATTACH', 'SAT20_REAL_PWA_EXISTING_URL', 'SAT20_REAL_PWA_CORE_BUNDLE',
      'SAT20_REAL_RGB_CROSS_LAYER', 'SAT20_REAL_RGB_REORG', 'SAT20_PWA_DARWIN_RGB_OWNER', 'SAT20_PWA_IAB_REGTEST']) delete cleanEnv[key]
    // This is the same non-invasive SDK/port preflight as the existing
    // workspace test. Repeat for boot, actor preparation, and each case.
    await beforeNative(cleanEnv)
    linuxOwner.check()
    environment.checkLive()
    const step = await runNative(exe.test, cleanEnv, join(dir, 'go.jsonl'))
    const unsafe = () => {
      let browserAdmissionHash
      if (mode === 'case') {
        try { browserAdmissionHash = readProof(join(dir, 'browser-admission.json'), dir, started).sha } catch {}
      }
      return { ...identity, stageId: stage?.id, stepNonce: nonce, actorId: actor?.actorId,
        actorStoreScope: actor?.storeScope, step, browserAdmissionHash, appliedEnv: stage?.env }
    }
    if (!sealedGo(step, exe.test)) return unsafe()
    let envelope
    try { envelope = readProof(join(dir, 'native-final.json'), dir, started).data }
    catch (err) { if (mode === 'case') return unsafe(); throw err }
    assert.ok(envelope.version === nativeVersion && Object.keys(header).every(key => envelope[key] === header[key]) &&
      envelope.activationHeight === 1 && envelope.runtime === environment.env.SAT20_REAL_REGTEST_RUNTIME,
      'native receipt not from this shared stage')
    if (mode !== 'case') assert.ok(step.status === 'pass', 'native preparation failed')
    assert.ok(envelope.lifecycle?.roundId === roundId && envelope.lifecycle.ownerId === ownerId &&
      envelope.lifecycle.stepNonce === nonce && envelope.lifecycle.stageId === header.stageId &&
      envelope.lifecycle.stageResources === 'confirmed', 'native cleanup not attested')
    const pair = envelope.services
    assert.deepEqual(Object.keys(pair ?? {}).sort(), ['bootstrap', 'core'], 'native receipt attempted to override L1 evidence')
    for (const role of ['core', 'bootstrap']) {
      const native = envelope.lifecycle.native?.[role]
      assert.ok(native?.ownerId === ownerId && native.roundId === roundId && native.stepNonce === nonce &&
        native.role === role && native.started === true && native.sealed === true && native.error === null &&
        native.signal === null && native.exitCode === 0 && hex(native.processIdentity) &&
        native.roleIdentity === pair[role]?.roleIdentity && native.durableScope === pair[role]?.durableScope &&
        native.configHash === pair[role]?.configHash, 'native role or clean exit did not match')
    }
    assert.notEqual(envelope.lifecycle.native.core.processIdentity, envelope.lifecycle.native.bootstrap.processIdentity)
    latest = envelope
    if (stage && envelope.actor) perJourney.set(stage.journey, envelope.actor)
    return { ...identity, stageId: header.stageId, stepNonce: nonce, actorId: actor?.actorId,
      actorStoreScope: actor?.storeScope, step, appliedEnv: stage?.env, lifecycle: envelope.lifecycle }
  }
  const summary = await runFullWalletShared({
    enabled, expected,
    async startRound() {
      try {
        environment = await startLocal({ directory: join(ownedRunDir, 'regtest'), workspaceRoot, env, linuxOwner,
          artifactsDirectory: join(ownedRunDir, 'artifacts') })
        const first = await sampleL1(environment, ownerId, undefined, undefined, l1Readiness, 'round-start')
        const prep = await requestFor('boot')
        assert.ok(prep.step && latest && hex(latest.sats?.anchor) && Number.isSafeInteger(latest.sats.anchorHeight),
          'single original H1 SatoshiNet boot was not attested')
        anchor = { height: first.btc.anchorHeight, hash: first.btc.anchor }
        return { ...identity, evidenceRoot: ownedRunDir, btcAnchor: anchor.hash, btcAnchorHeight: anchor.height,
          satsAnchor: latest.sats.anchor, satsAnchorHeight: latest.sats.anchorHeight,
          runtimeHash: sharedRuntimeHash({ ...first.services, ...latest.services }),
          async close() {
            assert.ok(!closing, 'duplicate shared round close')
            closing = true
            await environment.close()
            return { closed: true, roundId, ownerId, runNonce }
          } }
      } catch (error) {
        if (environment && !closing) { closing = true; await environment.close() }
        throw error
      }
    },
    async validateEpoch({ prior, phase }) {
      assert.ok(latest && anchor && !closing, 'no valid sealed native epoch')
      const current = await sampleL1(environment, ownerId, prior?.btc, anchor, l1Readiness, phase)
      const sats = { ...latest.sats }
      // If no native stage occurred in between, reuse the exact already sealed
      // same-height observation. For an advance use native GetBlockHash(prior.height).
      if (prior?.sats.height === sats.height) sats.priorHash = sats.hash
      return { ...identity, ownerVerified: true, network: 'regtest', activationHeight: 1,
        btc: current.btc, sats, pending: { btc: current.pending, sats: latest.pendingSats },
        services: { ...current.services, ...latest.services } }
    },
    async prepareJourney({ stage, prior }) {
      const prep = await requestFor('prepare', stage, prior)
      const actor = perJourney.get(stage.journey)
      assert.ok(sealedGo(prep.step, prepTest) && prep.step.status === 'pass' && actor?.journey === stage.journey,
        'journey preparation failed')
      return actor
    },
    async validateActors({ stage }) {
      const actor = perJourney.get(stage.journey)
      assert.ok(actor, 'no fresh scoped actor evidence from native proof')
      return actor
    },
    async runStep({ stage, actors, actorProof, prior, stepScope }) {
      return requestFor('case', stage, prior, { ...actors, storeScope: actorProof.storeScope,
        storeSnapshot: actorProof.storeSnapshot, originalFunding: actorProof.originalFunding }, stepScope)
    },
  })
  summary.l1Readiness = l1Readiness
  try {
    const finalInputs = await sharedSmokeInputs(coreDir, walletRoot)
    assert.equal(finalInputs.sourceHash, expected.sourceHash)
    assert.equal(finalInputs.artifactHash, expected.artifactHash)
  } catch {
    // Keep the exact attempted verdicts and original browser failure, but a
    // changed source or artifact can never be certified by the outer owner.
    summary.workloadStatus = 'fail'
    summary.stopped ??= 'source-or-artifact-changed-after-run'
  }
  return { ...plan, status: summary.workloadStatus === 'fail' ? 'fail' : 'blocked',
    closeConfirmed: summary.cleanup?.closed === true, native: plan.native, fullWalletShared: summary,
    smoke: Object.fromEntries(enabled.map(id => [id, summary.stages[id]])) }
}

import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { chmodSync, closeSync, lstatSync, mkdirSync, mkdtempSync, openSync, readdirSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs'
import { dirname, isAbsolute, join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { promisify } from 'node:util'
import { address, crypto, networks, Transaction } from 'bitcoinjs-lib'

const run = promisify(execFile)
const binaryPins = Object.freeze({
  darwin: '3a11f41254edbfba42ed352fb88b3ed615c5338c751074b9dbad2839e1b13d40',
  linux: '23ae9fe714e25eeaf4317553075240ff2c7dd25b219e6dce23332cdba913ebe8',
})
const binaryPin = binaryPins[process.platform]
const schemaPin = 'bd2c21d76ba225095b8f3e1ee8785a540a6d9cace77977439c7fbef00dee21e4'
const niaSchema = 'rgb:sch:RWhwUfTMpuP2Zfx1~j4nswCANGeJrYOqDcKelaMV4zU#remote-digital-pegasus'
const fixtureName = 'rgb-official-invoice.json'
export const officialReturnFixture = 'rgb-official-invoice-return.json'
const walletName = 'invoice'
const psbtLimit = 4 * 1024 * 1024
const fee = 400
const carrier = 2000
const hexID = /^[0-9a-f]{64}$/
const sha256 = data => createHash('sha256').update(data).digest('hex')
class OfficialSignerBlocked extends Error {
  name = 'OfficialSignerBlocked'
}

function readPrivateJSON(path) {
  const info = lstatSync(path)
  assert.ok(info.isFile() && (info.mode & 0o777) === 0o600, 'requires a private regular JSON file (0600)')
  return JSON.parse(readFileSync(path, 'utf8'))
}

export function readOfficialConfig(path) {
  assert.ok(path, 'the official RGB invoice stage requires --rgb-interop-config')
  try {
    const { cli, schema } = readPrivateJSON(path)
    assert.ok(isAbsolute(cli) && isAbsolute(schema))
    const cliInfo = lstatSync(cli)
    assert.ok(cliInfo.isFile() && (cliInfo.mode & 0o111) !== 0 && sha256(readFileSync(cli)) === binaryPin)
    assert.ok(lstatSync(schema).isFile() && sha256(readFileSync(schema)) === schemaPin)
    return { cli, schema }
  } catch {
    throw new Error('requires private JSON with absolute cli and schema paths matching the pinned RGB 0.11.2-rc.2 binary and NIA schema')
  }
}

function loopback(value) {
  const url = new URL(value)
  assert.ok(url.protocol === 'http:' && url.hostname === '127.0.0.1' && url.port &&
    !url.username && !url.password && !url.search && !url.hash, 'requires runner-owned loopback HTTP')
  return url
}

export function coreRPC(manifest, wallet) {
  assert.ok(manifest.mode === 'local-real-regtest' && manifest.network === 'regtest' &&
    manifest.remoteServices === false && manifest.fakeL1 === false, 'requires owned real Regtest')
  const url = loopback(`http://${manifest.endpoints.coreRPC}`)
  if (wallet) url.pathname = `/wallet/${encodeURIComponent(wallet)}`
  const authorization = `Basic ${Buffer.from(readFileSync(manifest.paths.coreCookie, 'utf8').trim()).toString('base64')}`
  return async (method, params = []) => {
    const result = await fetch(url, {
      method: 'POST', redirect: 'error', signal: AbortSignal.timeout(20_000),
      headers: { authorization, 'content-type': 'application/json' },
      body: JSON.stringify({ jsonrpc: '1.0', id: 'official-invoice', method, params }),
    }).then(response => response.json()).catch(() => null)
    assert.ok(result && !result.error && Object.hasOwn(result, 'result'), `owned Core ${method} failed`)
    return result.result
  }
}

async function esploraRead(manifest, path, json = false) {
  const base = loopback(manifest.endpoints.esplora).href.replace(/\/$/, '')
  const response = await fetch(`${base}/${path}`, { redirect: 'error', signal: AbortSignal.timeout(10_000) })
  if (response.status === 404) return null
  assert.ok(response.ok, 'owned Esplora request failed')
  return json ? response.json() : (await response.text()).trim()
}

async function waitObserved(observe, description) {
  const until = Date.now() + 120_000
  while (Date.now() < until) {
    if (await observe()) return
    await delay(250)
  }
  throw new Error(description)
}

async function runCLI(config, manifest, directory, args, wallet = true) {
  const options = ['--network', 'regtest', '--no-network-prefix', '--data-dir', directory,
    '--esplora=' + loopback(manifest.endpoints.esplora).href.replace(/\/$/, '')]
  if (wallet) options.push('--wallet', walletName)
  const owner = process.env.SAT20_WORKSPACE_E2E_STAGE
  const result = await run(config.cli, [...options, ...args], {
    cwd: directory, env: owner ? { SAT20_WORKSPACE_E2E_STAGE: owner } : {},
    timeout: 120_000, killSignal: 'SIGKILL', maxBuffer: 1024 * 1024,
  }).catch(() => null)
  assert.ok(result, `official RGB CLI ${args[0] === '--sync' ? args[1] : args[0]} failed`)
  privatize(directory)
  return result
}

export function scriptAt(addr) {
  return address.toOutputScript(addr, networks.regtest)
}

function privatize(path) {
  const info = lstatSync(path)
  assert.ok(info.isDirectory() || info.isFile(), 'signer storage must be regular private files')
  chmodSync(path, info.isDirectory() ? 0o700 : 0o600)
  if (info.isDirectory()) for (const name of readdirSync(path)) privatize(join(path, name))
}

export function startOfficialInvoiceSigner(manifest, config, registerCleanup) {
  return startInvoiceSigner(manifest, config, registerCleanup, fixtureName)
}

export function startOfficialReturnSigner(manifest, config, registerCleanup) {
  return startInvoiceSigner(manifest, config, registerCleanup, officialReturnFixture)
}

async function startInvoiceSigner(manifest, config, registerCleanup, fixture) {
  const rpc = coreRPC(manifest)
  const cores = manifest.processes.filter(entry => entry.command[0] === manifest.binaries.bitcoind &&
    entry.cwd === manifest.paths.bitcoinData && Number.isInteger(entry.pid) && entry.pid > 0)
  assert.equal(cores.length, 1, 'requires exactly one owned Regtest Core process')
  const [core] = cores
  try {
    const tip = await rpc('getblockchaininfo')
    assert.ok(tip.chain === 'regtest' && tip.blocks > 0 && hexID.test(tip.bestblockhash), 'requires a non-genesis Regtest tip')
    await waitObserved(async () => await esploraRead(manifest, `block-height/${tip.blocks}`) === tip.bestblockhash,
      'Core and Esplora did not report the same Regtest block')
  } catch (error) { throw new OfficialSignerBlocked(error.message) }

  const root = mkdtempSync(join(realpathSync(manifest.paths.runtime), 'official-invoice-'))
  const signer = join(root, 'signer')
  const directory = join(root, 'cli')
  const handoff = join(manifest.paths.runtime, fixture)
  let createdHandoff = false
  let signerOpened = false
  let signerUnloaded = false
  registerCleanup(async (afterCoreClose = false) => {
    if (createdHandoff) rmSync(handoff, { force: true })
    rmSync(directory, { recursive: true, force: true })
    if (!signerUnloaded) {
      if (afterCoreClose) {
        assert.ok(core.endedAt && (Number.isInteger(core.exitCode) || core.signal),
          'owned Core exit could not be confirmed and the protected signer directory was retained')
      } else {
        // An unacknowledged createwallet may still be in flight.
        if (!signerOpened) return false
        // Let the parent finish stopping its owned Core if RPC cannot prove unload.
        try {
          const loaded = await rpc('listwallets')
          assert.ok(Array.isArray(loaded), 'owned Core did not report loaded wallets')
          if (loaded.includes(signer)) await rpc('unloadwallet', [signer])
        } catch { return false }
      }
      signerUnloaded = true
    }
    rmSync(root, { recursive: true, force: true })
    return true
  })
  try {
    mkdirSync(directory, { mode: 0o700 })
    await rpc('createwallet', [signer, false, false, '', false, true, false])
    assert.ok((await rpc('listwallets')).includes(signer), 'Core did not open the dedicated signer')
    signerOpened = true
    privatize(signer)
    const signerRPC = coreRPC(manifest, signer)
    const descriptions = (await signerRPC('listdescriptors', [false])).descriptors
    const scopes = [false, true].map((internal, branch) => {
      const candidates = descriptions.filter(item => item.active && item.internal === internal && item.desc.startsWith('wpkh('))
      assert.equal(candidates.length, 1, 'requires one active Core wpkh descriptor per branch')
      const desc = candidates[0].desc
      const parsed = desc.match(new RegExp(`^wpkh\\((\\[[0-9a-f]{8}(?:/[0-9]+[h']?)*\\]tpub[1-9A-HJ-NP-Za-km-z]+)/${branch}/\\*\\)#[a-z0-9]{8}$`))
      assert.ok(parsed, 'requires public testnet wpkh account descriptors')
      return { desc, key: parsed[1] }
    })
    assert.ok(scopes[0].key === scopes[1].key, 'descriptor branches do not share the same public origin')
    const key = `${scopes[0].key}/<0;1>/*`
    const cli = (...args) => runCLI(config, manifest, directory, args)
    await runCLI(config, manifest, directory, ['--wpkh', key, 'create', walletName], false)
    const coreAddresses = [await signerRPC('getnewaddress', ['', 'bech32']), await signerRPC('getrawchangeaddress', ['bech32'])]
    const addresses = []
    for (const [branch, { desc }] of scopes.entries()) {
      const [expected] = await rpc('deriveaddresses', [desc, [0, 0]])
      const output = (await cli('address', '--index', '0', ...(branch ? ['--change'] : []))).stdout.trim()
      const match = output.match(new RegExp(`^Term\\.\\tAddress\\n&${branch}/0\\t(bcrt1q[a-z0-9]+)$`))
      const actual = match?.[1]
      const info = await signerRPC('getaddressinfo', [expected])
      assert.ok(actual && expected === coreAddresses[branch] && scriptAt(actual).equals(scriptAt(expected)) && info.ismine && info.solvable &&
        info.ischange === Boolean(branch) && info.scriptPubKey === scriptAt(expected).toString('hex'),
      'official CLI and Core do not own the same branch script')
      addresses.push(expected)
    }
    assert.ok(addresses[0] !== addresses[1], 'receive and change scripts must differ')
    const handoffFD = openSync(handoff, 'wx', 0o600)
    createdHandoff = true
    const handoffData = { manifest, directory, signer, fundAddress: addresses[0] }
    try {
      writeFileSync(handoffFD, JSON.stringify(fixture === fixtureName
        ? { ...handoffData, config }
        : { ...handoffData, descriptor: key.replaceAll("'", 'h'), walletName }))
    }
    finally { closeSync(handoffFD) }
  } catch (error) {
    throw new OfficialSignerBlocked(error.message)
  }
}

export function parsePSBT(data) {
  assert.ok(data.length <= psbtLimit && data.subarray(0, 5).equals(Buffer.from('70736274ff', 'hex')), 'requires binary PSBT v0')
  let offset = 5
  const take = size => {
    assert.ok(offset + size <= data.length, 'truncated PSBT')
    const bytes = data.subarray(offset, offset + size)
    offset += size
    return bytes
  }
  const size = () => {
    const tag = take(1)[0]
    if (tag < 253) return tag
    assert.ok(tag === 253 || tag === 254, 'PSBT field exceeds the test bound')
    const width = tag === 253 ? 2 : 4
    const value = take(width).readUIntLE(0, width)
    assert.ok(value >= (tag === 253 ? 253 : 65536) && value <= psbtLimit, 'invalid PSBT field size')
    return value
  }
  const readMap = () => {
    const entries = new Map()
    for (let length = size(); length !== 0; length = size()) {
      const key = take(length).toString('hex')
      assert.ok(!entries.has(key), 'duplicate PSBT key')
      entries.set(key, take(size()))
    }
    return entries
  }
  const global = readMap()
  assert.ok(global.has('00') && (!global.has('fb') || global.get('fb').equals(Buffer.alloc(4))), 'PSBT must use version zero')
  const tx = Transaction.fromBuffer(global.get('00'))
  assert.ok(tx.ins.length && tx.outs.length && tx.ins.every(input => !input.script.length && !input.witness.length),
    'PSBT global transaction must be unsigned')
  const inputs = tx.ins.map(readMap), outputs = tx.outs.map(readMap)
  assert.ok(offset === data.length, 'trailing PSBT data')
  return { tx, global, inputs, outputs }
}

function keepPSBTFields(before, after, allowExtra) {
  for (const [key, value] of before) assert.ok(after.get(key)?.equals(value), 'Core changed an original PSBT field')
  for (const key of after.keys()) assert.ok(before.has(key) || allowExtra(key), 'Core added an unexpected PSBT field')
}

function isWpkhKey(key, type, script) {
  if (!new RegExp(`^${type}(02|03)[0-9a-f]{64}$`).test(key)) return false
  const hash = crypto.hash160(Buffer.from(key.slice(2), 'hex'))
  return script.equals(Buffer.concat([Buffer.from([0, 20]), hash]))
}

export async function signOfficialPSBT(rpc, signerRPC, original, before, funding, expectedScript) {
  // All original PSBT entries, including RGB proprietary data, must survive the signer.
  const signed = await signerRPC('walletprocesspsbt', [original.toString('base64'), true, 'ALL', true, false])
  const signedBytes = Buffer.from(signed.psbt, 'base64')
  const after = parsePSBT(signedBytes)
  const expectedGlobal = new Map(before.global)
  if (expectedGlobal.get('fb')?.equals(Buffer.alloc(4)) && !after.global.has('fb')) {
    // PSBTv0 permits omitting this default value.
    expectedGlobal.delete('fb')
  }
  keepPSBTFields(expectedGlobal, after.global, () => false)
  for (const [index, input] of after.inputs.entries()) {
    keepPSBTFields(before.inputs[index], input, key => /^(00|01|03)$/.test(key) ||
      isWpkhKey(key, '02', expectedScript) || isWpkhKey(key, '06', expectedScript))
    assert.ok([...input.keys()].some(key => isWpkhKey(key, '02', expectedScript)), 'Core did not sign a signer input')
    if (input.has('03')) assert.ok(input.get('03').equals(Buffer.from([1, 0, 0, 0])), 'unexpected signer sighash')
    const coin = funding.get(inputPoint(before.tx.ins[index]))
    if (input.has('00')) {
      const parent = Transaction.fromBuffer(input.get('00'))
      assert.ok(parent.getId() === coin.txid && parent.outs[coin.vout]?.value === satoshis(coin.amount) &&
        parent.outs[coin.vout].script.equals(expectedScript), 'Core supplied a different input transaction')
    }
    if (input.has('01')) {
      const prevout = input.get('01')
      assert.ok(prevout.length === 9 + expectedScript.length && prevout.readBigUInt64LE() === BigInt(satoshis(coin.amount)) &&
        prevout[8] === expectedScript.length && prevout.subarray(9).equals(expectedScript), 'Core supplied a different witness prevout')
    }
  }
  for (const [index, fields] of after.outputs.entries()) {
    keepPSBTFields(before.outputs[index], fields, key => isWpkhKey(key, '02', before.tx.outs[index].script))
  }
  const final = await rpc('finalizepsbt', [signed.psbt, true])
  assert.ok(final.complete, 'Core could not extract a fully signed witness for inspection')
  const witness = Transaction.fromHex(final.hex)
  const stripped = witness.clone()
  for (const input of stripped.ins) input.witness = []
  assert.ok(stripped.toBuffer().equals(before.global.get('00')) && witness.ins.every(input => input.witness.length === 2),
    'signed witness changed the unsigned transaction or omitted a signer input')
  return { signedBytes, witness, hex: final.hex }
}

export function inputPoint(input) {
  return `${Buffer.from(input.hash).reverse().toString('hex')}:${input.index}`
}

export function satoshis(btc) {
  const amount = Math.round(btc * 100_000_000)
  assert.ok(Number.isSafeInteger(amount) && amount > 0, 'invalid confirmed input amount')
  return amount
}

export function assertOwnedState(stdout, amount, point) {
  const owned = stdout.split('\nOwned:\n')
  assert.ok(owned.length === 2 && !stdout.includes('no wallets found'), 'official CLI did not report wallet-owned allocations')
  const rows = [...owned[1].matchAll(/^\s*(\d+)\t([0-9a-f]{64}:\d+)\t/gm)]
  assert.ok(rows.length === 1 && rows[0][1] === amount && rows[0][2] === point, 'official CLI owned RGB amount or carrier differs')
}

export function transferHeaders(armor) {
  const [header] = armor.split(/\r?\n\r?\n/, 1)
  const [title, ...rows] = header.split(/\r?\n/)
  assert.ok(title === '-----BEGIN RGB CONSIGNMENT-----', 'official CLI did not produce a consignment header')
  const fields = new Map()
  for (const row of rows) {
    const match = /^(Id|Type|Contract|Schema): (\S+)$/.exec(row)
    if (!match) continue
    assert.ok(!fields.has(match[1]), 'official CLI returned a duplicate consignment header')
    fields.set(match[1], match[2])
  }
  const id = fields.get('Id')
  assert.ok(id?.startsWith('rgb:csg:') && fields.get('Type') === 'transfer', 'requires an official transfer consignment')
  return { id, contract: fields.get('Contract'), schema: fields.get('Schema') }
}

export async function openOfficialInvoice(path) {
  const runtime = realpathSync(process.env.SAT20_REAL_REGTEST_RUNTIME)
  assert.ok(isAbsolute(path) && path === join(dirname(path), fixtureName) && realpathSync(dirname(path)) === runtime,
    'requires the current owned runtime fixture')
  const { config, manifest, signer, directory, fundAddress } = readPrivateJSON(path)
  assert.ok(realpathSync(manifest.paths.runtime) === runtime && dirname(signer) === dirname(directory) &&
    dirname(dirname(signer)) === runtime, 'signer must belong to this owned runtime')
  assert.ok(sha256(readFileSync(config.cli)) === binaryPin && sha256(readFileSync(config.schema)) === schemaPin,
    'official CLI or NIA schema changed after preflight')
  const rpc = coreRPC(manifest), signerRPC = coreRPC(manifest, signer)
  const cli = (...args) => runCLI(config, manifest, directory, args)
  const coins = await signerRPC('listunspent', [1, 9999999, [fundAddress]])
  assert.ok(coins.length === 2 && coins[0].txid === coins[1].txid && hexID.test(coins[0].txid) &&
    coins.every(coin => coin.spendable && coin.solvable && coin.confirmations > 0 && satoshis(coin.amount) === 100_000),
  'requires the two confirmed, dedicated Core inputs')
  coins.sort((a, b) => a.vout - b.vout)
  const seal = `${coins[0].txid}:${coins[0].vout}`
  const genesis = join(directory, 'genesis.yaml')
  const contract = join(directory, 'contract.rgb')
  writeFileSync(genesis, `schema: '${niaSchema}'
globals:
  spec:
    ticker: RGBCLI
    name: Official CLI Invoice
    details: A local Regtest interoperability asset
    precision: 2
  terms:
    text: Local Regtest interoperability
    media: ~
  issuedSupply: 10000
assignments:
  assetOwner:
    seal: '${seal}'
    amount: 10000
`, { mode: 0o600, flag: 'wx' })
  await cli('import', config.schema)
  const issued = await cli('issue', 'issuerName', genesis)
  const match = issued.stderr.match(/A new contract (rgb:[^\s]+) is issued and added to the store\./)
  assert.ok(match, 'official CLI did not issue a contract ID')
  const contractID = match[1]
  await cli('export', contractID, contract)
  assertOwnedState((await cli('--sync', 'state', contractID)).stdout, '10000', seal)

  return { contractID, contract: readFileSync(contract), async prepare(invoice) {
    const consignment = join(directory, 'transfer.rgb')
    const unsigned = join(directory, 'unsigned.psbt')
    await cli('--sync', 'transfer', '--sats', String(carrier), '--fee', String(fee), invoice, consignment, unsigned)
    const official = transferHeaders((await cli('armor', consignment)).stdout)
    assert.ok(official.contract === contractID && official.schema === niaSchema, 'official transfer does not match the issued NIA contract')
    const proof = readFileSync(consignment)
    const original = readFileSync(unsigned)
    const before = parsePSBT(original)
    assert.ok(before.inputs.every(fields => [...fields.keys()].every(key => !/^(02|07|08)/.test(key))),
      'the official CLI must provide an unsigned PSBT to the isolated signer')
    const txid = before.tx.getId()
    const points = before.tx.ins.map(inputPoint)
    const funding = new Map(coins.map(coin => [`${coin.txid}:${coin.vout}`, coin]))
    assert.ok(new Set(points).size === points.length && points.includes(seal) && points.every(point => funding.has(point)),
      'official PSBT must spend its RGB seal using only the independent signer inputs')
    const inputValue = points.reduce((sum, point) => sum + satoshis(funding.get(point).amount), 0)
    assert.ok(inputValue - before.tx.outs.reduce((sum, output) => sum + output.value, 0) === fee, 'unexpected Bitcoin fee')
    assert.ok(!(await rpc('getrawmempool')).includes(txid) && await esploraRead(manifest, `tx/${txid}`, true) === null,
      'official transfer must remain private before the browser receipt')
    return { proof, txid, async publish(receiptText, schemaID) {
      const receipt = JSON.parse(receiptText)
      const outpoint = new RegExp(`^${txid}:(0|[1-9]\\d*)$`).exec(receipt.recipient_outpoint)
      const vout = outpoint && Number(outpoint[1])
      const output = outpoint && before.tx.outs[vout]
      assert.ok(receipt.version === 1 && receipt.stage === 'validated-awaiting-broadcast' &&
        receipt.contract_id === official.contract && receipt.schema_id === official.schema && schemaID === official.schema &&
        receipt.consignment_hash === sha256(proof) && receipt.transfer_id === official.id &&
        receipt.witness_txid === txid && receipt.invoice_hash === sha256(invoice) && receipt.amount_raw === '1000' &&
        receipt.precision === 2 && output?.value === carrier && output.script.length === 34 &&
        output.script[0] === 0x51 && output.script[1] === 32, 'browser validation receipt does not bind the exact official transfer')

      const { signedBytes, witness, hex } = await signOfficialPSBT(rpc, signerRPC, original, before, funding, scriptAt(fundAddress))
      assert.ok(!(await rpc('getrawmempool')).includes(txid), 'transaction reached Core before official publication')

      const signedPath = join(directory, 'signed.psbt')
      const witnessPath = join(directory, 'published.tx')
      writeFileSync(signedPath, signedBytes, { mode: 0o600, flag: 'wx' })
      await cli('finalize', '--publish', signedPath, witnessPath)
      assert.ok(readFileSync(witnessPath).equals(witness.toBuffer()) &&
        (await rpc('getrawmempool')).includes(txid) && await rpc('getrawtransaction', [txid, false]) === hex,
      'the official CLI did not publish the exact signed transaction to Core')

      const [block] = await rpc('generatetoaddress', [1, fundAddress])
      const confirmed = await rpc('getrawtransaction', [txid, true, block])
      const header = await rpc('getblockheader', [block])
      assert.ok(header.height > 0 && confirmed.blockhash === block && confirmed.confirmations > 0 && confirmed.hex === hex,
        'Core did not confirm the exact published transaction')
      await waitObserved(async () => {
        const status = await esploraRead(manifest, `tx/${txid}/status`, true)
        return status?.confirmed && status.block_hash === block && status.block_height === header.height &&
          await esploraRead(manifest, `block-height/${header.height}`) === block
      }, 'Esplora did not confirm the same signed transaction on the Core branch')

      const change = []
      for (const [index, candidate] of witness.outs.entries()) {
        if (index === vout || candidate.value === 0) continue
        const addr = address.fromOutputScript(candidate.script, networks.regtest)
        const info = await signerRPC('getaddressinfo', [addr])
        assert.ok(info.ismine && info.ischange && info.solvable, 'official transfer change is not owned by the independent signer')
        change.push(index)
      }
      assert.equal(change.length, 1, 'requires one actual signer change output')
      assertOwnedState((await cli('--sync', 'state', contractID)).stdout, '9000', `${txid}:${change[0]}`)
      return { txid, outpoint: receipt.recipient_outpoint }
    } }
  } }
}

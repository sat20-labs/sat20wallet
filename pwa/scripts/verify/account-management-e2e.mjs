import { registerOwnedBrowser } from './pwa-owned-browser.mjs'
import { createRunnerResources } from './pwa-runner-resources.mjs'
import { walletPWARuntimeCases as requiredWalletRuntimeCases } from './wallet-pwa-groups.mjs'
import assert from 'node:assert/strict'
import { appendFileSync, chmodSync, existsSync, mkdirSync, readFileSync, statSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { createHash } from 'node:crypto'
import { dirname, isAbsolute, join } from 'node:path'
import { chromium, expect } from '@playwright/test'
import { spawn } from 'node:child_process'
import { createServer as createTcpServer } from 'node:net'
import { Transaction } from 'bitcoinjs-lib'
import { createServer } from 'vite'
import {
  runtimeAccountCases, fixedRegtestUsageCases,
  installWalletStartProbe,
  runPwaUsageCases,
  runRgbPwaCases,
  waitForAccountWrite,
} from './account-management-usage-e2e.mjs'
import { requiredPwaBiometricCases, runPwaBiometricCases } from './wallet-biometric-e2e.mjs'
import { requiredPwaPosCases, requiredPwaRgbCrossLayerCases, optionalPwaEscapeCases, runPwaPosCases } from './pos-pwa-e2e.mjs'
import { requiredPwaL1ProtocolCases, runPwaL1ProtocolCases } from './wallet-l1-assets-e2e.mjs'
import { requiredPwaWalletBasicCases, runPwaWalletBasicCases } from './wallet-basic-e2e.mjs'
import { requiredPwaRegtestSPCases, requiredPwaSilentPayCases, runPwaSilentPayCases } from './silentpay-e2e.mjs'
import { createPwaIntegrationDapp, requiredPwaIntegrationCases, runPwaIntegrationCases } from './wallet-integrations-e2e.mjs'
import { regtestCorePubKey } from './local-real-regtest.mjs'
import { requiredPwaMiningCases, requiredPwaRegtestMiningCases, runPwaMiningCases } from './wallet-mining-e2e.mjs'
import { requiredPwaNodeCases, runPwaNodeCases } from './wallet-node-e2e.mjs'
import { requiredPwaToolsCases, runPwaToolsCases } from './wallet-tools-e2e.mjs'
import { requiredPwaMintCases, runPwaMintCases } from './wallet-mint-e2e.mjs'
import { requiredSDKWASMCases, runSDKWASMCases } from './sdk-wasm-e2e.mjs'
import { sdkUICases as sdkJourneys, sdkAccountCases as accountJourneys, sdkUIRoles as journeyRoles, runSDKUICases } from './sdk-ui-e2e.mjs'
import { setupAccount, restoreAccount, waitAccountBackup } from './account-fixture-e2e.mjs'
import { autopayPageCase, runAutopayPageCase } from './autopay-page-e2e.mjs'
import { accountPageCases, runAccountPageCases } from './account-pages-e2e.mjs'
const sdkUICases = [...sdkJourneys, ...accountPageCases]
const sdkAccountCases = [...accountJourneys, ...accountPageCases]
const sdkUIRoles = { ...journeyRoles, ...Object.fromEntries(accountPageCases.map(name => [name, []])) }

const argumentValue = (name) => {
  const index = process.argv.indexOf(name)
  if (index < 0) return null
  assert.ok(process.argv[index + 1] && !process.argv[index + 1].startsWith('--'), `${name} requires a value`)
  return process.argv[index + 1]
}
const argumentList = name => {
  const index = process.argv.indexOf(name)
  if (index < 0) return null
  const values = []
  for (const value of process.argv.slice(index + 1)) {
    if (value.startsWith('--')) break
    values.push(value)
  }
  return values
}
const readJson = path => JSON.parse(readFileSync(path, 'utf8'))
const regtestMode = process.argv.includes('--regtest')
const regtestConfigPath = argumentValue('--regtest-config')
const regtestFixturePath = argumentValue('--regtest-fixture')
const sdkWASM = process.argv.includes('--sdk-wasm')
const focusedUsageCases = argumentList('--usage-cases')
const focusedWalletCases = argumentList('--wallet-cases') ?? (sdkWASM ? requiredSDKWASMCases : null)
const focusedRGBCases = argumentList('--rgb-cases')
const sdkUIOnly = sdkWASM && focusedWalletCases?.length > 0 && focusedWalletCases.every(name => sdkUICases.includes(name))
const accountUIOnly = sdkWASM && focusedWalletCases?.length > 0 && focusedWalletCases.every(name => sdkAccountCases.includes(name))
if (regtestMode) {
  assert.ok(regtestConfigPath && regtestFixturePath,
    '--regtest requires both --regtest-config and --regtest-fixture')
} else {
  assert.ok(!regtestConfigPath && !regtestFixturePath,
    '--regtest-config and --regtest-fixture require --regtest')
}

const assertRegtestEndpointConfig = value => {
  assert.equal(value?.Env, 'dev')
  assert.equal(value?.Chain, 'regtest')
  assert.equal(value?.Mode, 'light')
  const assertLoopbackHost = (host, label) => {
    const endpoint = new URL(`http://${host}`)
    assert.equal(endpoint.hostname, '127.0.0.1', `${label} must use the configured loopback tunnel`)
    assert.ok(endpoint.port, `${label} must specify its forwarded port`)
    assert.equal(endpoint.pathname, '/')
    assert.equal(endpoint.username, '')
    assert.equal(endpoint.password, '')
    return endpoint.port
  }
  assert.equal(value?.IndexerL1?.Scheme, 'http')
  assert.equal(value?.IndexerL1?.Proxy, 'btc/regtest')
  assert.equal(value?.IndexerL2?.Scheme, 'http')
  assert.equal(value?.IndexerL2?.Proxy, 'regtest')
  assertLoopbackHost(value?.IndexerL1?.Host, 'L1 indexer')
  assertLoopbackHost(value?.IndexerL2?.Host, 'L2 indexer')
  const expectedPeers = sdkUIOnly ? [`s@${regtestCorePubKey}`] : [
    'b@025fb789035bc2f0c74384503401222e53f72eefdebf0886517ff26ac7985f52ad',
    `s@${regtestCorePubKey}`,
  ].sort()
  const peers = [...(value?.Peers || [])]
  assert.equal(peers.length, expectedPeers.length)
  assert.deepEqual(peers.map(peer => {
    const [role, pubkey, address, extra] = peer.split('@')
    assert.equal(extra, undefined)
    const endpoint = new URL(address)
    assert.equal(endpoint.protocol, 'http:')
    assert.equal(endpoint.hostname, '127.0.0.1')
    assert.equal(endpoint.pathname, '/regtest')
    assert.ok(endpoint.port, 'peer must specify its forwarded port')
    assert.equal(endpoint.username, '')
    assert.equal(endpoint.password, '')
    return `${role}@${pubkey}`
  }).sort(), expectedPeers)
}

const normalizeDecimal = value => {
  const text = String(value)
  assert.match(text, /^\d+(?:\.\d+)?$/)
  const [whole, fraction = ''] = text.split('.')
  const digits = `${whole}${fraction}`.replace(/^0+(?=\d)/, '')
  return { units: BigInt(digits || '0'), scale: fraction.length }
}
const assertDecimalEqual = (left, right, message) => {
  const a = normalizeDecimal(left)
  const b = normalizeDecimal(right)
  const scale = Math.max(a.scale, b.scale)
  assert.equal(a.units * 10n ** BigInt(scale - a.scale), b.units * 10n ** BigInt(scale - b.scale), message)
}
const endpointUrl = (endpoint, path) =>
  `${endpoint.Scheme}://${endpoint.Host}/${String(endpoint.Proxy).replace(/^\/+|\/+$/g, '')}/${path}`
const readJsonEndpoint = async url => {
  const response = await fetch(url, { signal: AbortSignal.timeout(15000) })
  assert.ok(response.ok, `regtest endpoint returned HTTP ${response.status}`)
  return response.json()
}
const verifyRegtestAnchorLink = async (config, anchor) => {
  const fundingOutpoint = `${anchor.txid}:${anchor.vout}`
  assert.ok(Number.isSafeInteger(anchor.valueSats) && anchor.valueSats > 0,
    'fixture must record the exact Bitcoin funding value')
  assert.match(anchor.scriptPubKey || '', /^(?:[0-9a-f]{2})+$/i,
    'fixture must record the exact Bitcoin funding script')
  assert.equal(anchor?.l2Credit?.fundingOutpoint, fundingOutpoint,
    'L2 credit evidence must use the exact Bitcoin funding outpoint')
  assert.match(anchor?.l2Credit?.anchorTxid || '', /^[0-9a-f]{64}$/i,
    'fixture must record the indexed SatoshiNet anchor transaction')
  assert.ok(Number.isSafeInteger(anchor?.l2Credit?.anchorHeight) && anchor.l2Credit.anchorHeight > 0,
    'fixture must record the indexed SatoshiNet anchor height')
  assert.equal(anchor.l2Credit.anchorValueSats, anchor.valueSats,
    'recorded SatoshiNet anchor value must match the exact Bitcoin funding value')
  assert.match(anchor?.l2Credit?.h2Txid || '', /^[0-9a-f]{64}$/i,
    'fixture must record the confirmed H2 channel spend')
  assert.match(anchor?.l2Credit?.h2RawHex || '', /^(?:[0-9a-f]{2})+$/i,
    'fixture must contain the actual witness-bearing H2 transaction bytes')
  assert.ok(Number.isSafeInteger(anchor?.l2Credit?.h2Height) && anchor.l2Credit.h2Height > anchor.l2Credit.anchorHeight,
    'fixture must record the confirmed H2 height')
  assert.equal(anchor.l2Credit.h2InputOutpoint, `${anchor.l2Credit.anchorTxid}:0`,
    'H2 must spend the output of the recorded H1 anchor')
  assert.ok(Number.isSafeInteger(anchor?.l2Credit?.h2OutputSats) && anchor.l2Credit.h2OutputSats > 0)
  assert.ok(Number.isSafeInteger(anchor?.l2Credit?.h2FeeSats) && anchor.l2Credit.h2FeeSats > 0)
  assert.equal(anchor.valueSats - anchor.l2Credit.h2OutputSats, anchor.l2Credit.h2FeeSats,
    'recorded H2 output and fee must account for the H1 anchor value')
  assert.ok(typeof anchor?.blockHash === 'string' && /^[0-9a-f]{64}$/i.test(anchor.blockHash))
  assert.ok(typeof anchor?.l2Credit?.currentBalance === 'string' && /^\d+(?:\.\d+)?$/.test(anchor.l2Credit.currentBalance),
    'fixture must record the actual current SDK L2 summary separately from the original anchor value')

  const l1Base = `${config.IndexerL1.Scheme}://${config.IndexerL1.Host}/${config.IndexerL1.Proxy}`
  const tipResponse = await readJsonEndpoint(`${l1Base}/bestheight`)
  assert.equal(tipResponse.code, 0, 'L1 indexer best-height query failed')
  const tipHeight = Number(tipResponse.data?.height ?? tipResponse.data)
  assert.ok(Number.isSafeInteger(tipHeight) && tipHeight >= anchor.confirmationHeight,
    'Bitcoin L1 indexer has not reached the recorded anchor confirmation height')
  const blockResponse = await readJsonEndpoint(endpointUrl(config.IndexerL1,
    `btc/block/blockhash/${anchor.confirmationHeight}`))
  assert.equal(blockResponse.code, 0, 'L1 indexer block-hash query failed')
  const indexedBlockHash = blockResponse.data
  assert.ok(typeof indexedBlockHash === 'string' && /^[0-9a-f]{64}$/i.test(indexedBlockHash),
    'L1 indexer returned an invalid block hash at the anchor confirmation height')
  assert.equal(indexedBlockHash.toLowerCase(), anchor.blockHash.toLowerCase(),
    'indexed L1 block does not match the recorded anchor block')

  const rawResponse = await readJsonEndpoint(endpointUrl(config.IndexerL1, `btc/rawtx/${anchor.txid}`))
  assert.equal(rawResponse.code, 0, 'L1 indexer did not return the Bitcoin funding transaction')
  assert.match(rawResponse.data || '', /^[0-9a-f]+$/i)
  const transaction = Transaction.fromHex(rawResponse.data)
  assert.equal(transaction.getId().toLowerCase(), anchor.txid.toLowerCase())
  assert.equal(transaction.isCoinbase(), false, 'native Bitcoin rewards cannot fund a regtest fixture')
  assert.ok(anchor.vout < transaction.outs.length, 'anchor output index is outside the transaction')
  assert.equal(BigInt(String(transaction.outs[anchor.vout].value)), BigInt(anchor.valueSats),
    'Bitcoin funding output value differs from the actual SDK fixture')
  assert.equal(transaction.outs[anchor.vout].script.toString('hex').toLowerCase(), anchor.scriptPubKey.toLowerCase(),
    'Bitcoin funding output script differs from the actual SDK fixture')
  const l1Transaction = await readJsonEndpoint(endpointUrl(config.IndexerL1, `btc/tx/${anchor.txid}`))
  assert.equal(l1Transaction.code, 0, 'L1 indexer did not return the confirmed funding transaction')
  assert.equal(String(l1Transaction.data?.txid).toLowerCase(), anchor.txid.toLowerCase())
  assert.equal(l1Transaction.data?.block_height, anchor.confirmationHeight,
    'Bitcoin funding transaction is not confirmed at the recorded height')
  assert.ok(l1Transaction.data?.confirmations > 0, 'Bitcoin funding transaction is not confirmed')

  const l2Tip = await readJsonEndpoint(endpointUrl(config.IndexerL2, 'bestheight'))
  assert.equal(l2Tip.code, 0, 'SatoshiNet indexer best-height query failed')
  const l2TipHeight = Number(l2Tip.data?.height ?? l2Tip.data)
  assert.ok(Number.isSafeInteger(l2TipHeight) && l2TipHeight >= anchor.l2Credit.h2Height,
    'SatoshiNet indexer has not reached the recorded H2 spend height')
  const l2RawTransaction = await readJsonEndpoint(endpointUrl(config.IndexerL2,
    `btc/rawtx/${anchor.l2Credit.h2Txid}`))
  assert.equal(l2RawTransaction.code, 0, 'SatoshiNet indexer did not return the actual H2 transaction')
  assert.equal(String(l2RawTransaction.data).toLowerCase(), anchor.l2Credit.h2RawHex.toLowerCase(),
    'SatoshiNet indexer H2 bytes differ from the witness-verified block transaction')
  const l2TransactionInfo = await readJsonEndpoint(endpointUrl(config.IndexerL2,
    `btc/tx/simpleinfo/${anchor.l2Credit.h2Txid}`))
  assert.equal(l2TransactionInfo.code, 0, 'SatoshiNet indexer did not return H2 confirmation metadata')
  assert.equal(String(l2TransactionInfo.data?.txid).toLowerCase(), anchor.l2Credit.h2Txid.toLowerCase())
  assert.equal(l2TransactionInfo.data?.block_height, anchor.l2Credit.h2Height,
    'SatoshiNet indexer H2 confirmation height differs from the actual block')
  assert.ok(l2TransactionInfo.data?.confirmations > 0, 'SatoshiNet H2 spend is not confirmed')

  const l2Anchor = await readJsonEndpoint(endpointUrl(config.IndexerL2, `v3/ascend/${fundingOutpoint}`))
  assert.equal(l2Anchor.code, 0, 'SatoshiNet indexer did not return the Bitcoin-funded anchor record')
  assert.equal(l2Anchor.data?.fundingUtxo, fundingOutpoint,
    'SatoshiNet anchor record does not point to the exact Bitcoin funding outpoint')
  assert.equal(String(l2Anchor.data?.anchorTxId).toLowerCase(), anchor.l2Credit.anchorTxid.toLowerCase(),
    'SatoshiNet anchor transaction differs from the recorded receipt')
  assert.equal(l2Anchor.data?.height, anchor.l2Credit.anchorHeight,
    'SatoshiNet anchor height differs from the recorded receipt')
  assert.equal(l2Anchor.data?.value, anchor.l2Credit.anchorValueSats,
    'SatoshiNet anchor record value differs from the exact L1-funded anchor value')
  assert.equal(l2Anchor.data?.address, anchor.l2Credit.channelAddress,
    'SatoshiNet anchor channel address differs from the H1 channel output')

  const ledger = await readJsonEndpoint(endpointUrl(config.IndexerL2,
    `v3/channel/ledger/${encodeURIComponent(anchor.l2Credit.channelAddress)}`))
  assert.equal(ledger.code, 0, 'SatoshiNet indexer did not return the channel ledger')
  assert.ok(Array.isArray(ledger.data))
  const ledgerEntry = ledger.data.find(entry =>
    entry.direction === 'ascending' && entry.operation === 'ascending' &&
    String(entry.l2TxId).toLowerCase() === anchor.l2Credit.anchorTxid.toLowerCase() &&
    String(entry.l1TxId).toLowerCase() === anchor.txid.toLowerCase() &&
    Array.isArray(entry.l1Outpoints) && entry.l1Outpoints.includes(fundingOutpoint))
  assert.ok(ledgerEntry, 'SatoshiNet ledger has no ascending entry linking the Bitcoin outpoint to the anchor tx')
  assert.equal(ledgerEntry.value, anchor.l2Credit.anchorValueSats,
    'SatoshiNet ledger value differs from the exact L1-funded anchor value')
  const [protocol, type, ...tickerParts] = anchor.l2Credit.assetKey.split(':')
  const ticker = tickerParts.join(':')

  const l2Summary = await readJsonEndpoint(endpointUrl(config.IndexerL2,
    `v3/address/summary/${encodeURIComponent(anchor.l2Credit.recipientAddress)}`))
  assert.equal(l2Summary.code, 0, 'SatoshiNet indexer did not return the anchor recipient summary')
  assert.ok(Array.isArray(l2Summary.data))
  const credited = l2Summary.data.find(asset =>
    asset.Name?.Protocol === protocol && asset.Name?.Type === type && asset.Name?.Ticker === ticker)
  assert.ok(credited, 'SatoshiNet current summary omitted the SDK fixture asset')
  assertDecimalEqual(credited.Amount, anchor.l2Credit.currentBalance,
    'SatoshiNet current summary differs from the actual SDK balance captured before browser startup')
}

let regtestConfig = null
let regtestFixture = null
if (regtestMode) {
  regtestConfig = readJson(regtestConfigPath)
  assertRegtestEndpointConfig(regtestConfig)
  const fixtureMode = statSync(regtestFixturePath).mode & 0o777
  assert.equal(fixtureMode & 0o077, 0, 'private regtest fixture must not be group/world accessible')
  regtestFixture = readJson(regtestFixturePath)
  if (sdkUIOnly) {
    // Account recovery needs a real Core/DKVS service, not a channel's H1/H2 history.
    const tip = await readJsonEndpoint(endpointUrl(regtestConfig.IndexerL2, 'bestheight'))
    assert.equal(tip.code, 0)
    assert.ok(tip.data.height >= 32, 'real Core must be past POSv2 activation')
    const health = await readJsonEndpoint(endpointUrl(regtestConfig.IndexerL1, 'health'))
    assert.equal(health.status, 'ok')
  } else {
  const anchor = regtestFixture.anchorEvidence
  assert.equal(anchor?.source, 'bitcoin-l1')
  assert.match(anchor?.txid || '', /^[0-9a-f]{64}$/i, 'fixture must record the actual Bitcoin L1 anchor txid')
  assert.ok(Number.isSafeInteger(anchor?.confirmationHeight) && anchor.confirmationHeight > 0,
    'fixture must record the confirmed L1 anchor height')
  assert.ok(Number.isSafeInteger(anchor?.vout) && anchor.vout >= 0,
    'fixture must record the anchor output index')
  assert.ok(typeof anchor?.l2Credit?.channelAddress === 'string' && anchor.l2Credit.channelAddress.length > 0)
  assert.ok(typeof anchor?.l2Credit?.recipientAddress === 'string' && anchor.l2Credit.recipientAddress.length > 0)
  assert.ok(typeof anchor?.l2Credit?.assetKey === 'string' && anchor.l2Credit.assetKey.length > 0)
  assert.equal(anchor.l2Credit.recipientAddress, regtestFixture.walletFixture?.basicWallet?.address,
    'anchor history and current balance must belong to the imported ordinary wallet')
  await verifyRegtestAnchorLink(regtestConfig, anchor)
  }
  assert.equal([focusedUsageCases, focusedWalletCases, focusedRGBCases].filter(Boolean).length, 1,
    'regtest uses one existing focused case group per run')
  assert.ok(!focusedRGBCases,
    'real regtest RGB cases use the existing wallet integration runner, not standalone legacy --rgb-cases')
  if (focusedUsageCases) {
    const fixed = regtestFixture.walletFixture?.fixedAccountManagement
    assert.ok(fixed?.owner?.mnemonic && fixed?.owner?.password &&
      fixed?.guardian?.mnemonic && fixed?.guardian?.password,
    'fixed-root account cases require the existing ordinary-1 owner and ordinary-2 Guardian fixture')
    assert.ok(focusedUsageCases.every(name => runtimeAccountCases.includes(name) || fixedRegtestUsageCases.includes(name)),
      'real regtest account management accepts only exact reviewed UI cases')
  } else {
    assert.ok(focusedWalletCases,
      'regtest requires an exact wallet-basic, biometric, or fixed-root account usage group')
  }
}

// Launched by sdk/e2e against a real temporary CoreNode or by --regtest with
// public loopback endpoints plus a private fixture. Only endpoint configuration
// is injected; wallet, account, crypto, storage and RPC implementations stay real.
const rgbFixtureFlag = process.argv.indexOf('--rgb-fixture')
const posFixtureFlag = process.argv.indexOf('--pos-fixture')
const legacyRgbFixture = rgbFixtureFlag >= 0 ? readJson(process.argv[rgbFixtureFlag + 1]) : null
const legacyPosFixture = posFixtureFlag >= 0 ? readJson(process.argv[posFixtureFlag + 1]) : null
const regtestWalletFixture = regtestFixture?.walletFixture ?? regtestFixture
const parseBrowserPort = (value, label) => {
  const text = String(value)
  assert.match(text, /^\d+$/, `${label} must be an integer port`)
  const port = Number(text)
  assert.ok(Number.isSafeInteger(port) && port >= 1 && port <= 65535,
    `${label} must be between 1 and 65535`)
  return port
}
const envBrowserPort = process.env.SAT20_PWA_E2E_PORT
const fixtureBrowserPort = regtestMode ? regtestWalletFixture?.browserPort : null
if (regtestMode && envBrowserPort && fixtureBrowserPort !== undefined) {
  assert.equal(parseBrowserPort(envBrowserPort, 'SAT20_PWA_E2E_PORT'),
    parseBrowserPort(fixtureBrowserPort, 'fixture browserPort'),
    'fixture browserPort must match SAT20_PWA_E2E_PORT')
}
const regtestBrowserPort = regtestMode
  ? parseBrowserPort(fixtureBrowserPort ?? envBrowserPort ?? 5179, 'regtest browser port')
  : null
const posFixture = regtestMode && (focusedWalletCases || sdkWASM)
  ? { ...regtestWalletFixture, config: regtestConfig }
  : legacyPosFixture
const rgbCrossLayerFixture = regtestMode && focusedWalletCases?.some(name => requiredPwaRgbCrossLayerCases.includes(name))
  ? regtestWalletFixture : null
const rgbFixture = regtestMode && focusedRGBCases
  ? { ...(regtestFixture?.rgbFixture || {}), config: regtestConfig }
  : legacyRgbFixture
assert.ok(!sdkWASM || posFixture, 'SDK WASM gate requires the existing real-node fixture')
const config = regtestMode
  ? regtestConfig
  : posFixture?.config ?? rgbFixture?.config ?? JSON.parse(process.env.SAT20_ACCOUNT_E2E_CONFIG || 'null')
const storageWasm = argumentValue('--storage-wasm')
const storageWasmTests = argumentValue('--storage-wasm-tests')
assert.ok(!storageWasmTests || storageWasm, '--storage-wasm-tests requires --storage-wasm')
const expectedNetwork = regtestMode || posFixture?.silentPay ? 'regtest' : 'testnet'
if (posFixture?.silentPay) {
  assert.ok(focusedWalletCases?.length && focusedWalletCases.every(name => requiredPwaSilentPayCases.includes(name)),
    'isolated L1 SP fixture runs only explicitly selected SP browser cases')
}
if (!storageWasm) {
  assert.ok(config?.IndexerL2?.Host, 'launch via go test ./e2e -run ^TestSDKAccountPWAConnectedBrowser$')
  assert.equal(config.Chain, expectedNetwork)
}
if (regtestMode && !sdkUIOnly) {
  console.log(JSON.stringify({
    event: 'regtest-anchor-link',
    bitcoinTxid: regtestFixture.anchorEvidence.txid,
    bitcoinVout: regtestFixture.anchorEvidence.vout,
    l1Height: regtestFixture.anchorEvidence.confirmationHeight,
    satsNetAnchorTxid: regtestFixture.anchorEvidence.l2Credit.anchorTxid,
    satsNetAnchorHeight: regtestFixture.anchorEvidence.l2Credit.anchorHeight,
    l2AssetKey: regtestFixture.anchorEvidence.l2Credit.assetKey,
    h2Txid: regtestFixture.anchorEvidence.l2Credit.h2Txid,
    h2Height: regtestFixture.anchorEvidence.l2Credit.h2Height,
    h2OutputSats: regtestFixture.anchorEvidence.l2Credit.h2OutputSats,
    h2FeeSats: regtestFixture.anchorEvidence.l2Credit.h2FeeSats,
    currentBalance: regtestFixture.anchorEvidence.l2Credit.currentBalance,
  }))
}
const nodeAPIOrigins = [...new Set([
  ...[config?.IndexerL1, config?.IndexerL2].filter(Boolean).map(endpoint => `${endpoint.Scheme}://${endpoint.Host}`),
  ...(config?.Peers || []).map(peer => new URL(peer.split('@').at(-1)).origin),
])]
for (const origin of nodeAPIOrigins) {
  assert.ok(['127.0.0.1', 'localhost'].includes(new URL(origin).hostname), 'fixture endpoints must be loopback')
}
const localRegtest = regtestMode && process.env.SAT20_E2E_LOCAL_REAL === '1'
const executable = process.env.SAT20_BROWSER_EXECUTABLE || (localRegtest ? undefined : [
  '/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge',
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
].find(existsSync))
if (regtestMode && focusedWalletCases) {
  const currentlyRegtestReadyCases = new Set([...requiredPwaWalletBasicCases, ...requiredPwaBiometricCases,
    ...(regtestWalletFixture?.realBitcoinControl ? requiredPwaIntegrationCases.filter(name => name.startsWith("RGB PWA:")) : []),
    ...(regtestWalletFixture?.dappWallet ? requiredPwaIntegrationCases.filter(name => name.startsWith("DApp PWA:")) : []),
    ...requiredPwaRegtestMiningCases,
    ...(regtestWalletFixture?.silentPay && regtestWalletFixture?.realBitcoinControl &&
      regtestWalletFixture?.control_url ? requiredPwaRegtestSPCases : []),
    ...(regtestWalletFixture?.realBitcoinControl ? requiredPwaMintCases : []),
    ...(regtestWalletFixture?.protocolWallets ? requiredPwaL1ProtocolCases : []),
    ...(regtestWalletFixture?.realBitcoinFunds ? [requiredPwaPosCases[9], requiredPwaPosCases[10], requiredPwaPosCases[11], requiredPwaPosCases[24]] : []),
    ...(regtestWalletFixture?.realSatoshiNetFunds ? [requiredPwaPosCases[12]] : []),
    ...(regtestWalletFixture?.realChannel ? [requiredPwaPosCases[0], requiredPwaPosCases[1], requiredPwaPosCases[14], requiredPwaPosCases[16], ...requiredPwaPosCases.slice(20, 23)] : []),
    ...(regtestWalletFixture?.realChannel && regtestWalletFixture?.realBitcoinControl ? [requiredPwaPosCases[23], requiredPwaPosCases[25]] : []),
    ...(regtestWalletFixture?.realChannel && regtestWalletFixture?.realBitcoinControl ? [optionalPwaEscapeCases[0]] : []),
    ...(regtestWalletFixture?.realChannel && regtestWalletFixture?.pos_activation_scheduled === true ? [requiredPwaPosCases[2]] : []),
    ...(regtestWalletFixture?.realChannel && regtestWalletFixture?.pos_v2_active === true ? [requiredPwaPosCases[3]] : []),
    ...(regtestWalletFixture?.realChannel && regtestWalletFixture?.realBitcoinControl && regtestWalletFixture?.posProducerRotation === true
      ? requiredPwaPosCases.slice(6, 9) : [])])
  if (regtestWalletFixture?.rgbCrossLayer === true) {
    for (const name of requiredPwaRgbCrossLayerCases) currentlyRegtestReadyCases.add(name)
    assert.ok(regtestWalletFixture.realBitcoinControl && regtestWalletFixture.realBitcoinFunds &&
      regtestWalletFixture.realSatoshiNetFunds && regtestWalletFixture.realChannel &&
      regtestWalletFixture.resumePrivateChannel,
    'RGB cross-layer cases require the existing real Bitcoin, SatoshiNet, and READY private-channel fixture')
    assert.ok(regtestWalletFixture.marketRoot && regtestWalletFixture.marketURL &&
      regtestWalletFixture.marketOrigin && Number(regtestWalletFixture.marketPort) === 3006,
    'RGB cross-layer cases require the isolated local Market fixture')
  }
  const sdkWASMSelector = sdkWASM && focusedWalletCases.length > 0
  const sdkWASMFixtureReady = sdkWASMSelector &&
    [regtestWalletFixture?.sdkWasmOwner, regtestWalletFixture?.recipient].every(actor =>
      actor?.mnemonic && actor?.address && actor?.pk_script && actor?.password) &&
    ((regtestWalletFixture?.uiBusinessOnly === true && focusedWalletCases.every(name => sdkUICases.includes(name)) &&
      focusedWalletCases.flatMap(name => sdkUIRoles[name]).every(role => regtestWalletFixture.uiActors?.[role]?.mnemonic)) ||
     (typeof regtestWalletFixture?.sdkPSBT?.psbt === 'string' && typeof regtestWalletFixture?.sdkPSBT?.unsignedTx === 'string')) &&
    (accountUIOnly || (typeof regtestWalletFixture?.control_url === 'string' &&
    regtestWalletFixture?.realBitcoinControl === true))
  if (sdkWASM) {
    assert.ok(sdkWASMFixtureReady,
      '--sdk-wasm requires a nonempty SDK-case selector and complete real owner, buyer, PSBT, and controller fixture')
  } else {
    assert.ok(focusedWalletCases.every(name => currentlyRegtestReadyCases.has(name)),
      'regtest case requires an existing real-node fixture and a connected real Bitcoin controller')
  }
  const pageDependentBasicCases = new Set(requiredPwaWalletBasicCases.slice(2)
    .filter(name => name !== requiredPwaWalletBasicCases[12] && name !== requiredPwaWalletBasicCases[14]))
  const needsImportedBasicWallet = focusedWalletCases.some(name => pageDependentBasicCases.has(name))
  assert.ok(!needsImportedBasicWallet || focusedWalletCases.includes(requiredPwaWalletBasicCases[1]),
    'focused wallet-basic cases that reuse the imported page must include the funded-import prerequisite')
  assert.ok(!focusedWalletCases.includes(requiredPwaWalletBasicCases[12]) || focusedWalletCases.includes(requiredPwaWalletBasicCases[0]),
    'the no-owned-name negative case must include its page-created wallet prerequisite')
}
const runnerResources = createRunnerResources()
let runnerPrimaryError
async function startRgbCrossLayerMarket(fixture, networkConfig) {
  assert.ok(fixture?.rgbCrossLayer === true, 'RGB Market fixture must be explicitly enabled')
  const root = fixture.marketRoot
  assert.ok(typeof root === 'string' && existsSync(join(root, 'package.json')),
    'real SatoshiNet Market source checkout must exist')
  const nextBin = join(root, 'node_modules', 'next', 'dist', 'bin', 'next')
  assert.ok(existsSync(nextBin), 'SatoshiNet Market Next.js dependencies must already be installed')
  const port = Number(fixture.marketPort)
  assert.equal(port, 3006, 'use the reviewed isolated Market port')
  const probe = createTcpServer()
  await new Promise((resolve, reject) => {
    probe.once('error', reject)
    probe.listen(port, '127.0.0.1', () => probe.close(error => error ? reject(error) : resolve()))
  }).catch(error => {
    throw new Error(`isolated Market port ${port} is not free; leaving the existing process untouched (${error.message})`)
  })
  const peer = (networkConfig.Peers || []).find(value => value.startsWith('s@'))
  assert.ok(peer, 'regtest SatoshiNet peer is required for the Market registry')
  const l1 = endpointUrl(networkConfig.IndexerL1, '')
  const l2 = endpointUrl(networkConfig.IndexerL2, '')
  const stp = peer.split('@').at(-1)
  const origin = `http://127.0.0.1:${port}`
  const url = `${origin}/swap/`
  const child = spawn(process.execPath, [nextBin, 'dev', '--webpack', '--hostname', '127.0.0.1', '--port', String(port)], {
    cwd: root,
    env: { ...process.env,
      NEXT_PUBLIC_NETWORK: 'regtest',
      NEXT_PUBLIC_REGTEST_L1_INDEXER_URL: l1,
      NEXT_PUBLIC_REGTEST_L2_INDEXER_URL: l2,
      NEXT_PUBLIC_REGTEST_STP_URL: stp,
    },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  let output = ''
  const retainOutput = chunk => { output = `${output}${chunk}`.slice(-8000) }
  child.stdout.on('data', retainOutput)
  child.stderr.on('data', retainOutput)
  let exited = false
  let exitInfo = ''
  child.once('exit', (code, signal) => { exited = true; exitInfo = `exit=${code} signal=${signal}` })
  const close = async () => {
    if (!exited) {
      child.kill('SIGTERM')
      await Promise.race([
        new Promise(resolve => child.once('exit', resolve)),
        new Promise(resolve => setTimeout(resolve, 5000)),
      ])
    }
    if (!exited) {
      child.kill('SIGKILL')
      await new Promise(resolve => child.once('exit', resolve))
    }
  }
  try {
    const deadline = Date.now() + 180000
    let ready = false
    while (Date.now() < deadline) {
      if (exited) throw new Error(`Market dev server exited before readiness (${exitInfo})\n${output}`)
      try {
        const response = await fetch(`${origin}/transcend?network=regtest`, { signal: AbortSignal.timeout(3000) })
        if (response.ok) { ready = true; break }
      } catch {}
      await new Promise(resolve => setTimeout(resolve, 500))
    }
    assert.ok(ready, `isolated Market did not become ready within three minutes\n${output}`)
    return { url, origin, close }
  } catch (error) {
    await close()
    throw error
  }
}
try {
const integrationDapp = posFixture && !rgbCrossLayerFixture
  ? runnerResources.own('dapp', await createPwaIntegrationDapp(expectedNetwork)) : null
const marketServer = rgbCrossLayerFixture
  ? runnerResources.own('market', await startRgbCrossLayerMarket(rgbCrossLayerFixture, regtestConfig)) : null
const existingPwaURL = regtestWalletFixture?.existingPwaURL
let existingReleaseId
if (existingPwaURL) {
  assert.ok(regtestMode && regtestFixture.remoteAttach === true,
    'an existing PWA service requires the explicit isolated regtest attach fixture')
  const endpoint = new URL(existingPwaURL)
  assert.equal(endpoint.origin + '/', existingPwaURL)
  assert.equal(endpoint.origin, `http://127.0.0.1:${regtestBrowserPort}`)
  const response = await fetch(`${existingPwaURL}generated/wasm-integrity.ts`, { signal: AbortSignal.timeout(10000) })
  assert.equal(response.status, 200, 'existing PWA service must expose its real integrity module')
  existingReleaseId = (await response.text()).match(/"releaseId"\s*:\s*"([^"]+)"/)?.[1]
  assert.ok(existingReleaseId, 'existing PWA release ID must be read from its actual integrity module')
}
const server = existingPwaURL ? {
  resolvedUrls: { local: [existingPwaURL] },
  listen: async () => {}, close: async () => {},
} : runnerResources.own('vite', await createServer({
  cacheDir: runnerResources.cacheDir,
  ...(regtestMode || posFixture?.silentPay ? { mode: 'regtest' } : {}),
  server: {
    host: '127.0.0.1',
    port: regtestMode ? regtestBrowserPort : posFixture?.browserPort ?? 0,
    strictPort: regtestMode || Boolean(posFixture?.browserPort),
    open: false,
  },
  ...(integrationDapp || marketServer ? { define: {
    'import.meta.env.VITE_SAT20_MARKET_URL': JSON.stringify((marketServer || integrationDapp).url),
    'import.meta.env.VITE_SAT20_DAPP_ALLOWED_ORIGINS': JSON.stringify((marketServer || integrationDapp).origin),
  } } : {}),
}))
// SDK browser tests use the current SDK compiled into Go's temporary directory. The
// production loader still verifies the actual bytes, MIME, size and SHA-256.
const walletWasmPath = storageWasm ? null : (regtestWalletFixture?.wasmPath ?? posFixture?.wasmPath ?? process.env.SAT20_PWA_E2E_WASM)
const walletRuntimePath = storageWasm ? null : (regtestWalletFixture?.wasmRuntimePath ?? posFixture?.wasmRuntimePath ?? process.env.SAT20_PWA_E2E_WASM_RUNTIME)
assert.equal(Boolean(walletWasmPath), Boolean(walletRuntimePath), 'both current SDK WASM and its Go runtime are required')
const walletRuntimeAssets = walletWasmPath ? [
  { role: 'go-runtime', path: '__wallet_e2e__/wasm_exec.js', mimeTypes: ['text/javascript', 'application/javascript'], bytes: readFileSync(walletRuntimePath) },
  { role: 'wallet-wasm', path: '__wallet_e2e__/wallet.wasm', mimeTypes: ['application/wasm'], bytes: readFileSync(walletWasmPath) },
] : []
const walletRuntimeManifest = walletWasmPath ? {
  schemaVersion: 1,
  releaseId: existingReleaseId ?? `${JSON.parse(server.config.define.__SAT20_APP_VERSION__)}-${JSON.parse(server.config.define.__SAT20_BUILD_ID__)}`,
  assets: walletRuntimeAssets.map(({ bytes, ...asset }) => ({ ...asset, size: bytes.length, sha256: createHash('sha256').update(bytes).digest('hex') })),
} : null
let browser
let browserFailureSnapshotSequence = 0
const savedFailureContexts = new WeakSet()
async function preserveBrowserFailureState() {
  if (!regtestMode) return
  try {
    const runtimeDir = process.env.SAT20_REAL_REGTEST_RUNTIME
    if (!runtimeDir || !isAbsolute(runtimeDir) || !existsSync(runtimeDir) || !statSync(runtimeDir).isDirectory()) {
      console.error(JSON.stringify({ diagnostic: 'browser-failure-state', status: 'unavailable',
        reason: 'real regtest runtime directory is unavailable' }))
      return
    }
    const contexts = browser?.contexts() ?? []
    if (!contexts.length) {
      console.error(JSON.stringify({ diagnostic: 'browser-failure-state', status: 'unavailable',
        reason: 'no browser contexts remained open when a required case failed' }))
      return
    }
    const stateDir = join(runtimeDir, 'browser-failure-state')
    mkdirSync(stateDir, { recursive: true, mode: 0o700 })
    chmodSync(stateDir, 0o700)
    const sequence = ++browserFailureSnapshotSequence
    for (const [index, context] of contexts.entries()) {
      if (savedFailureContexts.has(context)) continue
      try {
        const state = await context.storageState({ indexedDB: true })
        const statePath = join(stateDir, `context-${process.pid}-${sequence}-${index + 1}.json`)
        writeFileSync(statePath, JSON.stringify(state), { flag: 'wx', mode: 0o600 })
        chmodSync(statePath, 0o600)
        savedFailureContexts.add(context)
        console.error(JSON.stringify({ diagnostic: 'browser-failure-state', status: 'saved', context: index + 1 }))
      } catch (error) {
        console.error(JSON.stringify({ diagnostic: 'browser-failure-state', status: 'save-failed',
          context: index + 1, message: error.message }))
      }
    }
  } catch (error) {
    console.error(JSON.stringify({ diagnostic: 'browser-failure-state', status: 'save-failed', message: error.message }))
  }
}
const rootImportCase = 'PWA root mnemonic import discovers latest account without recovery shares'
// Explicit required cases also report later cases as not-run after an early failure.
const requiredAccountCases = [...runtimeAccountCases, ...accountPageCases, ...requiredPwaBiometricCases,
  'first wallet initializes account; PWA identity matches SDK',
  'IndexedDB failed operations remain unchanged after page restart',
  'PWA adds and renames subaccount and preserves root identity',
  'root wallet cannot be deleted',
  rootImportCase,
  'remote selected-wallet deletion refreshes PWA selection address and public key',
  'PWA password change survives page reload and retains selection',
  'PWA offline reload unlocks persisted account and retains local wallet data',
  'network password prompt rejects wrong password and cancel preserves account',
  'locked remote deletion followed by offline unlock refreshes PWA identity from local SDK',
  'IndexedDB profile failure leaves updateWalletName unchanged',
  'IndexedDB profile failure leaves ensureAccount unchanged',
  'IndexedDB profile failure leaves updateAccountMetadata unchanged',
  'IndexedDB profile failure leaves createWallet unchanged',
  'IndexedDB profile failure leaves importWallet unchanged',
]
const requiredRGBCases = ['RGB PWA: cold remote import retry keeps unfinished local channel visible', autopayPageCase]
const completedCases = new Map()

// Explicit local reruns use the same browser, WASM and node fixture. The
// ordinary Go gate remains the complete required-case ledger above.
if (focusedWalletCases) {
  assert.ok(posFixture && focusedWalletCases.length, 'wallet rerun requires the existing wallet fixture and exact cases')
  const known = sdkWASM ? [...requiredSDKWASMCases, ...sdkUICases] : [...requiredPwaPosCases, ...optionalPwaEscapeCases, ...requiredPwaL1ProtocolCases, ...requiredPwaWalletBasicCases, ...requiredPwaBiometricCases, ...requiredPwaMintCases,
    ...requiredPwaRgbCrossLayerCases,
    ...(regtestMode ? requiredPwaRegtestMiningCases : requiredPwaMiningCases),
    ...requiredPwaNodeCases, ...requiredPwaIntegrationCases, ...requiredPwaToolsCases, ...requiredPwaSilentPayCases,
    ...requiredWalletRuntimeCases]
  assert.ok(focusedWalletCases.every(name => known.includes(name)), 'unknown wallet case')
  assert.equal(new Set(focusedWalletCases).size, focusedWalletCases.length)
}
if (focusedUsageCases) {
  assert.ok(focusedUsageCases.length > 0, 'focused rerun needs at least one case')
  assert.equal(new Set(focusedUsageCases).size, focusedUsageCases.length)
  assert.ok(focusedUsageCases.every(name => name === rootImportCase || runtimeAccountCases.includes(name) ||
    (regtestMode && fixedRegtestUsageCases.includes(name)) ||
    accountPageCases.includes(name) || requiredPwaBiometricCases.includes(name)), 'unknown usage case')
  if (focusedUsageCases.some(name => requiredPwaBiometricCases.includes(name))) {
    assert.ok(requiredPwaBiometricCases.every(name => focusedUsageCases.includes(name)),
      'biometric reruns require the original PRF creation and reload prerequisites')
  }
}
if (focusedRGBCases) {
  assert.ok(rgbFixture && focusedRGBCases.length, 'RGB rerun requires the existing RGB fixture and exact cases')
  assert.equal(new Set(focusedRGBCases).size, focusedRGBCases.length)
  assert.ok(focusedRGBCases.every(name => requiredRGBCases.includes(name)), 'unknown RGB case')
}
const verdicts = []
const pageErrors = []
const password = 'pwa-e2e-local-password'
const newPassword = 'pwa-e2e-new-password'
const questions = [
  { id: 'book', prompt: 'book phrase', answer: 'moonlight over the old bridge', confirmation: 'moonlight over the old bridge' },
  { id: 'note', prompt: 'private note', answer: 'yellow bicycle beside the river', confirmation: 'yellow bicycle beside the river' },
  { id: 'family', prompt: 'family phrase', answer: 'meet under the tree at six', confirmation: 'meet under the tree at six' },
]
const answers = questions.slice(0, 2).map(q => ({ question_id: q.id, answer: q.answer }))
// Parent Go gates buffer child stdout. Mirror only nonsensitive case progress
// to a private temporary log so a long cold-recovery case remains observable.
const caseProgressPath = join(tmpdir(), `sat20wallet-pwa-e2e-progress-${process.pid}.jsonl`)
const recordProgress = (name, status, duration_ms) => appendFileSync(caseProgressPath,
  JSON.stringify({ case: name, status, duration_ms, at: new Date().toISOString() }) + '\n', { mode: 0o600 })

async function check(name, action) {
  if (focusedUsageCases && !focusedUsageCases.includes(name)) return
  if (focusedWalletCases && !focusedWalletCases.includes(name)) return
  if (focusedRGBCases && !focusedRGBCases.includes(name)) return
  const startedAt = Date.now()
  const started_at = new Date(startedAt).toISOString()
  recordProgress(name, 'running', 0)
  console.log(JSON.stringify({ case: name, status: 'running', started_at, duration_ms: 0 }))
  let metrics
  try {
    metrics = (await action())?.metrics
  } catch (error) {
    completedCases.set(name, 'fail')
    recordProgress(name, 'fail', Date.now() - startedAt)
    console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt, message: error.message,
      ...(error.metrics ? { metrics: error.metrics } : {}) }))
    for (const context of browser.contexts()) {
      for (const page of context.pages()) {
        if (page.isClosed()) continue
        // A blocked WASM callback can also block page evaluation. Keep the
        // original failure and let the remaining cases and cleanup proceed.
        let diagnosticTimer
        const state = await Promise.race([
          page.evaluate(() => ({
            headings: [...document.querySelectorAll('h1,h2')].map(el => el.textContent),
            alerts: [...document.querySelectorAll('[role="alert"]')].map(el => el.textContent),
            // Error feedback is rendered as inline text in RGB dialogs and the
            // asset panel; role=alert alone omits the reason controls are gated.
            rgbErrors: [...document.querySelectorAll('[role="dialog"] p.text-red-400, .mt-1.break-all.text-red-400')]
              .filter(el => el.getClientRects().length).map(el => el.textContent),
            rgbDialogs: [...document.querySelectorAll('[role="dialog"]')]
              .filter(el => /RGB/.test(el.querySelector('h2')?.textContent || ''))
              .map(el => ({ title: el.querySelector('h2')?.textContent,
                readonlyTextareas: el.querySelectorAll('textarea[readonly]').length,
                buttons: [...el.querySelectorAll('button')].map(button => ({ label: button.textContent?.trim(), disabled: button.disabled })) })),
          })).catch(() => null),
          new Promise(resolve => { diagnosticTimer = setTimeout(() => resolve(null), 2000) }),
        ]).finally(() => clearTimeout(diagnosticTimer))
        console.error(JSON.stringify({ url: page.url(), state }))
      }
    }
    throw error
  }
  completedCases.set(name, 'pass')
  recordProgress(name, 'pass', Date.now() - startedAt)
  verdicts.push(name)
  console.log(JSON.stringify({ case: name, status: 'pass', started_at, duration_ms: Date.now() - startedAt,
    ...(metrics ? { metrics } : {}) }))
}
async function ready(page) {
  await page.waitForFunction(() => Boolean(window.__SAT20_PWA_VERIFY__) ||
    document.querySelector('[data-testid=wallet-startup-shell][data-state=error]'), undefined, { timeout: 90000 })
  if (!await page.evaluate(() => Boolean(window.__SAT20_PWA_VERIFY__))) {
    throw new Error(`PWA startup failed: ${await page.locator('[data-testid=wallet-startup-status]').textContent()}`)
  }
  await page.evaluate(async ({ expectedNetwork, expectedConfig, regtestMode }) => {
    const verify = window.__SAT20_PWA_VERIFY__
    assertNetwork(verify.useWalletStore().network)
    if (regtestMode) {
      const productionConfig = await import('/config/wasm.ts')
      const actual = productionConfig.getConfig('dev', expectedNetwork)
      const httpConfig = (await import('/config/index.ts')).config.regtest
      if (httpConfig.ordxBaseUrl !== `${expectedConfig.IndexerL1.Scheme}://${expectedConfig.IndexerL1.Host}` ||
          httpConfig.satnetBaseUrl !== `${expectedConfig.IndexerL2.Scheme}://${expectedConfig.IndexerL2.Host}`) {
        throw new Error('PWA HTTP and WASM regtest endpoints must use the same real-node fixture')
      }
      const sortedPeers = value => [...(value?.Peers || [])].sort()
      if (actual.Env !== expectedConfig.Env || actual.Chain !== expectedConfig.Chain ||
          actual.Mode !== expectedConfig.Mode || actual.IndexerL1?.Scheme !== expectedConfig.IndexerL1?.Scheme ||
          actual.IndexerL1?.Host !== expectedConfig.IndexerL1?.Host || actual.IndexerL1?.Proxy !== expectedConfig.IndexerL1?.Proxy ||
          actual.IndexerL2?.Scheme !== expectedConfig.IndexerL2?.Scheme || actual.IndexerL2?.Host !== expectedConfig.IndexerL2?.Host ||
          actual.IndexerL2?.Proxy !== expectedConfig.IndexerL2?.Proxy ||
          JSON.stringify(sortedPeers(actual)) !== JSON.stringify(sortedPeers(expectedConfig))) {
        throw new Error('production regtest config differs from the real-node fixture')
      }
    }
    window.accountE2E = (await import('/utils/accountManagement.ts')).default
    function assertNetwork(network) {
      if (network !== expectedNetwork) throw new Error(`unexpected fixture network: ${network}`)
    }
  }, { expectedNetwork, expectedConfig: config, regtestMode })
  const continueButton = page.getByRole('button', { name: 'Continue in browser', exact: true })
  if (await continueButton.isVisible()) await continueButton.click()
}
// Optional test-only metadata audit. Never log signed values, credentials,
// account keys, signatures, or full response bodies; do not alter traffic.
let diagnosticContextSequence = 0
function auditAccountCAS(context) {
  const writer = ++diagnosticContextSequence
  const requests = new WeakMap()
  let sequence = 0
  const digest = value => createHash('sha256').update(String(value ?? '')).digest('hex').slice(0, 16)
  const keyClass = key => /account\/root-key-wrapper\/current$/.test(key) ? 'root-wrapper'
    : /account\/state$/.test(key) ? 'account-state'
    : /account-managed-data$/.test(key) ? 'managed-data'
    : /account\/recovery\//.test(key) ? 'recovery-package'
    : /\/account\//.test(key) ? 'account-binding' : 'other'
  const record = r => ({ key_class: keyClass(r?.Key ?? r?.key ?? ''),
    key_digest: digest(r?.Key ?? r?.key), seq: r?.Seq ?? r?.seq,
    value_digest: digest(r?.Value ?? r?.value), issue_height: r?.IssueHeight ?? r?.issue_height })
  const emit = data => console.error(JSON.stringify({ event: 'test-cas-diagnostic', writer, at: Date.now(), ...data }))
  context.on('request', request => {
    if (request.method() !== 'POST' || !new URL(request.url()).pathname.endsWith('/records/batch-cas')) return
    try {
      const body = request.postDataJSON()
      const id = ++sequence
      requests.set(request, id)
      emit({ id, phase: 'request', endpoint_digest: digest(body.endpoint_id),
        rows: (body.mutations ?? []).map(m => ({ ...record(m.record),
          expected_etag: m.expected_etag?.slice(0, 16) ?? null, expect_absent: m.expect_absent === true })) })
    } catch { emit({ phase: 'request-unreadable' }) }
  })
  context.on('response', async response => {
    const id = requests.get(response.request())
    if (!id) return
    try {
      const body = await response.json()
      const data = body.data ?? {}
      const message = String(body.msg ?? body.message ?? '')
      emit({ id, phase: 'response', http_status: response.status(), code: body.code,
        error_class: /write conflict/i.test(message) ? 'write-conflict' : /stale generation/i.test(message) ? 'stale-generation' : message && body.code ? 'other' : null,
        applied: data.applied, rows: (data.records ?? []).map(record),
        etags: (data.hashes ?? data.etags ?? []).map(value => String(value).slice(0, 16)),
        prefix_states: (data.prefix_states ?? []).map(item => ({ prefix_digest: digest(item.prefix), generation: item.generation })) })
    } catch { emit({ id, phase: 'response-unreadable', http_status: response.status() }) }
  })
}

// Diagnostic messages can contain application data. Keep only known runtime
// reasons and structural stack locations, never arbitrary panic payloads.
const safeRuntimeReason = value => String(value ?? '').match(
  /Go program has already exited|all goroutines are asleep - deadlock!|invalid memory address or nil pointer dereference|concurrent map (?:read and map write|writes|iteration and map write)|(?:index|slice bounds) out of range|integer divide by zero|(?:runtime: )?out of memory|stack overflow|unlock of unlocked mutex|memory access out of bounds|unreachable|Maximum call stack size exceeded|call to released function|syscall\/js: call of Value\.(?:Call|Invoke|New|Get|Set|Index|SetIndex|Length|Int|Float|Bool|String|InstanceOf|Type) on (?:undefined|null|boolean|number|string|symbol|object|function)/
)?.[0] ?? '[custom diagnostic message omitted]'
const safeGoStackLine = raw => {
  const line = raw.trim()
  const header = line.match(/^(panic:|fatal error:)\s*(.*)$/)
  if (header) return `${header[1]} ${safeRuntimeReason(header[2])}`
  if (/^goroutine \d+ \[[A-Za-z0-9 .,:;()/-]+\]:$/.test(line)) return line.slice(0, 120)
  if (line === 'runtime stack:') return line
  const signal = line.match(/^\[signal (SIG[A-Z]+)/)
  if (signal) return `[signal ${signal[1]}]`
  const source = line.match(/(?:^|[/\\])([A-Za-z0-9_.-]+\.go|<autogenerated>):(\d+)(?:\s|$)/)
  if (source) return `${source[1]}:${source[2]}`
  const created = line.match(/^created by ([A-Za-z0-9_./*()[\]·$<>:-]+)(?: in goroutine \d+)?$/)
  if (created) return `created by ${created[1].slice(0, 240)}`
  const name = line.slice(0, line.lastIndexOf('('))
  if (line.endsWith(')') && /^[A-Za-z0-9_./*()[\]·$<>:-]+$/.test(name)) return `${name.slice(0, 240)}([arguments omitted])`
  return null
}
const safePageErrorStack = stack => String(stack ?? '').split('\n').slice(0, 32).flatMap(line => {
  const wasm = line.match(/wasm-function\[\d+\]:0x[0-9a-f]+/i)
  if (wasm) return [wasm[0]]
  const source = line.match(/[/\\]([A-Za-z0-9_.-]+\.(?:m?js|ts))(?:\?[^)\s]*)?:(\d+):(\d+)\)?$/)
  return source ? [`${source[1]}:${source[2]}:${source[3]}`] : []
}).slice(0, 8)

let accountDiagnosticDevice = 0

async function device(sharedContext, waitForReady = true, beforeGoto, diagnosticRole = 'unassigned', storageState) {
  if (storageState) {
    assert.ok(sdkUIOnly && Object.values(regtestWalletFixture.uiResumeStates || {}).includes(storageState))
    assert.equal(statSync(storageState).mode & 0o077, 0, 'restored browser state must remain private')
  }
  const diagnosticDeviceId = ++accountDiagnosticDevice
  const context = sharedContext ?? await browser.newContext({ locale: 'en-US', ...(storageState ? { storageState } : {}) })
  if (!sharedContext && regtestMode) {
    // Playwright's newContext uses an ephemeral profile, where Chromium denies
    // persistent storage. Model the user's successful browser grant so the
    // real WalletStorageGate path remains active in these regtest journeys.
    const pwaURL = new URL(server.resolvedUrls.local[0])
    const pwaOrigins = [pwaURL.origin]
    if (pwaURL.hostname === '127.0.0.1') {
      pwaURL.hostname = 'localhost'
      pwaOrigins.push(pwaURL.origin)
    }
    await context.addInitScript(origins => {
      if (!origins.includes(location.origin)) return
      const storage = navigator.storage
      if (typeof storage?.persist !== 'function') return
      Object.defineProperty(storage, 'persisted', { configurable: true, value: async () => false })
      Object.defineProperty(storage, 'persist', { configurable: true, value: async () => true })
    }, pwaOrigins)
  }
  if (!sharedContext && posFixture && process.env.SAT20_PWA_DIAGNOSTIC === '1') auditAccountCAS(context)
  context.setDefaultTimeout(30000)
  context.setDefaultNavigationTimeout(90000)
  // Keep the real config modules and point this private test build at its
  // group's real services, including freshly assigned loopback ports.
  // Network, schema and peer identities remain checked below.
  if (!sharedContext && regtestMode) {
    await context.route('**/config/index.ts*', async route => {
      const response = await route.fetch()
      assert.ok(response.ok(), 'real PWA HTTP config module must load')
      const httpConnections = {
        ordxBaseUrl: `${config.IndexerL1.Scheme}://${config.IndexerL1.Host}`,
        satnetBaseUrl: `${config.IndexerL2.Scheme}://${config.IndexerL2.Host}`,
      }
      const body = `${await response.text()}
        Object.assign(config.regtest, ${JSON.stringify(httpConnections)});
      `
      await route.fulfill({ response, body })
    })
    await context.route('**/config/wasm.ts*', async route => {
      const response = await route.fetch()
      assert.ok(response.ok(), 'real PWA config module must load')
      // Keep background reconciliation failures observable in private evidence.
      // Only logging and this group's connection addresses are changed.
      const source = await response.text()
      const logLevelDeclaration = /^([ \t]*(?:export[ \t]+)?const[ \t]+logLevel[ \t]*=[ \t]*)[^\r\n;]+/gm
      assert.equal([...source.matchAll(logLevelDeclaration)].length, 1, 'expected one PWA logLevel declaration')
      const diagnosticLevel = process.env.SAT20_PWA_DIAGNOSTIC === 'debug' ? 5 : 3
      const diagnosticSource = source.replace(logLevelDeclaration, (_, assignment) => `${assignment}${diagnosticLevel}`)
      const connectionConfig = {
        l1Host: config.IndexerL1.Host,
        l2Host: config.IndexerL2.Host,
        peers: config.Peers,
      }
      const body = `${diagnosticSource}
        const fixtureConnections = ${JSON.stringify(connectionConfig)};
        const fixtureConfig = getConfig('dev', 'regtest');
        const peerIdentity = value => value.split('@').slice(0, 2).join('@');
        const basePeers = fixtureConfig.Peers.map(peerIdentity)
          .filter(peer => !${JSON.stringify(sdkUIOnly)} || peer.startsWith('s@')).sort();
        const targetPeers = fixtureConnections.peers.map(peerIdentity).sort();
        if (JSON.stringify(basePeers) !== JSON.stringify(targetPeers)) {
          throw new Error('fixture must preserve production regtest peer identities');
        }
        fixtureConfig.IndexerL1.Host = fixtureConnections.l1Host;
        fixtureConfig.IndexerL2.Host = fixtureConnections.l2Host;
        fixtureConfig.Peers = fixtureConnections.peers;
      `
      await route.fulfill({ response, body })
    })
  }
  // Legacy fixture runs keep their endpoint override. Regtest must load the
  // production config module so the isolated build mode and endpoint are tested.
  if (!sharedContext && !regtestMode) await context.route('**/config/wasm.ts*', route => route.fulfill({
    contentType: 'text/javascript',
    body: `import { walletStorage } from '/lib/walletStorage.ts';
      await walletStorage.initializeState();
      await walletStorage.setValue('network', '${expectedNetwork}');
      export const logLevel = ${process.env.SAT20_PWA_DIAGNOSTIC === 'debug' ? 5 : process.env.SAT20_PWA_DIAGNOSTIC === '1' ? 3 : 2}; export const getConfig = () => (${JSON.stringify(config)});`,
  }))
  if (!sharedContext) await context.route('**/*', route => {
    const url = new URL(route.request().url())
    if (['127.0.0.1', 'localhost'].includes(url.hostname)) return route.fallback()
    return route.abort('blockedbyclient')
  })
  if (!sharedContext && walletRuntimeManifest) {
    await context.route('**/generated/wasm-integrity.ts*', route => route.fulfill({
      contentType: 'text/javascript',
      body: `export const WASM_INTEGRITY_MANIFEST = ${JSON.stringify(walletRuntimeManifest)};`,
    }))
    for (const asset of walletRuntimeAssets) {
      await context.route(`**/${asset.path}*`, route => route.fulfill({
        contentType: asset.mimeTypes[0], body: asset.bytes,
      }))
    }
  }
  if (!regtestMode && !sharedContext && posFixture) {
    // Asset lists use the PWA HTTP clients as well as WASM. Forward their
    // existing requests to the same SDK fixture; never fabricate an RPC body.
    await context.route('https://apiprd.ordx.market/**', async route => {
      const requested = new URL(route.request().url())
      let endpoint
      let suffix
      const l1Prefix = `/btc/${expectedNetwork}/`
      const l2Prefix = `/satsnet/${expectedNetwork}/`
      if (requested.pathname.startsWith(l1Prefix)) {
        endpoint = config.IndexerL1
        suffix = requested.pathname.slice(l1Prefix.length)
      } else if (requested.pathname.startsWith(l2Prefix)) {
        endpoint = config.IndexerL2
        suffix = requested.pathname.slice(l2Prefix.length)
      } else if (requested.pathname === `/${expectedNetwork}/ordx/GetRecommendedFees` || requested.pathname === '/ordx/GetBTCPrice') {
        endpoint = config.IndexerL1
        suffix = requested.pathname.replace(/^\/(?:(?:testnet|regtest)\/)?/, '')
      } else return route.abort('blockedbyclient')
      const proxy = String(endpoint.Proxy || 'testnet').replace(/^\/+|\/+$/g, '')
      const target = `${endpoint.Scheme}://${endpoint.Host}/${proxy}/${suffix}${requested.search}`
      const response = await route.fetch({ url: target, maxRedirects: 0, timeout: 30000 })
      const serving = new URL(server.resolvedUrls.local[0])
      const origin = new URL(route.request().headers().origin || serving.origin)
      assert.ok(origin.protocol === serving.protocol && origin.port === serving.port &&
        ['localhost', '127.0.0.1'].includes(origin.hostname), 'unexpected PWA request origin')
      await route.fulfill({ response, headers: { ...response.headers(), 'access-control-allow-origin': origin.origin } })
    })
  }
  const page = await context.newPage()
  await page.addInitScript(() => {
    const documentId = crypto.randomUUID()
    window.__SAT20_E2E_NOTE__ = (method, phase, details = {}) => {
      console.log(JSON.stringify({ event: 'test-call-diagnostic', document_id: documentId,
        method, phase, at: Date.now(), ready: document.readyState, ...details }))
    }
    for (const event of ['DOMContentLoaded', 'pageshow', 'pagehide']) {
      window.addEventListener(event, () => window.__SAT20_E2E_NOTE__('document', event))
    }
    window.__SAT20_E2E_NOTE__('document', 'created')
    window.addEventListener('sat20:wasm-runtime-error', event => {
      const diagnostic = event.detail?.wasmDiagnostics
      const token = value => typeof value === 'string' && /^[A-Za-z0-9_.:-]{1,96}$/.test(value)
        ? value : '[invalid token omitted]'
      console.error(JSON.stringify({ event: 'test-wasm-runtime-error', document_id: documentId,
        browser_at: Date.now(),
        kind: ['go-runtime-exit', 'host-runtime-failure'].includes(diagnostic?.kind) ? diagnostic.kind : 'unknown',
        exit_code: Number.isSafeInteger(diagnostic?.exitCode) ? diagnostic.exitCode : null,
        recent_operations: Array.isArray(diagnostic?.recentOperations) ? diagnostic.recentOperations.slice(-32)
          .map(item => ({ method: token(item?.method), phase: token(item?.phase),
            at: Number.isSafeInteger(item?.at) ? item.at : null })) : [],
      }))
    })
  })
  let goStackStarted = false, goStackLines = 0, goStackBytes = 0, runtimeEvents = 0, pageErrorEvents = 0
  page.on('console', message => {
    const text = message.text()
    const observed_at = new Date().toISOString()
    if (/^(Wallet entry failed while holding the instance lock:|Wallet instance lock request failed:|SAT20 Wallet startup failed:)/.test(text)) {
      console.error(JSON.stringify({ event: 'account-startup-error', message: text.slice(0, 800) }))
    }
    if (text.startsWith('{"event":"test-wasm-runtime-error"')) {
      if (runtimeEvents++ >= 4) return
      try {
        const event = JSON.parse(text)
        const token = value => typeof value === 'string' && /^[A-Za-z0-9_.:-]{1,96}$/.test(value)
          ? value : '[invalid token omitted]'
        console.error(JSON.stringify({ event: 'test-wasm-runtime-error', observed_at, device_id: diagnosticDeviceId,
          browser_at: Number.isSafeInteger(event.browser_at) ? event.browser_at : null,
          kind: ['go-runtime-exit', 'host-runtime-failure'].includes(event.kind) ? event.kind : 'unknown',
          exit_code: Number.isSafeInteger(event.exit_code) ? event.exit_code : null,
          recent_operations: Array.isArray(event.recent_operations) ? event.recent_operations.slice(-32)
            .map(item => ({ method: token(item?.method), phase: token(item?.phase),
              at: Number.isSafeInteger(item?.at) ? item.at : null })) : [],
        }))
      } catch { /* Diagnostic parsing must not change the test outcome. */ }
      return
    }
    const lines = []
    for (const raw of text.split('\n').slice(0, 160)) {
      if (/^(panic:|fatal error:)/.test(raw.trim())) goStackStarted = true
      if (!goStackStarted || goStackLines >= 80 || goStackBytes >= 8192) continue
      const line = safeGoStackLine(raw)
      if (!line) continue
      const bytes = Buffer.byteLength(line, 'utf8')
      if (goStackBytes + bytes > 8192) continue
      lines.push(line)
      goStackLines++
      goStackBytes += bytes
    }
    if (lines.length) console.error(JSON.stringify({ event: 'go-runtime-diagnostic', observed_at,
      device_id: diagnosticDeviceId, console_type: message.type(), lines }))
    if (message.type() === 'log' && message.text().startsWith('{"event":"test-call-diagnostic"')) console.log(message.text())
    const rgbDebug = process.env.SAT20_PWA_DIAGNOSTIC === 'debug' &&
      /\[debug\] default: RGB (?:snapshot (?:operation|rejected)|broadcast diagnostic):/.test(message.text())
    const accountDebug = process.env.SAT20_PWA_DIAGNOSTIC === 'debug' &&
      /\[debug\] default: (?:account authorization (?:completion|gate)|account managed write rejected):/.test(message.text())
    if (message.type() === 'log' && accountDebug) {
      console.log(JSON.stringify({ event: 'account-authorization-diagnostic', device_id: diagnosticDeviceId,
        role: diagnosticRole, message: message.text() }))
      return
    }
    if (message.type() === 'log' && (rgbDebug || /(?:DKVS paths rejected|account ACK precheck rejected|account managed write rejected|account baseline rejected|account activation snapshot rejected|account generation advanced):/.test(message.text()))) {
      console.log(message.text())
    }
  })
  page.on('pageerror', error => {
    pageErrors.push(error.message)
    if (pageErrorEvents++ < 20) console.error(JSON.stringify({ event: 'pwa-page-error',
      observed_at: new Date().toISOString(), device_id: diagnosticDeviceId,
      message: safeRuntimeReason(error.message), stack: safePageErrorStack(error.stack) }))
  })
  if (beforeGoto) await page.addInitScript(beforeGoto)
  await page.goto(server.resolvedUrls.local[0], { waitUntil: 'domcontentloaded', timeout: 90000 })
  if (waitForReady) await ready(page)
  if (waitForReady && regtestMode) await page.evaluate(async () => {
    const manager = (await import('/utils/sat20.ts')).default
    window.__observedAssetReads = []
    for (const method of ['getRGB11View', 'getAssetSummary']) {
      const read = manager[method].bind(manager)
      manager[method] = async (...args) => {
        const observation = { method, status: 'pending', startedAt: Date.now() }
        const reads = window.__observedAssetReads
        reads.push(observation)
        if (reads.length > 32) reads.shift()
        try {
          const result = await read(...args)
          observation.status = result[0] ? 'error' : 'ok'
          if (method === 'getRGB11View' && !result[0]) {
            try {
              const view = result[1]
              observation.rgb = { syncing: view.syncing, can_write: view.can_write,
                error_code: view.error_code, assets: view.assets.map(asset => ({
                  asset: asset.asset, available: asset.available, pending: asset.pending,
                })) }
            } catch { observation.rgb_diagnostic_unavailable = true }
          }
          if (method === 'getAssetSummary' && !result[0]) observation.assets = (result[1]?.assets || []).slice(0, 20)
            .map(item => `${item.Name?.Protocol || ''}:${item.Name?.Type || ''}:${item.Name?.Ticker || ''}`)
          return result
        } catch (error) {
          observation.status = 'threw'
          throw error
        } finally {
          observation.durationMs = Date.now() - observation.startedAt
        }
      }
    }
    const original = manager.recoverAccountManagementFromRootMnemonic.bind(manager)
    manager.recoverAccountManagementFromRootMnemonic = async (...args) => {
      const result = await original(...args)
      window.__observedRootRecovery = { error: result[0]?.message ?? '', success: Boolean(result[1]) }
      return result
    }
  })
  return page
}
async function waitingDevice(sharedContext) {
  const page = await device(sharedContext, false, installWalletStartProbe)
  // The caller must already hold the wallet lock; install the probe before navigation.
  await page.getByTestId('wallet-startup-shell').waitFor()
  await expect(page.getByTestId('wallet-startup-shell')).toHaveAttribute('data-state', 'waiting')
  return page
}
async function walletCall(page, method, ...args) {
  return page.evaluate(async ({ method, args }) => {
    const note = phase => window.__SAT20_E2E_NOTE__?.(method, phase, {
      has_global: Boolean(window.sat20),
      has_method: typeof window.sat20?.[method] === 'function',
      same_verify_instance: window.sat20 === window.__SAT20_PWA_VERIFY__?.sat20,
    })
    note('enter')
    try {
      const [error, result] = await window.sat20[method](...args)
      note(error ? 'returned-error' : 'returned')
      if (error) throw new Error(`${method}: ${error.message}`)
      return result
    } catch (error) { note('threw'); throw error }
  }, { method, args })
}
async function accountCall(page, method, ...args) {
  return page.evaluate(async ({ method, args, diagnostic }) => {
    const note = phase => { if (diagnostic) window.__SAT20_E2E_NOTE__?.(`account.${method}`, phase) }
    note('enter')
    try {
      const result = await window.accountE2E[method](...args)
      note('returned')
      return result
    } catch (error) { note('threw'); throw error }
  }, { method, args, diagnostic: process.env.SAT20_PWA_DIAGNOSTIC === '1' })
}
async function unlock(page, credential = password) {
  await page.evaluate(async credential => {
    const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().unlockWallet(credential)
    if (error) throw error
  }, credential)
}
async function catalog(page) {
  return (await walletCall(page, 'getWalletCatalog')).wallets
}

async function runIndexedDBStorageGate() {
  // Run the Go KVDB regressions against Chromium's real IndexedDB, using the
  // same Playwright/Vite runner as the account acceptance suite.
  const page = await browser.newPage()
  page.on('console', message => console.log(message.text()))
  page.on('pageerror', error => pageErrors.push(error.message))
  await page.route('**/__sdk_storage_tests__', route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>SDK storage tests</title>' }))
  await page.goto(`${server.resolvedUrls.local[0]}__sdk_storage_tests__`)
  await page.addScriptTag({ path: join(dirname(storageWasm), 'wasm_exec.js') })
  await page.route('**/__sdk_storage_tests__.wasm', route => route.fulfill({ contentType: 'application/wasm', body: readFileSync(storageWasm) }))
  const code = await page.evaluate(async testSelector => {
    const go = new Go()
    go.argv = ['storage.test', '-test.v', '-test.timeout=2m']
    if (testSelector) go.argv.push(`-test.run=${testSelector}`)
    let exitCode
    go.exit = code => { exitCode = code }
    const bytes = await (await fetch('/__sdk_storage_tests__.wasm')).arrayBuffer()
    const { instance } = await WebAssembly.instantiate(bytes, go.importObject)
    await go.run(instance)
    return exitCode
  }, storageWasmTests)
  assert.equal(code, 0, 'Go WASM IndexedDB tests failed')
  assert.deepEqual(pageErrors, [], 'storage tests produced unhandled page errors')
}

// The full gate records each root step; the focused case runs the same steps
// under one verdict. Unrelated IndexedDB and deletion checks stay filtered.
async function runRootImport(rootStep = check) {
  const owner = await device()
  let root
  let rootMnemonic
  await rootStep('first wallet initializes account; PWA identity matches SDK', async () => {
    const [error, mnemonic] = await owner.evaluate(async credential => {
      const [error, mnemonic] = await window.__SAT20_PWA_VERIFY__.useWalletStore().createWallet(credential)
      return [error?.message, mnemonic]
    }, password)
    assert.equal(error, undefined)
    rootMnemonic = mnemonic
    root = (await catalog(owner))[0]
    const status = await accountCall(owner, 'getAccountView')
    assert.equal(status.state, 'local')
    assert.equal(status.backup_risk, 'notConfigured')
    assert.equal(status.account_id, root.accounts[0].account_id)
  })
  for (const [method, args] of [
    ['updateWalletName', [String(root.id), 'Rejected name']],
    ['ensureAccount', [String(root.id), 1, 'Rejected account']],
    ['updateAccountMetadata', [String(root.id), 0, 'Rejected metadata']],
    ['createWallet', [password]],
    ['importWallet', ['comfort very add tuition senior run eight snap burst appear exile dutch', password]],
  ]) {
    await check(`IndexedDB profile failure leaves ${method} unchanged`, async () => {
      const observed = await owner.evaluate(async ({ method, args }) => {
        const digest = async () => {
          const db = await new Promise((resolve, reject) => {
            const request = indexedDB.open('sat20-wallet-sdk', 1)
            request.onsuccess = () => resolve(request.result)
            request.onerror = () => reject(request.error)
          })
          try {
            const records = await new Promise((resolve, reject) => {
              const transaction = db.transaction('kv', 'readonly')
              const store = transaction.objectStore('kv')
              const keys = store.getAllKeys()
              const values = store.getAll()
              transaction.oncomplete = () => resolve(keys.result.flatMap((key, index) =>
                String(key).includes('wallet-id-') || String(key).endsWith('account-management-profile-v1')
                  ? [[key, values.result[index]]] : []))
              transaction.onabort = () => reject(transaction.error)
            })
            const hash = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify(records)))
            return [...new Uint8Array(hash)].map(byte => byte.toString(16).padStart(2, '0')).join('')
          } finally { db.close() }
        }
        const before = await digest()
        const prototype = IDBObjectStore.prototype
        const put = prototype.put
        let injected = false
        prototype.put = function(value, key) {
          if (this.name === 'kv' && String(key).endsWith('account-management-profile-v1')) {
            injected = true
            throw new DOMException('injected account profile failure', 'QuotaExceededError')
          }
          return put.call(this, value, key)
        }
        let failure
        try {
          const [error] = await window.sat20[method](...args)
          failure = error?.message
        } finally { prototype.put = put }
        return { injected, failure, unchanged: before === await digest() }
      }, { method, args })
      assert.equal(observed.injected, true, `profile fault did not reach IndexedDB: ${JSON.stringify(observed)}`)
      assert.match(observed.failure, /injected account profile failure/)
      assert.equal(observed.unchanged, true, 'failed API changed durable wallet/profile records')
      assert.deepEqual(await catalog(owner), [root], 'failed API changed the live catalog')
    })
  }
  await check('IndexedDB failed operations remain unchanged after page restart', async () => {
    await owner.reload()
    await ready(owner)
    await unlock(owner)
    assert.deepEqual(await catalog(owner), [root])
  })
  await rootStep('PWA adds and renames subaccount and preserves root identity', async () => {
    // Unlock makes the local catalog readable before discovery allows edits.
    const started = Date.now()
    let initial, latest
    try {
      await expect.poll(async () => {
        const view = await accountCall(owner, 'getAccountView')
        latest = { state: view.state, discovery_status: view.discovery_status, error_code: view.error_code || '' }
        initial ??= latest
        return latest
      }, { timeout: 90000, message: 'unactivated root must finish discovery before adding a subaccount' })
        .toEqual({ state: 'local', discovery_status: 'inactive', error_code: '' })
    } finally {
      console.log(JSON.stringify({ rootSubaccountDiscovery: { initial, latest, elapsed_ms: Date.now() - started } }))
    }
    await owner.evaluate(async () => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      await wallet.addAccount('Savings', 1)
      await wallet.updateAccountName(1, 'Travel')
      await wallet.updateWalletName(wallet.walletId, 'PWA Root')
    })
    root = (await catalog(owner))[0]
    assert.equal(root.name, 'PWA Root')
    assert.equal(root.accounts[1].name, 'Travel')
    assert.equal((await accountCall(owner, 'getAccountView')).account_id, root.accounts[0].account_id)
  })
  await check('root wallet cannot be deleted', async () => {
    const failure = await owner.evaluate(async id => {
      const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().deleteWallet(id)
      return error?.message
    }, String(root.id))
    assert.match(failure, /Root wallet cannot be deleted/)
    await assert.rejects(walletCall(owner, 'deleteWallet', String(root.id)))
    assert.deepEqual(await catalog(owner), [root])
  })
  const helpers = { device, ready, unlock, catalog, accountCall, password }
  const material = await setupAccount(helpers, owner)
  const recovery = await device()
  await restoreAccount(helpers, recovery, material, newPassword)
  const imported = await device()
  await rootStep(rootImportCase, async () => {
    // Wallet IDs are local to each device; all other catalog fields must match.
    const catalogData = wallets => wallets.map(({ id, ...entry }) => entry)
    const expected = catalogData(await catalog(owner))
    assert.deepEqual(await catalog(imported), [])
    const fillForm = async page => {
      await page.goto(new URL('#/import', page.url()).href)
      await page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }).fill(rootMnemonic)
      await page.getByLabel('New Wallet Password', { exact: true }).fill(newPassword)
      await page.getByLabel('Confirm Password', { exact: true }).fill(newPassword)
    }
    const abandoned = await device()
    let releasePacket
    const heldPacket = new Promise(resolve => { releasePacket = resolve })
    let rootPrefix
    let packageHeld = false
    const holdPackage = async route => {
      const req = route.request()
      const scope = req.method() === 'POST' && req.postDataJSON()?.scope
      if (scope?.keys?.length === 1 && scope.keys[0].endsWith('/account/root')) rootPrefix = scope.prefix
      else if (rootPrefix && scope?.prefix === rootPrefix && !packageHeld) {
        packageHeld = true
        await heldPacket
      }
      return route.fallback()
    }
    try {
      await fillForm(abandoned)
      await abandoned.context().route('**/dkvs/active/sync*', holdPackage)
      await abandoned.getByRole('button', {name:'Import Wallet',exact:true}).click()
      await expect.poll(() => packageHeld, {timeout:90000,message:'root found, recovery collection read outstanding'}).toBe(true)
      await abandoned.evaluate(() => {
        location.hash = '#/create'
        window.__importRelease = null
        window.sat20wallet_wasm.release().then(result => { window.__importRelease = result.code })
      })
      await expect.poll(() => abandoned.evaluate(() => window.__importRelease),
        {timeout:8000,message:'release must complete with the recovery response still held'}).toBe(0)
      releasePacket()
      await abandoned.context().unroute('**/dkvs/active/sync*', holdPackage)
      await abandoned.reload()
      await ready(abandoned)
      assert.deepEqual(await catalog(abandoned), [], 'late recovery data did not restore the cancelled wallet')
    } finally {
      releasePacket()
      await abandoned.context().close()
    }

    await fillForm(imported)
    let rootReads = 0
    const rootRoute = '**/dkvs/active/sync*'
    const firstReadBusy = route => {
      const req = route.request()
      const keys = req.method() === 'POST' && req.postDataJSON()?.scope?.keys
      if (keys?.length === 1 && keys[0].endsWith('/account/root') && ++rootReads === 1) {
        return route.fulfill({status:503, contentType:'text/plain', body:'unavailable',
          headers:{'access-control-allow-origin':'*'}})
      }
      return route.fallback()
    }
    await imported.context().route(rootRoute, firstReadBusy)
    try {
      await imported.getByRole('button', { name: 'Import Wallet', exact: true }).click()
      await imported.waitForURL('**/#/wallet', { timeout: 90000 })
      assert.ok(rootReads >= 2, 'verified recovery must follow the temporary failure')
    } finally {
      await imported.context().unroute(rootRoute, firstReadBusy)
    }
    assert.equal(await imported.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().accountRecovery?.status), 'found')
    assert.equal((await accountCall(imported, 'getAccountView')).account_id, root.accounts[0].account_id)
    const restored = await catalog(imported)
    assert.deepEqual(catalogData(restored), expected)
    assert.equal(restored[0].accounts[1].name, 'Travel')
    await imported.reload()
    await ready(imported)
    await imported.getByLabel('Enter Your Password', { exact: true }).fill(newPassword)
    await imported.getByRole('button', { name: 'Unlock', exact: true }).click()
    await imported.waitForURL('**/#/wallet', { timeout: 90000 })
    const reopened = await catalog(imported)
    assert.deepEqual(reopened, restored)
    assert.equal(reopened[0].name, 'PWA Root')
  })
  return { owner, recovery, imported, root, rootMnemonic }
}

async function runAccountGate() {
  const { owner, recovery, imported, root, rootMnemonic } = await runRootImport()
  await check('remote selected-wallet deletion refreshes PWA selection address and public key', async () => {
    await owner.evaluate(async credential => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const [error] = await wallet.createWallet(credential)
      if (error) throw error
      await wallet.addAccount('Child savings', 1)
    }, password)
    const child = (await catalog(owner)).find(wallet => wallet.fingerprint !== root.fingerprint)
    await assert.rejects(walletCall(owner, 'updateWalletName', String(child.id), 'PWA Root'))
    await assert.rejects(walletCall(owner, 'ensureAccount', String(child.id), 1024, 'Too many'))
    for (const index of [-1, 0.5, 2 ** 32, 2 ** 32 - 1]) {
      await assert.rejects(walletCall(owner, 'updateAccountMetadata', String(child.id), index, 'Invalid index'))
    }
    await recovery.waitForFunction(fingerprint => {
      const catalog = window.__SAT20_PWA_VERIFY__.useWalletStore().wallets
      return catalog.some(wallet => wallet.fingerprint === fingerprint && wallet.accounts.length === 2)
    }, child.fingerprint, { timeout: 90000 })
    await recovery.evaluate(async fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      await wallet.switchWallet(wallet.wallets.find(item => item.fingerprint === fingerprint).id)
      await wallet.switchToAccount(1)
    }, child.fingerprint)
    // Keep the deleting device on the root; the selected child is remote.
    await owner.evaluate(async fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const rootWallet = wallet.wallets.find(item => item.fingerprint === fingerprint)
      if (!rootWallet) throw new Error('Owner root wallet is missing before remote deletion')
      await wallet.switchWallet(rootWallet.id)
      if (wallet.wallet?.fingerprint !== fingerprint || wallet.accountIndex !== 0) {
        throw new Error('Owner root selection did not complete before remote deletion')
      }
    }, root.fingerprint)
    await owner.evaluate(async id => {
      const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().deleteWallet(id)
      if (error) throw error
    }, String(child.id))
    await recovery.waitForFunction(fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return wallet.wallets.length === 1 && wallet.wallet?.fingerprint === fingerprint && wallet.accountIndex === 0
        && wallet.address === wallet.wallet.accounts[0].address && wallet.publicKey === wallet.wallet.accounts[0].pubKey
    }, root.fingerprint, { timeout: 90000 })
    const identity = await recovery.evaluate(() => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return { address: wallet.address, publicKey: wallet.publicKey }
    })
    assert.equal(identity.address, (await walletCall(recovery, 'getWalletAddress', 0)).address)
    assert.equal(identity.publicKey, (await walletCall(recovery, 'getWalletPubkey', 0)).pubKey)
    await recovery.reload()
    await ready(recovery)
    await unlock(recovery, newPassword)
    assert.equal(await recovery.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().accountIndex), 0)
  })
  await check('PWA password change survives page reload and retains selection', async () => {
    await walletCall(owner, 'changePassword', password, newPassword)
    await owner.reload()
    await ready(owner)
    await assert.rejects(walletCall(owner, 'unlockWallet', password))
    await unlock(owner, newPassword)
    assert.equal((await accountCall(owner, 'getAccountView')).account_id, root.accounts[0].account_id)
    assert.equal((await catalog(owner))[0].name, 'PWA Root')
  })
  await check('PWA offline reload unlocks persisted account and retains local wallet data', async () => {
    const before = await catalog(owner)
    const identity = (await accountCall(owner, 'getAccountView')).account_id
    const endpoints = nodeAPIOrigins.map(origin => `${origin}/**`)
    const unavailable = route => route.abort('failed')
    for (const endpoint of endpoints) await owner.context().route(endpoint, unavailable)
    try {
      // Keep PWA assets available while indexer and CoreNode APIs are unreachable.
      // Reload discards the WASM Manager; encrypted wallet data and the DKVS
      // replica remain in this device's SDK IndexedDB.
      await owner.reload()
      await ready(owner)
      await assert.rejects(walletCall(owner, 'unlockWallet', password))
      await unlock(owner, newPassword)
      assert.deepEqual(await catalog(owner), before)
      const status = await accountCall(owner, 'getAccountView')
      assert.equal(status.account_id, identity)
      assert.equal(Boolean(status.locator), true)
      assert.equal((await accountCall(owner, 'preflightRecovery', newPassword, (await catalog(owner)).map(wallet => wallet.id))).account_id, identity)
    } finally {
      for (const endpoint of endpoints) await owner.context().unroute(endpoint, unavailable)
    }
    assert.equal((await accountCall(owner, 'getAccountView')).account_id, identity)
    await waitForAccountWrite(owner, accountCall)
  })
  await check('network password prompt rejects wrong password and cancel preserves account', async () => {
    const before = await catalog(owner)
    const switching = owner.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().setNetwork('mainnet'))
    const dialog = owner.getByRole('dialog')
    await dialog.locator('input[type="password"]').fill('incorrect')
    await dialog.getByRole('button', { name: 'Confirm', exact: true }).click()
    await dialog.getByRole('alert').waitFor()
    await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
    assert.equal(await switching, false)
    assert.deepEqual(await catalog(owner), before)
    assert.equal(await owner.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().network), expectedNetwork)
    assert.equal((await accountCall(owner, 'getAccountView')).account_id, root.accounts[0].account_id)
  })
  // Keep this strict regression last, after completing the other replicas.
  await check('locked remote deletion followed by offline unlock refreshes PWA identity from local SDK', async () => {
    // Earlier recovery cases have their own replicas. Finish those devices so
    // this boundary is exercised by exactly the owner and the locked replica.
    for (const page of [imported]) await page.context().close()
    await owner.evaluate(async credential => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const [error] = await wallet.createWallet(credential)
      if (error) throw error
      await wallet.addAccount('Locked deletion savings', 1)
    }, newPassword)
    const child = (await catalog(owner)).find(wallet => wallet.fingerprint !== root.fingerprint)
    assert.ok(child, 'fixture must create a non-root wallet')
    await recovery.waitForFunction(fingerprint => {
      return window.__SAT20_PWA_VERIFY__.useWalletStore().wallets
        .some(wallet => wallet.fingerprint === fingerprint && wallet.accounts.length === 2)
    }, child.fingerprint, { timeout: 90000 })
    await recovery.evaluate(async fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      await wallet.switchWallet(wallet.wallets.find(item => item.fingerprint === fingerprint).id)
      await wallet.switchToAccount(1)
    }, child.fingerprint)
    const beforeLock = await recovery.evaluate(async () => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const session = await import('/lib/walletSession.ts')
      return { walletId: wallet.walletId, accountIndex: wallet.accountIndex, runtimeRunning: session.isWalletRuntimeUnlocked() }
    })
    assert.equal(beforeLock.accountIndex, 1)
    assert.equal(beforeLock.runtimeRunning, true, 'exercise lock with a running SDK')
    // A stale UI selection can remain in the catalog while the SDK has already
    // selected another wallet. Unlock must adopt its authenticated current ID,
    // rather than treating existence of the old catalog entry as confirmation.
    const replicaRoot = (await catalog(recovery)).find(wallet => wallet.fingerprint === root.fingerprint)
    await walletCall(recovery, 'switchWallet', String(replicaRoot.id), '')
    await recovery.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().lockWallet())
    await unlock(recovery, newPassword)
    const adopted = await recovery.evaluate(() => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      return { id: wallet.walletId, index: wallet.accountIndex, count: wallet.wallets.length,
        address: wallet.address, pubKey: wallet.publicKey }
    })
    assert.equal(adopted.id, String(replicaRoot.id))
    assert.equal(adopted.index, 0)
    assert.equal(adopted.count, 2, 'adoption must work while the previous wallet still exists')
    assert.equal(adopted.address, replicaRoot.accounts[0].address)
    assert.equal(adopted.pubKey, replicaRoot.accounts[0].pub_key)
    await recovery.evaluate(async fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      await wallet.switchWallet(wallet.wallets.find(item => item.fingerprint === fingerprint).id)
      await wallet.switchToAccount(1)
    }, child.fingerprint)
    await recovery.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().lockWallet())
    // Keep the deleting device on the root; the selected child is remote.
    await owner.evaluate(async fingerprint => {
      const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
      const rootWallet = wallet.wallets.find(item => item.fingerprint === fingerprint)
      if (!rootWallet) throw new Error('Owner root wallet is missing before remote deletion')
      await wallet.switchWallet(rootWallet.id)
      if (wallet.wallet?.fingerprint !== fingerprint || wallet.accountIndex !== 0) {
        throw new Error('Owner root selection did not complete before remote deletion')
      }
    }, root.fingerprint)
    await owner.evaluate(async id => {
      const [error] = await window.__SAT20_PWA_VERIFY__.useWalletStore().deleteWallet(id)
      if (error) throw error
    }, String(child.id))
    await waitAccountBackup(owner, accountCall)
    await assert.rejects(accountCall(recovery, 'getAccountView'), /Wallet must be unlocked/)
    await expect.poll(async () => {
      const wallets = await catalog(recovery)
      return wallets.length === 1 && !wallets.some(wallet => wallet.fingerprint === child.fingerprint)
    }, { timeout: 90000 }).toBe(true)
    assert.equal(await recovery.evaluate(() => window.__SAT20_PWA_VERIFY__.useWalletStore().locked), true)
    // Let the deletion event finish while locked, then take only the node APIs
    // offline. Unlock must reconcile persisted local state without another RPC.
    await new Promise(resolve => setTimeout(resolve, 1500))
    const endpoints = nodeAPIOrigins.map(origin => `${origin}/**`)
    const unavailable = route => route.abort('failed')
    for (const endpoint of endpoints) await recovery.context().route(endpoint, unavailable)
    try {
      await unlock(recovery, newPassword)
      const observed = await recovery.evaluate(async () => {
        const wallet = window.__SAT20_PWA_VERIFY__.useWalletStore()
        const [catalogError, sdkCatalog] = await window.sat20.getWalletCatalog()
        const [addressError, sdkAddress] = await window.sat20.getWalletAddress(0)
        const [keyError, sdkKey] = await window.sat20.getWalletPubkey(0)
        if (catalogError || addressError || keyError) throw catalogError || addressError || keyError
        return { locked: wallet.locked, pwaWalletId: wallet.walletId, sdkRootId: String(sdkCatalog.wallets[0].id),
          pwaWalletCount: wallet.wallets.length, sdkWalletCount: sdkCatalog.wallets.length, accountIndex: wallet.accountIndex,
          rootFingerprint: sdkCatalog.wallets[0].fingerprint,
          addressMatches: wallet.address === sdkAddress.address, publicKeyMatches: wallet.publicKey === sdkKey.pubKey }
      })
      console.log(JSON.stringify({ case: 'locked deletion offline unlock', observation: observed }))
      assert.equal(observed.locked, false)
      assert.equal(observed.sdkWalletCount, 1)
      assert.equal(observed.rootFingerprint, root.fingerprint)
      assert.equal(observed.pwaWalletId, observed.sdkRootId, 'unlock retained a deleted selected wallet')
      assert.equal(observed.pwaWalletCount, observed.sdkWalletCount)
      assert.equal(observed.accountIndex, 0)
      assert.equal(observed.addressMatches, true)
      assert.equal(observed.publicKeyMatches, true)
    } finally {
      for (const endpoint of endpoints) await recovery.context().unroute(endpoint, unavailable)
    }
  })
  await recovery.context().close()
  await owner.context().close()
  await runPwaBiometricCases({ check, device, ready, walletCall, accountCall }, { basicWallet: {
    mnemonic: rootMnemonic, password: newPassword, address: root.accounts[0].address,
  } })
  await runPwaUsageCases({ check, device, waitingDevice, ready, unlock, catalog, walletCall, accountCall,
    password, newPassword, nodeAPIOrigins, preserveBrowserFailureState })
  await runAccountPageCases({ check, device, preserveBrowserFailureState })
  assert.deepEqual(pageErrors, [], 'PWA must not produce unhandled page errors')
}

let runFailed = false

async function prepareBiometricRoot() {
  const owner = await device()
  let actor
  try {
    const mnemonic = await owner.evaluate(async credential => {
      const [error, phrase] = await window.__SAT20_PWA_VERIFY__.useWalletStore().createWallet(credential)
      if (error) throw error
      return phrase
    }, password)
    await waitForAccountWrite(owner, accountCall)
    await setupAccount({ accountCall, catalog, password }, owner)
    actor = { mnemonic, password, address: (await walletCall(owner, 'validateMnemonic', mnemonic, '')).address }
  } finally { await owner.context().close() }
  return actor
}

try {
  await server.listen()
  browser = runnerResources.own('browser', await chromium.launch({ headless: true, ...(executable ? { executablePath: executable } : {}) }))
  await registerOwnedBrowser(browser)
  if (storageWasm) await runIndexedDBStorageGate()
  else if (sdkWASM) {
    if (posFixture.uiBusinessOnly) {
      const helpers = { check, device, pageErrors, selectedCases: focusedWalletCases, preserveBrowserFailureState }
      if (focusedWalletCases.every(name => accountPageCases.includes(name))) await runAccountPageCases(helpers)
      else await runSDKUICases(helpers, posFixture)
    } else {
      await runSDKWASMCases({ check, device, pageErrors, preserveBrowserFailureState }, posFixture)
    }
  }
  else if (posFixture) {
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers, nodeAPIOrigins, integrationDapp, selectedCases: focusedWalletCases, preserveBrowserFailureState }
    // Independent feature groups use fresh browser stores and continue after
    // another group fails; the required-case ledger still fails the whole gate.
    for (const [run, names] of [[runPwaSilentPayCases, requiredPwaSilentPayCases], [runPwaPosCases, [...requiredPwaPosCases, ...requiredPwaRgbCrossLayerCases, ...optionalPwaEscapeCases]], [runPwaL1ProtocolCases, requiredPwaL1ProtocolCases], [runPwaWalletBasicCases, requiredPwaWalletBasicCases],
      [runPwaIntegrationCases, requiredPwaIntegrationCases], [runPwaToolsCases, requiredPwaToolsCases],
      [runPwaMintCases, requiredPwaMintCases], [runPwaMiningCases, regtestMode ? requiredPwaRegtestMiningCases : requiredPwaMiningCases],
      [runPwaNodeCases, requiredPwaNodeCases]]) {
      if (run === runPwaSilentPayCases && !posFixture.silentPay) continue
      if (focusedWalletCases && !names.some(name => focusedWalletCases.includes(name))) continue
      try { await run(helpers, posFixture) }
      catch (error) {
        console.error(JSON.stringify({ suite: run.name, status: 'fail', message: error.message }))
        if (focusedWalletCases) throw error
        process.exitCode = 1
      }
    }
    if (focusedWalletCases) assert.deepEqual(pageErrors, [], 'focused wallet rerun must not produce unhandled page errors')
    await check(requiredWalletRuntimeCases[0], async () => {
      assert.deepEqual(pageErrors, [], 'Wallet PWA must not produce unhandled page errors')
    })
  }
  else if (rgbFixture) {
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions }
    if (!focusedRGBCases || focusedRGBCases.includes(requiredRGBCases[0])) await runRgbPwaCases(helpers, rgbFixture)
    if (!focusedRGBCases || focusedRGBCases.includes(autopayPageCase)) await runAutopayPageCase(helpers, rgbFixture)
    assert.deepEqual(pageErrors, [], 'RGB recovery must not produce unhandled page errors')
  }
  else if (focusedUsageCases) {
    if (focusedUsageCases.includes(rootImportCase)) {
      await check(rootImportCase, async () => {
        const { owner, recovery, imported } = await runRootImport((_name, action) => action())
        for (const page of [imported, recovery, owner]) await page.context().close()
      })
    }
    if (focusedUsageCases.some(name => requiredPwaBiometricCases.includes(name))) {
      const actor = await prepareBiometricRoot()
      try { await runPwaBiometricCases({ check, device, ready, walletCall, accountCall }, { basicWallet: actor }) }
      catch (error) {
        console.error(JSON.stringify({ suite: 'runPwaBiometricCases', status: 'fail', message: error.message }))
        process.exitCode = 1
      }
    }
    await runPwaUsageCases({ check, device, waitingDevice, ready, unlock, catalog, walletCall, accountCall,
      password, newPassword, questions, answers, nodeAPIOrigins, regtestMode, preserveBrowserFailureState,
      focusedUsageCases,
      fixedAccountManagement: regtestMode ? regtestWalletFixture?.fixedAccountManagement : undefined })
    if (focusedUsageCases.some(name => accountPageCases.includes(name))) {
      await runAccountPageCases({ check, device, preserveBrowserFailureState, selectedCases: focusedUsageCases })
    }
    assert.deepEqual(pageErrors, [], 'focused account rerun must not produce unhandled page errors')
  }
  else await runAccountGate()
} catch (error) {
  runFailed = true
  throw error
} finally {
  const required = storageWasm ? [] : sdkWASM ? focusedWalletCases ?? requiredSDKWASMCases : posFixture ? focusedWalletCases ?? [...requiredPwaPosCases, ...requiredPwaL1ProtocolCases, ...requiredPwaWalletBasicCases, ...requiredPwaIntegrationCases, ...requiredPwaToolsCases, ...requiredPwaMintCases, ...requiredPwaMiningCases, ...requiredPwaNodeCases, ...requiredWalletRuntimeCases] : rgbFixture ? focusedRGBCases ?? requiredRGBCases : focusedUsageCases ?? requiredAccountCases
  for (const name of required) {
    if (!completedCases.has(name)) console.log(JSON.stringify({ case: name, status: 'not-run' }))
  }
  const complete = required.every(name => completedCases.get(name) === 'pass')
  const summary = { required: required.length, pass: [...completedCases.values()].filter(status => status === 'pass').length,
    fail: [...completedCases.values()].filter(status => status === 'fail').length,
    not_run: required.filter(name => !completedCases.has(name)).length }
  if (required.length) console.log(JSON.stringify({ caseSummary: summary, scope: focusedUsageCases || focusedWalletCases || focusedRGBCases ? 'focused-rerun' : 'full-gate' }))
  if (regtestMode && required.length && (runFailed || Number(process.exitCode ?? 0) !== 0 || !complete)) {
    await preserveBrowserFailureState()
  }
  if (required.length && !complete) process.exitCode = 1
  assert.equal(new Set(required).size, required.length, 'required case names must be unique')
  assert.ok([...completedCases.keys()].every(name => required.includes(name)), 'required case registry is incomplete')
}

} catch (error) {
  runnerPrimaryError = error
  throw error
} finally {
  await runnerResources.close(runnerPrimaryError)
}

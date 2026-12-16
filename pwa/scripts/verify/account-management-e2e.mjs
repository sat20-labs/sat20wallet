import { pwaNodeRoleCases, pwaNodeRoleEnv, runPwaNodeRoles } from './pwa-node-role-regtest-e2e.mjs'
import { pwaFaucetCase, pwaFaucetEnv, runPwaFaucet } from './pwa-faucet-regtest-e2e.mjs'
import { pwaRgbExpandCase, pwaRgbExpandEnv, runPwaRgbExpand } from './pwa-rgb-expand-e2e.mjs'
import { registerOwnedBrowser } from './pwa-owned-browser.mjs'
import { rgbOfflineCloseCase } from './rgb-offline-recovery-e2e.mjs'
import { createRunnerResources } from './pwa-runner-resources.mjs'
import { regtestChannelCases, walletPWARuntimeCases as requiredWalletRuntimeCases } from './wallet-pwa-groups.mjs'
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
import { requiredPwaPosCases, requiredPwaRgbCrossLayerCases, optionalPwaRgbMarketCases, optionalRgbLaunchCase, optionalRgbAmmCase, optionalPwaEscapeCases, rgbPriL2Case, mainWalletCases, mainWalletLanes, rgbMarketLimitPartialCase, rgbMarketAmmLiquidityCase, runPwaPosCases } from './pos-pwa-e2e.mjs'
import { requiredPwaL1ProtocolCases, runPwaL1ProtocolCases } from './wallet-l1-assets-e2e.mjs'
import { requiredPwaWalletBasicCases, runPwaWalletBasicCases } from './wallet-basic-e2e.mjs'
import { requiredPwaRegtestSPCases, requiredPwaSilentPayCases, runPwaSilentPayCases } from './silentpay-e2e.mjs'
import { createPwaIntegrationDapp, regtestPwaDappCases, requiredPwaIntegrationCases, runPwaIntegrationCases } from './wallet-integrations-e2e.mjs'
import { regtestCorePubKey } from './local-real-regtest.mjs'
import { requiredPwaMiningCases, requiredPwaRegtestMiningCases, runPwaMiningCases } from './wallet-mining-e2e.mjs'
import { requiredPwaNodeCases, runPwaNodeCases } from './wallet-node-e2e.mjs'
import { requiredPwaToolsCases, runPwaToolsCases } from './wallet-tools-e2e.mjs'
import { requiredPwaMintCases, runeOpenMintCase, runPwaMintCases } from './wallet-mint-e2e.mjs'
import { runeOpenFailure } from './wallet-runes-mint-e2e.mjs'
import { requiredSDKWASMCases, runSDKWASMCases } from './sdk-wasm-e2e.mjs'
import { sdkUICases as sdkJourneys, sdkAccountCases as accountJourneys, sdkUIRoles as journeyRoles, runSDKUICases } from './sdk-ui-e2e.mjs'
import { setupAccount, restoreAccount, waitAccountBackup } from './account-fixture-e2e.mjs'
import { autopayPageCase, runAutopayPageCase } from './autopay-page-e2e.mjs'
import { accountPageCases, runAccountPageCases } from './account-pages-e2e.mjs'
import { rgbScopeCase, rgbPriBackupCase, rgbOfficialOutCase, rgbOfficialAcceptCase, rgbOfficialReturnCase, rgbOfficialBlindCase, rgbColdProbeCases, rgbColdCheckpointCase, rgbOrdinarySendCases, runPwaRgbCases } from './wallet-rgb-e2e.mjs'
import { rgbChildInvoiceCase } from './rgb-child-invoice-e2e.mjs'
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
const localRegtest = regtestMode && process.env.SAT20_E2E_LOCAL_REAL === '1'
const rgbOrdinarySend = focusedWalletCases?.some(name => rgbOrdinarySendCases.includes(name)) === true
const runeOpenSelected = focusedWalletCases?.includes(runeOpenMintCase) === true
const runeOpenActor = regtestWalletFixture?.runeOpenWallet
if (runeOpenSelected || runeOpenActor !== undefined) {
  assert.ok(runeOpenSelected && focusedWalletCases.length === 1 && localRegtest && !sdkWASM &&
    regtestFixture?.remoteAttach === false && !regtestWalletFixture.existingPwaURL &&
    typeof process.env.SAT20_REAL_PWA_SHARED_REQUEST === 'string' &&
    isAbsolute(process.env.SAT20_REAL_PWA_SHARED_REQUEST) &&
    process.env.SAT20_REAL_PWA_SHARED_REQUEST.endsWith('/request.json') &&
    regtestWalletFixture.realBitcoinControl === true && typeof regtestWalletFixture.control_url === 'string',
  'Runes requires the exact single case and its original owned shared Regtest request')
  const controller = new URL(regtestWalletFixture.control_url)
  assert.ok(controller.protocol === 'http:' && controller.hostname === '127.0.0.1' && controller.port &&
    !controller.username && !controller.password && !controller.search && !controller.hash, 'Runes requires the owned Bitcoin controller')
  const bootAddress = regtestFixture.anchorEvidence?.l2Credit?.recipientAddress
  assert.ok(typeof bootAddress === 'string' && bootAddress === regtestWalletFixture.basicWallet?.address &&
    typeof runeOpenActor?.address === 'string' && /^bcrt1p[0-9a-z]+$/.test(runeOpenActor.address) &&
    runeOpenActor.address !== bootAddress && /^5120[0-9a-f]{64}$/.test(runeOpenActor.pk_script ?? '') &&
    typeof runeOpenActor.mnemonic === 'string' && runeOpenActor.mnemonic.length > 0 &&
    typeof runeOpenActor.password === 'string' && runeOpenActor.password.length > 0,
  'Runes wallet must be the funded independent actor, not the original H2 wallet')
}
const rgbBackupOnly = regtestWalletFixture?.rgbPriorityBackupOnly === true
const rgbPriCases = rgbBackupOnly ? [rgbPriBackupCase] : [rgbPriL2Case, rgbPriBackupCase]
const rgbPriReady = regtestWalletFixture?.rgbPriority === true && localRegtest && !sdkWASM &&
  regtestFixture?.remoteAttach === false && regtestWalletFixture.realBitcoinControl === true &&
  regtestWalletFixture.node_count === 2 &&
  (rgbBackupOnly
    ? Boolean(regtestWalletFixture.rgbPriorityBackup) && !regtestWalletFixture.asset?.key && !regtestWalletFixture.rgbPriorityL2Indexers
    : regtestWalletFixture.realSatoshiNetFunds === true) &&
  focusedWalletCases?.length === rgbPriCases.length &&
  focusedWalletCases.every((name, index) => name === rgbPriCases[index])
if (regtestWalletFixture?.rgbPriority === true) {
  assert.ok(rgbPriReady, 'run the exact selected RGB priority cases on the runner-owned chains')
  assert.ok(!regtestWalletFixture.rgbCrossLayer && !regtestWalletFixture.marketRoot &&
    !regtestWalletFixture.existingPwaURL, 'priority cases need no Market or existing wallet')
  assert.ok(regtestWalletFixture.asset?.key || regtestWalletFixture.rgbPriorityBackup, 'no prepared priority lane')
}
const sharedMarketLanes = [[optionalPwaRgbMarketCases[0], rgbMarketLimitPartialCase],
  [optionalRgbAmmCase, rgbMarketAmmLiquidityCase]]
const sharedMarketCases = sharedMarketLanes.flat()
const marketShared = regtestWalletFixture?.rgbMarketShared === true
const marketSharedReady = marketShared && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  regtestWalletFixture?.rgbCrossLayer === true && regtestWalletFixture.realSatoshiNetFunds === true &&
  regtestWalletFixture.realBitcoinControl === true &&
  focusedWalletCases?.length === sharedMarketCases.length &&
  focusedWalletCases.every((name, index) => name === sharedMarketCases[index])
if (marketShared) {
  assert.ok(marketSharedReady, 'shared Market requires its exact four cases on runner-owned chains')
  const { rgbMarketLimit: limit, rgbMarketAmm: amm, rgbMarketBlocked: blocked } = regtestWalletFixture
  assert.ok(blocked && Object.keys(blocked).every(lane => lane === 'limit' || lane === 'amm'))
  assert.equal(Boolean(limit), !blocked.limit, 'Limit fixture readiness must be explicit')
  assert.equal(Boolean(amm), !blocked.amm, 'AMM fixture readiness must be explicit')
  assert.ok(limit || amm, 'at least one safe native Market fixture is required')
  if (limit && amm) {
    assert.notEqual(limit.asset, amm.asset)
    assert.notEqual(limit.contract, amm.contract)
  }
}
const marketLimitSelected = focusedWalletCases?.some(name => optionalPwaRgbMarketCases.includes(name)) === true
const marketLimitReady = marketLimitSelected && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  regtestWalletFixture?.rgbCrossLayer === true && regtestWalletFixture.realSatoshiNetFunds === true &&
  Boolean(regtestWalletFixture.rgbMarketLimit)
if (marketLimitSelected && !marketSharedReady) {
  assert.ok(marketLimitReady && focusedWalletCases.length === 1,
    'Market Limit requires just its selected case and the funded, runner-owned RGB Regtest fixture')
}
const marketLaunchSelected = focusedWalletCases?.includes(optionalRgbLaunchCase) === true
const marketLaunchReady = marketLaunchSelected && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  regtestWalletFixture?.rgbCrossLayer === true && regtestWalletFixture.realSatoshiNetFunds === true &&
  Boolean(regtestWalletFixture.rgbMarketLaunchpool)
if (marketLaunchSelected) {
  assert.ok(marketLaunchReady && focusedWalletCases.length === 1,
    'Market Launchpool requires just its selected case and the funded, runner-owned RGB Regtest fixture')
}
const marketAmmSelected = focusedWalletCases?.includes(optionalRgbAmmCase) === true
const marketAmmReady = marketAmmSelected && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  regtestWalletFixture?.rgbCrossLayer === true && regtestWalletFixture.realSatoshiNetFunds === true &&
  Boolean(regtestWalletFixture.rgbMarketAmm)
if (marketAmmSelected && !marketSharedReady) {
  assert.ok(marketAmmReady && focusedWalletCases.length === 1,
    'Market AMM requires just its selected case and the funded, runner-owned RGB Regtest fixture')
}
const rgbOfflineCloseSelected = focusedWalletCases?.includes(rgbOfflineCloseCase) === true
const rgbOfflineCloseEnv = 'SAT20_REAL_PWA_RGB_OFFLINE_CLOSE'
if (rgbOfflineCloseSelected || regtestWalletFixture?.rgbOfflineClose || process.env[rgbOfflineCloseEnv] !== undefined) {
  assert.deepEqual(focusedWalletCases, [rgbOfflineCloseCase], 'offline recovery requires the exact selected leaf')
  assert.ok(rgbOfflineCloseSelected && process.env[rgbOfflineCloseEnv] === '1' &&
    localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
    regtestWalletFixture?.rgbOfflineClose && regtestWalletFixture.rgbPrivateCoreReady === true &&
    regtestWalletFixture.rgbCrossLayer === true && regtestWalletFixture.node_count === 2 &&
    regtestWalletFixture.realSatoshiNetFunds === true && regtestWalletFixture.realBitcoinControl === true &&
    regtestWalletFixture.realChannel === true && regtestWalletFixture.resumePrivateChannel === true &&
    !regtestWalletFixture.marketRoot && !regtestWalletFixture.existingPwaURL,
  'offline recovery requires its original owned real Regtest, not Market or an attached wallet')
}
const rgbCrossLayerFixture = !rgbOfflineCloseSelected && (regtestMode && focusedWalletCases?.some(name => requiredPwaRgbCrossLayerCases.includes(name)) || marketLimitReady || marketLaunchReady || marketAmmReady)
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
if (rgbOrdinarySend || regtestWalletFixture?.rgbOrdinarySend !== undefined) {
  assert.ok(rgbOrdinarySend && localRegtest && process.platform === 'linux' && !sdkWASM && !storageWasm &&
    regtestFixture?.remoteAttach === false && !regtestWalletFixture.existingPwaURL &&
    regtestWalletFixture.rgbOrdinarySend === true && regtestWalletFixture.realBitcoinControl === true &&
    regtestWalletFixture.directWallets && regtestWalletFixture.rgbWallets &&
    typeof regtestWalletFixture.rgbOrdinaryEsplora === 'string' && typeof regtestWalletFixture.control_url === 'string',
  'ordinary RGB sends require the original owned Regtest, two funded root pairs and the real Bitcoin endpoints')
  assert.deepEqual(focusedWalletCases, rgbOrdinarySendCases, 'ordinary RGB sends require all four original UI leaves in order')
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
const officialInvoiceOut = localRegtest && !sdkWASM && Boolean(regtestWalletFixture?.officialInvoiceOutPath) &&
  focusedWalletCases?.length === 1 && [rgbOfficialOutCase, rgbOfficialAcceptCase, rgbOfficialReturnCase, rgbOfficialBlindCase].includes(focusedWalletCases[0])
const officialOutPrivacy = officialInvoiceOut && focusedWalletCases[0] !== rgbOfficialOutCase
const officialInvoiceCase = 'RGB PWA: official CLI witness invoice validates before broadcast and completes on chain'
const officialInvoice = localRegtest && !sdkWASM && Boolean(regtestWalletFixture?.officialInvoicePath) &&
  focusedWalletCases?.length === 1 && focusedWalletCases[0] === officialInvoiceCase
const accountScopeRgb = localRegtest && !sdkWASM && !regtestFixture?.remoteAttach &&
  regtestWalletFixture?.rgbAccountScope === true && regtestWalletFixture.realBitcoinControl === true &&
  focusedWalletCases?.length === 1 && focusedWalletCases[0] === rgbScopeCase
const childInvoiceRgb = localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  Boolean(regtestWalletFixture?.childInvoiceWallets) && regtestWalletFixture.realBitcoinControl === true &&
  focusedWalletCases?.length === 1 && focusedWalletCases[0] === rgbChildInvoiceCase
const accountProxy = regtestWalletFixture?.rgbAccountSync && regtestWalletFixture?.rgbProxyWallets
  ? Object.assign({}, await import('./rgb-account-sync-e2e.mjs'), await import('./rgb-proxy-invoice-e2e.mjs')) : null
const accountProxyRecheck = process.env.SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK
const rgbManualColdFull = accountProxyRecheck === 'manual-cold-full'
const rgbManualColdOfficial = accountProxyRecheck === 'manual-cold-official'
const rgbManualColdBlind = accountProxyRecheck === 'manual-cold-blind'
const rgbManualCold = accountProxyRecheck === 'manual-cold' || rgbManualColdFull || rgbManualColdOfficial || rgbManualColdBlind
if (rgbManualCold) Object.assign(accountProxy ?? {}, await import('./rgb-manual-cold-e2e.mjs'))
if (accountProxyRecheck !== undefined) {
  assert.ok(accountProxyRecheck === '1' || accountProxyRecheck === 'account-only' || rgbManualCold, 'unsupported account/Proxy recheck')
  assert.ok(accountProxy, 'the recheck requires the dedicated account and Proxy fixture')
}
const accountOnly = accountProxyRecheck === 'account-only'
const standardProxy = Boolean(accountProxy) && accountProxyRecheck === undefined
const accountProxyCases = rgbManualCold ? (rgbManualColdOfficial ? [accountProxy.rgbManualOfficialCase]
  : rgbManualColdFull ? [accountProxy.rgbManualFullColdCase] : rgbManualColdBlind ? [accountProxy.rgbManualColdBlindCase]
    : accountProxy.rgbManualColdCases) : accountProxy ? [accountProxy.rgbAccountSyncCase, ...accountProxy.rgbProxyInvoiceCases
  .slice(0, accountOnly ? 0 : accountProxyRecheck ? 1 : accountProxy.rgbProxyInvoiceCases.length),
  ...(standardProxy ? accountProxy.rgbBlindGroupCases : [])] : []
if (accountProxy) {
  assert.ok(localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
    regtestWalletFixture.realBitcoinControl === true && regtestWalletFixture.rgbProxy && regtestWalletFixture.rgbProxyEsplora &&
    regtestWalletFixture.rgbProxyWallets.length === accountProxy.rgbProxyInvoiceCases.length,
  'RGB account and Proxy cases require the dedicated owned Regtest fixture')
  if (standardProxy) {
    assert.deepEqual(Object.keys(regtestWalletFixture.rgbBlindWallets ?? {}).sort(),
      ['blind-cold', 'blind-prepared', 'isolation-batch', 'isolation-prepared', 'isolation-relayed', 'witness-batch'])
  }
  assert.deepEqual(focusedWalletCases, accountProxyCases)
}
if (rgbManualCold || regtestWalletFixture?.rgbManualCold || regtestWalletFixture?.rgbManualColdWallets) {
  assert.ok(rgbManualCold && accountProxy && regtestWalletFixture?.rgbManualCold === true &&
    process.platform === 'linux' && !regtestWalletFixture.existingPwaURL && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
    !process.env.SAT20_REAL_SDK_WALLET_DIR && !process.env.SAT20_REAL_PWA_SHARED_REQUEST)
  const actors = regtestWalletFixture.rgbManualColdWallets
  assert.equal(Boolean(regtestWalletFixture.officialInvoiceOutPath), rgbManualColdOfficial)
  const count = rgbManualColdFull || rgbManualColdOfficial || rgbManualColdBlind ? 1 : 2
  assert.ok(actors?.length === count)
  if (rgbManualColdBlind) assert.match(actors[0]?.receiver?.plain_funding_txid ?? '', /^[0-9a-f]{64}$/)
  const all = actors.flatMap(({ sender, receiver }) => [sender, receiver])
  assert.ok(all.length === 2 * count && all.every(actor => /^bcrt1[a-z0-9]+$/.test(actor?.address ?? '') &&
    /^5120[0-9a-f]{64}$/.test(actor?.pk_script ?? '') && actor?.mnemonic && actor?.password) &&
    new Set(all.map(actor => actor.address)).size === all.length, 'selected cases require actual independent test funding')
}
const mainWalletFunds = regtestWalletFixture?.mainWalletFunds === true
if (mainWalletFunds || process.env.SAT20_REAL_PWA_MAIN_WALLET) {
  assert.ok(mainWalletFunds && process.env.SAT20_REAL_PWA_MAIN_WALLET === '1' &&
    localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
    !regtestWalletFixture.existingPwaURL && !regtestWalletFixture.rgbCrossLayer &&
    !process.env.SAT20_REAL_SATOSHINET_ATTACH && regtestWalletFixture.realChannel === true &&
    regtestWalletFixture.realSatoshiNetFunds === true && regtestWalletFixture.realBitcoinFunds === true &&
    regtestWalletFixture.realBitcoinControl === true && regtestWalletFixture.node_count === 2 &&
    regtestWalletFixture.pos_v2_active === true && regtestWalletFixture.activation_height === 1 &&
    regtestWalletFixture.resumePrivateChannel === true &&
    typeof regtestWalletFixture.privateChannelID === 'string' && /^bcrt1[a-z0-9]+$/.test(regtestWalletFixture.privateChannelID) &&
    regtestWalletFixture.asset?.key === 'ordx:f:pwapos',
  'main-wallet funds requires its exact own H1 and original real channel')
  assert.deepEqual(focusedWalletCases, mainWalletCases)
  const keys = ['::', 'ordx:f:pwapos']
  assert.deepEqual(Object.keys(regtestWalletFixture.publicContracts ?? {}).sort(), keys)
  assert.deepEqual(Object.keys(regtestWalletFixture.publicBridgeEvidence ?? {}).sort(), keys)
  for (const key of keys) {
    const route = regtestWalletFixture.publicContracts[key]
    const witness = regtestWalletFixture.publicBridgeEvidence[key]
    assert.ok(typeof route === 'string' && route.length > 0 && route.length < 256 &&
      /^[0-9a-f]{64}$/.test(witness?.enable_txid ?? '') && /^[0-9a-f]{64}$/.test(witness.enable_block_hash) &&
      witness.withdraw_amount === (key === '::' ? 4000 : 400) &&
      Number.isSafeInteger(witness.planned_invoke_fee) && witness.planned_invoke_fee > 0,
    'the original native stages must prove both independent active public routes')
  }
}
const rgbColdProbe = regtestWalletFixture?.rgbColdProbe === true
const rgbColdCheckpoint = regtestWalletFixture?.rgbColdCheckpoint === true
const coldProbeMode = process.env.SAT20_REAL_PWA_RGB_COLD_PROBE
const coldCases = new Map([
  ['1', rgbColdProbeCases],
  ['checkpoint-only', [rgbColdCheckpointCase]],
  ['no-checkpoint-only', [rgbColdProbeCases[0]]],
  ['two-relayed-only', [rgbColdProbeCases[1]]],
]).get(coldProbeMode)
const coldProbeSelection = focusedWalletCases?.some(name => name === rgbColdCheckpointCase || rgbColdProbeCases.includes(name)) === true
if (rgbColdProbe || rgbColdCheckpoint || coldProbeSelection || coldProbeMode) {
  assert.ok(rgbColdProbe && coldProbeSelection && coldCases &&
    rgbColdCheckpoint === (coldProbeMode === 'checkpoint-only') &&
    localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
    !regtestWalletFixture.existingPwaURL && !accountProxy && !regtestWalletFixture.rgbPriority &&
    !regtestWalletFixture.rgbCrossLayer && regtestWalletFixture.realBitcoinControl === true &&
    !process.env.SAT20_REAL_SATOSHINET_ATTACH,
  'RGB cold probe must use the dedicated owned Regtest fixtures and browser')
  assert.deepEqual(focusedWalletCases, coldCases)
  const first = regtestWalletFixture.rgbPriorityBackup
  const actors = [first?.owner, first?.peer]
  if (rgbColdCheckpoint) {
    assert.ok(['rgbProxy', 'rgbProxyEsplora', 'rgbProxyWallets'].every(key => !Object.hasOwn(regtestWalletFixture, key)),
      'the independent checkpoint companion must not prepare or select the Proxy leaf')
  } else {
    assert.ok(typeof regtestWalletFixture.rgbProxy === 'string' && typeof regtestWalletFixture.rgbProxyEsplora === 'string' &&
      regtestWalletFixture.rgbProxyWallets?.length === 1)
    const pair = regtestWalletFixture.rgbProxyWallets[0]
    assert.match(pair?.sender?.pk_script ?? '', /^5120[0-9a-f]{64}$/)
    actors.push(pair?.sender, pair?.receiver)
  }
  assert.ok(actors.every(actor => /^bcrt1[a-z0-9]+$/.test(actor?.address ?? '') &&
    typeof actor.mnemonic === 'string' && actor.mnemonic.length > 0 &&
    typeof actor.password === 'string' && actor.password.length > 0) &&
    new Set(actors.map(actor => actor.address)).size === actors.length,
  'each selected cold-probe leaf must use independently prepared Regtest actors')
}
const coldProbeCleanups = new Map()
const coldRelayReasons = new Set([
  'fixture-or-cleanup', 'fixture-not-ready', 'traffic-observer-unverified', 'cold-cohort-not-established',
  'both-real-acks-not-proven', 'broadcast-count-or-order', 'post-ack-window-unverified', 'settlement-unverified',
  'chain-or-custody-unverified', 'both-acks-zero-broadcast-locks-held', 'zero-broadcast-locks-changed',
  'one-of-two-broadcast', 'broadcast-chain-observations-disagree',
])
const faucetSelected = focusedWalletCases?.includes(pwaFaucetCase) === true
const faucetReady = process.platform === 'linux' && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  !regtestWalletFixture?.existingPwaURL && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
  !process.env.SAT20_REAL_PWA_SHARED_REQUEST && regtestWalletFixture?.realBitcoinControl === true &&
  regtestWalletFixture?.activation_height === 1 && regtestWalletFixture?.node_count === 2 &&
  regtestWalletFixture?.pos_v2_active === true && Boolean(regtestWalletFixture?.faucetRegtest) &&
  Boolean(regtestWalletFixture?.faucetBuyer) && typeof regtestWalletFixture?.control_url === 'string'
if (faucetSelected || regtestWalletFixture?.faucetRegtest || regtestWalletFixture?.faucetBuyer || process.env[pwaFaucetEnv] !== undefined) {
  assert.ok(faucetSelected && faucetReady && process.env[pwaFaucetEnv] === '1',
    'Faucet requires its original owned two-node Regtest fixture and exact runner marker')
  assert.deepEqual(focusedWalletCases, [pwaFaucetCase], 'Faucet requires only its exact browser case')
}
const nodeRoleSelected = focusedWalletCases?.some(name => pwaNodeRoleCases.includes(name)) === true
const nodeRoleReady = process.platform === 'linux' && localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  !regtestWalletFixture?.existingPwaURL && !regtestWalletFixture?.marketRoot && !regtestWalletFixture?.rgbCrossLayer &&
  !process.env.SAT20_REAL_SATOSHINET_ATTACH && !process.env.SAT20_REAL_PWA_SHARED_REQUEST &&
  !process.env.SAT20_PWA_DARWIN_RGB_OWNER && regtestWalletFixture?.realBitcoinControl === true &&
  regtestWalletFixture?.activation_height === 1 && regtestWalletFixture?.node_count === 2 &&
  regtestWalletFixture?.pos_v2_active === true && Boolean(regtestWalletFixture?.nodeRoleRegtest) &&
  Boolean(regtestWalletFixture?.nodeRoleActors) && typeof regtestWalletFixture?.control_url === 'string' &&
  typeof regtestWalletFixture?.nodeRoleProof === 'string'
if (nodeRoleSelected || regtestWalletFixture?.nodeRoleRegtest || regtestWalletFixture?.nodeRoleActors ||
  regtestWalletFixture?.nodeRoleProof || process.env[pwaNodeRoleEnv] !== undefined) {
  assert.ok(nodeRoleSelected && nodeRoleReady && process.env[pwaNodeRoleEnv] === '1',
    'Settings node roles require their owned two-node Regtest fixture and exact runner marker')
  assert.deepEqual(focusedWalletCases, pwaNodeRoleCases, 'Settings node role dependencies must run in the original order')
}
const dappSatsSelected = focusedWalletCases?.some(name => regtestPwaDappCases.includes(name)) === true
const macOfflineGroup = process.env.SAT20_PWA_DARWIN_OFFLINE_GROUP === '1'
const privateRgbOutput = rgbOrdinarySend || macOfflineGroup || nodeRoleSelected || faucetSelected || rgbOfflineCloseSelected || dappSatsSelected || officialOutPrivacy || Boolean(accountProxy) || rgbColdProbe || mainWalletFunds ||
  focusedWalletCases?.includes(pwaRgbExpandCase) === true
const sharedRgbSpliceRecheck = regtestWalletFixture?.rgbSharedSpliceRecheck === true
const sharedRgbCases = sharedRgbSpliceRecheck ? requiredPwaRgbCrossLayerCases
  : [...requiredPwaRgbCrossLayerCases, rgbScopeCase, rgbChildInvoiceCase]
const sharedRgbReady = localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  regtestWalletFixture?.rgbSharedJourney === true && regtestWalletFixture.realBitcoinControl === true &&
  regtestWalletFixture.rgbCrossLayer === true && regtestWalletFixture.rgbAccountScope === true &&
  Boolean(regtestWalletFixture.directWallets && regtestWalletFixture.childInvoiceWallets) &&
  focusedWalletCases?.length === sharedRgbCases.length &&
  focusedWalletCases.every((name, index) => name === sharedRgbCases[index])
if (regtestWalletFixture?.rgbSharedJourney === true || sharedRgbSpliceRecheck) {
  assert.ok(sharedRgbReady, 'the shared fixture requires its exact planned UI leaves')
}
const rgbExpandSelected = focusedWalletCases?.includes(pwaRgbExpandCase) === true
const rgbExpandReady = localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
  !regtestWalletFixture?.existingPwaURL && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
  regtestWalletFixture?.realBitcoinControl === true && Boolean(regtestWalletFixture?.rgbExpandPage)
if (rgbExpandSelected || regtestWalletFixture?.rgbExpandPage) {
  assert.ok(rgbExpandSelected && rgbExpandReady && process.env[pwaRgbExpandEnv] === '1',
    'RGB Expand requires its original owned Regtest fixture and exact runner marker')
  assert.deepEqual(focusedWalletCases, [pwaRgbExpandCase], 'RGB Expand cannot share its synthetic local device handoff')
}
const dappSatsFixture = regtestWalletFixture?.dappSatsPSBT
if (dappSatsSelected || dappSatsFixture) {
  assert.deepEqual(focusedWalletCases, regtestPwaDappCases, 'SatoshiNet DApp must select only its exact signing case')
  assert.ok(localRegtest && !sdkWASM && regtestFixture?.remoteAttach === false &&
    !regtestWalletFixture?.existingPwaURL && !process.env.SAT20_REAL_SATOSHINET_ATTACH &&
    regtestWalletFixture?.realBitcoinControl === true && regtestWalletFixture?.dappWallet?.mnemonic &&
    regtestWalletFixture?.dappRecipient?.address && typeof dappSatsFixture?.psbt === 'string' &&
    typeof regtestWalletFixture?.control_url === 'string', 'SatoshiNet DApp requires its owned real two-node fixture')
}
const executable = process.env.SAT20_BROWSER_EXECUTABLE || (localRegtest ? undefined : [
  '/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge',
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
].find(existsSync))
if (regtestMode && focusedWalletCases) {
  const currentlyRegtestReadyCases = new Set([...requiredPwaWalletBasicCases, ...requiredPwaBiometricCases,
    ...(rgbPriReady ? rgbPriCases : []),
    ...(rgbOrdinarySend ? rgbOrdinarySendCases : []),
    ...(officialInvoice ? [officialInvoiceCase] : []),
    ...(officialInvoiceOut ? [focusedWalletCases[0]] : []),
    ...(accountScopeRgb ? [rgbScopeCase] : []),
    ...(marketSharedReady ? sharedMarketLanes[0] : marketLimitReady ? optionalPwaRgbMarketCases : []),
    ...(marketLaunchReady ? [optionalRgbLaunchCase] : []),
    ...(marketSharedReady ? sharedMarketLanes[1] : marketAmmReady ? [optionalRgbAmmCase] : []),
    ...(childInvoiceRgb ? [rgbChildInvoiceCase] : []),
    ...accountProxyCases,
    ...(rgbColdProbe ? coldCases : []),
    ...(mainWalletFunds ? mainWalletCases : []),
    ...(sharedRgbReady && !sharedRgbSpliceRecheck ? [rgbScopeCase, rgbChildInvoiceCase] : []),
    ...(regtestWalletFixture?.realBitcoinControl ? requiredPwaIntegrationCases.filter(name => name.startsWith("RGB PWA:")) : []),
    ...(regtestWalletFixture?.dappWallet ? requiredPwaIntegrationCases.filter(name => name.startsWith("DApp PWA:")) : []),
    ...(dappSatsSelected ? regtestPwaDappCases : []),
    ...(faucetReady ? [pwaFaucetCase] : []),
    ...(nodeRoleReady ? pwaNodeRoleCases : []),
    ...(rgbExpandReady ? [pwaRgbExpandCase] : []),
    ...(rgbOfflineCloseSelected ? [rgbOfflineCloseCase] : []),
    ...requiredPwaRegtestMiningCases,
    ...(regtestWalletFixture?.silentPay && regtestWalletFixture?.realBitcoinControl &&
      regtestWalletFixture?.control_url ? requiredPwaRegtestSPCases : []),
    ...(regtestWalletFixture?.realBitcoinControl ? requiredPwaMintCases : []),
    ...(runeOpenSelected ? [runeOpenMintCase] : []),
    ...(regtestWalletFixture?.protocolWallets ? requiredPwaL1ProtocolCases : []),
    ...(regtestWalletFixture?.realBitcoinFunds ? [requiredPwaPosCases[9], requiredPwaPosCases[10], requiredPwaPosCases[11], requiredPwaPosCases[24]] : []),
    ...(regtestWalletFixture?.realSatoshiNetFunds ? [requiredPwaPosCases[12]] : []),
    ...regtestChannelCases(regtestWalletFixture),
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
    if (!rgbOfflineCloseSelected) {
      assert.ok(regtestWalletFixture.marketRoot && regtestWalletFixture.marketURL &&
        regtestWalletFixture.marketOrigin && Number(regtestWalletFixture.marketPort) === 3006,
      'RGB cross-layer cases require the isolated local Market fixture')
    }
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
const darwinOwnedRGB = process.env.SAT20_PWA_DARWIN_RGB_OWNER === '1'
const crossExpand = regtestWalletFixture?.crossExpand
if (crossExpand) {
  assert.ok(localRegtest && !regtestFixture.remoteAttach && !regtestWalletFixture.existingPwaURL &&
    !darwinOwnedRGB && regtestWalletFixture.rgbCrossLayer === true && /^[0-9a-f-]{36}$/.test(crossExpand.token) &&
    typeof crossExpand.probe === 'boolean', 'CrossLayer evidence requires the owned local browser fixture')
  assert.deepEqual(focusedWalletCases, requiredPwaRgbCrossLayerCases)
}
let darwinOwners
if (macOfflineGroup) assert.ok(darwinOwnedRGB, 'Mac offline group requires the private browser owner')
if (darwinOwnedRGB) {
  assert.equal(process.platform, 'darwin')
  assert.ok(localRegtest && posFixture && !sdkWASM && !storageWasm && !regtestFixture.remoteAttach &&
    !regtestWalletFixture.existingPwaURL && regtestWalletFixture.realBitcoinControl === true,
  'owned offline RGB browser requires the original local real-chain fixture')
  if (macOfflineGroup) {
    const opening = ['POS PWA: opening confirms the signed Anchor after pending reload',
      'POS PWA: existing READY channel survives page reload without a new funding']
    assert.ok(focusedWalletCases?.length === 1 && (rgbOfflineCloseSelected || opening.includes(focusedWalletCases[0])),
      'Mac private owner admits only the original opening prerequisite and offline recovery')
  } else assert.deepEqual(focusedWalletCases, ['RGB PWA: local NIA balance survives an unavailable public Bitcoin summary'])
  assert.ok(!Object.hasOwn(process.env, 'SAT20_PWA_BROWSER_OWNER_FD') &&
    !Object.hasOwn(process.env, 'NODE_OPTIONS') && !Object.hasOwn(process.env, 'ESBUILD_BINARY_PATH') &&
    process.execArgv.length === 0, 'owned offline RGB browser cannot inherit owner or runtime overrides')
  const [{ startOwnedPipeBrowser }, { createOwnedVite }] = await Promise.all([
    import('./pwa-owned-browser.mjs'), import('./pwa-runner-resources.mjs'),
  ])
  assert.ok(typeof startOwnedPipeBrowser === 'function' && typeof createOwnedVite === 'function',
    'owned offline RGB browser requires the Darwin browser and Vite owners')
  darwinOwners = { startOwnedPipeBrowser, createOwnedVite }
}
const runnerResources = createRunnerResources(darwinOwnedRGB ? {
  preserveOnUnconfirmed: true, retainEvidence: true, expected: { browser: 'browser', vite: 'vite' },
} : undefined)
let runnerPrimaryError
const ordinarySendFail = 'RGB_ORDINARY_SEND_CASE_FAILED'
const ordinarySendPhases = new Set(['asset-setup', 'direct-preview', 'invoice-validation', 'broadcast',
  'chain-confirmation', 'settlement', 'history'])
let ordinarySendPhase = 'runner-setup'
let ordinaryPageError = false
let crossBusinessAssertion
let crossBusinessChannel
let crossFailureVerified = false
let ownedBusinessPass = false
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
    const readinessPath = fixture.rgbMarketLimit ? '/limitOrder/' : fixture.rgbMarketLaunchpool ? '/launchpool/' : fixture.rgbMarketAmm ? '/swap/' : '/transcend'
    const paths = fixture.rgbMarketShared && fixture.rgbMarketLimit && fixture.rgbMarketAmm
      ? ['/limitOrder/', '/swap/'] : [readinessPath]
    while (Date.now() < deadline) {
      if (exited) throw new Error(`Market dev server exited before readiness (${exitInfo})\n${output}`)
      try {
        // Either live route can admit the shared server; each original leaf
        // still grades its own route and can fail independently.
        await Promise.any(paths.map(async path => {
          const response = await fetch(`${origin}${path}?network=regtest`, { signal: AbortSignal.timeout(3000) })
          assert.ok(response.ok)
        }))
        ready = true
        break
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
const integrationDapp = posFixture && !rgbCrossLayerFixture && !officialInvoice && !officialInvoiceOut && !darwinOwnedRGB && !childInvoiceRgb && !rgbPriReady && !accountProxy && !runeOpenSelected && !rgbColdProbe && !mainWalletFunds && !rgbExpandSelected && !rgbOfflineCloseSelected && !faucetSelected && !nodeRoleSelected && !rgbOrdinarySend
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
const viteOptions = {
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
}
const viteOwner = darwinOwners ? runnerResources.own('vite', darwinOwners.createOwnedVite()) : undefined
const browserOwner = darwinOwners ? runnerResources.own('browser', darwinOwners.startOwnedPipeBrowser({
  executablePath: executable,
  profileDir: join(runnerResources.rootDir, 'profile'),
  artifactsDir: join(runnerResources.rootDir, 'artifacts'),
})) : undefined
const server = existingPwaURL ? {
  resolvedUrls: { local: [existingPwaURL] },
  listen: async () => {}, close: async () => {},
} : viteOwner ? await viteOwner.start(() => createServer(viteOptions), instance => instance.listen())
  : runnerResources.own('vite', await createServer(viteOptions))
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
// As in the original Limit grader, decimal histories can encode whole
// RGB units or price sats at either their own scale or as scalar strings.
function wholeMarketUnits(value) {
  if (value && typeof value === 'object') {
    const { Precision, Value } = value
    assert.ok(Number.isInteger(Precision) && Precision >= 0 && Precision <= 64)
    if (typeof Value === 'number') assert.ok(Number.isSafeInteger(Value), 'unsafe market amount')
    assert.match(String(Value), /^\d+$/)
    const divisor = 10n ** BigInt(Precision)
    assert.equal(BigInt(Value) % divisor, 0n, 'expected whole market units')
    return BigInt(Value) / divisor
  }
  if (typeof value === 'number') assert.ok(Number.isSafeInteger(value), 'unsafe market amount')
  assert.match(String(value), /^\d+(?:\.0+)?$/)
  return BigInt(String(value).split('.')[0])
}

// A failed Limit leaf may continue to a different asset only if the shared
// buyer has no unsettled order. The only accepted venue states are empty
// or the exact same fully escrowed seller-only order on both live STP peers.
async function idleLimitAfterError(fixture, completedFull = false) {
  const limit = fixture.rgbMarketLimit
  const quantity = wholeMarketUnits(limit.amount)
  const price = wholeMarketUnits(limit.unitPrice)
  assert.ok(quantity > 0n && price > 0n)
  const expectedTotal = quantity * price
  const peers = fixture.config.Peers
  assert.equal(peers.length, 2)
  assert.deepEqual(peers.map(peer => peer.split('@')[0]).sort(), ['b', 's'])
  const rows = await Promise.all(peers.map(async peer => {
    const stp = new URL(peer.split('@').at(-1))
    assert.ok(stp.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(stp.hostname) &&
      stp.port && !stp.username && !stp.password)
    const url = new URL('/regtest/info/contract/history/' + encodeURIComponent(limit.contract) + '?start=0&limit=100', stp)
    const response = await fetch(url, { redirect: 'error', signal: AbortSignal.timeout(10000) })
    assert.ok(response.ok)
    const body = await response.json()
    assert.equal(body.code, 0)
    const result = typeof body.status === 'string' ? JSON.parse(body.status) : body.status
    const data = result.data ?? []
    assert.ok(Array.isArray(data))
    assert.equal(result.total, data.length, 'Limit state is paginated or incomplete')
    let current = data
    let previousSettlement = ''
    if (completedFull) {
      const finished = data.filter(row => [1, 2].includes(row.OrderType) && row.Done === 1 && row.Reason === '' &&
        row.AssetName === limit.asset && row.FromL1 === false && row.ToL1 === false &&
        wholeMarketUnits(row.ExpectedAmt) === quantity && wholeMarketUnits(row.UnitPrice) === price)
      const fullSell = finished.filter(row => row.OrderType === 1 && row.Address === limit.sellerAddress)
      const fullBuy = finished.filter(row => row.OrderType === 2 && row.Address === limit.buyerAddress)
      assert.equal(fullSell.length, 1)
      assert.equal(fullBuy.length, 1)
      assert.match(fullSell[0].OutTxId, /^[0-9a-f]{64}$/)
      assert.equal(fullSell[0].OutTxId, fullBuy[0].OutTxId)
      assert.equal(wholeMarketUnits(fullSell[0].RemainingAmt ?? '0'), 0n)
      assert.equal(wholeMarketUnits(fullBuy[0].RemainingValue), 0n)
      assert.equal(wholeMarketUnits(fullSell[0].OutValue), expectedTotal)
      assert.equal(wholeMarketUnits(fullBuy[0].OutAmt), quantity)
      previousSettlement = fullSell[0].OutTxId
      current = data.filter(row => row !== fullSell[0] && row !== fullBuy[0])
    }
    if (current.length === 0) return { resting: '', previousSettlement }
    assert.equal(current.length, 1)
    const sell = current[0]
    assert.equal(sell.OrderType, 1)
    assert.equal(sell.Done, 0)
    assert.equal(sell.FromL1, false)
    assert.equal(sell.Address, limit.sellerAddress)
    assert.equal(sell.AssetName, limit.asset)
    assert.equal(sell.Reason, '')
    assert.ok(!sell.OutTxId && /^[0-9a-f]{64}:[0-9]+$/.test(sell.InUtxo))
    const placedAmount = wholeMarketUnits(sell.ExpectedAmt)
    const placedPrice = wholeMarketUnits(sell.UnitPrice)
    const restingAmount = wholeMarketUnits(sell.RemainingAmt)
    assert.equal(placedAmount, quantity, 'resting Sell must have the original expected RGB amount')
    assert.equal(placedPrice, price, 'resting Sell must have the original sats per RGB')
    assert.equal(restingAmount, quantity, 'resting Sell must retain the full original escrow')
    assert.equal(placedAmount * placedPrice, expectedTotal, 'resting Sell must have the original total sats')
    return { resting: sell.InUtxo, previousSettlement }
  }))
  assert.deepEqual(rows[0], rows[1], 'both real peers must agree on the same untouched Limit order state')
  return rows[0].resting
}

async function sharedMarketRead(controller, path, body = {}) {
  const response = await fetch(new URL(path, controller), {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    redirect: 'error', signal: AbortSignal.timeout(10000),
  })
  assert.ok(response.ok)
  return response.json()
}

async function sharedMarketTip(controller) {
  const { l1, height, hash, nodes, market_pending_by_node: pools } =
    await sharedMarketRead(controller, '/snapshot?market_shared=1')
  assert.ok(Number.isSafeInteger(l1?.height) && /^[0-9a-f]{64}$/.test(l1.hash) &&
    Array.isArray(l1.pending_txids), 'shared Bitcoin snapshot is incomplete')
  assert.ok(Number.isSafeInteger(height) && /^[0-9a-f]{64}$/.test(hash) && nodes?.length === 2 &&
    nodes.every(node => node.height === height && node.api_height === height && node.hash === hash),
    'both SatoshiNet nodes and indexers must be aligned')
  assert.ok(pools?.length === 2 && pools.every(count => Number.isSafeInteger(count) && count >= 0))
  return { l1: l1.hash, l2: hash, height, pending: l1.pending_txids.length > 0 || pools.some(count => count > 0) }
}

async function settledLimitAfterError(fixture, controller, completedFull) {
  const resting = await idleLimitAfterError(fixture, completedFull)
  if (!resting) return
  const [txid, vout] = resting.split(':')
  const tx = await sharedMarketRead(controller, '/transaction', { txid })
  assert.equal(tx.txid, txid)
  assert.ok(tx.confirmations >= 1 && /^[0-9a-f]{64}$/.test(tx.blockhash))
  assert.ok(tx.vout?.some(output => output.n === Number(vout)), 'the resting Sell must identify an actual confirmed output')
}

const mainWalletPrivateRoundTrip = mainWalletLanes[0][1]
let mainWalletLockProof

async function runMainWalletFunds(fixture) {
  const controller = new URL(fixture.control_url)
  assert.ok(controller.protocol === 'http:' && controller.hostname === '127.0.0.1' && controller.port &&
    controller.pathname === '/' && !controller.username && !controller.password && !controller.search && !controller.hash)
  const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers, nodeAPIOrigins }
  let drained = true
  let uncertainB0Write = false
  for (const [index, selectedCases] of mainWalletLanes.entries()) {
    let reason
    if (uncertainB0Write) reason = 'earlier-B0-operation-lifecycle-unverified'
    else if (!drained || !browser.isConnected()) reason = 'owned-browser-unavailable'
    else {
      try {
        if ((await sharedMarketTip(controller)).pending) reason = 'unresolved-shared-chain-transactions'
      } catch { reason = 'owned-controller-unavailable' }
    }
    if (reason) {
      for (const name of selectedCases) sharedReasons.set(name, reason)
      continue
    }
    const before = new Set(browser.contexts())
    try {
      // Public deposit/withdrawal never requires a READY private-channel
      // read on the fresh browser. The node and funded B0 stay identical.
      let submitted = false
      const laneCheck = async (name, action) => {
        if (!selectedCases.includes(name)) return
        submitted = false
        if (name === mainWalletPrivateRoundTrip) mainWalletLockProof = { phase: 'before-relock' }
        try { await check(name, action) }
        catch (error) {
          uncertainB0Write ||= submitted
          throw error
        }
      }
      await runPwaPosCases({ ...helpers, check: laneCheck, selectedCases,
        markMainWalletSubmit: () => { submitted = true },
        markMainWalletLock: index === 0 ? (phase, facts) => {
          mainWalletLockProof = { ...mainWalletLockProof, ...facts, phase }
        } : undefined },
      index === 0 ? fixture : { ...fixture, resumePrivateChannel: false })
    } catch {
      process.exitCode = 1
      console.error(JSON.stringify({ event: 'main-wallet-lane-failed', lane: ['private-ordx', 'public-btc', 'public-ordx'][index] }))
    }
    drained = browser.isConnected() && browser.contexts().every(context => before.has(context))
    if (!drained) process.exitCode = 1
    let predecessorFailed = false
    for (const name of selectedCases) {
      if (!completedCases.has(name)) sharedReasons.set(name,
        predecessorFailed ? 'depends-on-earlier-main-wallet-case' : 'phase-did-not-reach-case')
      predecessorFailed ||= completedCases.get(name) !== 'pass'
    }
  }
  assert.equal((await sharedMarketTip(controller)).pending, false,
    'main-wallet teardown must observe no pending transactions in either actual chain')
  assert.deepEqual(pageErrors, [], 'main-wallet browser recorded unhandled page errors')
}

async function runSharedMarket(fixture) {
  const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers,
    nodeAPIOrigins, integrationDapp, preserveBrowserFailureState }
  const controller = new URL(fixture.control_url)
  assert.ok(controller.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(controller.hostname) &&
    controller.port && !controller.username && !controller.password)
  let contextsDrained = true
  let limitFailed = false
  const runPhase = async (lane, selectedCases) => {
    const before = new Set(browser.contexts())
    try {
      await runPwaPosCases({ ...helpers, selectedCases }, fixture)
    } catch (error) {
      if (lane === 'limit') limitFailed = true
      process.exitCode = 1
      console.error(JSON.stringify({ event: 'shared-market-phase-failure', lane, message: error.message }))
    }
    contextsDrained = browser.isConnected() && browser.contexts().every(context => before.has(context))
    if (!contextsDrained) process.exitCode = 1
  }
  for (const [index, lane] of ['limit', 'amm'].entries()) {
    const names = sharedMarketLanes[index]
    let blocked = fixture.rgbMarketBlocked[lane]
    if (!blocked && (!contextsDrained || !browser.isConnected())) blocked = 'owned-browser-unavailable'
    let tip
    if (!blocked) {
      try {
        tip = await sharedMarketTip(controller)
        if (tip.pending) blocked = 'unresolved-shared-market-transactions'
      } catch { blocked = 'owned-controller-unavailable' }
    }
    if (!blocked && lane === 'amm' && limitFailed && completedCases.get(rgbMarketLimitPartialCase) !== 'pass') {
      try {
        await settledLimitAfterError(fixture, controller, completedCases.get(sharedMarketLanes[0][0]) === 'pass')
        // Do not interpret history from a different chain state as safe.
        assert.deepEqual(await sharedMarketTip(controller), tip)
      } catch { blocked = 'unresolved-shared-limit-order' }
    }
    if (blocked) {
      for (const name of names) sharedReasons.set(name, blocked)
      continue
    }
    console.log(JSON.stringify({ event: 'shared-market-tip', lane, l1: tip.l1, l2: tip.l2, height: tip.height }))
    await runPhase(lane, names)
    const [predecessor, companion] = names
    if (lane === 'limit' && contextsDrained && completedCases.get(predecessor) !== 'pass' &&
        !completedCases.has(companion)) {
      // This isn't a retry: the second leaf hasn't submitted anything.
      // Admit it only if both real peers prove the first leaf didn't leave
      // an order and neither chain changed since before the first attempt.
      let independent = false
      try {
        assert.deepEqual(await sharedMarketTip(controller), tip)
        if (!(await idleLimitAfterError(fixture))) {
          assert.deepEqual(await sharedMarketTip(controller), tip)
          independent = true
        }
      } catch {}
      if (independent) await runPhase(lane, [companion])
    }
    if (!completedCases.has(predecessor)) sharedReasons.set(predecessor, 'phase-did-not-reach-case')
    if (!completedCases.has(companion)) sharedReasons.set(companion,
      completedCases.get(predecessor) === 'pass' ? 'phase-did-not-reach-case' : 'depends-on-unverified-market-state')
    if (lane === 'limit') limitFailed ||= names.some(name => completedCases.get(name) !== 'pass')
  }
}

let browser
let browserFailureSnapshotSequence = 0
const savedFailureContexts = new WeakSet()
async function preserveBrowserFailureState() {
  if (!regtestMode || privateRgbOutput || runeOpenSelected) return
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
const sharedReasons = new Map()

// Explicit local reruns use the same browser, WASM and node fixture. The
// ordinary Go gate remains the complete required-case ledger above.
if (focusedWalletCases) {
  assert.ok(posFixture && focusedWalletCases.length, 'wallet rerun requires the existing wallet fixture and exact cases')
  const known = sdkWASM ? [...requiredSDKWASMCases, ...sdkUICases] : [...requiredPwaPosCases, ...optionalPwaEscapeCases, ...requiredPwaL1ProtocolCases, ...requiredPwaWalletBasicCases, ...requiredPwaBiometricCases, ...requiredPwaMintCases,
    ...(rgbPriReady ? rgbPriCases : []),
    ...(rgbOrdinarySend ? rgbOrdinarySendCases : []),
    ...(officialInvoice ? [officialInvoiceCase] : []),
    ...(officialInvoiceOut ? [focusedWalletCases[0]] : []),
    ...(accountScopeRgb ? [rgbScopeCase] : []),
    ...(marketSharedReady ? sharedMarketLanes[0] : marketLimitReady ? optionalPwaRgbMarketCases : []),
    ...(marketLaunchReady ? [optionalRgbLaunchCase] : []),
    ...(marketSharedReady ? sharedMarketLanes[1] : marketAmmReady ? [optionalRgbAmmCase] : []),
    ...(childInvoiceRgb ? [rgbChildInvoiceCase] : []),
    ...accountProxyCases,
    ...(rgbColdProbe ? coldCases : []),
    ...(mainWalletFunds ? mainWalletCases : []),
    ...(sharedRgbReady && !sharedRgbSpliceRecheck ? [rgbScopeCase, rgbChildInvoiceCase] : []),
    ...requiredPwaRgbCrossLayerCases,
    ...(regtestMode ? requiredPwaRegtestMiningCases : requiredPwaMiningCases),
    ...requiredPwaNodeCases, ...requiredPwaIntegrationCases, ...(dappSatsSelected ? regtestPwaDappCases : []),
    ...(faucetReady ? [pwaFaucetCase] : []),
    ...(nodeRoleReady ? pwaNodeRoleCases : []),
    ...(rgbExpandReady ? [pwaRgbExpandCase] : []),
    ...(rgbOfflineCloseSelected ? [rgbOfflineCloseCase] : []),
    ...requiredPwaToolsCases, ...requiredPwaSilentPayCases,
    ...(runeOpenSelected ? [runeOpenMintCase] : []), ...requiredWalletRuntimeCases]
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
  if (rgbOrdinarySend) ordinarySendPhase = 'wallet-setup'
  recordProgress(name, 'running', 0)
  console.log(JSON.stringify({ case: name, status: 'running', started_at, duration_ms: 0,
    ...(rgbOrdinarySend ? { phase: ordinarySendPhase } : {}) }))
  let metrics
  const proxyRegression = standardProxy && accountProxy.rgbBlindGroupCases.includes(name)
  const pageErrorCount = rgbOrdinarySend || rgbColdProbe || mainWalletFunds || proxyRegression || rgbManualCold ? pageErrors.length : 0
  try {
    metrics = (await action())?.metrics
    if (rgbOrdinarySend && pageErrors.length !== pageErrorCount) throw new Error('RGB_ORDINARY_SEND_PAGE_ERROR')
    if (mainWalletFunds && pageErrors.length !== pageErrorCount) throw new Error('MAIN_WALLET_PAGE_ERROR')
    if (rgbColdProbe && pageErrors.length !== pageErrorCount) throw new Error('RGB_COLD_PROBE_PAGE_ERROR')
    if (proxyRegression && pageErrors.length !== pageErrorCount) throw new Error('BLIND_COLD_PAGE_ERROR')
    if (rgbManualCold && pageErrors.length !== pageErrorCount) throw new Error('RGB_MANUAL_COLD_PAGE_ERROR')
  } catch (error) {
    if (rgbManualCold) {
      const code = error?.manualColdCode
      const pageClean = pageErrors.length === pageErrorCount
      const status = !pageClean ? 'invalid' :
        code === 'RGB_MANUAL_COLD_REPRODUCED' ? 'fail' :
          code === 'RGB_MANUAL_COLD_PREIMAGE_NOT_HIT' ? 'not-hit' : 'invalid'
      completedCases.set(name, status)
      recordProgress(name, status, Date.now() - startedAt)
      console.error(JSON.stringify({ case: name, status, started_at, duration_ms: Date.now() - startedAt,
        error_code: status === 'fail' ? 'RGB_MANUAL_COLD_REPRODUCED' :
          status === 'not-hit' ? 'RGB_MANUAL_COLD_PREIMAGE_NOT_HIT' : 'RGB_MANUAL_COLD_UNVERIFIED' }))
      throw new Error('RGB manual cold browser acceptance did not pass')
    }
    if (proxyRegression) {
      const pageClean = pageErrors.length === pageErrorCount
      const reason = error?.message
      const reproduced = name === accountProxy.rgbBlindColdCase && reason === 'BLIND_COLD_REAL_ACK_ZERO_BROADCAST' ||
        name === accountProxy.rgbWitnessBatchCase && reason === 'PROXY_WITNESS_BATCH_ACK_ZERO_BROADCAST'
      const preparedRefusal = name === accountProxy.rgbBlindPreparedCase &&
        ['PROXY_PREPARED_CONTINUE_UNAVAILABLE', 'PROXY_PREPARED_CONFIRM_REFUSED',
          'PROXY_PREPARED_ACK_ZERO_BROADCAST'].includes(reason)
      const otherAssetHeld = name === accountProxy.rgbBlindAssetCase && reason === 'PROXY_OTHER_CONFIRMED_ASSET_READ_ONLY'
      const hit = pageClean && (reproduced || preparedRefusal || otherAssetHeld)
      const miss = pageClean && reason === 'BLIND_COLD_NOT_HIT'
      const status = hit ? 'fail' : miss ? 'not-hit' : 'invalid'
      completedCases.set(name, status)
      recordProgress(name, status, Date.now() - startedAt)
      const fixed = ['isolation-prepared', 'isolation-relayed', 'isolation-batch']
      const phases = name === accountProxy.rgbBlindAssetCase && Array.isArray(error?.isolationPhases) &&
        error.isolationPhases.length === fixed.length && error.isolationPhases.every((item, i) =>
          item?.phase === fixed[i] && ['pass', 'fail', 'not-hit', 'invalid', 'not-run'].includes(item.status))
        ? error.isolationPhases.map(({ phase, status }) => ({ phase, status: pageClean ? status : 'invalid' })) : null
      console.error(JSON.stringify({ case: name, status, started_at, duration_ms: Date.now() - startedAt,
        error_code: hit ? reason : miss ? 'BLIND_COLD_NOT_HIT' : 'BLIND_COLD_UNVERIFIED',
        ...(phases ? { isolationPhases: phases } : {}) }))
      throw new Error('Proxy Invoice cold recovery did not pass')
    }
    if (rgbColdProbe) {
      const first = name === rgbColdProbeCases[0] || name === rgbColdCheckpointCase
      const hadPageErrors = pageErrors.length !== pageErrorCount
      const notHit = first ? error?.message === 'FIRST_WITNESS_RECEIVE_NOT_HIT' : error?.coldRelayStatus === 'NOT_HIT'
      const failed = first ? error?.message === 'FIRST_WITNESS_RECEIVE_FAILED' : error?.coldRelayStatus === 'FAIL'
      const status = hadPageErrors ? 'invalid' : notHit ? 'not-hit' : failed ? 'fail' : 'invalid'
      completedCases.set(name, status)
      recordProgress(name, status, Date.now() - startedAt)
      console.error(JSON.stringify({ case: name, status, started_at, duration_ms: Date.now() - startedAt,
        error_code: status === 'not-hit' ? 'RGB_COLD_PREIMAGE_NOT_HIT' :
          status === 'fail' ? 'RGB_COLD_REPLICATED_FAILURE' : 'RGB_COLD_OBSERVATION_INVALID',
        ...(!hadPageErrors && !first && coldRelayReasons.has(error?.coldRelayReason) ? { reason: error.coldRelayReason } : {}) }))
      return
    }
    completedCases.set(name, 'fail')
    if (crossExpand && (error !== crossBusinessAssertion || !requiredPwaRgbCrossLayerCases.includes(name) ||
        !browser.isConnected() || pageErrors.length !== 0)) crossBusinessAssertion = undefined
    recordProgress(name, 'fail', Date.now() - startedAt)
    if (rgbOrdinarySend) {
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: ordinarySendFail, phase: ordinarySendPhase, page_error_seen: pageErrors.length !== pageErrorCount }))
      throw new Error(ordinarySendFail)
    }
    if (runeOpenSelected && name === runeOpenMintCase) {
      // Playwright errors can contain the value passed to fill(). The
      // runner's private PASS metrics are separate and remain unchanged.
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'RUNE_OPEN_CASE_FAILED', ...runeOpenFailure(error) }))
      throw new Error('Runes open etch and mint case failed')
    }
    if (mainWalletFunds) {
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'MAIN_WALLET_CASE_FAILED',
        ...(name === mainWalletPrivateRoundTrip ? { private_ordx_lock: {
          ...mainWalletLockProof, page_error_seen: pageErrors.length !== pageErrorCount,
        } } : {}) }))
      throw new Error('Main-wallet browser case failed')
    }
    if (nodeRoleSelected) {
      const phase = /^[a-z-]+$/.test(error?.rolePhase ?? '') ? error.rolePhase : undefined
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'PWA_NODE_ROLE_CASE_FAILED', ...(phase ? { phase } : {}) }))
      throw new Error('owned Settings node role browser case failed')
    }
    if (faucetSelected) {
      const phase = /^owned Faucet case failed at ([a-z-]+)$/.exec(error?.message)?.[1]
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'PWA_FAUCET_CASE_FAILED', ...(phase ? { phase } : {}) }))
      throw new Error('owned Faucet browser case failed')
    }
    if (rgbOfflineCloseSelected) {
      const phase = /^owned private RGB offline recovery failed at ([a-z-]+)$/.exec(error?.message)?.[1]
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'RGB_OFFLINE_RECOVERY_CASE_FAILED', ...(phase ? { phase } : {}) }))
      throw new Error('offline RGB recovery browser case failed')
    }
    if (macOfflineGroup) {
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: 'MAC_OFFLINE_PREPARATION_FAILED' }))
      throw new Error('Mac offline browser preparation failed')
    }
    if (privateRgbOutput) {
      const errorCode = dappSatsSelected ? 'DAPP_SATS_CASE_FAILED' : rgbExpandSelected ? 'RGB_EXPAND_CASE_FAILED' :
        accountProxy ? 'RGB_ACCOUNT_PROXY_CASE_FAILED' : 'OFFICIAL_INVOICE_OUT_CASE_FAILED'
      console.error(JSON.stringify({ case: name, status: 'fail', started_at, duration_ms: Date.now() - startedAt,
        error_code: errorCode }))
      throw new Error(dappSatsSelected ? 'SatoshiNet DApp signing case failed' : rgbExpandSelected ? 'RGB Expand case failed' :
        accountProxy ? 'RGB account or Proxy case failed' : 'official CLI invoice-out acceptance failed')
    }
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
  if (runeOpenSelected) assert.ok(!sharedContext && storageState === undefined,
    'the Runes case must use a fresh browser context without restored authentication state')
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
    if (macOfflineGroup) return
    if (privateRgbOutput || runeOpenSelected) return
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
    if (rgbOrdinarySend) {
      ordinaryPageError = true
      pageErrors.push('RGB_ORDINARY_SEND_PAGE_ERROR')
      return
    }
    if (runeOpenSelected) {
      pageErrors.push('RUNE_OPEN_PAGE_ERROR')
      return
    }
    if (macOfflineGroup) {
      pageErrors.push('MAC_OFFLINE_PAGE_ERROR')
      return
    }
    if (privateRgbOutput) {
      pageErrors.push(nodeRoleSelected ? 'PWA_NODE_ROLE_PAGE_ERROR' : faucetSelected ? 'PWA_FAUCET_PAGE_ERROR' : mainWalletFunds ? 'MAIN_WALLET_PAGE_ERROR' : rgbColdProbe ? 'RGB_COLD_PROBE_PAGE_ERROR' :
        dappSatsSelected ? 'DAPP_SATS_PAGE_ERROR' : rgbExpandSelected ? 'RGB_EXPAND_PAGE_ERROR' :
        rgbOfflineCloseSelected ? 'RGB_OFFLINE_RECOVERY_PAGE_ERROR' : accountProxy ? 'RGB_ACCOUNT_PROXY_PAGE_ERROR' : 'OFFICIAL_INVOICE_OUT_PAGE_ERROR')
      return
    }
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
    const rootAccountID = root?.accounts?.[0]?.account_id
    assert.ok(rootAccountID, 'created wallet must expose its root account identity')
    const started = Date.now()
    let initial, latest
    try {
      await expect.poll(async () => {
        const view = await accountCall(owner, 'getAccountView')
        latest = {
          state: view.state,
          discovery_status: view.discovery_status,
          error_code: view.error_code ?? '',
          backup_risk: view.backup_risk,
          same_account: view.account_id === rootAccountID,
        }
        initial ??= latest
        assert.equal(latest.same_account, true, 'account view must retain the created root identity')
        assert.equal(latest.error_code, '', 'account discovery reported an error')
        return latest
      }, { timeout: 90000, message: 'created root must finish discovery before import setup continues' })
        .toMatchObject({ state: 'local', discovery_status: 'inactive', error_code: '' })
      assert.equal(latest.backup_risk, 'notConfigured')
    } finally {
      console.log(JSON.stringify({ rootCreationDiscovery: { initial, latest, elapsed_ms: Date.now() - started } }))
    }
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

// Time from the trusted browser click, not from Playwright locating a button.
// A DOM response (disabled, replaced, or hidden control) is distinct from
// the actionable next state. If no earlier feedback is visible, say so.
async function rgbPriClick(button, phase, actionable) {
  const mark = await button.evaluateHandle(el => {
    const now = () => performance.timeOrigin + performance.now()
    const state = { clicked: null, feedback: null, stop: null }
    const watch = new MutationObserver(() => {
      if (state.clicked !== null && state.feedback === null &&
        (el.disabled || el.getAttribute('aria-disabled') === 'true' || !el.isConnected || !el.getClientRects().length)) {
        state.feedback = now()
      }
    })
    function clicked(event) {
      if (event.isTrusted && state.clicked === null) state.clicked = now()
    }
    el.addEventListener('click', clicked, true)
    watch.observe(el.ownerDocument, { subtree: true, childList: true, attributes: true, attributeFilter: ['disabled', 'aria-disabled', 'hidden', 'class', 'style'] })
    state.stop = () => { watch.disconnect(); el.removeEventListener('click', clicked, true) }
    return state
  })
  let available = false
  try {
    await button.click()
    assert.ok(await mark.evaluate(({ clicked }) => clicked !== null), 'the real control did not receive a trusted click')
    await actionable()
    available = true
  } finally {
    const ended = Date.now()
    const timing = await mark.evaluate(({ clicked, feedback, stop }) => {
      stop()
      return { clicked, feedback }
    }).catch(() => null)
    await mark.dispose().catch(() => {})
    const elapsed = timing?.clicked == null ? null : Math.max(0, Math.round(ended - timing.clicked))
    const feedback = timing?.feedback == null ? null : Math.max(0, Math.round(timing.feedback - timing.clicked))
    console.log(JSON.stringify({ event: 'rgb-priority-ui', phase, trusted_click: timing?.clicked != null,
      first_feedback_ms: feedback ?? (available ? elapsed : null),
      feedback_observed: feedback != null ? 'control-change' : available ? 'actionable-state' : 'none',
      actionable_ms: available ? elapsed : null, elapsed_after_click_ms: elapsed,
      latency: elapsed == null ? 'not-measured' : elapsed > 10000 ? 'over-10s' : elapsed > 5000 ? 'over-5s' : 'within-5s' }))
  }
}

async function rgbPriImport(page, actor, phase, requireBackedUp = false) {
  // No app storage is copied into this context. The browser's normal
  // onboarding link and form own import. Do not surface input values in a
  // Playwright call log even on error.
  assert.equal((await walletCall(page, 'getWalletCatalog')).wallets.length, 0, 'the new browser must start without a wallet')
  const link = page.locator('a[href="#/import"]').filter({ visible: true })
  await expect(link).toHaveCount(1)
  await rgbPriClick(link, phase + '-open', () =>
    expect(page.getByRole('textbox', { name: 'Recovery Phrase', exact: true })).toBeVisible())
  try {
    await page.getByRole('textbox', { name: 'Recovery Phrase', exact: true }).fill(actor.mnemonic)
    await page.getByLabel('New Wallet Password', { exact: true }).fill(actor.password)
    await page.getByLabel('Confirm Password', { exact: true }).fill(actor.password)
  } catch { throw new Error('The recovery import form was not usable') }
  await rgbPriClick(page.getByRole('button', { name: 'Import Wallet', exact: true }), phase, async () => {
    await expect(page.getByRole('tab', { name: 'Bitcoin', exact: true })).toBeVisible({ timeout: 180000 })
    if (requireBackedUp) {
      await expect.poll(async () => {
        const recovered = await accountCall(page, 'getAccountView')
        return recovered.active && recovered.state === 'ready' && recovered.backup_state === 'backed_up' &&
          recovered.modules?.some(module => module.name === 'rgb11' && module.can_write)
      }, { timeout: 180000 }).toBe(true)
    } else await waitForAccountWrite(page, accountCall)
  })
  const identity = await walletCall(page, 'getWalletAddress', 0)
  assert.equal(identity.address, actor.address, 'import restored a different Regtest address')
}

async function runRgbPriority(fixture) {
  const controller = new URL(fixture.control_url)
  assert.ok(controller.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(controller.hostname) &&
    controller.port && !controller.username && !controller.password)
  const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers,
    nodeAPIOrigins, rgbPriClick, rgbPriImport }
  let drained = true
  for (const [name, hasFixture, run] of [
    [rgbPriL2Case, Boolean(fixture.asset?.key), runPwaPosCases],
    [rgbPriBackupCase, Boolean(fixture.rgbPriorityBackup), runPwaRgbCases],
  ].filter(([name]) => rgbPriCases.includes(name))) {
    let reason
    if (!hasFixture) reason = 'native-fixture-failed'
    else if (!drained || !browser.isConnected()) reason = 'owned-browser-unavailable'
    else {
      try {
        const state = await sharedMarketRead(controller, '/snapshot?market_shared=1')
        assert.ok(Number.isSafeInteger(state.l1?.height) && /^[0-9a-f]{64}$/.test(state.l1.hash) &&
          Array.isArray(state.l1.pending_txids))
        assert.ok(Number.isSafeInteger(state.height) && /^[0-9a-f]{64}$/.test(state.hash) &&
          state.nodes?.length === 2 && state.nodes.every(node =>
            node.height === state.height && node.api_height === state.height && node.hash === state.hash))
        if (state.l1.pending_txids.length) reason = 'unresolved-shared-bitcoin-transactions'
        if (name === rgbPriL2Case) {
          assert.ok(state.market_pending_by_node?.length === 2 && state.market_pending_by_node.every(count =>
            Number.isSafeInteger(count) && count >= 0))
          if (state.market_pending_by_node.some(count => count > 0)) reason ||= 'unresolved-shared-satoshinet-transactions'
        }
        // The backup case uses separately funded L1 actors and does not
        // spend through SatoshiNet, so an L2-only pending tx does not block it.
        if (!reason) console.log(JSON.stringify({ event: 'rgb-priority-tip', case: name,
          l1: state.l1.hash, l2: state.hash, height: state.height }))
      } catch { reason = 'owned-controller-unavailable' }
    }
    if (reason) {
      sharedReasons.set(name, reason)
      continue
    }
    const before = new Set(browser.contexts())
    try { await run({ ...helpers, selectedCases: [name] }, fixture) }
    catch {
      process.exitCode = 1
      if (!completedCases.has(name)) {
        sharedReasons.set(name, 'phase-did-not-reach-case')
        console.error(JSON.stringify({ event: 'rgb-priority-phase-failure', case: name }))
      }
    } finally {
      drained = browser.isConnected() && browser.contexts().every(context => before.has(context))
      if (!drained) process.exitCode = 1
    }
  }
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
  if (browserOwner) browser = await browserOwner.connect(chromium)
  else {
    await server.listen()
    browser = runnerResources.own('browser', await chromium.launch({ headless: true, ...(executable ? { executablePath: executable } : {}) }))
    await registerOwnedBrowser(browser)
  }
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
  else if (rgbOrdinarySend) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'ordinary RGB sends use only their original owned Regtest services')
    await runPwaRgbCases({ check, device, ready, unlock, catalog, walletCall, accountCall, selectedCases: focusedWalletCases,
      markOrdinaryPhase(phase) {
        assert.ok(ordinarySendPhases.has(phase), 'unknown ordinary RGB send phase')
        ordinarySendPhase = phase
      },
    }, posFixture)
    ordinarySendPhase = 'runner-finalize'
    assert.equal(pageErrors.length, 0, 'ordinary RGB sends must not produce unhandled page errors')
  }
  else if (rgbOfflineCloseSelected) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'offline recovery starts no unrelated services')
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, selectedCases: focusedWalletCases }
    try {
      await runPwaPosCases(helpers, posFixture)
    } catch {
      throw new Error('owned offline RGB recovery browser failed')
    }
    assert.deepEqual(pageErrors, [], 'offline recovery must not produce an unhandled page error')
  }
  else if (nodeRoleSelected) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'Settings node roles start no unrelated services')
    await runPwaNodeRoles({ check, device, catalog, walletCall, accountCall }, posFixture)
    assert.deepEqual(pageErrors, [], 'Settings node roles must not produce an unhandled page error')
  }
  else if (faucetSelected) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'Faucet starts no unrelated services')
    await runPwaFaucet({ check, device, catalog, walletCall, accountCall }, posFixture)
    assert.deepEqual(pageErrors, [], 'Faucet must not produce an unhandled page error')
  }
  else if (rgbExpandSelected) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'RGB Expand starts no unrelated services')
    await runPwaRgbExpand({ check, device, ready, unlock, catalog, walletCall, accountCall }, posFixture)
    assert.deepEqual(pageErrors, [], 'RGB Expand must not produce an unhandled page error')
  }
  else if (mainWalletFunds) {
    assert.ok(posFixture && !marketServer && !integrationDapp, 'main-wallet funds must not start unrelated services')
    await runMainWalletFunds(posFixture)
  }
  else if (rgbColdProbe) {
    assert.ok(!marketServer && !integrationDapp && posFixture, 'RGB cold probe uses only the dedicated owned services')
    const controller = new URL(posFixture.control_url)
    assert.ok(controller.protocol === 'http:' && controller.hostname === '127.0.0.1' && controller.port &&
      controller.pathname === '/' && !controller.username && !controller.password && !controller.search && !controller.hash)
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, rgbPriClick, rgbPriImport, rgbColdProbe }
    let drained = true
    for (const name of coldCases) {
      if (!drained || !browser.isConnected()) {
        sharedReasons.set(name, 'owned-browser-unavailable')
        continue
      }
      // An unrelated assertion does not stop the other leaf. An unobserved
      // or pending shared BTC operation does: never mine another leaf's tx.
      let safeTip = false
      try {
        const response = await fetch(new URL('/snapshot', controller), {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
          redirect: 'error', signal: AbortSignal.timeout(10000),
        })
        const l1 = (await response.json()).l1
        safeTip = response.ok && Number.isSafeInteger(l1?.height) && l1.height > 0 &&
          /^[0-9a-f]{64}$/.test(l1.hash) && Array.isArray(l1.pending_txids) && l1.pending_txids.length === 0
      } catch {}
      if (!safeTip) {
        sharedReasons.set(name, 'owned-bitcoin-state-unavailable-or-pending')
        continue
      }
      const before = new Set(browser.contexts())
      let caseReturned = false
      try {
        await runPwaRgbCases({ ...helpers, selectedCases: [name] }, posFixture)
        caseReturned = true
      } catch { process.exitCode = 1 }
      drained = browser.isConnected() && browser.contexts().every(context => before.has(context))
      coldProbeCleanups.set(name, caseReturned && drained)
      if (!drained) process.exitCode = 1
      if (!completedCases.has(name)) sharedReasons.set(name, 'phase-did-not-reach-case')
    }
  }
  else if (accountProxy) {
    assert.ok(!marketServer && !integrationDapp, 'RGB account and Proxy cases use only the dedicated owned services')
    const { runPwaRgbCases } = await import('./wallet-rgb-e2e.mjs')
    const controller = new URL(posFixture.control_url)
    assert.ok(controller.protocol === 'http:' && controller.hostname === '127.0.0.1' && controller.port &&
      controller.pathname === '/' && !controller.username && !controller.password && !controller.search && !controller.hash)
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall,
      rgbPriClick, rgbPriImport, preserveBrowserFailureState, accountProxy, rgbManualCold }
    let drained = true
    for (const name of accountProxyCases) {
      if (!drained || !browser.isConnected()) {
        sharedReasons.set(name, 'owned-browser-unavailable')
        continue
      }
      let quiet = false
      try {
        const response = await fetch(new URL('/snapshot', controller), {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
          redirect: 'error', signal: AbortSignal.timeout(10000),
        })
        const l1 = (await response.json()).l1
        quiet = response.ok && l1 && Number.isSafeInteger(l1.height) && l1.height > 0 &&
          /^[0-9a-f]{64}$/.test(l1.hash) && Array.isArray(l1.pending_txids) && l1.pending_txids.length === 0
      } catch {}
      if (!quiet) {
        sharedReasons.set(name, 'owned-bitcoin-state-unavailable-or-pending')
        continue
      }
      const before = new Set(browser.contexts())
      try { await runPwaRgbCases({ ...helpers, selectedCases: [name] }, posFixture) }
      catch { process.exitCode = 1 }
      drained = browser.isConnected() && browser.contexts().every(context => before.has(context))
      if (!drained) process.exitCode = 1
      if (!completedCases.has(name)) sharedReasons.set(name, 'phase-did-not-reach-case')
    }
    assert.deepEqual(pageErrors, [], 'RGB account and Proxy cases must not produce unhandled page errors')
  }
  else if (rgbPriReady) {
    assert.ok(!marketServer && !integrationDapp, 'priority UI starts no extra service')
    await runRgbPriority(posFixture)
    assert.deepEqual(pageErrors, [], 'RGB priority must not produce unhandled page errors')
  }
  else if (marketSharedReady) {
    assert.ok(marketServer, 'shared Market needs its one real Market service')
    await runSharedMarket(posFixture)
    assert.deepEqual(pageErrors, [], 'shared Market must not produce unhandled page errors')
  }
  else if (sharedRgbReady) {
    assert.ok(marketServer, 'the one shared journey requires the existing real Market process')
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers,
      nodeAPIOrigins, integrationDapp, preserveBrowserFailureState }
    const controller = new URL(posFixture.control_url)
    assert.ok(controller.protocol === 'http:' && ['127.0.0.1', 'localhost'].includes(controller.hostname) &&
      controller.port && !controller.username && !controller.password)
    const phases = [[requiredPwaRgbCrossLayerCases, runPwaPosCases]]
    if (!sharedRgbSpliceRecheck) {
      const { runPwaRgbCases } = await import('./wallet-rgb-e2e.mjs')
      phases.push([[rgbScopeCase], runPwaRgbCases], [[rgbChildInvoiceCase], runPwaRgbCases])
    }
    let contextsDrained = true
    for (const [selectedCases, run] of phases) {
      let blocked
      if (!contextsDrained || !browser.isConnected()) blocked = 'owned-browser-unavailable'
      else {
        try {
          const response = await fetch(new URL('/snapshot', controller), {
            method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
            redirect: 'error', signal: AbortSignal.timeout(10000),
          })
          const snapshot = (await response.json()).l1
          assert.ok(response.ok && Number.isSafeInteger(snapshot?.height) && /^[0-9a-f]{64}$/.test(snapshot.hash) &&
            Array.isArray(snapshot.pending_txids), 'shared Bitcoin read-only snapshot is incomplete')
          if (snapshot.pending_txids.length) blocked = 'unresolved-shared-bitcoin-transactions'
        } catch { blocked = 'owned-controller-unavailable' }
      }
      if (blocked) {
        for (const name of selectedCases) sharedReasons.set(name, blocked)
        continue
      }

      const before = new Set(browser.contexts())
      try {
        await run({ ...helpers, selectedCases }, posFixture)
      } catch (error) {
        process.exitCode = 1
        console.error(JSON.stringify({ event: 'shared-rgb-phase-failure', cases: selectedCases, message: error.message }))
      }
      contextsDrained = browser.isConnected() && browser.contexts().every(context => before.has(context))
      if (!contextsDrained) process.exitCode = 1
      for (const name of selectedCases) {
        if (!completedCases.has(name)) sharedReasons.set(name,
          name === requiredPwaRgbCrossLayerCases[1] && completedCases.get(requiredPwaRgbCrossLayerCases[0]) !== 'pass'
            ? 'depends-on-successful-public-rgb-asset' : 'phase-did-not-reach-case')
      }
    }
    assert.deepEqual(pageErrors, [], 'shared RGB must not produce unhandled page errors')
  }
  else if (posFixture) {
    const helpers = { check, device, ready, unlock, catalog, walletCall, accountCall, questions, answers, nodeAPIOrigins, integrationDapp, selectedCases: focusedWalletCases, preserveBrowserFailureState }
    if (crossExpand) helpers.crossAssertion = (error, channel) => {
      if (channel?.status !== 16 || !channel.assetActionsReady || channel.pendingSplicing ||
        typeof channel.channelId !== 'string' || !channel.channelId ||
        !/^[0-9a-f]{64}:[0-9]+$/.test(channel.chanPoint) ||
        !Number.isSafeInteger(channel.commitHeight) || channel.commitHeight < 0) return
      crossBusinessAssertion = error
      crossBusinessChannel = createHash('sha256').update(`${channel.channelId}\0${channel.chanPoint}\0${channel.commitHeight}`).digest('hex')
    }
    if (officialInvoice || officialInvoiceOut || accountScopeRgb || childInvoiceRgb) {
      const { runPwaRgbCases } = await import('./wallet-rgb-e2e.mjs')
      await runPwaRgbCases(helpers, posFixture)
    }
    // Independent feature groups use fresh browser stores and continue after
    // another group fails; the required-case ledger still fails the whole gate.
    for (const [run, names] of [[runPwaSilentPayCases, requiredPwaSilentPayCases], [runPwaPosCases, [...requiredPwaPosCases, ...requiredPwaRgbCrossLayerCases, ...(marketLimitReady ? optionalPwaRgbMarketCases : []), ...(marketLaunchReady ? [optionalRgbLaunchCase] : []), ...(marketAmmReady ? [optionalRgbAmmCase] : []), ...optionalPwaEscapeCases]], [runPwaL1ProtocolCases, requiredPwaL1ProtocolCases], [runPwaWalletBasicCases, requiredPwaWalletBasicCases],
      [runPwaIntegrationCases, dappSatsSelected ? regtestPwaDappCases : requiredPwaIntegrationCases],
      [runPwaToolsCases, requiredPwaToolsCases],
      [runPwaMintCases, runeOpenSelected ? [runeOpenMintCase] : requiredPwaMintCases], [runPwaMiningCases, regtestMode ? requiredPwaRegtestMiningCases : requiredPwaMiningCases],
      [runPwaNodeCases, requiredPwaNodeCases]]) {
      if (run === runPwaSilentPayCases && !posFixture.silentPay) continue
      if (focusedWalletCases && !names.some(name => focusedWalletCases.includes(name))) continue
      try { await run(helpers, posFixture) }
      catch (error) {
        if (runeOpenSelected) throw new Error('Runes browser suite failed')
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
    if (!completedCases.has(name)) console.log(JSON.stringify({ case: name, status: 'not-run', reason: sharedReasons.get(name) }))
  }
  const complete = required.every(name => completedCases.get(name) === 'pass')
  const summary = { required: required.length, pass: [...completedCases.values()].filter(status => status === 'pass').length,
    fail: [...completedCases.values()].filter(status => status === 'fail').length,
    not_run: required.filter(name => !completedCases.has(name)).length,
    ...((rgbColdProbe || standardProxy || rgbManualCold) ? { not_hit: [...completedCases.values()].filter(status => status === 'not-hit').length,
      invalid: [...completedCases.values()].filter(status => status === 'invalid').length } : {}) }
  if (required.length) console.log(JSON.stringify({ caseSummary: summary,
    ...(rgbColdProbe ? { coldProbeCleanups: Object.fromEntries(coldCases.map(name => [name, coldProbeCleanups.get(name) === true])) } : {}),
    ...(accountOnly ? { leaf: { case: accountProxy.rgbAccountSyncCase,
      status: completedCases.get(accountProxy.rgbAccountSyncCase) ?? 'not-run' }, notSelected: accountProxy.rgbProxyInvoiceCases }
      : accountProxyRecheck && !rgbManualCold ? { notSelected: [accountProxy.rgbProxyInvoiceCases[1]] } : {}),
    scope: rgbManualCold ? (rgbManualColdOfficial ? 'pwa-rgb-manual-cold-official' : rgbManualColdFull ? 'pwa-rgb-manual-cold-full'
      : rgbManualColdBlind ? 'pwa-rgb-manual-cold-blind' : 'pwa-rgb-manual-cold') : mainWalletFunds ? 'pwa-main-wallet-funds' : rgbColdProbe ? 'pwa-rgb-cold-probe' : accountOnly ? 'pwa-rgb-account-sync-recheck' : accountProxyRecheck ? 'pwa-rgb-account-proxy-recheck' : rgbPriReady ? (rgbBackupOnly ? 'rgb-priority-backup-recheck' : 'shared-rgb-priority') : marketSharedReady ? 'shared-rgb-market'
    : sharedRgbSpliceRecheck && sharedRgbReady
    ? 'shared-rgb-splice-recheck' : focusedUsageCases || focusedWalletCases || focusedRGBCases ? 'focused-rerun' : 'full-gate' }))
  if (!rgbManualCold && regtestMode && required.length && (runFailed || Number(process.exitCode ?? 0) !== 0 || !complete)) {
    await preserveBrowserFailureState()
  }
  if (required.length && !complete) process.exitCode = 1
  assert.equal(new Set(required).size, required.length, 'required case names must be unique')
  assert.ok([...completedCases.keys()].every(name => required.includes(name)), 'required case registry is incomplete')
  crossFailureVerified = Boolean(crossExpand && crossBusinessAssertion && runFailed && browser.isConnected() &&
    [...completedCases.values()].filter(status => status === 'fail').length === 1 && pageErrors.length === 0)
  if (darwinOwnedRGB) ownedBusinessPass = required.length === 1 && complete && !runFailed && Number(process.exitCode ?? 0) === 0
}

} catch (error) {
  if (rgbOrdinarySend && error?.message !== ordinarySendFail) {
    console.error(JSON.stringify({ event: 'rgb-ordinary-send-runner-failure',
      error_code: ordinarySendFail, phase: ordinarySendPhase, page_error_seen: ordinaryPageError }))
  }
  runnerPrimaryError = rgbOrdinarySend ? new Error(ordinarySendFail)
    : macOfflineGroup ? new Error('Mac offline browser stage failed')
    : runeOpenSelected ? new Error('Runes browser acceptance failed')
    : rgbManualCold ? new Error('RGB manual cold browser acceptance failed')
    : rgbColdProbe ? new Error('RGB cold probe browser acceptance failed')
    : mainWalletFunds ? new Error('Main-wallet browser acceptance failed')
      : dappSatsSelected ? new Error('SatoshiNet DApp browser acceptance failed')
        : faucetSelected ? new Error('owned Faucet browser acceptance failed')
          : nodeRoleSelected ? new Error('owned Settings node roles browser acceptance failed') : error
  throw runnerPrimaryError
} finally {
  const business = ownedBusinessPass && !runnerPrimaryError ? 'pass' : 'unconfirmed'
  const crossFailed = crossFailureVerified && runnerPrimaryError === crossBusinessAssertion
  // For this edge, a cleanup error must prevent the receipt even if the
  // browser assertion already failed. The original failure is in the log.
  const closeRunner = runnerResources.close(crossFailed ? undefined : runnerPrimaryError || (darwinOwnedRGB && business !== 'pass'))
  const receipt = rgbOrdinarySend || runeOpenSelected || rgbColdProbe || mainWalletFunds || dappSatsSelected ? await closeRunner.catch(() => {
    if (rgbOrdinarySend) {
      console.error(JSON.stringify({ event: 'rgb-ordinary-send-runner-failure',
        error_code: ordinarySendFail, phase: 'runner-close', page_error_seen: ordinaryPageError }))
      throw new Error(ordinarySendFail)
    }
    throw new Error(runeOpenSelected ? 'Runes browser cleanup failed'
      : rgbColdProbe ? 'RGB cold probe browser cleanup failed'
        : dappSatsSelected ? 'SatoshiNet DApp browser cleanup failed' : 'Main-wallet browser cleanup failed')
  }) : await closeRunner
  if (crossFailed) console.log(JSON.stringify({ event: 'cross-expand-browser-closed', token: crossExpand.token, channel: crossBusinessChannel }))
  if (darwinOwnedRGB) {
    const resources = receipt?.status === 'confirmed' && receipt.mayHoldRunnerOpen === false ? 'confirmed' : 'unconfirmed'
    console.log(JSON.stringify({ event: 'darwin-owned-rgb-close', business, resources }))
    if (business !== 'pass' || resources !== 'confirmed') process.exitCode = 1
  }
}

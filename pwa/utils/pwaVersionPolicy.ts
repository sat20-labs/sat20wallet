import { ref } from 'vue'
import { isXapBuild } from './networkMode'
import { VersionPolicy } from './versionPolicy'
const local = typeof __SAT20_APP_VERSION__ === 'string' ? __SAT20_APP_VERSION__ : '0.0.0'
const build = typeof __SAT20_BUILD_ID__ === 'string' ? __SAT20_BUILD_ID__ : ''
export const versionUrl = import.meta.env.VITE_SAT20_VERSION_URL || `${import.meta.env.BASE_URL}version.json`
export const policyRevision = ref(0)
export const versionPolicy = new VersionPolicy(local, build, () => { policyRevision.value++ })
const cacheKey = `sat20-version-policy:v1:${import.meta.env.MODE}:${versionUrl}:${local}:${build}`
try { const stored=localStorage.getItem(cacheKey); if(stored)versionPolicy.accept(JSON.parse(stored)) } catch { /* Unknown keeps existing capability. */ }
export const acceptVersionPolicy = (info: unknown) => {
  if(!versionPolicy.accept(info))return false
  try {localStorage.setItem(cacheKey,JSON.stringify(versionPolicy.remote))} catch { /* Keep known restriction in memory. */ }
  return true
}
const readOnlyWalletMethods = new Set(["commitmentExport", "estimateDeployUnifiedContract", "exportRGB11Contract", "exportPublicRGB11Contract", "verifyRGB11PublicContract", "exportRGB11Transfer", "forceClosePlan", "getAddressStatusInContract", "getAllAddressInContract", "getAllChannels", "getAllLockedUtxo", "getAllLockedUtxo_SatsNet", "getAllRegisteredReferrerName", "getAllWallets", "getAssetAmount", "getAssetAmount_SatsNet", "getAssetSummary", "getAssetTickerCatalog", "getBTCLuckyMiningStatus", "getBTCLuckyRewards", "getChain", "getChannel", "getChannelAddrByPeerPubkey", "getChannelOverview", "getChannelStatus", "getCommitTxAssetInfo", "getContractInvokeHistoryByAddressInServer", "getContractInvokeHistoryInServer", "getCrossLayerContractURL", "getCurrentChannel", "getDeployedContractStatus", "getDeployedContractsInServer", "getFeeForDeployContract", "getFeeForInvokeContract", "getFeeForInvokeUnifiedContract", "getMnemonice", "getNodePubKey", "getParamForInvokeContract", "getParamForInvokeUnifiedContract", "getPaymentPubKey", "getPublicKey", "getRGB11View", "getSupportedContracts", "getTickerInfo", "getTxAssetInfoFromPsbt", "getTxAssetInfoFromPsbt_SatsNet", "getUtxos", "getUtxosWithAsset", "getUtxosWithAssetV2", "getUtxosWithAssetV2_SatsNet", "getUtxosWithAsset_SatsNet", "getUtxos_SatsNet", "getVersion", "getWallet", "getWalletAddress", "getWalletCatalog", "getWalletPubkey", "hello", "init", "isWalletExist", "isWalletExisting", "previewAssetSend", "prepareAssetOperation", "quoteAssetMarket", "discardAssetSendPreview", "previewOpenChannel", "previewChannelFunding", "previewClosedChannelRecovery", "quoteClosedChannelSingleUTXOTopup", "punishStatus", "queryContract", "registerCallback", "release", "reservationStatus", "safetySnapshot", "start", "switchChain", "validateBitcoinAddress", "validateMnemonic", "validateSatsNetAddress"])
if (isXapBuild) {
  for (const name of ['getDevETHAddress', 'getDevETH', 'getDevXAPT', 'getXAPActivity', 'getXAPMarkets', 'getDevPrivate', 'previewDevETH', 'previewDevXAPT', 'trackDevXAPT']) readOnlyWalletMethods.add(name)
}
const readOnlyAccountMethods = new Set(['getAccountView','getStorageOptions','preflightRecovery','cancelStorageSetup','abortRecovery'])
export const beginVersionDispatch = (method: string, account = false) => {
  const readOnly = (account ? readOnlyAccountMethods : readOnlyWalletMethods).has(method)
  // Cold unlock can persist recovery state. Keep unlock available before an
  // update starts, but drain it like a write once the user starts updating.
  return versionPolicy.begin(readOnly, !account && method === 'unlockWallet')
}

// Preflight only; the facade must still recheck immediately before dispatch.
export const assertWalletWriteAllowed = () => versionPolicy.assertAllowed(false)

import { access, readFile, stat } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(__dirname, '../..');

const checks = [];

const readJson = async (relativePath) => {
  const fullPath = path.join(root, relativePath);
  return JSON.parse(await readFile(fullPath, 'utf8'));
};

async function assertFile(relativePath, label) {
  const fullPath = path.join(root, relativePath);
  await access(fullPath);
  const info = await stat(fullPath);
  if (!info.isFile() || info.size <= 0) {
    throw new Error(`${label} is missing or empty: ${relativePath}`);
  }
  checks.push(`${label}: ${relativePath} (${info.size} bytes)`);
  return fullPath;
}

async function assertContains(relativePath, patterns, label) {
  const fullPath = path.join(root, relativePath);
  const content = await readFile(fullPath, 'utf8');
  for (const pattern of patterns) {
    const ok = pattern instanceof RegExp ? pattern.test(content) : content.includes(pattern);
    if (!ok) {
      throw new Error(`${label} missing pattern ${pattern.toString()} in ${relativePath}`);
    }
  }
  checks.push(`${label}: ${relativePath}`);
}

async function assertNotContains(relativePath, patterns, label) {
  const fullPath = path.join(root, relativePath);
  const content = await readFile(fullPath, 'utf8');
  for (const pattern of patterns) {
    const found = pattern instanceof RegExp ? pattern.test(content) : content.includes(pattern);
    if (found) {
      throw new Error(`${label} contains obsolete pattern ${pattern.toString()} in ${relativePath}`);
    }
  }
  checks.push(`${label}: ${relativePath}`);
}

await assertFile('public/wasm/sat20wallet.wasm', 'Wallet wasm');

const version = await readJson('public/version.json');
if (!version.version || !version.buildId) {
  throw new Error('public/version.json must contain version and buildId');
}

await assertContains('public/service-worker.js', [
  '/* __SAT20_BUILD_ASSETS__ */ []',
  '/* __SAT20_RELEASE_MANIFEST__ */ {}',
  'SAT20_PAGE_READY',
], 'PWA service worker template');

await assertFile('dist/service-worker.js', 'Built service worker');
await assertFile('dist/integrity-manifest.json', 'Built WASM integrity manifest');
await assertFile('dist/release-manifest.json', 'Built release manifest');

const integrityManifest = await readJson('dist/integrity-manifest.json');
const releaseManifest = await readJson('dist/release-manifest.json');
if (!releaseManifest.releaseId || releaseManifest.releaseId !== integrityManifest.releaseId) {
  throw new Error('Built release and WASM integrity manifests have different release IDs');
}
if (releaseManifest.version !== version.version || releaseManifest.buildId !== version.buildId) {
  throw new Error('Built release manifest does not match public/version.json');
}
const walletWasm = integrityManifest.assets?.find((asset) => asset.role === 'wallet-wasm');
if (!walletWasm?.path || !walletWasm.sha256) {
  throw new Error('Built WASM integrity manifest has no wallet-wasm asset');
}
await assertContains('dist/service-worker.js', [
  releaseManifest.releaseId,
  "const CACHE_PREFIX = 'sat20-wallet-pwa-'",
  `/${walletWasm.path}`,
  walletWasm.sha256,
  'SAT20_PAGE_READY',
], 'Built PWA offline release');
await assertNotContains('dist/service-worker.js', [
  '/* __SAT20_BUILD_ASSETS__ */ []',
  '/* __SAT20_RELEASE_MANIFEST__ */ {}',
], 'Built service worker has injected release metadata');

await assertContains('utils/wasm.ts', [
  'WASM_INTEGRITY_MANIFEST',
  "item.role === 'wallet-wasm'",
  'fetchVerifiedAsset',
  'walletManager.init',
], 'Wallet wasm loader');

await assertContains('utils/stp.ts', [
  'sat20wallet_wasm',
  'openChannel',
  'splicingIn',
  'splicingOut',
  'lockToChannel',
  'unlockFromChannel',
  'parseLockExpandRequiredAmount',
], 'Channel wrapper API');

await assertContains('composables/useAssetActions.ts', [
  'parseLockExpandRequiredAmount',
  'lockUtxoWithExpand',
], 'Capacity-aware channel lock action');

await assertContains('components/wallet/LockWithExpandConfirmDialog.vue', [
  'lockExpandFeeInfo',
  "@click.prevent=\"$emit('confirm')\"",
], 'Paid channel expansion confirmation');

await assertContains('store/channel.ts', [
  'getCurrentChannel',
  'getCurrentChannelPromise',
  'isMissingCurrentChannelError',
  'clearChannelState()',
  'localbalanceL1',
], 'Channel store');

await assertNotContains('store/channel.ts', [
  'satsnetStp.getAllChannels()',
  'channels.length === 0',
], 'Channel store uses current channel only');

await assertContains('entrypoints/popup/pages/wallet/index.vue', [
  "case 'channelrestored':",
  "case 'expanded':",
  'await channelStore.getCurrentChannel()',
], 'Recovered channel refresh callback');

await assertNotContains('entrypoints/popup/pages/wallet/index.vue', [
  "case 'expanded\"':",
], 'Expanded channel callback spelling');

await assertContains('components/setting/EscapeHatch.vue', [
  ':disabled="loading"',
  '@click="requestCooperativeClose"',
  'v-model:open="showCooperativeCloseConfirm"',
  '@click.prevent="confirmCooperativeClose"',
  'cooperativeCloseSubmitting.value',
  "snapshot.channelId !== channelId.value",
  "snapshot.networkKey !== String(network.value || 'testnet')",
  "snapshot.feeRate !== String(btcFeeRate.value)",
  '@click="requestForceClose"',
  'v-model:open="showForceCloseConfirm"',
  'await satsnetStp.safetySnapshot(id)',
  'assessStpValueMovementSafety(snapshot)',
  'await satsnetStp.closeChannel(snapshot.channelId, snapshot.feeRate, false)',
  'await satsnetStp.closeChannel(id, btcFeeRate.value, true)',
  'satsnetStp.previewOpenChannel(btcFeeRate.value, 1)',
  "escapeHatch.closeChannelNoteWithFee",
  'finally',
], 'Escape hatch explicit safety-gated force close');

const enLocale = JSON.parse(await readFile(path.join(root, 'locales/en.json'), 'utf8'));
const zhLocale = JSON.parse(await readFile(path.join(root, 'locales/zh.json'), 'utf8'));
for (const [locale, messages] of [['en', enLocale], ['zh', zhLocale]]) {
  const generic = messages.escapeHatch?.closeChannelNote || '';
  const withFee = messages.escapeHatch?.closeChannelNoteWithFee || '';
  if (/3[,.]?000/.test(generic) || /3[,.]?000/.test(withFee)) {
    throw new Error(`${locale} escape hatch close note contains a fixed reopening fee`);
  }
  if (!withFee.includes('{fee}')) {
    throw new Error(`${locale} escape hatch close note does not parameterize feeToDao`);
  }
  for (const key of [
    'cooperativeCloseConfirmTitle',
    'cooperativeCloseChannel',
    'cooperativeCloseNetwork',
    'cooperativeCloseCapacity',
    'cooperativeCloseFeeRate',
    'cooperativeCloseReturnable',
    'cooperativeCloseTypeValue',
    'cooperativeCloseWarning',
  ]) {
    if (!messages.escapeHatch?.[key]) {
      throw new Error(`${locale} escape hatch is missing ${key}`);
    }
  }
}
checks.push('Escape hatch reopening fee and cooperative close review are localized');

const escapeHatchSource = await readFile(path.join(root, 'components/setting/EscapeHatch.vue'), 'utf8');
const cooperativeRequestStart = escapeHatchSource.indexOf('const requestCooperativeClose = () =>');
const cooperativeCloseStart = escapeHatchSource.indexOf('const confirmCooperativeClose = async () =>');
const cooperativeCloseEnd = escapeHatchSource.indexOf('const readSafeForceCloseSnapshot = async');
if (cooperativeRequestStart < 0 || cooperativeCloseStart <= cooperativeRequestStart || cooperativeCloseEnd <= cooperativeCloseStart) {
  throw new Error('Unable to locate cooperative close function boundaries');
}
const cooperativeRequestSource = escapeHatchSource.slice(cooperativeRequestStart, cooperativeCloseStart);
const cooperativeCloseSource = escapeHatchSource.slice(cooperativeCloseStart, cooperativeCloseEnd);
if (cooperativeRequestSource.includes('satsnetStp.closeChannel(')) {
  throw new Error('Opening the cooperative close review must not submit a wallet operation');
}
if (cooperativeCloseSource.includes('closeChannel(id, btcFeeRate.value, true)')) {
  throw new Error('Cooperative close must not automatically fall back to force close');
}
const cooperativeSubmits = cooperativeCloseSource.match(/satsnetStp\.closeChannel\(/g) || [];
if (cooperativeSubmits.length !== 1 || !cooperativeCloseSource.includes('snapshot.channelId, snapshot.feeRate, false')) {
  throw new Error('Cooperative close confirmation must make exactly one non-force close call');
}
checks.push('Escape hatch cooperative close is review-first, single-submit, and has no force-close fallback');

await assertNotContains('entrypoints/popup/pages/wallet/index.vue', [
  'channelStore.getAllChannels',
], 'Wallet page uses current channel only');

await assertNotContains('store/wallet.ts', [
  'channelStore.getAllChannels',
], 'Wallet store uses current channel only');

await assertNotContains('composables/useAssetActions.ts', [
  'channelStore.getAllChannels',
], 'Asset actions use current channel only');

await assertNotContains('components/wallet/ChannelCard.vue', [
  'channelStore.getAllChannels',
], 'Channel card uses current channel only');

await assertNotContains('utils/stp.ts', [
  "_handleRequest('start')",
], 'Obsolete STP start wrapper removed');

await assertNotContains('store/wallet.ts', [
  'satsnetStp.start()',
], 'Obsolete STP start calls removed');

await assertNotContains('components/wallet/HomeHeader.vue', [
  'TranscendingMode',
], 'Mode switch removed');

await assertContains('components/wallet/AssetList.vue', [
  'ChannelCard',
  'splicing_in',
  'splicing_out',
  'lock',
  'unlock',
  'LockWithExpandConfirmDialog',
  'confirmLockWithExpand',
  'await walletManager.prepareAssetOperation(type,',
], 'Channel asset operations');

await assertNotContains('components/wallet/AssetList.vue', [
  'getCrossLayerContractURL(',
  'getDeployedContractStatus(',
  'getFeeForDeployContract(',
  'contractType: TRANSCEND_TEMPLATE',
  'walletStore.accountIndex !== 0',
], 'Asset operation UI does not choose markets or interpret protocol eligibility');

await assertContains('components/asset/BalanceSummary.vue', [
  "emit('asset-action',",
], 'Native balance actions share the asset flow');

await assertContains('components/wallet/ChannelCard.vue', [
  'channelAddress',
  'await satsnetStp.previewChannelFunding()',
  "if (view.fundingAction !== 'rebuild')",
  'channel.value?.assetActionsReady',
  'fundingView.value?.canReviewExpand',
  'addressAssets',
], 'Channel address and recovery choices');

await assertContains('store/channel.ts', [
  'await satsnetStp.getChannelOverview()',
  'addressAssets.value = view.addressAssets',
], 'Channel display uses SDK-prepared inventory');

await assertNotContains('store/channel.ts', [
  'satsnetStp.previewChannelFunding()',
  'getMinerInfo(',
  'getAssetSummary(',
], 'Funding eligibility is checked when requested, after Channel display');

await assertNotContains('components/wallet/ChannelCard.vue', [
  'addressAssets.value.length',
], 'Asset rows never decide which funding action is available');

await assertContains('entrypoints/popup/pages/wallet/Setting.vue', [
  'EscapeHatch',
], 'Escape hatch settings entry');

await assertContains('components/approve/ApproveDeployContractRemote.vue', [
  "import sat20 from '@/utils/sat20'",
  'sat20.deployContract_Remote',
], 'Remote contract deploy uses SDK wallet wasm');

await assertContains('public/wasm/sat20wallet.wasm', [
  'getCommitTxAssetInfo',
  'safetySnapshot',
  'commitmentExport',
  'punishStatus',
  'punishBuild',
  'punishBroadcast',
  'forceClosePlan',
  'sweepBuild',
  'deployContract_Remote',
  'stakeToBeMiner',
  'minerUnstake',
  'DeployRunes_Remote',
], 'Wallet wasm exports SDK action methods');

console.log(JSON.stringify({
  ok: true,
  checks,
}, null, 2));

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { parse, compileScript } from '@vue/compiler-sfc'
import * as Vue from 'vue'
import ts from 'typescript'
import { QueryClient, VueQueryPlugin, onlineManager, useQuery } from '@tanstack/vue-query'

// Compile the real entry, including its template. Only external services/UI are doubles.
const require = createRequire(import.meta.url)
const root = new URL('../../', import.meta.url)
const transpile = source => ts.transpileModule(source, { compilerOptions: {
  target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS,
} }).outputText
const evaluate = (source, resolve) => {
  const module = { exports: {} }
  new Function('require', 'module', 'exports', transpile(source))(resolve, module, module.exports)
  return module.exports
}
const amount = evaluate(readFileSync(new URL('utils/sendAmount.ts', root), 'utf8'), require)
const context = evaluate(readFileSync(new URL('lib/assetContext.ts', root), 'utf8'), require)
const { descriptor } = parse(readFileSync(new URL('components/asset/BalanceSummary.vue', root), 'utf8'))
const compiled = compileScript(descriptor, { id: 'balance-summary-test', inlineTemplate: true })
const native = { id: '::', key: '::', protocol: '', type: '*', label: 'sats', amount: '1000' }
const fixture = async (chain = 'bitcoin', getAssetAmount) => {
  const wallet = Vue.reactive({ address: 'test-address', network: 'testnet', btcFeeRate: 1, walletId: 'wallet-b', accountIndex: 0 })
  const global = Vue.reactive({ env: 'test', hideBalance: false })
  const balances = Vue.reactive({ totalSats: 1000, publicStatus: 'fresh', localStatus: 'known',
    plainList: [{ ...native, type: chain === 'bitcoin' ? '' : native.type }] })
  const channel = Vue.reactive({ totalSats: 0, plainList: [], channel: null })
  const data = Vue.ref(), isError = Vue.ref(false), isFetching = Vue.ref(false), isPaused = Vue.ref(false)
  const queryClient = getAssetAmount ? new QueryClient({ defaultOptions: {
    queries: { retry: 3, retryDelay: 0, gcTime: 0, refetchOnWindowFocus: false },
  } }) : undefined
  const calls = [], errors = [], buttons = [], previews = []
  let dialog, query, observedQuery, mouseEnter
  const mocks = {
    vue: Vue,
    pinia: { storeToRefs: Vue.toRefs },
    '@/store': { useL1Store: () => balances, useL2Store: () => balances, useWalletStore: () => wallet,
      useChannelStore: () => channel, useTranscendingModeStore: () => Vue.reactive({ selectedTranscendingMode: 'poolswap' }) },
    '@/store/global': { useGlobalStore: () => global },
    '@/lib/assetContext': context, '@/utils/sendAmount': amount,
    '@/composables/useAssetActions': { useAssetActions: () => ({
      loading: Vue.ref(false), handleError: e => errors.push(e),
      l1Send: async p => calls.push(['l1', p]), l2Send: async p => calls.push(['l2', p]),
    }) },
    '@/components/ui/toast-new': { useToast: () => ({ toast: e => errors.push(e) }) },
    'vue-i18n': { useI18n: () => ({ t: s => s }) },
    '@tanstack/vue-query': { onlineManager, useQuery: q => {
      query = Vue.unref(q)
      if (queryClient) return (observedQuery = useQuery(q))
      return { data, isError, isFetching, isPaused, refetch: async () => ({ data: data.value, isError: isError.value }) }
    } },
    '@/utils/sat20': { default: { getAssetAmount, previewAssetSend: async (...args) => {
      previews.push(args); return [undefined, { mode: 'basic' }]
    } } }, '@/utils/browser': { openLink: async () => {} },
    '@/utils': { generateMempoolUrl: () => '' }, '@/types/index': { Chain: {} },
    '@/components/ui/button': { Button: { setup(_, { attrs, slots }) {
      buttons.push(attrs); return () => Vue.h('button', {}, slots.default?.())
    } } },
    '@iconify/vue': { Icon: () => null },
    '@/components/wallet/AssetOperationDialog.vue': { default: { setup(_, { attrs }) {
      return () => { dialog = { ...attrs }; return null }
    } } },
  }
  const component = evaluate(compiled.content, id => mocks[id] || (id.endsWith('.vue') ? { default: () => null } : require(id))).default
  const renderer = Vue.createRenderer({
    createElement: tag => ({ tag }), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {},
    patchProp(node, key, _, handler) {
      if (node.tag === 'h2' && key.toLowerCase() === 'onmouseenter') mouseEnter = handler
    },
    parentNode: () => null, nextSibling: () => null,
  })
  const app = renderer.createApp(component, { selectedChain: chain, mempoolUrl: '' })
  app.config.globalProperties.$t = s => s
  if (queryClient) app.use(VueQueryPlugin, { queryClient })
  app.mount({})
  const ready = async value => {
    isError.value = false
    data.value = { contextKey: query.queryKey[1].value, balance: { availableAmt: value, lockedAmt: '0' } }
    await Vue.nextTick()
  }
  const open = async () => { await buttons[0].onClick(); await Vue.nextTick() }
  const enter = async text => {
    dialog['onUpdate:amount'](text); dialog['onUpdate:address']('recipient'); await Vue.nextTick()
  }
  return { ready, open, enter, wallet, balances, isError, data, calls, errors, previews, observedQuery, query,
    hover: async () => { assert.equal(typeof mouseEnter, 'function'); await mouseEnter(); await Vue.nextTick() },
    // This stub checks the native entry contract; send-review.mjs mounts the real dialog.
    get dialog() { return dialog }, error: () => amount.validateSendAmount(dialog.amount, dialog['asset-key'] === '::' && dialog['asset-type'] === '*' ? 0 : dialog['amount-precision'], dialog['max-amount']),
    confirm: async () => { await dialog.onConfirm(); await Vue.nextTick() }, close: () => { app.unmount(); queryClient?.clear() } }
}

const f = await fixture()
await f.ready('1000'); await f.open(); await f.enter('330')
console.log('actual SFC gate:', JSON.stringify({ amount: f.dialog.amount, precision: f.dialog['amount-precision'] ?? 'undefined', balance: f.dialog['max-amount'], error: f.error() }))
assert.equal(f.error(), null, 'loaded native 330 / 1000 sats must reach review without a gross display row')
assert.equal(f.dialog['asset-key'], '::')
await f.dialog['prepare-send']('recipient', f.dialog['asset-key'], '330', '2')
assert.deepEqual(f.previews, [['recipient', '::', '330', '2']], 'Bitcoin review is prepared by the common SDK')
await f.dialog['prepare-send']('tsp1-local-test-destination', '::', '330', '2')
assert.equal(f.previews.length, 1, 'the existing Silent Payment path does not use the ordinary Bitcoin preview')
assert.equal(f.dialog['amount-precision'], undefined, 'native entry does not pass precision')
assert.equal(f.calls.length, 0, 'opening review does not dispatch')
f.dialog['onUpdate:open'](false); await Vue.nextTick()
assert.equal(f.calls.length, 0, 'cancel does not dispatch')
await f.open(); await f.enter('330')
await f.ready('329'); await f.confirm(); assert.equal(f.calls.length, 0, 'balance drop blocks final dispatch')
await f.ready('1000'); const oldResult = { ...f.data.value }
f.wallet.accountIndex++; await Vue.nextTick()
assert.equal(f.error(), 'unavailable', 'new scope has no loaded balance')
f.data.value = oldResult; await Vue.nextTick()
assert.equal(f.error(), 'unavailable', 'late old-scope response is rejected')
await f.ready('1000'); await f.confirm(); assert.equal(f.calls.length, 0, 'old dialog cannot send in new scope')
await f.open(); await f.enter('330'); await f.confirm()
assert.deepEqual(f.calls, [['l1', { toAddress: 'recipient', asset_name: '::', amt: '330' }]])
f.close()

const g = await fixture('satoshinet')
assert.equal(Vue.unref(g.query.retry), undefined, 'SatoshiNet retains the default retry policy')
await g.open(); assert.ok(g.errors.includes('assetOperationDialog.amountErrors.unavailable'))
await g.ready('1000'); await g.open(); await g.enter('330'); assert.equal(g.error(), null)
assert.equal(g.dialog['max-amount'], '990', 'L2 recipient maximum reserves the fixed network fee')
assert.equal(g.dialog['network-fee'], '10'); assert.equal(g.dialog['total-spend'], '340')
g.dialog['onUpdate:open'](false); await Vue.nextTick()
g.isError.value = true; await Vue.nextTick(); await g.open(); await g.enter('330')
assert.equal(g.error(), null, 'a background query error retains the last exact same-scope snapshot')
await g.ready('9007199254740993'); await g.enter('9007199254740983'); assert.equal(g.error(), null)
await g.ready(9007199254740992); await g.confirm(); assert.equal(g.calls.length, 0, 'unsafe numeric refresh blocks final dispatch')
await g.ready('1e3'); await g.confirm(); assert.equal(g.calls.length, 0, 'non-integer refresh blocks final dispatch')
await g.ready('1000')
for (const [value, expected] of [['1e3', 'decimal'], ['1.5', 'precision'], ['1001', 'balance']]) {
  await g.enter(value); assert.equal(g.error(), expected); await g.confirm(); assert.equal(g.calls.length, 0)
}
await g.enter('330'); await g.confirm()
assert.deepEqual(g.calls, [['l2', { toAddress: 'recipient', asset_name: '::', amt: '330' }]])
g.close()
const blockedBitcoin = await fixture()
blockedBitcoin.balances.totalSats = null
blockedBitcoin.balances.publicStatus = 'unavailable'
blockedBitcoin.balances.plainList = []
await blockedBitcoin.ready('1000')
blockedBitcoin.isError.value = true // a failed current lookup still returns stale TanStack data
await blockedBitcoin.open()
assert.equal(blockedBitcoin.dialog.open, false, 'local-only display cannot open the Bitcoin send form')
assert.ok(blockedBitcoin.errors.includes('assetOperationDialog.amountErrors.unavailable'))
assert.deepEqual(blockedBitcoin.previews, [])
assert.deepEqual(blockedBitcoin.calls, [])
blockedBitcoin.close()
// Real Vue Query, real BalanceSummary SFC, fake native SDK transport.
// The browser defaults to three retries; explicitly set that default here
// so the test is equally strict in Node's server-like environment.
let requests = 0
let announceStarted, finishPending
const started = new Promise(resolve => { announceStarted = resolve })
const pending = new Promise(resolve => { finishPending = resolve })
const outage = new Error('native BTC UTXO route returned 503')
const previousOnline = onlineManager.isOnline()
const real = await fixture('bitcoin', async () => {
  requests++
  if (requests === 1 || requests === 4) return [undefined, { availableAmt: '1000', lockedAmt: '0' }]
  if (requests === 2) { announceStarted(); return pending }
  return [outage, undefined]
})
try {
  const first = await real.observedQuery.refetch({ cancelRefetch: false })
  await Vue.nextTick()
  assert.equal(first.data.balance.availableAmt, '1000')
  assert.equal(requests, 1)
  const alreadyFetching = real.observedQuery.refetch({ cancelRefetch: false })
  await started
  await Vue.nextTick()
  assert.equal(real.observedQuery.data.value.balance.availableAmt, '1000', 'TanStack retains the previous strict read')
  assert.equal(real.observedQuery.isFetching.value, true)
  const clickWhileFetching = real.open()
  await Vue.nextTick()
  assert.equal(real.dialog.open, false, 'cached BTC may be displayed but cannot enter the send form during a new fetch')
  assert.equal(requests, 2, 'the user click joins rather than restarting an already-running strict BTC GET')
  finishPending([outage, undefined])
  await Promise.all([alreadyFetching, clickWhileFetching])
  assert.equal(requests, 2, 'the BTC query must not use browser-default retries on a 503')
  assert.equal(real.observedQuery.isError.value, true)
  assert.equal(real.dialog.open, false)
  assert.equal(real.previews.length, 0)
  await real.open()
  assert.equal(requests, 3, 'a separate explicit attempt uses only one GET')
  assert.equal(real.dialog.open, false)
  assert.equal(real.calls.length, 0)
  await real.open()
  assert.equal(requests, 4)
  assert.equal(real.dialog.open, true, 'recovery with strict data can open the real send form')
  await real.enter('330')
  assert.equal(real.observedQuery.isFetching.value, false)
  assert.equal(real.observedQuery.isPaused.value, false)
  assert.equal(real.observedQuery.isError.value, false)

  // Offline starts while the observer is idle and still has a successful
  // value. No preparatory refetch is allowed to set isPaused in this case.
  onlineManager.setOnline(false)
  await real.confirm()
  assert.equal(real.calls.length, 0, 'the first final action offline cannot spend a cached balance')
  assert.ok(real.errors.includes('assetOperationDialog.amountErrors.unavailable'))
  assert.equal(requests, 4, 'offline confirm makes no new GET')
  real.dialog['onUpdate:open'](false)
  await Vue.nextTick()
  await real.open()
  await real.hover()
  assert.equal(real.dialog.open, false, 'the first open while disconnected rejects the idle cached balance')
  assert.equal(real.observedQuery.isPaused.value, false, 'the early check never creates a paused refetch')
  assert.equal(requests, 4, 'offline first open and hover make no new GET')
  assert.equal(real.previews.length, 0)
} finally {
  finishPending([outage, undefined])
  real.close()
  onlineManager.setOnline(previousOnline)
}
const invalid = await fixture('satoshinet')
invalid.balances.plainList = [{ ...native, id: 'ordx:f:test', key: 'ordx:f:test', protocol: 'ordx', type: 'f' }]
await invalid.ready('1000'); await invalid.open()
assert.equal(invalid.dialog.open, false, 'a nonnative snapshot cannot enter the sats send path')
assert.equal(invalid.calls.length, 0)
invalid.close()
assert.equal(amount.validateSendAmount('1', undefined, '1000'), 'unavailable', 'unknown asset precision stays closed')
console.log('BalanceSummary real SFC send wiring/context/exact balance/dispatch checks passed (mock dispatch only)')

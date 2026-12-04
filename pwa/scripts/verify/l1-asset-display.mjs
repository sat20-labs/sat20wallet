import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { setImmediate } from 'node:timers/promises'
import * as Vue from 'vue'
import * as Pinia from 'pinia'
import * as VueQuery from '@tanstack/vue-query'
import ts from 'typescript'

const root = new URL('../../', import.meta.url)
const require = createRequire(import.meta.url)
const evaluate = (file, mocks = {}) => {
  const module = { exports: {} }
  const source = readFileSync(new URL(file, root), 'utf8')
  const code = ts.transpileModule(source, { compilerOptions: {
    target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS,
  } }).outputText
  new Function('require', 'module', 'exports', code)(id => mocks[id] || require(id), module, module.exports)
  return module.exports
}
const context = evaluate('lib/assetContext.ts')
const display = evaluate('lib/l1Display.ts')
const amount = evaluate('utils/assetAmount.ts')
const { useL1Store } = evaluate('store/l1.ts', { vue: Vue, pinia: Pinia })
const { knownRGBDisplayAmount } = display
assert.equal(knownRGBDisplayAmount(undefined, false), undefined, 'unverified metadata must render unknown')
assert.equal(knownRGBDisplayAmount(undefined, true), '0', 'healthy scoped emptiness is a real zero')
assert.equal(knownRGBDisplayAmount('7', false), '7', 'independently known local evidence survives a damaged sibling')

const row = (Protocol, Ticker, n, extra = {}) => ({
  Name: { Protocol, Type: Protocol === '' ? '' : 'f', Ticker },
  Amount: n, Precision: 0, ...extra,
})
const rgb = n => row('rgb11', 'verified', n, { available_amount: String(n), locked_amount: '0' })
const sats = n => row('', '', n)
const rune = row('runes', 'other', 4)
const reply = (public_status, local_status, total_sats, assets) =>
  [null, { public_status, local_status, total_sats, assets }]
const fresh = (total = 2000, amount = 12) => reply('fresh', 'known', String(total), [sats(800), rune, rgb(amount)])
const cached = (amount = 28) => reply('cached', 'known', '99', [sats(5), rgb(amount)])

const useWalletStore = Pinia.defineStore('l1-display-wallet', {
  state: () => ({ address: 'account-a', network: 'testnet', walletId: 'wallet', accountIndex: 0 }),
})
const useGlobalStore = Pinia.defineStore('l1-display-global', { state: () => ({ env: 'test' }) })

const fixture = ({ keepFreshCache = false } = {}) => {
  const queries = new VueQuery.QueryClient({ defaultOptions: { queries: {
    retry: false, gcTime: keepFreshCache ? Infinity : 0,
    staleTime: keepFreshCache ? Infinity : 0, refetchOnWindowFocus: false,
  } } })
  const pinia = Pinia.createPinia()
  const wallet = useWalletStore(pinia)
  const originalWindow = globalThis.window
  const walletEvents = new EventTarget()
  globalThis.window = walletEvents
  const queue = []
  const { useL1Assets } = evaluate('composables/hooks/useL1Assets.ts', {
    vue: Vue, pinia: Pinia, '@tanstack/vue-query': VueQuery,
    '@/lib/assetContext': context, '@/lib/l1Display': display, '@/utils/assetAmount': amount,
    '@/utils/sat20': { default: { getAssetSummary(address, local) {
      return new Promise(resolve => queue.push({ address, local, resolve }))
    } } },
    '@/store': { useL1Store, useWalletStore, useGlobalStore },
  })
  const renderer = Vue.createRenderer({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  let assets, hook, app
  const mount = () => {
    app = renderer.createApp({ setup() { assets = useL1Store(); hook = useL1Assets(); return () => null } })
    app.use(pinia)
    app.use(VueQuery.VueQueryPlugin, { queryClient: queries })
    app.mount({})
  }
  mount()
  const settle = async () => { await Vue.nextTick(); await setImmediate(); await Vue.nextTick() }
  const take = (local, address = 'account-a') => {
    const at = queue.findIndex(p => p.local === local && p.address === address)
    assert.notEqual(at, -1, `expected ${local ? 'local' : 'public'} request for ${address}`)
    return queue.splice(at, 1)[0]
  }
  return { assets, wallet, take, settle, queue, refreshLocal: () => hook.refreshL1Assets({ refreshSummary: false }),
    refreshPublic: () => hook.refreshL1Assets({ resetState: false, clearCache: false }),
    localEvent: () => walletEvents.dispatchEvent(new Event('sat20:l1-assets-updated')),
    remount() { app.unmount(); mount() }, close() {
    app.unmount(); queries.clear()
    if (originalWindow === undefined) delete globalThis.window
    else globalThis.window = originalWindow
  } }
}

const heldLocal = fixture()
await heldLocal.settle()
const oldCached = heldLocal.take(true)
heldLocal.take(false).resolve(fresh())
await heldLocal.settle()
oldCached.resolve(cached())
await heldLocal.settle()
assert.deepEqual([heldLocal.assets.publicStatus, heldLocal.assets.totalSats], ['fresh', 2000])
assert.equal(heldLocal.assets.rgb11List[0].available_amount, '12', 'older local work was computed before this fresh observation')
const newer = heldLocal.refreshLocal()
heldLocal.take(true).resolve(cached(34))
await newer
assert.deepEqual([heldLocal.assets.publicStatus, heldLocal.assets.totalSats], ['fresh', 2000])
assert.equal(heldLocal.assets.plainList[0].amount, '5', 'white sats use the SDK cached classification')
assert.equal(heldLocal.assets.runesList[0].amount, '4')
assert.equal(heldLocal.assets.rgb11List[0].available_amount, '34', 'later local-only events refresh RGB without replacing unrelated public assets')
const failed = heldLocal.refreshLocal()
heldLocal.take(true).resolve([new Error('local storage unavailable')])
await failed
assert.deepEqual([heldLocal.assets.publicStatus, heldLocal.assets.totalSats, heldLocal.assets.localStatus], ['fresh', 2000, 'unavailable'])
assert.equal(heldLocal.assets.plainList.length, 0, 'no stale white-sat tile when local evidence becomes unreadable')
assert.equal(heldLocal.assets.runesList.length, 1)
assert.equal(heldLocal.queue.length, 0, 'local work never starts a second public GET')
heldLocal.close()

const heldPublic = fixture()
await heldPublic.settle()
heldPublic.take(true).resolve(cached())
await heldPublic.settle()
assert.equal(heldPublic.assets.rgb11List[0].available_amount, '28', 'a long public GET does not hide the local holding')
heldPublic.take(false).resolve(fresh())
await heldPublic.settle()
const oldA = heldPublic.refreshLocal()
const detach = heldPublic.take(true)
heldPublic.wallet.address = 'account-b'
await heldPublic.settle()
heldPublic.take(true, 'account-b').resolve(reply('unavailable', 'unavailable', null, []))
heldPublic.take(false, 'account-b').resolve(reply('unavailable', 'unavailable', null, []))
await heldPublic.settle()
heldPublic.wallet.address = 'account-a'
await heldPublic.settle()
heldPublic.take(true).resolve(cached(45))
await heldPublic.settle()
heldPublic.take(false).resolve(fresh(3000, 46))
await heldPublic.settle()
detach.resolve(cached(999))
await oldA
assert.deepEqual([heldPublic.assets.publicStatus, heldPublic.assets.totalSats], ['fresh', 3000])
assert.equal(heldPublic.assets.rgb11List[0].available_amount, '46', 'an A→B→A transition invalidates the old A callback')
heldPublic.close()
for (const localFirst of [true, false]) {
  const overlap = fixture()
  await overlap.settle()
  overlap.take(true).resolve(cached())
  overlap.take(false).resolve(fresh())
  await overlap.settle()
  const olderPublic = overlap.refreshPublic()
  const publicRequest = overlap.take(false)
  // Use the same cached-only update triggered by a real wallet event.
  // The public request has already captured the old local values.
  overlap.localEvent()
  const localRequest = overlap.take(true)
  if (localFirst) {
    localRequest.resolve(cached(50))
    await overlap.settle()
  }
  publicRequest.resolve(fresh(4000, 12))
  await olderPublic
  await overlap.settle()
  if (!localFirst) {
    localRequest.resolve(reply('unavailable', 'unavailable', null, []))
    await overlap.settle()
  }
  assert.deepEqual([overlap.assets.publicStatus, overlap.assets.totalSats], ['fresh', 4000])
  if (localFirst) {
    assert.equal(overlap.assets.rgb11List[0].available_amount, '50', 'late public promise cannot overwrite the newer event')
  } else {
    assert.equal(overlap.assets.localStatus, 'unavailable', 'late local fault retains fresh public, not old RGB')
    assert.equal(overlap.assets.rgb11List.length, 0)
  }
  assert.equal(overlap.queue.length, 0, 'local event did not make another public call')
  overlap.close()
}
const shared = fixture({ keepFreshCache: true })
await shared.settle()
shared.take(true).resolve(cached())
shared.take(false).resolve(fresh())
await shared.settle()
for (const latest of [31, 32, 33]) {
  const local = shared.refreshLocal()
  shared.take(true).resolve(cached(latest))
  await local
}
const publicBeforeRemount = shared.refreshPublic()
shared.take(false).resolve(fresh(5000, 33))
await publicBeforeRemount
await shared.settle()
shared.remount()
await shared.settle()
const bootstrap = shared.take(true)
shared.localEvent()
shared.take(true).resolve(cached(77))
await shared.settle()
bootstrap.resolve(cached(32))
await shared.settle()
assert.deepEqual([shared.assets.publicStatus, shared.assets.totalSats], ['fresh', 5000])
assert.equal(shared.assets.rgb11List[0].available_amount, '77', 'old shared QueryClient epoch cannot suppress a remounted wallet event')
assert.equal(shared.queue.length, 0, 'remount/local event kept the existing fresh public snapshot without another GET')
shared.close()

// The prior component saw the event but was destroyed before either read
// resolved. Its exact required epoch outlives it on the shared QueryClient.
for (const localFirst of [true, false]) {
  const remount = fixture({ keepFreshCache: true })
  await remount.settle()
  remount.take(true).resolve(cached(12))
  remount.take(false).resolve(fresh(2000, 12))
  await remount.settle()
  const refetch = remount.refreshPublic()
  const oldOnline = remount.take(false)
  remount.localEvent()
  const unmountedLocal = remount.take(true)
  remount.remount()
  await remount.settle()
  const newLocal = remount.take(true)
  if (localFirst) {
    newLocal.resolve(cached(87))
    await remount.settle()
  }
  oldOnline.resolve(fresh(8000, 12))
  await refetch
  await remount.settle()
  assert.deepEqual([remount.assets.publicStatus, remount.assets.totalSats], ['fresh', 8000])
  if (!localFirst) {
    assert.equal(remount.assets.localStatus, 'unavailable', 'old public completion cannot refill the unverified local lane')
    newLocal.resolve(cached(88))
    await remount.settle()
  }
  unmountedLocal.resolve(cached(999))
  await remount.settle()
  assert.equal(remount.assets.rgb11List[0].available_amount, localFirst ? '87' : '88')
  assert.equal(remount.assets.runesList[0].amount, '4')
  assert.equal(remount.queue.length, 0, 'shared remount did not trigger another public GET')
  remount.close()
}

console.log('L1 display: exact local availability and separate fresh public state')

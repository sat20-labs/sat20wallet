import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { test } from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'

// Execute the actual production decorator. Reactive/UI dependencies are not
// invoked by the pure mapping function, so no browser, wallet, or network is
// started by these tests.
const load = async (path, require = () => ({})) => {
  const source = await readFile(new URL(path, import.meta.url), 'utf8')
  const compiled = ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  const exports = {}
  vm.runInNewContext(compiled, { exports, require }, { filename: path })
  return exports
}
const walletViews = await load('../../utils/walletViews.ts')
const { decorateRGB11AssetItems: decorate } = await load('../../composables/hooks/useRgb11Assets.ts',
  path => path === '@/utils/walletViews' ? walletViews : {})
assert.equal(typeof decorate, 'function')

const keyA = 'rgb11:f:usdt@0101'
const keyB = 'rgb11:f:usdt@0202'
const item = (asset, ticker = '', name = '', metadata = {}) => ({asset, ticker, name, available:'42', pending:'3', precision:0, ...metadata})
test('the SDK ticker is opaque to display and selection', () => {
  for (const ticker of ['qan17t9@xDlM', 'pad@A1bE', 'pad@A1Be', 'opaque-sdk-ticker']) {
    const key = `rgb11:f:${ticker}`
    const result = decorate([item(key)])[0]
    assert.equal(result.label, ticker)
    assert.equal(result.key, key)
    assert.equal(walletViews.parseRGB11AssetName(key).ticker, ticker)
  }
  for (const key of ['ordx:f:other', 'rgb11:unknown:pad', 'rgb11:f:', 'rgb11:f:pad:extra']) {
    assert.equal(walletViews.parseRGB11AssetName(key), null)
    assert.equal(decorate([item(key)]).length, 0)
  }
})
// The SDK owns verification/canonical naming policy. This adapter only decorates
// its RGBAssetView for display and must never change selection/transfer identity.
test('the canonical ticker replaces old display aliases while the full asset name remains the transfer key', () => {
  const metadata = {canonical_name:'rgb11:f:usdt@0101'}
  const first = decorate([item(keyA, 'usdt@0101', '', { ...metadata, display_ticker: 'usdt@x3n6aq6qv65g' })])[0]
  const renamed = decorate([item(keyA, 'usdt@0101', '', { ...metadata, display_ticker: 'usdt@bob' })])[0]
  assert.equal(first.label, 'usdt@0101')
  assert.equal(renamed.label, 'usdt@0101')
  for (const field of ['id','key','asset_key','asset']) assert.equal(renamed[field], keyA)
  assert.equal(first.id, renamed.id)
  assert.equal(renamed.amount,'42'); assert.equal(renamed.pending_amount,'3')
})
test('the suffix distinguishes assets with the same genesis ticker', () => {
  const result = decorate([item(keyA,'USDT','',{contract_id:'rgb:contract-a'}), item(keyB,'USDT','',{contract_id:'rgb:contract-b'})])
  assert.equal(result.length,2)
  assert.equal(result[0].label,'usdt@0101')
  assert.equal(result[1].label,'usdt@0202')
  assert.notEqual(result[0].key,result[1].key)
  assert.notEqual(result[0].contract_id,result[1].contract_id)
})
test('the validated asset key supplies the label when naming metadata is absent', () => {
  assert.equal(decorate([item(keyA,'','Asset name')])[0].display_name,'Asset name')
  const result = decorate([item(keyA)])[0]
  assert.equal(result.label,'usdt@0101')
  assert.equal(result.ticker,'usdt@0101')
  assert.equal(result.protocol,'rgb11'); assert.equal(result.type,'f')
  assert.equal(decorate([item('rgb11:f:')]).length, 0)
})

test('SDK local and registered naming metadata is preserved without PWA policy', () => {
  for (const metadata of [
    {contract_id:'rgb:contract-a', canonical_name:'', verified:false},
    {contract_id:'rgb:contract-a', canonical_name:'rgb11:f:usdt@0101', verified:true},
  ]) {
    const result = decorate([item(keyA,'USDT','',metadata)])[0]
    for (const field of ['contract_id','canonical_name','verified']) assert.equal(result[field],metadata[field])
    assert.equal(result.key,keyA)
    assert.equal(result.asset_key,keyA)
  }
})

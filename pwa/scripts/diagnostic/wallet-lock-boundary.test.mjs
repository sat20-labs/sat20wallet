import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { runInNewContext } from 'node:vm'
import { transformSync } from 'esbuild'
import * as vue from 'vue'
import { tryit } from 'radash'
import { BoundedApprovalQueue } from '../../lib/approval-queue.ts'
import * as grantModel from '../../lib/dapp-grant-model.ts'

const storeSource = readFileSync(new URL('../../store/wallet.ts', import.meta.url), 'utf8')
const wrapperSource = readFileSync(new URL('../../utils/sat20.ts', import.meta.url), 'utf8')
const sessionSource = readFileSync(new URL('../../lib/walletSession.ts', import.meta.url), 'utf8')
const createSource = readFileSync(new URL('../../entrypoints/popup/pages/Create.vue', import.meta.url), 'utf8')
const importSource = readFileSync(new URL('../../entrypoints/popup/pages/Import.vue', import.meta.url), 'utf8')
const unlockSource = readFileSync(new URL('../../entrypoints/popup/pages/Unlock.vue', import.meta.url), 'utf8')
const validationSource = readFileSync(new URL('../../utils/validation.ts', import.meta.url), 'utf8')
const englishLocale = JSON.parse(readFileSync(new URL('../../locales/en.json', import.meta.url), 'utf8'))
const chineseLocale = JSON.parse(readFileSync(new URL('../../locales/zh.json', import.meta.url), 'utf8'))

test('wallet password is not exposed as Pinia state', () => {
  assert.doesNotMatch(storeSource, /const\s+password\s*=\s*ref\s*\(/)
  const returnedStore = storeSource.slice(storeSource.lastIndexOf('\n  return {'))
  assert.doesNotMatch(returnedStore, /^\s*password,\s*$/m)
	assert.doesNotMatch(returnedStore, /^\s*(getSessionPassword|setPassword),\s*$/m)
	assert.doesNotMatch(sessionSource, /walletSessionPassword|SessionPassword/)
	assert.doesNotMatch(`${createSource}\n${importSource}\n${unlockSource}`, /hashPassword|utils\/crypto/)
	assert.match(createSource, /createWallet\(values\.password\)/)
	assert.match(importSource, /importWallet\([\s\S]*values\.password/)
	assert.match(unlockSource, /unlockWallet\(values\.password\)/)
	assert.doesNotMatch(sessionSource, /from\s+['"]pinia|from\s+['"].*walletStorage|\bdefineStore\s*\(|\bref\s*\(/)
})

function loadModule(path, dependencies = {}, globals = {}) {
  const source = readFileSync(new URL(path, import.meta.url), 'utf8')
  return loadSource(source, dependencies, globals)
}

function loadSource(source, dependencies = {}, globals = {}) {
  const code = transformSync(source, { loader: 'ts', format: 'cjs', target: 'es2022' }).code
  const module = { exports: {} }
  runInNewContext(code, {
    module, exports: module.exports, Error, crypto, TextEncoder, structuredClone,
    setTimeout, clearTimeout, console: { log() {}, warn() {}, error() {} },
    require(name) {
      if (!(name in dependencies)) throw new Error(`Unexpected dependency: ${name}`)
      return dependencies[name]
    },
    ...globals,
  })
  return module.exports
}

test('WASM wallet and account facades record phases without call data', async () => {
  const diagnostics = loadModule('../../utils/wasmRuntimeDiagnostics.ts')
  const deps = {
    '@/utils/wasmRuntimeDiagnostics': diagnostics,
    '@/utils/wasmError': loadModule('../../utils/wasmError.ts'),
    '@/lib/walletSession': loadModule('../../lib/walletSession.ts', {
      './identity-boundary': loadModule('../../lib/identity-boundary.ts'),
    }),
    '@/utils/pwaVersionPolicy': { beginVersionDispatch: () => () => {} },
    '@/utils/walletAwaitTrace': { beginWalletAwaitTrace: () => () => {} },
    radash: { tryit },
  }
  const input = 'DIAG_INPUT_CANARY', output = 'DIAG_RESULT_CANARY', rejection = 'DIAG_ERROR_CANARY'
  const wallet = loadModule('../../utils/sat20.ts', deps, { sat20wallet_wasm: {
    validateMnemonic: async (_, password) => {
      assert.equal(password, input)
      return { code: 0, data: { fingerprint: output } }
    },
  } }).default
  const account = loadModule('../../utils/accountManagement.ts', deps, { sat20account_wasm: {
    loadRecovery: async raw => {
      assert.equal(JSON.parse(raw).recovery_file, input)
      return { code: 0, data: { session_id: 'test-session', mode: '2of2', questions: [],
        summary: { account_id: output, wallets: [] }, can_commit: false } }
    },
    previewRecovery: async raw => {
      assert.deepEqual(JSON.parse(raw).factors.answers, [{ question_id: 'question-1', text: input }])
      return { code: -1, error_code: 'TEST_REFUSED', msg: rejection }
    },
  } }).default

  const [err, value] = await wallet.validateMnemonic('test-only', input)
  assert.ifError(err)
  assert.equal(value.fingerprint, output)
  const setup = await account.loadRecovery(input)
  assert.equal(setup.summary.account_id, output)
  await assert.rejects(account.previewRecovery(setup.session_id, { answers: [{ question_id: 'question-1', text: input }], guardian_response: '' }),
    error => error.code === 'TEST_REFUSED' && error.message === rejection)

  const rows = Array.from(diagnostics.snapshotWasmRuntimeDiagnostics())
  const phases = (method, end) => rows.filter(row => row.method === method &&
    (row.phase === 'dispatch' || row.phase === end)).map(row => row.phase)
  assert.deepEqual(phases('validateMnemonic', 'returned'), ['dispatch', 'returned'])
  const serialized = JSON.stringify(rows)
  for (const canary of [input, output, rejection]) assert.ok(!serialized.includes(canary), 'diagnostics leaked call data')
  assert.deepEqual({ success: phases('account.loadRecovery', 'returned'), refused: phases('account.previewRecovery', 'failed') },
    { success: ['dispatch', 'returned'], refused: ['dispatch', 'failed'] })
})

function walletSessionFixture(globals = {}) {
  const calls = [], handlers = {}, listeners = []
  const state = { locked: false, hasWallet: true, walletId: '1', accountIndex: 0,
    rootAccountId: 'root-account', address: 'address', pubkey: 'pubkey', network: 'testnet', chain: 'btc',
    accountRecovery: { status: 'found', code: 'recovered', rootAccountId: 'root-account', network: 'testnet', env: 'prd' },
    wallets: [{ id: '1', name: 'Wallet 1', fingerprint: 'wallet-fingerprint', accounts: [{
      index: 0, name: 'Account 1', address: 'address', pubKey: 'pubkey', accountId: 'root-account',
    }] }] }
  const walletStorage = {
    getValue: (key) => state[key], getState: () => state,
    initializeState: async () => {}, subscribe: (fn) => listeners.push(fn),
    apply(key, value) {
      const old = state[key]
      state[key] = value
      for (const listener of listeners) listener(key, value, old)
    },
    setRuntimeLocked(value) { this.apply('locked', value) },
    async persistNetworkForReload(value) { await handlers.writePreference?.('network', value) },
    async setValue(key, value) {
      assert.notEqual(key, 'locked', 'lock state must not use the storage write API')
      await handlers.writePreference?.(key, value)
      this.apply(key, value)
    },
    async batchUpdate(values) {
      for (const [key, value] of Object.entries(values)) await this.setValue(key, value)
    },
  }
  const identity = loadModule('../../lib/identity-boundary.ts')
  const session = loadModule('../../lib/walletSession.ts', { './identity-boundary': identity })
  session.setWalletRuntimeUnlocked(true)
  session.setWalletSessionUnlocked(true)
  const passwordPrompt = loadModule('../../lib/walletPasswordPrompt.ts', {
    './identity-boundary': identity, './walletSession': session,
  })
  const grants = loadModule('../../lib/authorized-origins.ts', {
    './storage-adapter': { Storage: { get: async () => ({ value: null }), set: async () => {} } },
    './walletStorage': { walletStorage }, './identity-boundary': identity,
    './dapp-grant-model': grantModel,
  })
  const dappEvents = loadModule('../../lib/dapp-identity-events.ts', {
    './dapp-grant-model': grantModel, './authorized-origins': grants, './identity-boundary': identity,
  })
  dappEvents.installDappIdentityEventCoordinator()
  const wasm = new Proxy({}, { get: (_target, name) => async (...args) => {
    calls.push([name, ...args])
    if (handlers[name]) return handlers[name](...args)
    if (name === 'unlockWallet' && args[0] !== 'correct-password') {
      return { code: -1, msg: 'password is incorrect' }
    }
    const data = name === 'getWalletCatalog' ? { current_wallet_id: '1', current_account_index: 0, root_account_id: 'root-account', wallets: [{
      id: '1', name: 'Wallet 1', fingerprint: 'wallet-fingerprint', accounts: [{
        index: 0, name: 'Account 1', did: '', address: 'address', pub_key: 'pubkey', account_id: 'root-account',
      }],
    }] }
      : name === 'recoverAccountManagementFromCurrentWallet'
        ? { status: 'found', code: 'recovered', walletId: '1', accountId: 'root-account' }
      : name === 'getWalletAddress' ? { address: 'address' }
        : name === 'getWalletPubkey' ? { pubKey: 'pubkey' }
          : { walletId: '1', signature: 'signed', psbt: 'signed' }
    return { code: 0, data }
  } })
  const dependencies = {
    '@/utils/wasmError': loadModule('../../utils/wasmError.ts'),
    radash: { tryit }, '@/lib/walletSession': session,
    '@/utils/pwaVersionPolicy': { beginVersionDispatch: () => () => {} },
    '@/utils/walletAwaitTrace': { beginWalletAwaitTrace: () => () => {} },
    '@/utils/wasmRuntimeDiagnostics': { noteWasmOperation: () => {} },
  }
  const walletManager = loadModule('../../utils/sat20.ts', dependencies, { sat20wallet_wasm: wasm })
  const stp = loadModule('../../utils/stp.ts', dependencies, { sat20wallet_wasm: wasm })
  const messageTypes = loadModule('../../types/message.ts')
  const typeEnums = loadModule('../../types/index.ts')
  const approve = loadModule('../../store/approve.ts', {
    vue, '@/types/message': messageTypes, '@/types': typeEnums,
    '@/lib/approval-queue': { BoundedApprovalQueue }, '@/lib/identity-boundary': identity,
    '@/lib/walletSession': session, '@/lib/walletStorage': { walletStorage },
  }).useApproveStore()
  const resets = []
  const networkReload = loadModule('../../lib/network-reload.ts', {
    '@/types': typeEnums, './authorized-origins': grants, './identity-boundary': identity, './walletSession': session,
    './walletStorage': { walletStorage }, './storage-adapter': { boundWalletNetwork: () => state.network },
    './wallet-reset': { reloadForWalletReset: network => resets.push(network) }, '@/utils/sat20': walletManager,
    '@/utils/networkMode': { isRegtestBuild: false },
  }, { window: { location: { reload() {} } } })
  const store = loadModule('../../store/wallet.ts', {
    pinia: { defineStore: (_name, factory) => factory }, vue,
    '@/lib/walletStorage': { walletStorage }, '@/types': typeEnums,
    '@/lib/wallet-upgrade-038': { finishWallet038: async () => {}, upgradeWallet038Password: async () => false },
    '@/utils/sat20': walletManager, '@/utils/stp': stp,
    './channel': { useChannelStore: () => ({ invalidateCurrentChannel() {}, getCurrentChannel: async () => {} }) },
    '@/lib/utils': { sendNetworkChangedEvent() {}, sendAccountsChangedEvent() {} },
    '@/config/wasm': { getConfig: (_env, network) => ({ network }) }, '@/lib/accountSwitchChannel': { awaitAccountChannelRefresh: (fn) => fn() },
    '@/lib/walletSession': session, '@/lib/identity-boundary': identity, '@/lib/authorized-origins': grants,
    '@/lib/network-reload': networkReload,
    '@/lib/walletPasswordPrompt': passwordPrompt,
    '@/utils/networkMode': { isRegtestBuild: false },
    '@/utils/accountManagement': { __esModule: true, default: {
      status: async () => ({ active: true, account_id: 'root-account' }),
    } },
  }, globals).useWalletStore()
  return { store, session, identity, grants, dappEvents, approve, calls, handlers, state, passwordPrompt, networkReload, resets,
    wallet: walletManager.default, stp: stp.default }
}

test('UI lock keeps the runtime, clears credentials/grants and rejects approvals', async () => {
  const h = walletSessionFixture()
  const scope = await h.grants.getCurrentDappScope()
  const grant = { ...scope, origin: 'https://app.example', createdAt: Date.now(),
    expiresAt: Date.now() + 60_000, capabilities: ['accounts:read'], sessionOnly: true }
  await h.grants.createDappGrant(grant)
  const pending = h.approve.showApprove({ action: 'signMessage', metadata: { origin: grant.origin } })
  const cancelled = assert.rejects(pending, /pending approvals were cancelled/)
  await h.store.lockWallet()
  await cancelled
  assert.equal(h.session.isWalletRuntimeUnlocked(), true)
  assert.equal(h.session.isWalletSessionUnlocked(), false)
  assert.equal(h.state.locked, true)
  assert.equal(h.approve.queueSize.value, 0)
  assert.equal(h.approve.isVisible.value, false)
  await assert.rejects(h.grants.getMatchingDappGrant(grant.origin, scope, 'accounts:read'),
    error => error.code === 'WALLET_IDENTITY_UNAVAILABLE')
  assert.throws(() => h.identity.assertWalletIdentityReady(scope.identityGeneration))
  await assert.rejects(h.approve.showApprove({ action: 'signMessage' }), /must be unlocked/)
  assert.deepEqual(h.calls, [['clearSettingsUTXORelease']], 'UI lock only clears the Settings release challenge')
  const [error] = await h.store.unlockWallet('wrong-password')
  assert.match(error.message, /password is incorrect/)
  assert.equal(h.state.locked, true)
  assert.equal(h.session.isWalletSessionUnlocked(), false)
  assert.deepEqual(h.calls, [['clearSettingsUTXORelease'], ['unlockWallet', 'wrong-password']])
  assert.ifError((await h.store.unlockWallet('correct-password'))[0])
  assert.equal(await h.grants.getMatchingDappGrant(grant.origin, scope, 'accounts:read'), null)
  assert.equal((await h.grants.snapshotCurrentDappGrantTargets(scope.identityGeneration)).length, 0)
})

test('100 UI lock/unlock cycles only re-authenticate the existing runtime', async () => {
  const h = walletSessionFixture()
  for (let i = 0; i < 100; i++) {
    const oldGeneration = h.identity.assertWalletIdentityReady()
    await h.store.lockWallet()
    const [error, result] = await h.store.unlockWallet('correct-password')
    assert.equal(error, undefined)
    assert.equal(result.walletId, '1')
    assert.equal(h.session.isWalletRuntimeUnlocked(), true)
    assert.equal(h.session.isWalletSessionUnlocked(), true)
    assert.equal(h.state.locked, false)
    assert.ok(h.identity.assertWalletIdentityReady() > oldGeneration)
    assert.throws(() => h.identity.assertWalletIdentityReady(oldGeneration), /generation changed/)
    assert.deepEqual(h.calls.slice(i * 3), [
      ['clearSettingsUTXORelease'], ['unlockWallet', 'correct-password'], ['getWalletCatalog'],
    ])
  }
})

test('locked PWA facades refuse signing, export and channel mutation but allow explicit release', async () => {
  const h = walletSessionFixture()
  await h.store.lockWallet()
  for (const [facade, method, args] of [
    [h.wallet, 'signMessage', ['message']], [h.wallet, 'signData', ['data']],
    [h.wallet, 'signPsbt', ['aabb', false]], [h.wallet, 'signPsbt_SatsNet', ['aabb', false]],
    [h.wallet, 'signPsbts', [['aabb']]], [h.wallet, 'getMnemonice', ['1', 'correct-password']],
    [h.wallet, 'sendAssets', ['address', 'asset', '1', '1']],
    [h.stp, 'commitmentExport', ['channel']], [h.stp, 'sweepBuild', ['channel']],
    [h.stp, 'openChannel', ['1', '1']],
  ]) {
    const [error, result] = await facade[method](...args)
    assert.match(error.message, /must be unlocked/, method)
    assert.equal(result, undefined)
  }
  assert.deepEqual(h.calls, [['clearSettingsUTXORelease']])
  assert.equal((await h.wallet.release())[0], undefined)
  assert.deepEqual(h.calls, [['clearSettingsUTXORelease'], ['release']])
})

test('lock rejects a signature result after immediate SDK dispatch', async () => {
  const h = walletSessionFixture()
  let resume
  h.handlers.signMessage = () => new Promise(resolve => { resume = resolve })
  const pending = h.wallet.signMessage('message')
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(h.calls.filter(([name]) => name === 'signMessage').length, 1)
  await h.store.lockWallet()
  resume({ code: 0, data: { signature: 'stale' } })
  const [error, result] = await pending
  assert.match(error.message, /session changed/)
  assert.equal(result, undefined)
  assert.equal(h.calls.filter(([name]) => name === 'signMessage').length, 1)
})

test('lock invalidates in-flight signatures and unlock responses even after re-unlock', async () => {
  for (const method of ['signMessage', 'unlockWallet']) {
    const h = walletSessionFixture()
    let resume
    h.handlers[method] = () => new Promise(resolve => { resume = resolve })
    const pending = method === 'unlockWallet'
      ? h.store.unlockWallet('correct-password') : h.wallet.signMessage('message')
    await new Promise(resolve => setImmediate(resolve))
    await h.store.lockWallet()
    delete h.handlers[method]
    assert.equal((await h.store.unlockWallet('correct-password'))[0], undefined)
    resume({ code: 0, data: { walletId: '1', signature: 'stale' } })
    const [error, result] = await pending
    assert.match(error.message, /session changed/)
    assert.equal(result, undefined)
    assert.equal(h.state.locked, false)
  }
})

test('cold unlock reconciles SDK identity and already-unlocked errors are not authorization', async () => {
  const h = walletSessionFixture()
  await h.store.lockWallet()
  h.session.setWalletRuntimeUnlocked(false)
  assert.equal((await h.store.unlockWallet('correct-password'))[0], undefined)
  assert.equal(h.state.locked, false)
  h.identity.assertWalletIdentityReady()
  assert.deepEqual(h.calls, [
    ['clearSettingsUTXORelease'], ['unlockWallet', 'correct-password'], ['getWalletCatalog'],
  ])
  assert.equal(h.state.address, 'address')
  assert.equal(h.state.pubkey, 'pubkey')
  assert.equal(h.state.walletId, '1')
  assert.equal(h.state.accountIndex, 0)
  assert.equal(h.state.rootAccountId, 'root-account')
  assert.equal(h.calls.some(([name]) => ['switchAccount', 'switchWallet', 'init', 'release'].includes(name)), false)
  for (const handler of [
    () => ({ code: -1, msg: 'wallet has been unlocked' }),
    () => { throw new Error('wallet has been unlocked') },
  ]) {
    h.handlers.unlockWallet = handler
    const [error, result] = await h.wallet.unlockWallet('wrong-password')
    assert.match(error.message, /wallet has been unlocked/)
    assert.equal(result, undefined)
  }
  assert.doesNotMatch(wrapperSource, /_isAlreadyUnlocked|async lockWallet/)
})

test('lock while an unlock is reading the SDK catalog cannot reopen the UI', async () => {
  const h = walletSessionFixture()
  await h.store.lockWallet()
  let resume
  h.handlers.getWalletCatalog = () => new Promise(resolve => { resume = resolve })
  const pending = h.store.unlockWallet('correct-password')
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(typeof resume, 'function')
  await h.store.lockWallet()
  resume({ code: 0, data: { wallets: h.state.wallets, current_wallet_id: '1',
    current_account_index: 0, root_account_id: 'root-account' } })
  const [error, result] = await pending
  assert.match(error.message, /session changed/)
  assert.equal(result, undefined)
  assert.equal(h.state.locked, true)
  assert.equal(h.session.isWalletSessionUnlocked(), false)
})

test('PWA network switching recreates the manager', () => {
	assert.doesNotMatch(storeSource, /walletManager\.switchChain\s*\(/)
	const setNetworkBody = storeSource.match(/const setNetwork = async \(value: Network\) => \{([\s\S]*?)\n  const setChain/)?.[1] || ''
	const release = setNetworkBody.indexOf('walletManager.release()')
	const init = setNetworkBody.indexOf('walletManager.init(targetConfig, logLevel)')
	assert.ok(release >= 0, 'setNetwork must release the old manager')
	assert.ok(init > release, 'setNetwork must initialize the target manager after release')
})

test('wallet password copy matches the approved six-character minimum', () => {
	assert.match(validationSource, /passwordSchema\s*=\s*z\.string\(\)\s*\.min\(6,/)
	assert.equal(englishLocale.create.passwordDescription, 'Password must be at least 6 characters')
	assert.equal(chineseLocale.create.passwordDescription, '密码必须至少包含 6 个字符')
})

function passwordDialogFixture(h) {
  const source = readFileSync(new URL('../../components/common/WalletPasswordDialog.vue', import.meta.url), 'utf8')
    .split('<script setup lang="ts">')[1].split('</script>')[0]
  const cleanup = []
  const route = vue.reactive({ fullPath: '/wallet' })
  const styleValues = new Map()
  const bodyStyle = {
    pointerEvents: '', overflow: '',
    getPropertyValue: (name) => styleValues.get(name) || '',
    setProperty: (name, value) => styleValues.set(name, value),
    removeProperty(name) {
      if (name === 'pointer-events') this.pointerEvents = ''
      else if (name === 'overflow') this.overflow = ''
      else styleValues.delete(name)
    },
  }
  let activeOverlay = false
  const dialog = loadSource(`${source}\nexport { open, busy, error, passwordInput, confirm, finish }`, {
    vue: { ...vue, onBeforeUnmount: (fn) => cleanup.push(fn) },
    'vue-router': { useRoute: () => route }, 'vue-i18n': { useI18n: () => ({ t: (key) => key }) },
    '@/lib/walletPasswordPrompt': h.passwordPrompt, '@/lib/identity-boundary': h.identity,
    '@/lib/credential-rate-limit': loadModule('../../lib/credential-rate-limit.ts'),
    '@/utils/sat20': { __esModule: true, default: h.wallet },
  }, { document: { body: { style: bodyStyle }, querySelector: () => activeOverlay ? {} : null } })
  dialog.passwordInput.value = { value: '' }
  return { ...dialog, route, bodyStyle, setActiveOverlay: (value) => { activeOverlay = value },
    dispose: () => cleanup.forEach(fn => fn()) }
}

test('session authorization starts locked and never retains a password', async () => {
  const identity = loadModule('../../lib/identity-boundary.ts')
  const session = loadModule('../../lib/walletSession.ts', { './identity-boundary': identity })
  assert.equal(session.isWalletSessionUnlocked(), false)
  assert.equal(session.isWalletRuntimeUnlocked(), false)
  assert.throws(() => session.walletRequestSessionGuard('signMessage'), /must be unlocked/)
  assert.ok(Object.keys(session).every(key => !/password/i.test(key)))
  const router = readFileSync(new URL('../../router/index.ts', import.meta.url), 'utf8')
  assert.match(router, /!isWalletSessionUnlocked\(\).*\|\| !isWalletRuntimeUnlocked\(\)/)
  assert.doesNotMatch(router, /unlockWallet\(|SessionPassword/)
})

test('password dialog verifies once, clears input, and asks again for the next operation', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  try {
    for (let i = 0; i < 2; i++) {
      let executed = false
      const result = h.passwordPrompt.withWalletPassword(async password => {
        assert.equal(password, 'correct-password')
        executed = true
        return 'done'
      })
      assert.equal(dialog.open.value, true)
      dialog.passwordInput.value.value = 'wrong-password'
      await dialog.confirm()
      assert.equal(dialog.passwordInput.value.value, '')
      assert.equal(dialog.open.value, true)
      assert.equal(executed, false)
      dialog.passwordInput.value.value = 'correct-password'
      await dialog.confirm()
      assert.equal(await result, 'done')
      assert.equal(dialog.passwordInput.value.value, '')
      assert.equal(dialog.open.value, false)
    }
    assert.deepEqual(h.calls.map(([name]) => name), Array(4).fill('unlockWallet'))
  } finally { dialog.dispose() }
})

test('password dialog releases a stale Radix body lock after close without disturbing another overlay', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  try {
    const cancelled = h.passwordPrompt.withWalletPassword(async () => 'unexpected')
    dialog.bodyStyle.pointerEvents = 'none'
    dialog.bodyStyle.overflow = 'hidden'
    dialog.bodyStyle.setProperty('--scrollbar-width', '15px')
    dialog.finish()
    assert.equal(await cancelled, undefined)
    assert.equal(dialog.bodyStyle.pointerEvents, '')
    assert.equal(dialog.bodyStyle.overflow, '')
    assert.equal(dialog.bodyStyle.getPropertyValue('--scrollbar-width'), '')
    // Simulate the late Radix dismissable-layer cleanup restoring the stale
    // values it captured before the scroll-lock cleanup ran.
    dialog.bodyStyle.pointerEvents = 'none'
    dialog.bodyStyle.overflow = 'hidden'
    await new Promise(resolve => setTimeout(resolve, 350))
    assert.equal(dialog.bodyStyle.pointerEvents, '')
    assert.equal(dialog.bodyStyle.overflow, '')

    const guarded = h.passwordPrompt.withWalletPassword(async () => 'unexpected')
    dialog.bodyStyle.pointerEvents = 'none'
    dialog.bodyStyle.overflow = 'hidden'
    dialog.setActiveOverlay(true)
    dialog.finish()
    assert.equal(await guarded, undefined)
    await new Promise(resolve => setTimeout(resolve, 350))
    assert.equal(dialog.bodyStyle.pointerEvents, 'none')
    assert.equal(dialog.bodyStyle.overflow, 'hidden')
  } finally { dialog.dispose() }
})

test('cancel, navigation, UI lock and unmount discard the prompt without executing', async () => {
  for (const stop of ['cancel', 'navigation', 'lock', 'unmount']) {
    const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
    let calls = 0
    const result = h.passwordPrompt.withWalletPassword(async () => { calls++ })
    dialog.passwordInput.value.value = 'not retained'
    if (stop === 'cancel') dialog.finish()
    if (stop === 'navigation') { dialog.route.fullPath = '/wallet/settings'; await vue.nextTick() }
    if (stop === 'lock') await h.store.lockWallet()
    if (stop === 'unmount') dialog.dispose()
    assert.equal(await result, undefined)
    assert.equal(calls, 0)
    assert.equal(dialog.passwordInput.value.value, '')
    dialog.dispose()
  }
})

test('a successful password response after lock cannot run the waiting operation', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  let resume, calls = 0
  h.handlers.unlockWallet = () => new Promise(resolve => { resume = resolve })
  const result = h.passwordPrompt.withWalletPassword(async () => { calls++ })
  dialog.passwordInput.value.value = 'correct-password'
  const checking = dialog.confirm()
  await new Promise(resolve => setImmediate(resolve))
  await h.store.lockWallet()
  resume({ code: 0, data: { walletId: '1' } })
  await checking
  assert.equal(await result, undefined)
  assert.equal(calls, 0)
  assert.equal(h.session.isWalletSessionUnlocked(), false)
  dialog.dispose()
})

test('network cancellation leaves the manager intact; switching and rollback share only an operation-local password', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  assert.equal(vue.isProxy(h.store.wallets.value), true)
  const canceled = h.store.setNetwork('mainnet')
  dialog.finish()
  assert.equal(await canceled, false)
  assert.equal(h.calls.length, 0)
  for (const fail of [true, false]) {
    h.calls.length = 0
    h.handlers.init = config => config.network === 'mainnet' && fail
      ? { code: -1, msg: 'target init failed' } : { code: 0 }
    const changed = h.store.setNetwork('mainnet')
    const outcome = fail ? assert.rejects(changed, /target init failed/) : changed
    dialog.passwordInput.value.value = 'correct-password'
    await dialog.confirm()
    await outcome
    const names = h.calls.map(([name]) => name)
    assert.equal(names[0], 'unlockWallet', 'verify before releasing the existing manager')
    assert.ok(names.includes('release'))
	if (!fail) assert.ok(names.includes('recoverAccountManagementFromCurrentWallet'))
    assert.ok(h.calls.filter(([name]) => name === 'switchWallet').every(call => call[2] === ''))
    assert.equal(h.state.network, fail ? 'testnet' : 'mainnet')
	assert.equal(h.state.rootAccountId, 'root-account')
    assert.equal(h.state.walletId, '1')
    assert.equal(h.state.accountIndex, 0)
    assert.equal(h.session.isWalletSessionUnlocked(), true)
  }
  dialog.dispose()
})

test('pending target account discovery does not roll back an otherwise valid network switch', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  h.handlers.recoverAccountManagementFromCurrentWallet = () => ({
    code: 0,
    data: { status: 'pending', code: 'ACCOUNT_ROOT_DISCOVERY_PENDING', accountId: 'root-account' },
  })
  const changed = h.store.setNetwork('mainnet')
  dialog.passwordInput.value.value = 'correct-password'
  await dialog.confirm()
  assert.equal(await changed, true)
  assert.equal(h.state.network, 'mainnet')
  assert.equal(h.state.accountRecovery.status, 'pending')
  assert.equal(h.calls.filter(([name]) => name === 'recoverAccountManagementFromCurrentWallet').length, 1)
  dialog.dispose()
})

test('network topology mismatch rolls back the manager before publishing target state', async () => {
  const h = walletSessionFixture(), dialog = passwordDialogFixture(h)
  const before = structuredClone(h.state)
  let activeNetwork = 'testnet'
  h.handlers.init = config => {
    activeNetwork = config.network
    return { code: 0 }
  }
  h.handlers.getWalletCatalog = () => ({ code: 0, data: { wallets: [{
    id: '1', name: 'Wallet 1', fingerprint: 'wallet-fingerprint', accounts: activeNetwork === 'mainnet' ? [
      { index: 0, name: 'Account 1', did: '', address: 'address', pub_key: 'pubkey', account_id: 'root-account' },
      { index: 1, name: 'Account 2', did: '', address: 'address-1', pub_key: 'pubkey-1', account_id: 'sub-account' },
    ] : [
      { index: 0, name: 'Account 1', did: '', address: 'address', pub_key: 'pubkey', account_id: 'root-account' },
    ],
  }] } })
  const changed = h.store.setNetwork('mainnet')
  const rejected = assert.rejects(changed, /Wallet topology changed/)
  dialog.passwordInput.value.value = 'correct-password'
  await dialog.confirm()
  await rejected
  assert.deepEqual(h.state, before)
  const initializedNetworks = h.calls
    .filter(([name]) => name === 'init')
    .map(([, config]) => config.network)
  assert.deepEqual(initializedNetworks, ['mainnet', 'testnet'])
  dialog.dispose()
})

test('ordinary wallet/account switching and signing do not request a password', async () => {
  const h = walletSessionFixture()
  h.passwordPrompt.registerWalletPasswordPrompt(() => { throw new Error('unexpected password prompt') })
  h.store.wallets.value = [{ id: '2', accounts: [{ index: 1 }] }]
  await h.store.switchWallet('2')
  await h.store.switchToAccount(0)
  assert.equal((await h.wallet.signMessage('message'))[0], undefined)
  assert.ok(h.calls.filter(([name]) => name === 'switchWallet').every(call => call[2] === ''))
})


test('network reload persists only the target, notifies the old DApp, and preserves the session on write failure', async () => {
  for (const fail of [true, false]) {
    const h = walletSessionFixture()
    const writes = []
    h.handlers.writePreference = async (key, value) => {
      writes.push([key, value])
      if (fail) throw new Error('storage write failed')
    }
    const scope = await h.grants.getCurrentDappScope()
    const origin = 'https://app.example'
    await h.grants.createDappGrant({ ...scope, origin, createdAt: Date.now(),
      expiresAt: Date.now() + 60_000, capabilities: ['accounts:read'], sessionOnly: true })
    const disconnects = []
    const notified = new Promise(resolve => {
      h.dappEvents.registerReadyDappIdentitySink(origin, event => { disconnects.push(event.reason); resolve() })
    })
    const result = h.store.prepareNetworkReload('mainnet')
    if (fail) {
      await assert.rejects(result, /storage write failed/)
      assert.equal(h.state.network, 'testnet')
      assert.equal(h.session.isWalletSessionUnlocked(), true)
      assert.equal(h.store.isSwitchingNetwork.value, false)
      assert.equal(h.calls.length, 0)
      assert.deepEqual(disconnects, [])
    } else {
      assert.equal(await result, true)
      await notified
      assert.deepEqual(disconnects, ['wallet_scope_changed'])
      assert.equal(h.state.network, 'testnet', 'the outgoing page retains its old identity')
      assert.equal(h.state.locked, true)
      assert.equal(h.session.isWalletSessionUnlocked(), false)
      assert.deepEqual(h.calls, [['clearSettingsUTXORelease'], ['release']])
    }
    assert.deepEqual(writes, [['network', 'mainnet']])
  }
})

test('local reset allows only release and requires an actual shutdown receipt', async () => {
  for (const response of [undefined, { code: 0 }]) {
    const h = walletSessionFixture()
    h.state.locked = true
    h.session.setWalletSessionUnlocked(false)
    h.handlers.release = () => response

    const resetting = h.networkReload.beginLocalWalletReset('testnet')
    const completed = response ? resetting : assert.rejects(resetting, /shutdown was not acknowledged/)
    assert.equal((await h.wallet.start())[0]?.message, 'Wallet reset is in progress')
    assert.equal((await h.wallet.unlockWallet('fixture'))[0]?.message, 'Wallet reset is in progress')
    assert.deepEqual(h.calls, [['release']])
    assert.equal(await h.networkReload.selectWalletNetwork('mainnet'), false)
    await completed
    assert.deepEqual(h.resets, response ? ['testnet'] : [])
  }
})

test('a blocked local reset waits for the original requests in order', async () => {
  const types = loadModule('../../types/index.ts')
  const storage = loadModule('../../lib/storage-adapter.ts', {
    '@/types': types, '@/utils/networkMode': { isRegtestBuild: false }, './walletSession': {},
  })
  const requests = [], progress = []
  const { deleteWalletScope } = loadModule('../../lib/wallet-reset.ts', {
    '@/types': types, './storage-adapter': storage,
  }, { indexedDB: { deleteDatabase(name) {
    const request = { name }
    requests.push(request)
    return request
  } } })
  let settled = false
  const deletion = deleteWalletScope('testnet', blocked => progress.push(blocked)).then(result => {
    settled = true
    return result
  })
  requests[0].onblocked()
  await Promise.resolve()
  assert.equal(requests.length, 1)
  assert.equal(settled, false)
  requests[0].onsuccess()
  await Promise.resolve()
  assert.equal(requests.length, 2)
  requests[1].onblocked()
  await Promise.resolve()
  assert.equal(settled, false)
  assert.deepEqual(requests.map(({ name }) => name), [
    'sat20-wallet-pwa-auth-v1-testnet4', 'sat20-wallet-pwa-v1-testnet4',
  ])
  requests[1].onsuccess()
  assert.equal(await deletion, 'deleted')
  assert.deepEqual(progress, [false, true, false, true])

  const failed = deleteWalletScope('testnet', () => {})
  requests[2].onerror()
  assert.equal(await failed, 'failed')
  assert.equal(requests.length, 3, 'an error does not start the wallet deletion')
})

test('regtest runtime fields never open a preferences transaction', async () => {
  const types = loadModule('../../types/index.ts')
  let value = JSON.stringify({ version: 1, revision: 1, state: { network: types.Network.TESTNET } })
  let transactions = 0
  const { walletStorage } = loadModule('../../lib/walletStorage.ts', {
    '@/types': types,
    '@/utils/networkMode': { isRegtestBuild: true, defaultWalletEnv: 'dev', defaultWalletNetwork: types.Network.REGTEST },
    './storage-adapter': { Storage: {
      get: async () => ({ value }),
      update: async ({ update }) => { transactions++; return value = update(value) },
    } },
  })
  await walletStorage.initializeState()
  walletStorage.setRuntimeLocked(false)
  await walletStorage.batchUpdate({ hasWallet: true, walletId: '1' })
  assert.equal(transactions, 0)
  assert.equal(walletStorage.getValue('locked'), false)
  assert.equal(walletStorage.getValue('network'), types.Network.REGTEST)
  await walletStorage.setValue('language', 'zh')
  assert.equal(transactions, 1)
  assert.equal(JSON.parse(value).state.network, types.Network.TESTNET)
  assert.equal(walletStorage.getValue('network'), types.Network.REGTEST)
})

test('persistent storage is requested once, never rechecked after admission, and denial is not remembered', async () => {
  const values = new Map()
  let requests = 0, checks = 0
  const globals = {
    localStorage: { getItem: k => values.get(k), setItem: (k, v) => values.set(k, v) },
    navigator: { storage: { persisted: async () => { checks++; return false },
      persist: async () => ++requests > 1 } },
  }
  const openWallet = () => loadModule('../../lib/walletPersistence.ts', {}, globals).checkWalletPersistence
  const first = openWallet()
  assert.equal(await first(), 'denied')
  assert.equal(await first(), 'denied')
  const retry = openWallet()
  assert.equal(await retry(), 'granted')
  assert.equal(await openWallet()(), 'granted')
  assert.equal(requests, 2)
  assert.equal(checks, 2)
})

test('wallet falls back only when its writable IndexedDB probe succeeds', async () => {
  for (const [storage, writable, expected, probeCount] of [
    [{ persisted: async () => true, persist: async () => { throw new Error('already granted') } }, true, 'granted', 0],
    [{ persist: async () => false }, true, 'best-effort', 1],
    [undefined, true, 'best-effort', 1],
    [{ persist: async () => { throw new Error('permission request failed') } }, true, 'best-effort', 1],
    [{ persist: async () => false }, false, 'unavailable', 1],
    [undefined, false, 'unavailable', 1],
  ]) {
    const values = new Map()
    const { checkWalletStorage } = loadModule('../../lib/walletPersistence.ts', {}, {
      navigator: { storage },
      localStorage: { getItem: k => values.get(k), setItem: (k, v) => values.set(k, v) },
    })
    let calls = 0
    assert.equal(await checkWalletStorage(async () => {
      calls++
      if (!writable) throw new Error('database write failed')
    }), expected)
    assert.equal(calls, probeCount)
    assert.equal(values.size, expected === 'granted' ? 1 : 0)
  }
})

test('asset cache stores only statistics and skips an unchanged summary', async () => {
  const assetContext = loadModule('../../lib/assetContext.ts')
  let stored, writes = 0
  const cache = loadModule('../../lib/assetSnapshotStorage.ts', {
    './assetContext': assetContext,
    './storage-adapter': { Storage: {
      get: async () => ({ value: stored }),
      set: async ({ value }) => { stored = value; writes++ },
    } },
  })
  const context = { env: 'dev', network: 'regtest', chain: 'btc', address: 'address', walletId: '1', accountIndex: 0 }
  const snapshot = cache.buildAssetSnapshotFromAssets([{ Utxos: ['point'], Amount: 5 }], [{ protocol: '', utxos: ['point'], amount: 5 }], 5)
  await cache.saveAssetSnapshot(context, snapshot)
  await cache.saveAssetSnapshot(context, { ...snapshot, updatedAt: snapshot.updatedAt + 1 })
  assert.equal(writes, 1)
  assert.doesNotMatch(stored, /utxos|point/i)
  assert.equal((await cache.loadAssetSnapshot(context)).plainList[0].amount, 5)
})


test('network preference for reload is durable without publishing an in-page identity change', async () => {
  const types = loadModule('../../types/index.ts')
  let value = JSON.stringify({ version: 1, revision: 1, state: { network: types.Network.TESTNET, language: 'zh' } })
  const open = () => loadModule('../../lib/walletStorage.ts', {
    '@/types': types,
    '@/utils/networkMode': { isRegtestBuild: false, defaultWalletEnv: 'prd', defaultWalletNetwork: types.Network.MAINNET },
    './storage-adapter': { Storage: {
      get: async () => ({ value }),
      update: async ({ update }) => { value = update(value); return value },
    } },
  }).walletStorage
  const oldPage = open()
  await oldPage.initializeState()
  const changes = []
  oldPage.subscribe(key => changes.push(key))
  await oldPage.persistNetworkForReload(types.Network.MAINNET)
  assert.equal(oldPage.getValue('network'), types.Network.TESTNET)
  assert.deepEqual(changes, [])
  assert.equal(JSON.parse(value).state.locked, undefined)
  const nextPage = open()
  await nextPage.initializeState()
  assert.equal(nextPage.getValue('network'), types.Network.MAINNET)
  assert.equal(nextPage.getValue('language'), 'zh')
})


test('asset snapshots skip superseded writes per key and continue after a failure', async () => {
  const assetContext = loadModule('../../lib/assetContext.ts')
  const stored = new Map()
  const attempts = []
  let releaseWrite, startWrite, failWrite, startFailure
  const started = new Promise(resolve => { startWrite = resolve })
  const failureStarted = new Promise(resolve => { startFailure = resolve })
  const cache = loadModule('../../lib/assetSnapshotStorage.ts', {
    './assetContext': assetContext,
    './storage-adapter': { Storage: {
      get: async ({ key }) => ({ value: stored.get(key) }),
      set: async ({ key, value }) => {
        const amount = JSON.parse(value).totalSats
        attempts.push(amount)
        if (amount === 20) {
          await new Promise(resolve => { releaseWrite = resolve; startWrite() })
        }
        if (amount === 30) {
          await new Promise(resolve => { failWrite = resolve; startFailure() })
          throw new Error('snapshot write failed')
        }
        stored.set(key, value)
      },
    } },
  })
  const context = { env: 'dev', network: 'regtest', chain: 'btc', address: 'address', walletId: '1', accountIndex: 0 }
  const otherAccount = { ...context, accountIndex: 1 }
  const save = (amount, scope = context) =>
    cache.saveAssetSnapshot(scope, cache.buildAssetSnapshotFromAssets([], [], amount))

  await save(10)
  const delayed = save(20)
  await started
  const superseded = save(25)
  const latest = save(10)
  const duplicate = save(10)
  await save(7, otherAccount)
  assert.deepEqual(attempts, [10, 20, 7])
  releaseWrite()
  await Promise.all([delayed, superseded, latest, duplicate])
  assert.deepEqual(attempts, [10, 20, 7, 10])
  assert.equal(cache.peekAssetSnapshot(context).totalSats, 10)
  assert.equal((await cache.loadAssetSnapshot(context)).totalSats, 10)

  const failed = save(30)
  await failureStarted
  const queued = save(40)
  failWrite()
  await Promise.all([failed, queued])
  assert.deepEqual(attempts, [10, 20, 7, 10, 30, 40])
  assert.equal((await cache.loadAssetSnapshot(context)).totalSats, 40)
})

test('account views share reads, follow intervening events, and reuse retry responses', async () => {
  const callbacks = new Map()
  const window = {
    addEventListener: (name, callback) => callbacks.set(name, callback),
    removeEventListener: name => callbacks.delete(name),
  }
  const document = { visibilityState: 'visible', ...window }
  const wallet = vue.reactive({hasWallet: true, walletId: '1', network: 'testnet', accountIndex: 0})
  const pending = []
  const view = (state, extra = {}) => ({state, backup_risk: 'unconfirmed', ...extra})
  let retries = 0
  const failures = []
  const accountSDK = {
    getAccountView: () => new Promise((resolve, reject) => { pending.push(resolve); failures.push(reject) }),
    refreshAccount: async () => { retries++; return view('syncing') },
  }
  const { useAccountManagementStore } = loadModule('../../store/accountManagement.ts', {
    vue,
    pinia: {defineStore: (_, setup) => setup},
    '@/utils/accountManagement': accountSDK,
    './wallet': {useWalletStore: () => wallet},
  }, {window, document})
  const store = useAccountManagementStore()
  store.start()
  const combined = Promise.all([store.refresh(), store.refresh()])
  await Promise.resolve()
  assert.equal(pending.length, 1)
  callbacks.get('visibilitychange')()
  callbacks.get('sat20:account-status-updated')()
  callbacks.get('sat20:account-status-updated')()
  pending[0](view('old'))
  await new Promise(resolve => setImmediate(resolve))
  assert.equal(pending.length, 2)
  assert.equal(store.status.value, null)
  pending[1](view('ready'))
  await combined
  await store.retryNow()
  assert.equal(retries, 1)
  assert.equal(store.status.value.state, 'syncing')
  assert.equal(pending.length, 2, 'retry already returned a complete view')
  const old = store.refresh()
  await Promise.resolve()
  wallet.accountIndex = 1
  await vue.nextTick()
  assert.equal(pending.length, 4)
  pending[2](view('old account'))
  await old
  assert.notEqual(store.status.value?.state, 'old account')
  pending[3](view('ready'))
  await store.refresh()
  document.visibilityState = 'hidden'
  callbacks.get('visibilitychange')()
  document.visibilityState = 'visible'
  callbacks.get('visibilitychange')()
  await Promise.resolve()
  assert.equal(pending.length, 4, 'unchanged view is reused on return')

  document.visibilityState = 'hidden'
  callbacks.get('visibilitychange')()
  callbacks.get('sat20:account-status-updated')()
  callbacks.get('sat20:account-status-updated')()
  await Promise.resolve()
  assert.equal(pending.length, 4, 'background events only mark the view dirty')
  document.visibilityState = 'visible'
  callbacks.get('visibilitychange')()
  await Promise.resolve()
  assert.equal(pending.length, 5, 'one read catches up with both updates')
  pending[4](view('updated while hidden'))
  await store.refresh()
  assert.equal(store.status.value.state, 'updated while hidden')

  callbacks.get('sat20:account-status-updated')()
  const failedRead = store.refresh()
  await Promise.resolve()
  failures[5](new Error('status read failed'))
  await failedRead
  assert.equal(store.statusReadFailed.value, true)
  callbacks.get('visibilitychange')()
  await Promise.resolve()
  assert.equal(pending.length, 7, 'returning to the foreground retries a failed read')
  pending[6](view('recovered'))
  await store.refresh()
  assert.equal(store.status.value.state, 'recovered')
  store.stop()
})

test('wallet catalog emits an account status update only when its content changes', async () => {
  const events = []
  const h = walletSessionFixture({
    window: { dispatchEvent: event => events.push(event.type) },
    CustomEvent: class { constructor(type) { this.type = type } },
  })
  await h.store.syncWalletCatalog()
  assert.deepEqual(events, ['sat20:account-status-updated'])
  events.length = 0
  const updates = []
  h.handlers.writePreference = (key) => updates.push(key)
  await h.store.syncWalletCatalog()
  assert.deepEqual(events, [])
  assert.deepEqual(updates, [], 'an unchanged catalog need not be cloned or republished')
  h.handlers.getWalletCatalog = async () => ({ code: 0, data: {
    current_wallet_id: '1', current_account_index: 0, root_account_id: 'root-account',
    wallets: [{ id: '1', name: 'Renamed', fingerprint: 'wallet-fingerprint', accounts: [{
      index: 0, name: 'Account 1', did: '', address: 'address', pub_key: 'pubkey', account_id: 'root-account',
    }] }],
  } })
  await h.store.syncWalletCatalog()
  assert.deepEqual(events, ['sat20:account-status-updated'])
})

test('background catalog yields a stale bridge response without publishing it', async () => {
  const h = walletSessionFixture()
  let resume
  h.handlers.getWalletCatalog = () => new Promise(resolve => { resume = resolve })
  const result = h.store.syncManagedWalletCatalog()
  await new Promise(resolve => setImmediate(resolve))
  const generation = h.identity.beginWalletIdentityTransition()
  h.identity.completeWalletIdentityTransition(generation)
  resume({code: 0, data: {wallets: [], current_wallet_id: '2', current_account_index: 0, root_account_id: ''}})
  assert.equal(await result, false, 'the event may be retried for the new identity')
  assert.equal(h.state.walletId, '1')
  assert.equal(h.state.locked, false)
})

test('background catalog reconciles only catalog events and does not drop a raced identity switch', async () => {
  const source = readFileSync(new URL('../../entrypoints/popup/App.vue', import.meta.url), 'utf8')
  const body = source.slice(source.indexOf('const catalogRefreshPending'), source.indexOf('const getWalletStatus'))
  assert.match(source, /addEventListener\("sat20:wallet-catalog-updated", markManagedWalletCatalogChanged\)/)
  assert.match(source, /removeEventListener\("sat20:wallet-catalog-updated", markManagedWalletCatalogChanged\)/)
  assert.doesNotMatch(source, /addEventListener\("sat20:wallet-data-updated"/)
  const seen = []
  const pending = []
  const walletStore = vue.reactive({
    hasWallet: true, locked: true, isSwitchingWallet: false, isSwitchingAccount: false, isSwitchingNetwork: false,
    syncManagedWalletCatalog: () => new Promise(resolve => {
      seen.push('read')
      pending.push(resolve)
    }),
  })
  const scope = vue.effectScope()
  try {
    const { markManagedWalletCatalogChanged } = scope.run(() => loadSource(
      body + '\nexport {markManagedWalletCatalogChanged}', {}, {walletStore, ref: vue.ref, watch: vue.watch},
    ))
    markManagedWalletCatalogChanged()
    markManagedWalletCatalogChanged()
    await vue.nextTick()
    assert.deepEqual(seen, [], 'a locked session must not read the catalog')
    walletStore.locked = false
    await vue.nextTick()
    assert.deepEqual(seen, ['read'])
    walletStore.isSwitchingAccount = true
    pending[0](false)
    await new Promise(resolve => setImmediate(resolve))
    assert.deepEqual(seen, ['read'])
    walletStore.isSwitchingAccount = false
    await vue.nextTick()
    assert.deepEqual(seen, ['read', 'read'], 'reconcile a discarded read after the switch')
    pending[1](true)
    await vue.nextTick()
  } finally {
    scope.stop()
  }
})

test('confirming the paid storage plan reads account status only once', async () => {
  const source = readFileSync(new URL('../../entrypoints/popup/pages/wallet/settings/account-management/Index.vue', import.meta.url), 'utf8')
  const body = source.slice(source.indexOf('const runPaymentAction'), source.indexOf('const cancelStorage'))
  const calls = []
  const payment = {value: null}
  const storage = {value: null}
  const accountSDK = {confirmStorage: async option => {
    calls.push('confirm')
    return {option}
  }}
  const accountState = {refresh: async () => { calls.push('refresh') }}
  const {selectStorage, confirmPayment} = loadSource(
    'let paymentAction;\n' + body + '\nexport {selectStorage, confirmPayment}', {},
    {payment, storage, accountSDK, accountState, run: async callback => await callback()},
  )
  const option = {id: 'paid', payment: {}}
  selectStorage(option)
  assert.deepEqual(calls, [])
  await confirmPayment()
  assert.equal(storage.value.option, option)
  assert.deepEqual(calls, ['confirm', 'refresh'])
  await confirmPayment()
  assert.deepEqual(calls, ['confirm', 'refresh'])
})

test('channel inventory and review affordances are relayed from one SDK overview', async () => {
  const address = 'local-channel'
  const rgb = { Protocol: 'rgb11', Type: 'f', Ticker: 'sample@fa12' }
  const plain = { Protocol: '', Type: '', Ticker: '' }
  const aggregate = { Protocol: '', Type: '*', Ticker: '' }
  let active = true
  let overview = { address, state: 'active', canReviewExpand: true, addressAssets: [
    { Name: rgb, Amount: '12.03' },
    { Name: plain, Amount: '777' },
  ] }
  const { useChannelStore } = loadModule('../../store/channel.ts', {
    '@/utils/stp': { __esModule: true, default: {
      getCurrentChannel: async () => [undefined, active ? { json: JSON.stringify({ address, channelId: address, status: 16 }) } : null],
      getChannelOverview: async () => [undefined, overview],
    } },
    '@/utils/walletViews': {},
    pinia: { defineStore: (_name, setup) => setup },
    vue,
  })
  const channel = useChannelStore()
  const assets = () => JSON.parse(JSON.stringify(channel.addressAssets.value))
  await channel.refreshChannelFunding()
  assert.equal(channel.fundingError.value, '')
  assert.equal(channel.fundingView.value.canReviewExpand, true)
  assert.deepEqual(assets(), [
    { Name: rgb, Amount: '12.03' },
    { Name: plain, Amount: '777' },
  ])

  overview = { address, state: 'active' }
  await channel.refreshChannelFunding()
  assert.match(channel.fundingError.value, /Channel assets are unavailable/)
  assert.deepEqual(assets(), [])

  active = false
  overview = { address, state: 'pending', addressAssets: [{ Name: aggregate, Amount: '40000' }] }
  await channel.refreshChannelFunding()
  assert.equal(channel.fundingError.value, '')
  assert.deepEqual(assets(), [{ Name: aggregate, Amount: '40000' }])
  assert.equal(channel.fundingView.value.fundingAction, undefined, 'funded address rows do not imply an allowed action')

  overview = { address, state: 'staked', stakeAsset: 'ordx:f:stake', stakeAmount: '40000', addressAssets: [] }
  await channel.refreshChannelFunding()
  assert.equal(channel.fundingView.value.state, 'staked')
  assert.equal(channel.fundingView.value.stakeAmount, '40000')
})

import { defineStore } from 'pinia'
import { walletStorage, type AccountRecoveryState } from '@/lib/walletStorage'
import { finishWallet038, upgradeWallet038Password } from '@/lib/wallet-upgrade-038'
import { Network, Chain, WalletData } from '@/types'
import walletManager, { type MnemonicValidation } from '@/utils/sat20'
import satsnetStp from '@/utils/stp'
import { useChannelStore } from './channel'
import { ref, computed, toRaw } from 'vue'
import { sendNetworkChangedEvent, sendAccountsChangedEvent } from '@/lib/utils'
import { getConfig, logLevel } from '@/config/wasm'
import { awaitAccountChannelRefresh } from '@/lib/accountSwitchChannel'
import {
	isWalletSessionUnlocked,
	setWalletSessionUnlocked,
	setWalletRuntimeUnlocked,
	walletRequestSessionGuard,
} from '@/lib/walletSession'
import { withWalletPassword } from '@/lib/walletPasswordPrompt'
import {
	beginWalletIdentityTransition,
	completeWalletIdentityTransition,
	getWalletIdentityState,
	assertWalletIdentityReady,
	setWalletIdentityPhase,
} from '@/lib/identity-boundary'
import { clearSessionDappGrants } from '@/lib/authorized-origins'
import accountManagementSDK from '@/utils/accountManagement'
import { isRegtestBuild } from '@/utils/networkMode'


export const useWalletStore = defineStore('wallet', () => {
  const channelStore = useChannelStore()
  const address = ref(walletStorage.getValue('address'))
  const publicKey = ref(walletStorage.getValue('pubkey'))
  const walletId = ref(walletStorage.getValue('walletId'))
  const rootAccountId = ref(walletStorage.getValue('rootAccountId'))
  const accountIndex = ref(walletStorage.getValue('accountIndex'))
  const feeRate = ref(0)
  const btcFeeRate = ref(1)
  const satsnetFeeRate = ref(10)
  const network = ref(walletStorage.getValue('network'))
  const chain = ref(walletStorage.getValue('chain'))
  const locked = ref(walletStorage.getValue('locked') ?? true)
  const hasWallet = ref(!!walletStorage.getValue('hasWallet'))
  const localWallets = walletStorage.getValue('wallets');
  const wallets = ref<WalletData[]>(localWallets ? structuredClone(localWallets) : [])
  const accountRecovery = ref<AccountRecoveryState | null>(walletStorage.getValue('accountRecovery'))

  // 添加全局切换状态管理
  const isSwitchingWallet = ref(false)
  const isSwitchingAccount = ref(false)
  const isSwitchingNetwork = ref(false)

  // 监听 walletStorage 状态变化，同步到 walletStore
  walletStorage.subscribe((key, newValue, oldValue) => {
    switch (key) {
      case 'locked':
        locked.value = newValue ?? true
        break
      case 'address':
        address.value = newValue
        break
      case 'pubkey':
        publicKey.value = newValue
        break
      case 'walletId':
        walletId.value = newValue
        break
      case 'rootAccountId':
        rootAccountId.value = newValue
        break
      case 'accountIndex':
        accountIndex.value = newValue
        break
      case 'network':
        network.value = newValue
        break
      case 'chain':
        chain.value = newValue
        break
      case 'hasWallet':
        hasWallet.value = !!newValue
        break
      case 'wallets':
        wallets.value = newValue ? structuredClone(newValue) : []
        break
    }
  })
  const wallet = computed(() => wallets.value.find(w => w.id === walletId.value))
  const accounts = computed(() => wallet.value?.accounts)
  const account = computed(() => wallet.value?.accounts.find(a => a.index === accountIndex.value))

  // 安全的账户变更事件发送函数
  const safeSendAccountsChangedEvent = async (accountsData: any) => {
    try {
      await sendAccountsChangedEvent(accountsData)
    } catch (error) {
      console.warn('sendAccountsChangedEvent failed:', error)
      // 不中断主流程，仅记录警告
    }
  }

  const refreshCurrentChannelInBackground = (label: string) => {
    void channelStore.getCurrentChannel().catch((error) => {
      console.warn(`Channel refresh failed during ${label}:`, error)
    })
  }

  const setAddress = async (value: string) => {
    address.value = value
    await walletStorage.setValue('address', value)
  }

  const setWalletId = async (value: string) => {
    await walletStorage.setValue('walletId', value)
    walletId.value = value
  }

  const setRootAccountId = async (value: string) => {
    await walletStorage.setValue('rootAccountId', value)
    rootAccountId.value = value
  }

  const setAccountIndex = async (value: number) => {
    await walletStorage.setValue('accountIndex', value)
    accountIndex.value = value
  }

  const setPublickey = async (value: string) => {
    await walletStorage.setValue('pubkey', value)
    publicKey.value = value
  }

  const readWalletIdentity = async (index: number) => {
    const [addressErr, addressRes] = await walletManager.getWalletAddress(index)
    if (addressErr || !addressRes?.address) {
      throw addressErr || new Error('Failed to load wallet address')
    }
    const [pubkeyErr, pubkeyRes] = await walletManager.getWalletPubkey(index)
    if (pubkeyErr || !pubkeyRes?.pubKey) {
      throw pubkeyErr || new Error('Failed to load wallet public key')
    }
    return {
      address: addressRes.address,
      pubKey: pubkeyRes.pubKey,
    }
  }

  const readWalletCatalogState = async () => {
    const [err, result] = await walletManager.getWalletCatalog()
    if (err || !result) {
      throw err || new Error('Failed to load wallet catalog')
    }
    const catalog: WalletData[] = result.wallets.map(item => {
      const generatedName = /^(Wallet [1-9]\d*) ([0-9a-f]{64})$/.exec(item.name)
      const name = generatedName && generatedName[2] === item.fingerprint ? generatedName[1] : item.name
      return {
        id: String(item.id),
        name,
        fingerprint: item.fingerprint,
        accounts: item.accounts.map(account => ({
          index: account.index,
          name: account.name,
          did: account.did,
          address: account.address,
          pubKey: account.pub_key,
          accountId: account.account_id,
          spEnabled: Boolean(account.sp_enabled),
        })),
      }
    })
    return { catalog, walletId: result.current_wallet_id, accountIndex: result.current_account_index, rootAccountId: result.root_account_id }
  }
  const readWalletCatalog = async (): Promise<WalletData[]> => (await readWalletCatalogState()).catalog
  const walletTopologySignature = (catalog: WalletData[]) => JSON.stringify(
    catalog.map(item => ({
      fingerprint: item.fingerprint || '',
      accounts: item.accounts.map(account => Number(account.index)).sort((a, b) => a - b),
    })).sort((a, b) => a.fingerprint.localeCompare(b.fingerprint)),
  )

  const assertWalletTopologyCompatible = (before: WalletData[], after: WalletData[], allowExpansion: boolean) => {
    if (walletTopologySignature(before) === walletTopologySignature(after)) return
    if (!allowExpansion) throw new Error('Wallet topology changed while switching networks')
    for (const sourceWallet of before) {
      if (!sourceWallet.fingerprint) throw new Error('Source wallet is missing its stable fingerprint')
      const targetWallet = after.find(item => item.fingerprint === sourceWallet.fingerprint)
      if (!targetWallet) throw new Error('A source wallet is missing after network recovery')
      const targetAccounts = new Set(targetWallet.accounts.map(account => Number(account.index)))
      if (sourceWallet.accounts.some(account => !targetAccounts.has(Number(account.index)))) {
        throw new Error('A source subaccount is missing after network recovery')
      }
    }
  }

  const walletByRootAccountId = (catalog: WalletData[], candidate?: string) => candidate
    ? catalog.find(item => item.accounts.some(account =>
      Number(account.index) === 0 && account.accountId === candidate))
    : undefined

  const backfillTrustedRootAccountId = async (catalog: WalletData[]) => {
    if (rootAccountId.value) {
      if (!walletByRootAccountId(catalog, rootAccountId.value)) {
        throw new Error('Root account is missing from the local wallet catalog')
      }
      return rootAccountId.value
    }
    const status = await accountManagementSDK.getAccountView()
    const managedRoot = status.active && status.account_id
      ? String(status.account_id)
      : ''
    if (managedRoot && !walletByRootAccountId(catalog, managedRoot)) {
      throw new Error('Managed root account is missing from the local wallet catalog')
    }
    if (managedRoot) {
      await setRootAccountId(managedRoot)
      return managedRoot
    }
    return ''
  }
  const setBtcFeeRate = async (value: number) => {
    btcFeeRate.value = value
  }

  const setSatsnetFeeRate = async (value: number) => {
    satsnetFeeRate.value = value
  }

  const openWalletSession = () => {
	setWalletSessionUnlocked(true)
	setWalletRuntimeUnlocked(true)
  }

  const setNetwork = async (value: Network) => {
    if (isRegtestBuild && value !== Network.REGTEST) {
      throw new Error('The isolated regtest build cannot switch to a public network')
    }
    if (value === network.value) return true
    if (isSwitchingNetwork.value) return false
    // Confirm before releasing the current manager. The password is local to
    // this switch (including rollback), never retained by the session/store.
    return (await withWalletPassword(password => changeNetwork(value, password))) ?? false
  }

  const prepareNetworkReload = async (value: Network) => {
    if (value === network.value || isSwitchingNetwork.value) return false
    if (isRegtestBuild || (value !== Network.MAINNET && value !== Network.TESTNET)) {
      throw new Error('Unsupported network for this wallet build')
    }
    const generation = assertWalletIdentityReady()
    walletRequestSessionGuard('prepareNetworkReload')()
    isSwitchingNetwork.value = true
    setWalletSessionUnlocked(false)
    try {
      await walletStorage.persistNetworkForReload(value)
    } catch (error) {
      if (getWalletIdentityState().generation === generation && !locked.value) {
        setWalletSessionUnlocked(true)
      }
      isSwitchingNetwork.value = false
      throw error
    }
    // Publish the transition after the preference is durable so other tabs
    // also start on the target network. The next page authenticates normally.
    lockWallet()
    channelStore.invalidateCurrentChannel()
    try {
      const [error] = await walletManager.release()
      if (error) console.warn('Wallet shutdown before network reload failed:', error)
    } catch (error) {
      console.warn('Wallet shutdown before network reload failed:', error)
    }
    setWalletRuntimeUnlocked(false)
    return true
  }

  const recoverTargetNetworkAccount = async (password: string, expectedRootAccountId: string) => {
	const initialCatalog = await readWalletCatalog()
	const rootWallet = walletByRootAccountId(initialCatalog, expectedRootAccountId)
	if (!rootWallet) throw new Error('Target network is missing the root account wallet')
	const [rootWalletErr] = await walletManager.switchWallet(rootWallet.id)
	if (rootWalletErr) throw rootWalletErr
	const [rootAccountErr] = await walletManager.switchAccount(0)
	if (rootAccountErr) throw rootAccountErr
    const [recoveryErr, recovery] = await walletManager.recoverAccountManagementFromCurrentWallet(
	  password,
    )
    if (recoveryErr || !recovery) {
	  throw recoveryErr || new Error('Root account discovery failed after network switch')
	}
	if (!recovery.accountId || recovery.accountId !== expectedRootAccountId) {
	  throw new Error('Target network recovery returned a different root account')
	}
    // Pending means the SDK has registered the deterministic DKVS paths and
    // scheduled background synchronization. It is valid target-network state,
    // not a reason to hold the wallet switch behind an HTTP retry window.
    return recovery
  }

  const changeNetwork = async (value: Network, password: string) => {
    if (value === network.value || isSwitchingNetwork.value) return false
    const sourceCatalog = await readWalletCatalog()
    const fixedRootAccountId = rootAccountId.value || await backfillTrustedRootAccountId(sourceCatalog)
    if (!fixedRootAccountId || !walletByRootAccountId(sourceCatalog, fixedRootAccountId)) {
      throw new Error('Root account is not explicitly available for network switch')
    }
    isSwitchingNetwork.value = true
    const env: 'dev' | 'prd' = isRegtestBuild ? 'dev' : 'prd'
    const previousNetwork = network.value
    const previousConfig = getConfig(env, previousNetwork)
    const targetConfig = getConfig(env, value)
    const previousWalletId = walletId.value
    const previousAccountIndex = Number(accountIndex.value ?? 0)
    const previousWalletFingerprint = sourceCatalog.find(item => item.id === previousWalletId)?.fingerprint
    if (!previousWalletFingerprint) throw new Error('Current wallet is missing its stable fingerprint')
    const sourceRecoveryWasComplete = accountRecovery.value?.status === 'found'
    let managerTransitioned = false
	const identityGeneration = beginWalletIdentityTransition()

    const restorePreviousManager = async () => {
      const [restoreReleaseErr] = await walletManager.release()
      setWalletRuntimeUnlocked(false)
      if (restoreReleaseErr && !/not initialized/i.test(restoreReleaseErr.message || '')) {
        throw restoreReleaseErr
      }
      const [restoreInitErr] = await walletManager.init(previousConfig, logLevel)
      if (restoreInitErr) throw restoreInitErr
      const [restoreUnlockErr] = await walletManager.unlockWallet(password)
      if (restoreUnlockErr) throw restoreUnlockErr
      setWalletRuntimeUnlocked(true)
      const restoredCatalog = await readWalletCatalog()
      const restoredWallet = restoredCatalog.find(item => item.fingerprint === previousWalletFingerprint)
      if (!restoredWallet) throw new Error('Previous wallet is unavailable after network switch rollback')
      if (restoredWallet.id) {
        const [restoreWalletErr] = await walletManager.switchWallet(
          restoredWallet.id,
        )
        if (restoreWalletErr) throw restoreWalletErr
      }
      const [restoreAccountErr] = await walletManager.switchAccount(previousAccountIndex)
      if (restoreAccountErr) throw restoreAccountErr
      channelStore.invalidateCurrentChannel()
      refreshCurrentChannelInBackground('network switch rollback')
    }

    try {
      channelStore.invalidateCurrentChannel()
	  setWalletIdentityPhase(identityGeneration, 'REBUILDING')
      const [releaseErr] = await walletManager.release()
      setWalletRuntimeUnlocked(false)
      if (releaseErr) throw releaseErr
      managerTransitioned = true

      const [initErr] = await walletManager.init(targetConfig, logLevel)
      if (initErr) throw initErr
		const [unlockErr] = await walletManager.unlockWallet(password)
      if (unlockErr) throw unlockErr
      setWalletRuntimeUnlocked(true)

      const recovery = await recoverTargetNetworkAccount(password, fixedRootAccountId)
      const targetRecovery = {
        status: recovery.status,
        code: recovery.code,
        env,
        network: value,
        rootAccountId: fixedRootAccountId,
      }
      const targetCatalog = await readWalletCatalog()
      assertWalletTopologyCompatible(sourceCatalog, targetCatalog, !sourceRecoveryWasComplete)
      if (!walletByRootAccountId(targetCatalog, fixedRootAccountId)) {
        throw new Error('Recovered target catalog does not contain the root account')
      }
      const targetWallet = targetCatalog.find(item => item.fingerprint === previousWalletFingerprint)
      if (!targetWallet) throw new Error('Current wallet is unavailable after target recovery')
      const [selectWalletErr] = await walletManager.switchWallet(targetWallet.id)
      if (selectWalletErr) throw selectWalletErr
      const [selectAccountErr] = await walletManager.switchAccount(previousAccountIndex)
      if (selectAccountErr) throw selectAccountErr

	  setWalletIdentityPhase(identityGeneration, 'VERIFYING')
      const identity = await readWalletIdentity(previousAccountIndex)
      await walletStorage.batchUpdate({
        network: value,
        walletId: targetWallet.id,
        accountIndex: previousAccountIndex,
        address: identity.address,
        pubkey: identity.pubKey,
        accountRecovery: targetRecovery,
		rootAccountId: fixedRootAccountId,
		wallets: toRaw(targetCatalog),
		hasWallet: targetCatalog.length > 0,
      })
      accountRecovery.value = targetRecovery
	  completeWalletIdentityTransition(identityGeneration)

      refreshCurrentChannelInBackground('network switch')

      try {
        console.log(`Sending NETWORK_CHANGED message with payload: ${value}`)
        await sendNetworkChangedEvent(value)
      } catch (error) {
        console.error('Failed to send NETWORK_CHANGED message to background:', error)
      }
      return true
    } catch (error) {
      if (managerTransitioned) {
        try {
		  setWalletIdentityPhase(identityGeneration, 'REBUILDING')
          await restorePreviousManager()
		  setWalletIdentityPhase(identityGeneration, 'VERIFYING')
		  await readWalletIdentity(previousAccountIndex)
		  completeWalletIdentityTransition(identityGeneration)
        } catch (rollbackError) {
          throw new AggregateError([error, rollbackError], 'Network switch and rollback both failed')
        }
	  } else {
		setWalletIdentityPhase(identityGeneration, 'VERIFYING')
		await readWalletIdentity(previousAccountIndex)
		completeWalletIdentityTransition(identityGeneration)
      }
      throw error
    } finally {
      isSwitchingNetwork.value = false
    }
  }

  const setChain = async (value: Chain) => {
    await walletStorage.setValue('chain', value)
    chain.value = value
  }

  const setLocked = (value: boolean) => {
    if (value) {
      walletManager.clearSettingsUTXORelease()
      setWalletSessionUnlocked(false)
    }
    walletStorage.setRuntimeLocked(value)
    locked.value = value
  }

  const lockWallet = () => {
    // Lock the current session without writing to browser storage.
    // The SDK wallet and its channel/mining workers continue running.
    beginWalletIdentityTransition()
    clearSessionDappGrants()
    setLocked(true)
  }

  const setHasWallet = async (value: boolean) => {
    await walletStorage.setValue('hasWallet', value)
    hasWallet.value = value
  }

  const setFeeRate = (value: number) => {
    feeRate.value = value
  }

  const sameWalletCatalog = (current: WalletData[], next: WalletData[]) =>
    current.length === next.length && current.every((item, index) => {
      const candidate = next[index]
      return item.id === candidate.id && item.name === candidate.name &&
        item.fingerprint === candidate.fingerprint && item.avatar === candidate.avatar &&
        item.accounts.length === candidate.accounts.length && item.accounts.every((account, i) => {
          const target = candidate.accounts[i]
          return account.index === target.index && account.name === target.name && account.did === target.did &&
            account.address === target.address && account.pubKey === target.pubKey &&
            account.accountId === target.accountId && account.spEnabled === target.spEnabled
        })
    })

  const readAndApplyWalletCatalog = async (signal?: AbortSignal, background = false) => {
    const readGeneration = getWalletIdentityState().generation
    const isCurrent = () => getWalletIdentityState().generation === readGeneration
    const snapshot = await readWalletCatalogState().catch((error) => {
      // The WASM facade may have rejected the response at this same identity
      // boundary. A catalog event can be replayed; an unlock still must abort.
      if (background && !isCurrent()) return
      throw error
    })
    signal?.throwIfAborted()
    // A user switch supersedes an earlier asynchronous catalog read. The
    // switch itself publishes its verified selection; discard the stale read.
    if (!snapshot || !isCurrent()) return
    const selected = snapshot.catalog.find(item => item.id === snapshot.walletId)
    const selectedAccount = selected?.accounts.find(item => item.index === snapshot.accountIndex)
    const selectionChanged = walletId.value !== snapshot.walletId || accountIndex.value !== snapshot.accountIndex
    if (selectionChanged && (isSwitchingWallet.value || isSwitchingAccount.value || isSwitchingNetwork.value)) {
      return
    }
    const generation = selectionChanged && isWalletSessionUnlocked() ? beginWalletIdentityTransition() : undefined
    try {
      if (snapshot.catalog.length && !selectedAccount) throw new Error('SDK selection is missing from wallet catalog')
      // Addresses/public keys were derived inside the same SDK catalog read.
      const identity = selectedAccount
        ? { address: selectedAccount.address, pubKey: selectedAccount.pubKey } : undefined
      if (selectedAccount && (!identity?.address || !identity.pubKey)) throw new Error('SDK wallet identity is unavailable')
      const nextHasWallet = snapshot.catalog.length > 0
      const accountChanged = selectionChanged || rootAccountId.value !== snapshot.rootAccountId ||
        address.value !== (identity?.address ?? null) || publicKey.value !== (identity?.pubKey ?? null) ||
        hasWallet.value !== nextHasWallet || !sameWalletCatalog(toRaw(wallets.value), snapshot.catalog)
      if (!accountChanged) return wallets.value
      await walletStorage.batchUpdate({
        wallets: snapshot.catalog, hasWallet: nextHasWallet,
        walletId: snapshot.walletId, accountIndex: snapshot.accountIndex,
        rootAccountId: snapshot.rootAccountId,
        address: identity?.address ?? null, pubkey: identity?.pubKey ?? null,
      })
      if (signal?.aborted || getWalletIdentityState().generation !== (generation ?? readGeneration)) return
      if (typeof window !== 'undefined') {
        window.dispatchEvent(new CustomEvent('sat20:account-status-updated'))
      }
      if (selectionChanged) {
        channelStore.invalidateCurrentChannel()
        if (generation !== undefined) completeWalletIdentityTransition(generation)
        safeSendAccountsChangedEvent(snapshot.catalog)
        refreshCurrentChannelInBackground('SDK wallet selection')
      }
      return snapshot.catalog
    } catch (error) {
      await lockWallet()
      throw error
    }
  }

  const syncWalletCatalog = async (_selectedWalletId?: string, signal?: AbortSignal) =>
    (await readAndApplyWalletCatalog(signal)) ?? wallets.value

  // A background event discarded at an identity boundary still needs to be
  // replayed for the new selection; foreground callers keep the catalog API.
  const syncManagedWalletCatalog = async () => (await readAndApplyWalletCatalog(undefined, true)) !== undefined

  const switchWallet = async (walletIdToSwitch: string) => {
    // 如果正在切换，直接返回
    if (isSwitchingWallet.value || isSwitchingAccount.value) {
      console.log('Wallet switch already in progress, ignoring...')
      return
    }

    const targetWallet = wallets.value.find(w => w.id === walletIdToSwitch)
    const targetAccountIndex = targetWallet?.accounts[0]?.index
    if (!targetWallet || targetAccountIndex === undefined) {
      throw new Error(`Wallet ${walletIdToSwitch} is not available`)
    }
    const previousWalletId = walletId.value
    const previousAccountIndex = Number(accountIndex.value ?? 0)
    let managerWalletSwitched = false
    let managerAccountSwitched = false
	const identityGeneration = beginWalletIdentityTransition()

    try {
      isSwitchingWallet.value = true
	  setWalletIdentityPhase(identityGeneration, 'REBUILDING')

      channelStore.invalidateCurrentChannel()
      const [walletSwitchErr] = await walletManager.switchWallet(
        walletIdToSwitch,
      )
      if (walletSwitchErr) throw walletSwitchErr
      managerWalletSwitched = true

      const [accountSwitchErr] = await walletManager.switchAccount(targetAccountIndex)
      if (accountSwitchErr) throw accountSwitchErr
      managerAccountSwitched = true

	  setWalletIdentityPhase(identityGeneration, 'VERIFYING')
      const identity = await readWalletIdentity(targetAccountIndex)
      await walletStorage.batchUpdate({
        walletId: walletIdToSwitch,
        accountIndex: targetAccountIndex,
        address: identity.address,
        pubkey: identity.pubKey,
      })
      walletId.value = walletIdToSwitch
      accountIndex.value = targetAccountIndex
      address.value = identity.address
      publicKey.value = identity.pubKey
	  completeWalletIdentityTransition(identityGeneration)

      try {
        await syncWalletCatalog()
      } catch (catalogError) {
        console.warn('Wallet catalog refresh failed after switch:', catalogError)
      }
      safeSendAccountsChangedEvent(wallets.value)
      refreshCurrentChannelInBackground('wallet switch')

    } catch (error) {
      try {
		setWalletIdentityPhase(identityGeneration, 'REBUILDING')
        if (managerWalletSwitched && previousWalletId && previousWalletId !== walletIdToSwitch) {
          const [restoreWalletErr] = await walletManager.switchWallet(
            previousWalletId,
          )
          if (restoreWalletErr) throw restoreWalletErr
        }
        if (managerAccountSwitched && previousAccountIndex !== targetAccountIndex) {
          const [restoreAccountErr] = await walletManager.switchAccount(previousAccountIndex)
          if (restoreAccountErr) throw restoreAccountErr
        }
		setWalletIdentityPhase(identityGeneration, 'VERIFYING')
		await readWalletIdentity(previousAccountIndex)
		completeWalletIdentityTransition(identityGeneration)
        channelStore.invalidateCurrentChannel()
        refreshCurrentChannelInBackground('wallet switch rollback')
      } catch (restoreError) {
        console.warn('Failed to restore wallet manager after switch failure:', restoreError)
      }
      throw error
    } finally {
      isSwitchingWallet.value = false
    }
  }
  const createWallet = async (password: string): Promise<[Error | undefined, string | undefined]> => {
    const [err, res] = await walletManager.createWallet(password)
    if (err || !res) return [err || new Error('Wallet creation failed'), undefined]
    // Core persistence is complete. Always deliver the recovery phrase even
    // if the following local read cannot refresh the page.
    try {
      await syncWalletCatalog()
      await setLocked(false)
      openWalletSession()
      refreshCurrentChannelInBackground('createWallet')
      return [undefined, res.mnemonic]
    } catch (error) {
      return [error instanceof Error ? error : new Error(String(error)), res.mnemonic]
    }
  }

  const importWallet = async (
		mnemonic: string,
		password: string,
    onProgress?: (stage: 'validating' | 'recovering' | 'importing' | 'catalog') => void,
    signal?: AbortSignal,
  ): Promise<[Error | undefined, MnemonicValidation | undefined]> => {
    signal?.throwIfAborted()
    const firstImportSignal = !hasWallet.value ? signal : undefined
    const shouldDiscoverRoot = !rootAccountId.value || !hasWallet.value || accountRecovery.value?.status === 'pending'
		// The password protects local wallet storage; it is not a BIP39
		// passphrase. Identity derivation must match ImportWallet, which uses an
		// empty BIP39 passphrase.
    onProgress?.('validating')
		const [validationError, mnemonicIdentity] = await walletManager.validateMnemonic(mnemonic, '')
	if (validationError || !mnemonicIdentity) {
	  return [validationError || new Error('Mnemonic validation failed'), undefined]
		}
		const processedMnemonic = mnemonicIdentity.normalized
		let recovered = false
		let res: { walletId: string } | undefined
		let discoveredRecovery: AccountRecoveryState | null = null
		let discoveredRootAccountId = ''
		signal?.throwIfAborted()
		if (shouldDiscoverRoot) {
      onProgress?.('recovering')
		  const [recoveryError, recovery] = await walletManager.recoverAccountManagementFromRootMnemonic(
			processedMnemonic,
			password,
			firstImportSignal,
		  )
		  if (recoveryError || !recovery) {
			return [recoveryError || new Error('Root account discovery failed'), undefined]
		  }
		  if (recovery.status === 'pending') {
			return [new Error('Root account discovery is unavailable; retry when connected'), undefined]
		  }
		  const env = 'prd'
		  const recoveredRootAccountId = recovery.accountId || mnemonicIdentity.accountId
		  if (!recoveredRootAccountId) {
			return [new Error('Recovered root account has no stable public identity'), undefined]
		  }
		  if (rootAccountId.value && rootAccountId.value !== recoveredRootAccountId) {
			return [new Error('Recovered root account does not match the local root account'), undefined]
		  }
		  const fixedRootAccountId = rootAccountId.value || recoveredRootAccountId
		  discoveredRootAccountId = fixedRootAccountId
		  discoveredRecovery = {
			status: recovery.status,
			code: recovery.code,
			env,
			network: network.value,
			rootAccountId: fixedRootAccountId,
		  }
		  if (recovery.status === 'found') {
			if (!recovery.walletId) {
			  return [new Error('Recovered account has no current wallet'), undefined]
			}
			recovered = true
			res = { walletId: recovery.walletId }
		  }
		}

		let err: Error | undefined
		if (!recovered) {
      signal?.throwIfAborted()
      onProgress?.('importing')
		  ;[err, res] = await walletManager.importWallet(processedMnemonic, password, firstImportSignal)
		}
    if (err || !res) {
      console.error(err)
      return [err || new Error('Wallet import failed'), undefined]
    }
    try {
      signal?.throwIfAborted()
      onProgress?.('catalog')
      if (discoveredRecovery) {
        await walletStorage.batchUpdate({ accountRecovery: discoveredRecovery, rootAccountId: discoveredRootAccountId })
        signal?.throwIfAborted()
        accountRecovery.value = discoveredRecovery
      }
      await syncWalletCatalog(undefined, firstImportSignal)
      signal?.throwIfAborted()
      await setLocked(false)
      if (signal?.aborted) {
        if (!isWalletSessionUnlocked()) await setLocked(true)
        signal.throwIfAborted()
      }
      openWalletSession()
      refreshCurrentChannelInBackground('importWallet')
      return [undefined, mnemonicIdentity]
    } catch (error) {
      // An identity alongside the error proves the SDK import committed.
      // The caller may reload its view, but must not import again.
      return [error instanceof Error ? error : new Error(String(error)), mnemonicIdentity]
    }
  }

  const getWalletInfo = async () => {
    const [_e, addressRes] = await walletManager.getWalletAddress(
      accountIndex.value
    )
    const [_j, pubkeyRes] = await walletManager.getWalletPubkey(
      accountIndex.value
    )

    if (addressRes && pubkeyRes) {
      const { address } = addressRes
      await setAddress(address)
      await setPublickey(pubkeyRes.pubKey)
    }
  }

  const unlockWallet = async (password: string) => {
    const checkSession = walletRequestSessionGuard('unlockWallet')
    let [err, result] = await walletManager.unlockWallet(password)
    if (err) {
      try {
        if (await upgradeWallet038Password(password, err)) {
          checkSession()
          ;[err, result] = await walletManager.unlockWallet(password)
        }
      } catch (error) {
        return [error, undefined]
      }
    }

    if (!err && result) {
      try {
        // The SDK keeps syncing while the UI is locked. Reconcile its local
        // catalog before authorizing the displayed identity, including offline.
        await syncWalletCatalog(String(result.walletId))
        checkSession()
        await setLocked(false)
        checkSession()
        openWalletSession()
        checkSession()
        // UI unlock must not switch/rebuild a live channel with pending work.
        completeWalletIdentityTransition(getWalletIdentityState().generation)
        refreshCurrentChannelInBackground('unlockWallet')
        await finishWallet038().catch(() => console.warn('Legacy wallet cleanup can be retried after unlock'))
        checkSession()
        return [undefined, result]
      } catch (error) {
        // A lock may have happened while the unlocked flag was being stored.
        // Do not leave that late write showing an unauthenticated UI as open.
        if (!isWalletSessionUnlocked()) await setLocked(true)
        return [error, undefined]
      }
    }

    return [err, result]
  }

  const deleteWallet = async (walletIdToDelete: string) => {
    try {
		  const walletToDelete = wallets.value.find(item => item.id === walletIdToDelete)
		  if (walletToDelete?.accounts.some(account => account.index === 0 && account.accountId === rootAccountId.value)) {
			return [new Error('Root wallet cannot be deleted'), undefined]
	  }
      const walletIndexToDelete = wallets.value.findIndex(w => w.id === walletIdToDelete);

      if (walletIndexToDelete === -1) {
        const errMsg = `Wallet with ID ${walletIdToDelete} not found.`
        console.error(errMsg);
        return [new Error(errMsg), undefined];
      }

      const isDeletingActiveWallet = walletIdToDelete === walletId.value;
      const [deleteError] = await walletManager.deleteWallet(walletIdToDelete)
      if (deleteError) {
        return [deleteError, undefined]
      }
      const catalog = await syncWalletCatalog()
      if (isDeletingActiveWallet) {
        const nextWalletIndex = walletIndexToDelete > 0 ? walletIndexToDelete - 1 : 0
        const nextWallet = catalog[nextWalletIndex] || catalog[0]
        if (!nextWallet || nextWallet.accounts.length === 0) {
          return [new Error('No wallet is available after deletion'), undefined]
        }
		await switchWallet(nextWallet.id)
      }

      return [undefined, true];
    } catch (error: any) {
      console.error('Failed to delete wallet:', error);
      return [error, undefined];
    }
  }

  const addAccount = async (name: string, accountId: number) => {
    const [ensureError] = await walletManager.ensureAccount(walletId.value, accountId, name)
    if (ensureError) throw ensureError
    await switchToAccount(accountId)
    // Publish only the catalog read back from the SDK. A provisional row
    // would be incomplete (e.g. no account ID) and immediately replaced.
    await syncWalletCatalog()
  }

  const switchToAccount = async (accountId: number) => {
    // 如果正在切换账户，直接返回
    if (isSwitchingAccount.value || isSwitchingWallet.value) {
      console.log('Account switch already in progress, ignoring...')
      return
    }

    const previousAccountIndex = Number(accountIndex.value ?? 0)
    let managerAccountSwitched = false
	const identityGeneration = beginWalletIdentityTransition()

    try {
      isSwitchingAccount.value = true
	  setWalletIdentityPhase(identityGeneration, 'REBUILDING')

      channelStore.invalidateCurrentChannel()
      const [accountSwitchErr] = await walletManager.switchAccount(accountId)
      if (accountSwitchErr) throw accountSwitchErr
      managerAccountSwitched = true
	  setWalletIdentityPhase(identityGeneration, 'VERIFYING')
      const identity = await readWalletIdentity(accountId)
      await walletStorage.batchUpdate({
        accountIndex: accountId,
        address: identity.address,
        pubkey: identity.pubKey,
      })
      accountIndex.value = accountId
      address.value = identity.address
      publicKey.value = identity.pubKey
	  completeWalletIdentityTransition(identityGeneration)

      // The SDK lookup is local, but waiting here keeps the account identity
      // and channel view on the same request generation. Failure is contained
      // because the account switch has already succeeded and must not roll back.
      await awaitAccountChannelRefresh(
        () => channelStore.getCurrentChannel(),
        (channelError) => console.warn('Channel refresh failed during account switch:', channelError),
      )

    } catch (error) {
	  try {
		setWalletIdentityPhase(identityGeneration, 'REBUILDING')
		if (managerAccountSwitched && previousAccountIndex !== accountId) {
          const [restoreAccountErr] = await walletManager.switchAccount(previousAccountIndex)
          if (restoreAccountErr) throw restoreAccountErr
		}
		setWalletIdentityPhase(identityGeneration, 'VERIFYING')
		await readWalletIdentity(previousAccountIndex)
		completeWalletIdentityTransition(identityGeneration)
		channelStore.invalidateCurrentChannel()
		refreshCurrentChannelInBackground('account switch rollback')
	  } catch (restoreError) {
		console.warn('Failed to restore account after switch failure:', restoreError)
	  }
      throw error
    } finally {
      isSwitchingAccount.value = false
    }
  }

  const updateAccountName = async (accountId: number, newName: string) => {
    const current = wallet.value?.accounts.find(a => a.index === accountId)
    const [err] = await walletManager.updateAccountMetadata(
      walletId.value, accountId, newName, current?.did || ''
    )
    if (err) throw err
    await syncWalletCatalog()
  }

  const updateAccountDID = async (accountId: number, did: string) => {
    const current = wallet.value?.accounts.find(a => a.index === accountId)
    if (!current) throw new Error('当前子账户不可用')
    const [err] = await walletManager.updateAccountMetadata(
      walletId.value, accountId, current.name, did.trim(),
    )
    if (err) throw err
    await syncWalletCatalog()
  }

  const updateWalletName = async (walletId: string, newName: string) => {
    const [err] = await walletManager.updateWalletName(walletId, newName)
    if (err) throw err
    await syncWalletCatalog()
  }

  const signPsbt = async (psbtData: string): Promise<string> => {
    if (!psbtData || typeof psbtData !== 'string') {
      throw new Error('Invalid PSBT data: must be a non-empty string')
    }

    // Validate PSBT hex format (basic validation)
    if (!/^[0-9a-fA-F]+$/.test(psbtData)) {
      throw new Error('Invalid PSBT format: must be a valid hex string')
    }

    try {
      let signedPsbt: string

      // Use appropriate signing method based on current network/chain
      if (chain.value === Chain.SATNET) {
        const [error, result] = await walletManager.signPsbt_SatsNet(psbtData, true)
        if (error) {
          throw new Error(`Failed to sign PSBT on SatoshiNet: ${error.message}`)
        }
        signedPsbt = (result as any)?.psbt || (result as any) || ''
      } else {
        const [error, result] = await walletManager.signPsbt(psbtData, true)
        if (error) {
          throw new Error(`Failed to sign PSBT: ${error.message}`)
        }
        signedPsbt = (result as any)?.psbt || (result as any) || ''
      }

      if (!signedPsbt || typeof signedPsbt !== 'string') {
        throw new Error('Invalid response from wallet manager')
      }

      return signedPsbt
    } catch (error: any) {
      console.error('PSBT signing error:', error)
      throw new Error(`PSBT signing failed: ${error.message || 'Unknown error'}`)
    }
  }

  const validateWallet = async (): Promise<boolean> => {
    try {
      if (!address.value || !walletId.value) {
        return false
      }

      // Try to get wallet info to validate wallet state
      await getWalletInfo()

      return address.value.length > 0 && !!walletId.value
    } catch (error) {
      console.error('Wallet validation error:', error)
      return false
    }
  }

  const getFeeRate = (): number => {
    // Return appropriate fee rate based on current chain
    switch (chain.value) {
      case Chain.BTC:
        return btcFeeRate.value
      case Chain.SATNET:
        return satsnetFeeRate.value
      default:
        return feeRate.value
    }
  }

  return {
    address,
    setAddress,
    walletId,
    setWalletId,
    rootAccountId,
    setRootAccountId,
    network,
    setNetwork,
    prepareNetworkReload,
    chain,
    setChain,
    locked,
    setLocked,
    lockWallet,
    hasWallet,
    setHasWallet,
    publicKey,
    setPublickey,
    feeRate,
    setFeeRate,
    accountIndex,
    setAccountIndex,
    createWallet,
    importWallet,
    accountRecovery,
    getWalletInfo,
    deleteWallet,
    unlockWallet,
    wallets,
    wallet,
    addAccount,
    switchToAccount,
    updateAccountName,
    updateAccountDID,
    updateWalletName,
    syncWalletCatalog,
    syncManagedWalletCatalog,
    accounts,
    switchWallet,
    btcFeeRate,
    setBtcFeeRate,
    satsnetFeeRate,
    setSatsnetFeeRate,
    signPsbt,
    validateWallet,
    getFeeRate,
    isSwitchingWallet,
    isSwitchingAccount,
    isSwitchingNetwork,
  }
})

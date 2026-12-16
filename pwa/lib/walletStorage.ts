import { Network, Balance, Chain, WalletAccount, WalletData, Language } from '@/types'
import { Storage, WALLET_PREFS_KEY } from './storage-adapter'
import { defaultWalletEnv, defaultWalletNetwork, isRegtestBuild } from '@/utils/networkMode'

export type AccountRecoveryState = Pick<RootAccountRecoveryResult, 'status' | 'code'> & {
  env?: 'dev' | 'test' | 'prd'
  network?: Network
  rootAccountId?: string
}

interface WalletState {
  env: 'dev' | 'test' | 'prd'
  language: Language
  hasWallet: boolean
  locked: boolean
  walletId: string
  rootAccountId: string
  accountIndex: number
  address: string | null
  isConnected: boolean
  network: Network
  chain: Chain
  balance: Balance
  pubkey: string | null
  wallets: WalletData[]
  autoLockTime: string
  hideBalance: boolean
  accountRecovery: AccountRecoveryState | null
}

type StateKey = keyof WalletState
type StateChangeCallback = (key: StateKey, newValue: any, oldValue: any) => void
type BatchUpdateData = Partial<WalletState>

// SDK owns the durable wallet catalog, selection and public identity. These
// fields are a reactive view for this page, never a second wallet database.
const preferenceKeys = ['language', 'network', 'chain', 'autoLockTime', 'hideBalance'] as const
const preferences = (state: Partial<WalletState>): Partial<WalletState> =>
  Object.fromEntries(preferenceKeys.filter(key => key in state).map(key => [key, state[key]]))

interface WalletStateSnapshot {
  version: 1
  revision: number
  state: WalletState
}

const defaultState: WalletState = {
  env: defaultWalletEnv,
  language: 'en',
  locked: true,
  hasWallet: false,
  address: null,
  isConnected: false,
  network: defaultWalletNetwork,
  chain: Chain.BTC,
  walletId: '',
  rootAccountId: '',
  accountIndex: 0,
  balance: { confirmed: 0, unconfirmed: 0, total: 0 },
  pubkey: null,
  wallets: [],
  autoLockTime: '5',
  hideBalance: false,
  accountRecovery: null,
}

class WalletStorage {
  private static instance: WalletStorage | null = null
  private state: WalletState
  private listeners: Set<StateChangeCallback>
  private initialized = false
  private initializing?: Promise<void>

  private constructor() {
    this.state = this.cloneState(defaultState)
    this.listeners = new Set()
  }

  public static getInstance(): WalletStorage {
    return WalletStorage.instance ??= new WalletStorage()
  }

  private cloneState(value: WalletState): WalletState {
    return JSON.parse(JSON.stringify(value)) as WalletState
  }

  private parseSnapshot(value: string | null): WalletStateSnapshot {
    if (value === null) return { version: 1, revision: 0, state: { ...this.cloneState(defaultState), network: Network.MAINNET } }
    const snapshot = JSON.parse(value) as WalletStateSnapshot
    if (snapshot?.version !== 1 || !snapshot.state || typeof snapshot.state !== 'object' || Array.isArray(snapshot.state) ||
      !Number.isSafeInteger(snapshot.revision) || snapshot.revision < 0 || snapshot.revision >= Number.MAX_SAFE_INTEGER) {
      throw new Error('Invalid wallet state snapshot')
    }
    const state = { ...this.cloneState(defaultState), network: Network.MAINNET, ...preferences(snapshot.state) }
    if (state.network !== Network.MAINNET && state.network !== Network.TESTNET) {
      throw new Error('Invalid startup network preference')
    }
    return { ...snapshot, state }
  }

  private applySnapshot(snapshot: WalletStateSnapshot, startup = false): void {
    const oldState = this.state
    const next = preferences(snapshot.state)
    delete next.network
    const network = startup && !isRegtestBuild ? snapshot.state.network : oldState.network
    this.state = { ...oldState, ...next, network }
    for (const key of Object.keys(defaultState) as StateKey[]) {
      if (JSON.stringify(oldState[key]) !== JSON.stringify(this.state[key])) {
        this.notifyListeners(key, this.state[key], oldState[key])
      }
    }
  }

  // Startup reads preferences; wallet identity is read from the SDK on unlock.
  public async initializeState(): Promise<void> {
    if (this.initialized) return
    this.initializing ??= Storage.get({ key: WALLET_PREFS_KEY }).then(({ value }) => {
      this.applySnapshot(this.parseSnapshot(value), true)
      this.initialized = true
    }).finally(() => { this.initializing = undefined })
    await this.initializing
  }

  public preferencesReady(): boolean {
    return this.initialized
  }

  // 获取状态
  public getState(): Readonly<WalletState> {
    return { ...this.state }
  }

  // 获取单个状态值
  public getValue<K extends StateKey>(key: K): WalletState[K] {
    return this.state[key]
  }

  // Commit only the requested fields against the current durable snapshot.
  // Concurrent pages can keep different caches; those caches are never a
  // replacement for fields committed by another page.
  public async setValue<K extends StateKey>(key: K, value: WalletState[K]): Promise<void> {
    await this.batchUpdate({ [key]: value } as BatchUpdateData)
  }

  public async batchUpdate(updates: BatchUpdateData): Promise<void> {
    const safeUpdates = { ...updates }
    // Only the startup path may change the active page network.
    delete safeUpdates.env
    delete safeUpdates.network
    const durable = preferences(safeUpdates)
    if (!Object.keys(durable).length) {
      this.applyRuntimeUpdates(safeUpdates)
      return
    }
    const committed = await this.commitPreferences(durable)
    this.applySnapshot(this.parseSnapshot(committed))
    this.applyRuntimeUpdates(safeUpdates)
  }

  // The old page must retain its network until it has invalidated its old
  // identity. Only the next page should read this preference as its network.
  public async persistNetworkForReload(
    network: Network.MAINNET | Network.TESTNET,
    checkCurrent: () => void,
  ): Promise<void> {
    if (isRegtestBuild || (network !== Network.MAINNET && network !== Network.TESTNET)) {
      throw new Error('Unsupported network for this wallet build')
    }
    if (!this.initialized) throw new Error('Wallet preferences are unavailable')
    await this.commitPreferences({ network }, checkCurrent)
  }

  private commitPreferences(durable: Partial<WalletState>, checkCurrent?: () => void): Promise<string> {
    return Storage.update({
      key: WALLET_PREFS_KEY,
      update: value => {
        checkCurrent?.()
        const previous = this.parseSnapshot(value)
        const nextState = {
          ...this.cloneState(defaultState),
          ...this.cloneState(previous.state),
          ...durable,
        } as WalletState
        const nextPreferences = preferences(nextState)
        if (value !== null && JSON.stringify(nextPreferences) === JSON.stringify(preferences(previous.state))) return value
        return JSON.stringify({ version: 1, revision: previous.revision + 1, state: nextPreferences })
      },
    })
  }

  public setRuntimeLocked(locked: boolean): void {
    this.applyRuntimeUpdates({ locked })
  }

  private applyRuntimeUpdates(updates: BatchUpdateData): void {
    const previous = this.state
    this.state = { ...this.state, ...JSON.parse(JSON.stringify(updates)) }
    for (const key of Object.keys(updates) as StateKey[]) {
      if (JSON.stringify(previous[key]) !== JSON.stringify(this.state[key])) {
        this.notifyListeners(key, this.state[key], previous[key])
      }
    }
  }

  // 订阅状态变化
  public subscribe(callback: StateChangeCallback): () => void {
    this.listeners.add(callback)
    return () => {
      this.listeners.delete(callback)
    }
  }

  // 通知所有监听器
  private notifyListeners<K extends StateKey>(
    key: K,
    newValue: WalletState[K],
    oldValue: WalletState[K]
  ): void {
    this.listeners.forEach((listener) => {
      try {
        listener(key, newValue, oldValue)
      } catch (error: unknown) {
        const errorMessage =
          error instanceof Error ? error.message : 'Unknown error'
        console.error('Error in state change listener:', errorMessage)
      }
    })
  }
}

// 导出单例实例获取器
export const walletStorage = WalletStorage.getInstance()

// 使用示例：
/*
// 获取状态
const state = walletStorage.getState()
const address = walletStorage.getValue('address')

// 更新单个状态
await walletStorage.setValue('address', '0x123...')

// 批量更新状态
await walletStorage.batchUpdate({
  address: '0x123...',
  isConnected: true
})

// 订阅状态变化
const unsubscribe = walletStorage.subscribe((key, newValue, oldValue) => {
})
// 取消订阅
unsubscribe()
*/

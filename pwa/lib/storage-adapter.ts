import { Network } from '@/types'
import { isRegtestBuild } from '@/utils/networkMode'
import { isWalletResetting } from './walletSession'

export const WALLET_PREFS_KEY = 'preferences'
const DB_VERSION = 1
const STORE_NAME = 'wallet-state'
const PREFS_DB = 'sat20-wallet-pwa-prefs-v1'
const ASSET_CACHE_DB = 'sat20-wallet-pwa-asset-cache-v1'
const authKeys = new Set(['local:wallet_biometric_credentials', 'local:dapp_grants_v2'])
const dbPromises = new Map<string, Promise<IDBDatabase>>()

let boundNetwork: Network | undefined

export const walletDbScope = (chain: unknown) => {
  if (isRegtestBuild ? chain !== Network.REGTEST : chain !== Network.MAINNET && chain !== Network.TESTNET) {
    throw new Error('Invalid PWA wallet storage scope')
  }
  const network = chain as Network
  const suffix = network === Network.TESTNET ? 'testnet4' : network
  return { network, auth: `sat20-wallet-pwa-auth-v1-${suffix}`, wallet: `sat20-wallet-pwa-v1-${suffix}` }
}

// The loader binds this once, from the Chain accepted by the PWA WASM.
export const bindWalletStorageScope = (chain: string): void => {
  const { network } = walletDbScope(chain)
  if (boundNetwork !== undefined && boundNetwork !== network) throw new Error('Wallet storage scope requires a page reload')
  boundNetwork = network
}

export const boundWalletNetwork = () => boundNetwork

const databaseFor = (key: string, writing = false): string | undefined => {
  if (key === WALLET_PREFS_KEY) return PREFS_DB
  if (authKeys.has(key)) {
    if (writing && isWalletResetting()) throw new Error('Wallet reset is in progress')
    if (boundNetwork === undefined) throw new Error('Wallet storage scope is not initialized')
    return walletDbScope(boundNetwork).auth
  }
  if (key.startsWith('local:wallet_asset_snapshot:')) return ASSET_CACHE_DB
  if (key.startsWith('local:wallet_') || key.startsWith('session:wallet_') ||
    key.startsWith('local:dapp_') || key.startsWith('local:authorized_origins')) {
    throw new Error('Unsupported wallet storage key')
  }
  return undefined
}

const openDatabase = (name: string): Promise<IDBDatabase> => {
  const pending = dbPromises.get(name)
  if (pending) return pending

  const forget = () => {
    if (dbPromises.get(name) === opening) dbPromises.delete(name)
  }
  const opening = new Promise<IDBDatabase>((resolve, reject) => {
    const request = indexedDB.open(name, DB_VERSION)
    request.onupgradeneeded = () => {
      const db = request.result
      if (!db.objectStoreNames.contains(STORE_NAME)) db.createObjectStore(STORE_NAME)
    }
    request.onsuccess = () => {
      const db = request.result
      db.onversionchange = () => { db.close(); forget() }
      db.onclose = forget
      resolve(db)
    }
    request.onerror = () => reject(request.error ?? new Error('IndexedDB open failed'))
  }).catch(error => { forget(); throw error })
  dbPromises.set(name, opening)
  return opening
}

const storedString = (value: unknown): string | null => {
  if (value === undefined) return null
  if (typeof value !== 'string') throw new Error('Invalid IndexedDB record')
  return value
}

const readIndexedDb = async (name: string, key: string): Promise<string | null> => {
  const db = await openDatabase(name)
  return new Promise((resolve, reject) => {
    const transaction = db.transaction(STORE_NAME, 'readonly')
    const request = transaction.objectStore(STORE_NAME).get(key)
    transaction.onabort = () => reject(transaction.error ?? new Error('IndexedDB read aborted'))
    transaction.oncomplete = () => {
      try { resolve(storedString(request.result)) }
      catch (error) { reject(error) }
    }
  })
}

const writeIndexedDb = async (name: string, key: string, value: string | null): Promise<void> => {
  const db = await openDatabase(name)
  return new Promise((resolve, reject) => {
    const transaction = db.transaction(STORE_NAME, 'readwrite')
    const store = transaction.objectStore(STORE_NAME)
    transaction.oncomplete = () => resolve()
    transaction.onabort = () => reject(transaction.error ?? new Error('IndexedDB write aborted'))
    if (value === null) store.delete(key)
    else store.put(value, key)
  })
}

// Read and merge within one transaction so pages cannot overwrite one
// another's independently committed fields.
const updateIndexedDb = async (
  name: string, key: string, update: (value: string | null) => string,
): Promise<string> => {
  const db = await openDatabase(name)
  return new Promise((resolve, reject) => {
    const transaction = db.transaction(STORE_NAME, 'readwrite')
    const store = transaction.objectStore(STORE_NAME)
    let value: string
    let failure: unknown
    transaction.oncomplete = () => resolve(value)
    transaction.onabort = () => reject(failure ?? transaction.error ?? new Error('IndexedDB update aborted'))
    const request = store.get(key)
    request.onsuccess = () => {
      try {
        value = update(storedString(request.result))
        if (value !== request.result) store.put(value, key)
      } catch (error) {
        failure = error
        transaction.abort()
      }
    }
  })
}

// Exercise the preferences store without leaving a record.
export const probeWalletStorage = async (): Promise<void> => {
  const db = await openDatabase(PREFS_DB)
  return new Promise((resolve, reject) => {
    const transaction = db.transaction(STORE_NAME, 'readwrite')
    const store = transaction.objectStore(STORE_NAME)
    const key = ['wallet-storage-probe']
    const value = 'probe'
    transaction.oncomplete = () => resolve()
    transaction.onabort = () => reject(transaction.error ?? new Error('IndexedDB storage check aborted'))
    store.put(value, key)
    const read = store.get(key)
    read.onsuccess = () => {
      if (read.result !== value) {
        transaction.abort()
        return
      }
      store.delete(key)
    }
  })
}

export const Storage = {
  async get({ key }: { key: string }): Promise<{ value: string | null }> {
    const name = databaseFor(key)
    return { value: name ? await readIndexedDb(name, key) : localStorage.getItem(key) }
  },

  async update({ key, update }: { key: string; update: (value: string | null) => string }): Promise<string> {
    const name = databaseFor(key, true)
    if (!name) throw new Error('Transactional updates require IndexedDB')
    return updateIndexedDb(name, key, update)
  },

  async set({ key, value }: { key: string; value: string }): Promise<void> {
    const name = databaseFor(key, true)
    if (name) await writeIndexedDb(name, key, value)
    else localStorage.setItem(key, value)
  },

  async remove({ key }: { key: string }): Promise<void> {
    const name = databaseFor(key, true)
    if (name) await writeIndexedDb(name, key, null)
    else localStorage.removeItem(key)
  },
}

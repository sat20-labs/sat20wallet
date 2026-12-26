import { isRegtestBuild, isXapTestnet } from '@/utils/networkMode'

export const WALLET_PREFS_KEY = 'preferences'
const DB_VERSION = 1
const STORE_NAME = 'wallet-state'
const PREFS_DB = 'sat20-wallet-pwa-prefs-v1'
const ASSET_CACHE_DB = 'sat20-wallet-pwa-asset-cache-v1'
const PROOF_CACHE_DB = isXapTestnet ? 'sat20-wallet-pwa-xap-public-testnet-v1' : 'sat20-wallet-pwa-xap-public-regtest-v1'
const authKeys = new Set(['local:wallet_biometric_credentials', 'local:dapp_grants_v2'])
const dbPromises = new Map<string, Promise<IDBDatabase>>()

let authDb: string | undefined

// The loader binds this once, from the Chain accepted by the PWA WASM.
export const bindWalletStorageScope = (chain: string): void => {
  let name: string
  if (isRegtestBuild && chain === 'regtest') name = 'sat20-wallet-pwa-auth-v1-regtest'
  else if (!isRegtestBuild && chain === 'mainnet') name = 'sat20-wallet-pwa-auth-v1-mainnet'
  else if (!isRegtestBuild && chain === 'testnet') name = 'sat20-wallet-pwa-auth-v1-testnet4'
  else throw new Error('Invalid PWA wallet storage scope')

  if (authDb !== undefined && authDb !== name) throw new Error('Wallet storage scope requires a page reload')
  authDb = name
}

const databaseFor = (key: string): string | undefined => {
  if (key === WALLET_PREFS_KEY) return PREFS_DB
  if (authKeys.has(key)) {
    if (authDb === undefined) throw new Error('Wallet storage scope is not initialized')
    return authDb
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

const readRecord = async (name: string, key: string): Promise<unknown> => {
  const db = await openDatabase(name)
  return new Promise((resolve, reject) => {
    const transaction = db.transaction(STORE_NAME, 'readonly')
    const request = transaction.objectStore(STORE_NAME).get(key)
    transaction.onabort = () => reject(transaction.error ?? new Error('IndexedDB read aborted'))
    transaction.oncomplete = () => resolve(request.result)
  })
}

const readIndexedDb = async (name: string, key: string) => storedString(await readRecord(name, key))

const writeIndexedDb = async (name: string, key: string, value: string | Blob | null): Promise<void> => {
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

// Public, content-addressed proving material is separate from wallet state.
export const proofCache = {
  get: (hash: string) => readRecord(PROOF_CACHE_DB, hash),
  put: (hash: string, bytes: Blob) => writeIndexedDb(PROOF_CACHE_DB, hash, bytes),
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
    const name = databaseFor(key)
    if (!name) throw new Error('Transactional updates require IndexedDB')
    return updateIndexedDb(name, key, update)
  },

  async set({ key, value }: { key: string; value: string }): Promise<void> {
    const name = databaseFor(key)
    if (name) await writeIndexedDb(name, key, value)
    else localStorage.setItem(key, value)
  },

  async remove({ key }: { key: string }): Promise<void> {
    const name = databaseFor(key)
    if (name) await writeIndexedDb(name, key, null)
    else localStorage.removeItem(key)
  },
}

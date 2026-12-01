import type { CodedWasmError } from '@/utils/wasmError'

const admittedKey = 'sat20:pwa:persistent-storage-granted'
type WalletPersistence = 'granted' | 'denied' | 'unsupported'
let admission: Promise<WalletPersistence> | undefined

export const skipWalletPersistence = () => {
  const { hostname, search } = window.location
  // Keep the opt-in scoped to a loopback URL and the current page.
  return ['localhost', '127.0.0.1', '[::1]'].includes(hostname) &&
    new URLSearchParams(search).get('persistcheck') === '0'
}

const admitWalletStorage = async (): Promise<WalletPersistence> => {
  try {
    if (localStorage.getItem(admittedKey) === '1') return 'granted'
  } catch { /* Fall back to the browser's remembered grant. */ }
  const storage = navigator.storage
  if (typeof storage?.persist !== 'function') return 'unsupported'
  try {
    if (!await storage.persisted?.() && !await storage.persist()) return 'denied'
  } catch {
    return 'denied'
  }
  try {
    localStorage.setItem(admittedKey, '1')
  } catch { /* The grant still applies to this page. */ }
  return 'granted'
}

export const checkWalletPersistence = () => admission ??= admitWalletStorage()

export type WalletStorageAccess = 'granted' | 'best-effort' | 'unavailable'

export const checkWalletStorage = async (probe: () => Promise<void>): Promise<WalletStorageAccess> => {
  if (await checkWalletPersistence() === 'granted') return 'granted'
  try {
    await probe()
    return 'best-effort'
  } catch {
    return 'unavailable'
  }
}

export const localWalletError = (t: (key: string) => string, error: unknown) => {
  switch ((error as CodedWasmError | undefined)?.code) {
    case 'WALLET_RECORD_MISSING': return t('unlock.recordMissing')
    case 'WALLET_RECORD_READ_FAILED': return t('unlock.recordReadFailed')
    case 'WALLET_PASSWORD_INCORRECT': return t('unlock.invalidPassword')
    default: return error instanceof Error ? error.message : undefined
  }
}

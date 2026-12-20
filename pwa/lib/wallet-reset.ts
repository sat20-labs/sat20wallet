import { Network } from '@/types'
import { walletDbScope } from './storage-adapter'

export const resetConfirmation = '清空'
export const resetNetworkLabels = {
  [Network.MAINNET]: 'Mainnet',
  [Network.TESTNET]: 'Testnet',
  [Network.REGTEST]: 'Regtest',
} as const

const resetKey = 'sat20-pwa-local-reset-v1'

interface ResetIntent {
  network: Network
  authorized: boolean
}

const writeResetState = (network: Network, ticket?: string) => {
  history.replaceState({ ...history.state, [resetKey]: { network, ticket } }, '')
}

export const reloadForWalletReset = (network: Network) => {
  const ticket = crypto.randomUUID()
  writeResetState(network, ticket)
  const authorizeReload = (event: PageTransitionEvent) => {
    if (!event.isTrusted || event.persisted) return
    try {
      sessionStorage.setItem(resetKey, JSON.stringify({ ticket, network, expires: Date.now() + 60_000 }))
    } catch { /* The next document will require confirmation. */ }
  }
  window.addEventListener('pagehide', authorizeReload, { once: true })
  try {
    window.location.reload()
  } catch (error) {
    window.removeEventListener('pagehide', authorizeReload)
    writeResetState(network)
    throw error
  }
}

export const takeResetIntent = (): ResetIntent | undefined => {
  const state = history.state?.[resetKey]
  if (!state) return
  const { network } = walletDbScope(state.network)
  // Consume the authorization before the first await or lock request. The
  // remaining entry can only prompt the user to confirm a new attempt.
  writeResetState(network)
  let authorized = false
  try {
    const value = sessionStorage.getItem(resetKey)
    sessionStorage.removeItem(resetKey)
    const grant = value ? JSON.parse(value) : null
    const navigation = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined
    authorized = window.top === window && navigation?.type === 'reload' &&
      typeof state.ticket === 'string' && state.ticket === grant?.ticket && network === grant.network &&
      Number.isFinite(grant.expires) && Date.now() <= grant.expires
  } catch { /* An unavailable or invalid grant cannot authorize deletion. */ }
  return { network, authorized }
}

export const clearResetIntent = (completed = false) => {
  if (completed) {
    history.replaceState(null, '', '#/')
    return
  }
  const state = { ...history.state }
  delete state[resetKey]
  history.replaceState(state, '')
}

type DeleteResult = 'deleted' | 'failed'

const deleteWalletDb = (name: string, progress: (blocked: boolean) => void): Promise<DeleteResult> => new Promise(resolve => {
  progress(false)
  const request = indexedDB.deleteDatabase(name)
  request.onsuccess = () => resolve('deleted')
  request.onerror = () => resolve('failed')
  // The original request can still complete when the connection closes.
  request.onblocked = () => progress(true)
})

// Call only from wallet-bootstrap under the original instance lock, before
// either the main module or WASM can open a connection in this document.
export const deleteWalletScope = async (network: Network, progress: (blocked: boolean) => void): Promise<DeleteResult> => {
  const { auth, wallet } = walletDbScope(network)
  const result = await deleteWalletDb(auth, progress)
  return result === 'deleted' ? deleteWalletDb(wallet, progress) : result
}

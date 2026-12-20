import { Network } from '@/types'
import { clearSessionDappGrants } from './authorized-origins'
import { beginWalletIdentityTransition, getWalletIdentityState, sealWalletIdentity } from './identity-boundary'
import { isWalletResetting, isWalletSessionUnlocked, sealWalletSession, setWalletRuntimeUnlocked, setWalletSessionUnlocked } from './walletSession'
import { walletStorage } from './walletStorage'
import { boundWalletNetwork } from './storage-adapter'
import { reloadForWalletReset } from './wallet-reset'
import walletManager from '@/utils/sat20'
import { isRegtestBuild } from '@/utils/networkMode'

let selectionPending = false
let reloadTask: Promise<void> | undefined

export const beginLocalWalletReset = async (network: Network): Promise<void> => {
  if (isWalletResetting() || selectionPending || reloadTask || getWalletIdentityState().phase !== 'READY' ||
    !walletStorage.getValue('hasWallet') || !walletStorage.getValue('locked') || isWalletSessionUnlocked() ||
    boundWalletNetwork() !== network || walletStorage.getValue('network') !== network) {
    throw new Error('The locked wallet is not ready to reset')
  }
  sealWalletSession()
  sealWalletIdentity()
  const [error] = await walletManager.release()
  if (error) throw error
  reloadForWalletReset(network)
}

// The identity boundary cancels requests and approvals before either tab calls this.
export const finishNetworkReload = (): Promise<void> => {
  reloadTask ??= (async () => {
    clearSessionDappGrants()
    setWalletSessionUnlocked(false)
    setWalletRuntimeUnlocked(false)
    walletStorage.setRuntimeLocked(true)
    try {
      walletManager.clearSettingsUTXORelease()
    } catch {
      console.warn('Wallet Settings authorization cleanup before reload failed')
    }
    try {
      const [error] = await walletManager.release()
      if (error) console.warn('Wallet shutdown before network reload failed:', error.message)
    } catch {
      console.warn('Wallet shutdown before network reload failed')
    } finally {
      window.location.reload()
    }
  })()
  return reloadTask
}

export const selectWalletNetwork = async (network: Network): Promise<boolean> => {
  if (isRegtestBuild || (network !== Network.MAINNET && network !== Network.TESTNET)) {
    throw new Error('Unsupported network for this wallet build')
  }
  const previousNetwork = walletStorage.getValue('network')
  if (selectionPending || reloadTask || isWalletResetting() || network === previousNetwork) return false
  const { generation, phase } = getWalletIdentityState()
  if (phase === 'REBUILDING' || phase === 'VERIFYING') {
    throw new Error('Wallet identity is changing')
  }

  const wasUnlocked = isWalletSessionUnlocked()
  selectionPending = true
  if (wasUnlocked) setWalletSessionUnlocked(false)
  try {
    await walletStorage.persistNetworkForReload(network, () => {
      if (getWalletIdentityState().generation !== generation) throw new Error('Wallet identity changed')
    })
  } catch (error) {
    if (wasUnlocked && !reloadTask && getWalletIdentityState().generation === generation &&
      walletStorage.getValue('network') === previousNetwork &&
      walletStorage.getValue('hasWallet') && !walletStorage.getValue('locked')) {
      setWalletSessionUnlocked(true)
    }
    selectionPending = false
    throw error
  }

  // The preference is durable and this page keeps its original scope until reload.
  beginWalletIdentityTransition(true)
  await finishNetworkReload()
  return true
}

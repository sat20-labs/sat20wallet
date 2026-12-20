import en from './locales/en.json'
import zh from './locales/zh.json'
import {
  clearResetIntent, deleteWalletScope, resetConfirmation, resetNetworkLabels, takeResetIntent,
} from './lib/wallet-reset'

const lockName = 'sat20-wallet-manager-v1'
const root = document.getElementById('app')
const locale = (navigator.language || 'en').toLowerCase().startsWith('zh') ? 'zh' : 'en'
const messages = locale === 'zh' ? zh : en
const copy = messages.pwaUi.bootstrap
const resetCopy = messages.pwaUi.localReset

let ownsLock = false
let statusNode: HTMLElement | undefined
let runChan: BroadcastChannel | undefined

const holdLock = () => new Promise(() => {})

const renderShell = (
  titleText: string, message: string, showFocus: boolean, showRetry: boolean, state: 'waiting' | 'error',
  retry = { label: copy.retry, run: () => window.location.reload() },
) => {
  if (!root) return
  const shell = document.createElement('main')
  shell.dataset.testid = 'wallet-startup-shell'
  shell.dataset.state = state
  shell.style.cssText = 'min-height:100vh;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:16px;background:#09090b;color:#f4f4f5;padding:24px;font-family:system-ui,sans-serif;text-align:center;'
  const heading = document.createElement('h1')
  heading.dataset.testid = 'wallet-startup-title'
  heading.textContent = titleText
  statusNode = document.createElement('p')
  statusNode.dataset.testid = 'wallet-startup-status'
  statusNode.dataset.state = state
  statusNode.setAttribute('role', 'status')
  statusNode.textContent = message
  shell.append(heading, statusNode)
  if (showFocus) {
    const button = document.createElement('button')
    button.type = 'button'
    button.dataset.testid = 'wallet-focus-existing'
    button.disabled = !runChan
    button.textContent = copy.focus
    button.style.cssText = 'padding:10px 20px;border:1px solid currentColor;border-radius:6px;cursor:pointer;'
    button.addEventListener('click', () => {
      runChan?.postMessage({ type: 'focus' })
      if (statusNode) {
        statusNode.dataset.state = 'focus-requested'
        statusNode.textContent = copy.focusRequested
      }
    })
    shell.append(button)
  }
  if (showRetry) {
    const button = document.createElement('button')
    button.type = 'button'
    button.dataset.testid = 'wallet-retry-startup'
    button.textContent = retry.label
    button.style.cssText = 'padding:10px 20px;border:1px solid currentColor;border-radius:6px;cursor:pointer;'
    button.addEventListener('click', retry.run)
    shell.append(button)
  }
  root.replaceChildren(shell)
  return shell
}

const showResetFailure = (message: string) =>
  renderShell(resetCopy.title, message, false, true, 'error', {
    label: resetCopy.reviewAgain, run: () => window.location.reload(),
  })

const confirmResetAgain = (network: string): Promise<void> => new Promise(resolve => {
  const shell = renderShell(resetCopy.title, resetCopy.incomplete, false, false, 'error')
  if (!shell) return
  const form = document.createElement('form')
  form.style.cssText = 'display:grid;gap:12px;justify-items:center;'
  const selected = Object.assign(document.createElement('p'), {
    textContent: resetCopy.network.replace('{network}', network),
  })
  const warning = Object.assign(document.createElement('p'), { textContent: resetCopy.warning })
  const label = Object.assign(document.createElement('label'), {
    htmlFor: 'wallet-reset-confirmation', textContent: resetCopy.confirmation,
  })
  const input = Object.assign(document.createElement('input'), {
    id: label.htmlFor, type: 'text', autocomplete: 'off', spellcheck: false,
  })
  const button = Object.assign(document.createElement('button'), {
    type: 'submit', textContent: resetCopy.confirm, disabled: true,
  })
  input.addEventListener('input', () => { button.disabled = input.value !== resetConfirmation })
  form.addEventListener('submit', event => {
    event.preventDefault()
    if (input.value === resetConfirmation) resolve()
  })
  form.append(selected, warning, label, input, button)
  shell.append(form)
  input.focus()
})

const resetBeforeStart = async (intent: NonNullable<ReturnType<typeof takeResetIntent>>): Promise<boolean> => {
  try {
    const { walletStorage } = await import('./lib/walletStorage')
    await walletStorage.initializeState()
    if (window.top !== window || walletStorage.getValue('network') !== intent.network) {
      renderShell(resetCopy.title, resetCopy.networkChanged, false, true, 'error', {
        label: resetCopy.openWallet,
        run: () => {
          clearResetIntent()
          window.location.reload()
        },
      })
      return false
    }
    if (!intent.authorized) {
      await confirmResetAgain(messages.networkSelect[resetNetworkLabels[intent.network]])
    }
    renderShell(resetCopy.title, resetCopy.working, false, false, 'waiting')
    const result = await deleteWalletScope(intent.network, blocked => {
      if (statusNode) statusNode.textContent = blocked ? resetCopy.databaseBlocked : resetCopy.working
    })
    if (result !== 'deleted') {
      showResetFailure(resetCopy.incomplete)
      return false
    }
    clearResetIntent(true)
    return true
  } catch {
    showResetFailure(resetCopy.incomplete)
    return false
  }
}

try {
  if (typeof BroadcastChannel === 'function') runChan = new BroadcastChannel('sat20-wallet-run-v1')
} catch {
  runChan = undefined
}

runChan?.addEventListener('message', event => {
  const data = event.data
  if (ownsLock && data?.type === 'focus') {
    try { window.focus() } catch { /* Focus is controlled by the browser. */ }
  }
})

window.addEventListener('pageshow', event => {
  if ((event as PageTransitionEvent).persisted) {
    document.documentElement.inert = true
    window.location.reload()
  }
})

const lockManager = (navigator as Navigator & { locks?: LockManager }).locks
let resetIntent: ReturnType<typeof takeResetIntent>
let resetSetupFailed = false
try {
  resetIntent = takeResetIntent()
} catch {
  resetSetupFailed = true
}
if (resetSetupFailed) {
  // A bad handoff must never start a reset or open the wallet over it.
  renderShell(resetCopy.title, resetCopy.networkChanged, false, true, 'error', {
    label: resetCopy.openWallet,
    run: () => {
      clearResetIntent()
      window.location.reload()
    },
  })
} else if (!lockManager) {
  renderShell(copy.unsupportedTitle, copy.unsupportedMessage, false, true, 'error')
} else {
  const busyTimer = setTimeout(() => renderShell(copy.busyTitle, copy.busyMessage, true, true, 'waiting'), 1000)
  void lockManager.request(lockName, { mode: 'exclusive', ...(resetIntent ? { ifAvailable: true } : {}) }, async lock => {
    clearTimeout(busyTimer)
    if (!lock) {
      if (resetIntent) showResetFailure(resetCopy.instanceBusy)
      else renderShell(copy.lockErrorTitle, copy.lockErrorMessage, false, true, 'error')
      return
    }
    ownsLock = true
    if (resetIntent && !await resetBeforeStart(resetIntent)) {
      await holdLock()
      return
    }
    if (statusNode) root?.replaceChildren()
    try {
      await import('./main')
    } catch (error) {
      console.error('Wallet entry failed while holding the instance lock:', error)
      try { renderShell(copy.lockErrorTitle, copy.startErrorMessage, false, true, 'error') } catch {}
    }
    await holdLock()
  }).catch(error => {
    clearTimeout(busyTimer)
    console.error('Wallet instance lock request failed:', error)
    try { renderShell(copy.lockErrorTitle, copy.lockErrorMessage, false, true, 'error') } catch {}
  })
}

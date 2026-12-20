import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { versionPolicy, policyRevision } from '@/utils/pwaVersionPolicy'
import { useToast } from '@/components/ui/toast-new/use-toast'

const APP_CACHE_PREFIX = 'sat20-wallet-pwa-'
const UPDATE_TIMEOUT_MS = 60000
const updatePhase = ref<'starting' | 'installing' | 'activating' | null>(null)

const untilAbort = async <T>(work: Promise<T>, signal: AbortSignal): Promise<T> => {
  let abort: () => void = () => {}
  const deadline = new Promise<never>((_, reject) => {
    abort = () => reject(signal.reason)
    if (signal.aborted) abort()
    else signal.addEventListener('abort', abort, { once: true })
  })
  try {
    return await Promise.race([work, deadline])
  } finally {
    signal.removeEventListener('abort', abort)
  }
}

const readWorkerRelease = async (worker: ServiceWorker, signal: AbortSignal) => {
  const channel = new MessageChannel()
  try {
    const response = new Promise<string | undefined>(resolve => {
      channel.port1.onmessage = ({ data }) => resolve(data?.releaseId)
      worker.postMessage({ type: 'GET_RELEASE_STATE' }, [channel.port2])
    })
    return await untilAbort(response, signal)
  } finally {
    channel.port1.close()
  }
}

const findUpdateWorker = async (registration: ServiceWorkerRegistration, signal: AbortSignal) => {
  if (registration.installing) return registration.installing
  const waiting = registration.waiting
  let onUpdateFound: () => void = () => {}
  const found = new Promise<ServiceWorker>(resolve => {
    onUpdateFound = () => {
      const worker = registration.installing || (registration.waiting !== waiting ? registration.waiting : null)
      if (worker) resolve(worker)
    }
    registration.addEventListener('updatefound', onUpdateFound)
  })
  try {
    // An already running browser job may queue this request behind its install.
    // Observe updatefound immediately instead of waiting for that queued request.
    const checked = registration.update().then(() => registration.installing || registration.waiting || registration.active)
    return await untilAbort(Promise.race([found, checked]), signal)
  } finally {
    registration.removeEventListener('updatefound', onUpdateFound)
  }
}

export function usePwaUpdate() {
  const { t } = useI18n()
  const { toast } = useToast()
  const isUpdating = computed(() => {
    void policyRevision.value
    return updatePhase.value !== null || versionPolicy.updating
  })
  const isWaitingForOperations = computed(() => {
    void policyRevision.value
    return versionPolicy.updating && versionPolicy.activeWrites > 0
  })
  const updateStatus = computed(() => {
    if (updatePhase.value === 'installing') return 'setting.updateInstalling'
    if (updatePhase.value === 'activating') {
      return isWaitingForOperations.value ? 'setting.updateWaitingOperations' : 'setting.updateActivating'
    }
    return 'setting.updating'
  })

  const clearAppShellCache = async () => {
    if (!('caches' in window)) {
      return
    }

    const keys = await caches.keys()
    await Promise.all(
      keys
        .filter((key) => key.startsWith(APP_CACHE_PREFIX))
        .map((key) => caches.delete(key))
    )
  }

  const awaitWorkerState = async (
    worker: ServiceWorker, ready: (state: ServiceWorkerState) => boolean, signal?: AbortSignal,
  ) => {
    let onStateChange: () => void = () => {}
    const reached = new Promise<void>((resolve, reject) => {
      onStateChange = () => {
        try {
          signal?.throwIfAborted()
          if (worker.state === 'redundant') throw new Error(t('pwaUi.update.redundant'))
          if (ready(worker.state)) resolve()
        } catch (error) {
          reject(error)
        }
      }
      worker.addEventListener('statechange', onStateChange)
      onStateChange()
    })
    try {
      await (signal ? untilAbort(reached, signal) : reached)
    } finally {
      worker.removeEventListener('statechange', onStateChange)
    }
  }

  const reloadApp = async () => {
    if (isUpdating.value) {
      return
    }

    const release = versionPolicy.remote
    if (!release || !versionPolicy.isNew(release)) throw new Error(t('pwaUi.update.noWorker'))
    const targetReleaseId = `${release.version}-${release.buildId || ''}`
    let signal: AbortSignal | undefined = AbortSignal.timeout(UPDATE_TIMEOUT_MS)
    updatePhase.value = 'starting'
    let holdsWriteGate = false
    try {
      if (!('serviceWorker' in navigator)) {
        throw new Error(t('pwaUi.update.unavailable'))
      }

      const existing = await untilAbort(navigator.serviceWorker.getRegistration(), signal)
      if (!existing && import.meta.env.DEV) {
        throw new Error(t('pwaUi.update.unregistered'))
      }
      const base = import.meta.env.BASE_URL
      const registration = existing ?? await untilAbort(navigator.serviceWorker.register(
        `${base}service-worker.js`, { scope: base },
      ), signal)
      const initialWaiting = registration.installing ? null : registration.waiting
      const worker = existing ? await findUpdateWorker(registration, signal)
        : registration.installing || registration.waiting || registration.active
      if (!worker) throw new Error(t('pwaUi.update.noWorker'))

      if (worker.state === 'parsed') await awaitWorkerState(worker, state => state !== 'parsed', signal)
      signal = undefined
      if (worker.state === 'installing') {
        updatePhase.value = 'installing'
        await awaitWorkerState(worker, state => state !== 'installing')
      }

      // Downloading is passive. Only close the wallet write gate once this release can be activated.
      signal = AbortSignal.timeout(UPDATE_TIMEOUT_MS)
      updatePhase.value = 'activating'
      const ensureCurrent = (candidate: ServiceWorker) => {
        if (candidate.state === 'redundant') throw new Error(t('pwaUi.update.redundant'))
        if (registration.waiting !== candidate && registration.active !== candidate) throw new Error(t('pwaUi.update.noWorker'))
      }
      ensureCurrent(worker)
      let releaseId = await readWorkerRelease(worker, signal)
      ensureCurrent(worker)
      let selected = worker
      const active = registration.active
      // Only a pre-existing, different waiting release can yield to an already active target.
      if (releaseId && releaseId !== targetReleaseId && worker === initialWaiting &&
          registration.waiting === worker && !registration.installing && active) {
        selected = active
        releaseId = await readWorkerRelease(active, signal)
      }
      if (releaseId !== targetReleaseId) throw new Error(t('pwaUi.update.noWorker'))
      ensureCurrent(selected)
      signal.throwIfAborted()
      const drain = versionPolicy.waitForUpdate(signal)
      holdsWriteGate = true
      await drain
      ensureCurrent(selected)
      let requested = false
      await awaitWorkerState(selected, state => {
        if (state === 'installed' && !requested) {
          requested = true
          selected.postMessage({ type: 'SAT20_ACTIVATE_UPDATE' })
        }
        return state === 'activated'
      }, signal)
      const isActive = () => registration.active === selected && selected.state === 'activated'
      if (!isActive() || await readWorkerRelease(selected, signal) !== targetReleaseId || !isActive()) {
        throw new Error(t('pwaUi.update.noWorker'))
      }
      window.location.reload()
    } catch (error) {
      if (holdsWriteGate) versionPolicy.updateFailed()
      updatePhase.value = null
      if (signal?.aborted && error === signal.reason) throw new Error(t('pwaUi.update.timedOut'))
      throw error
    }
  }

  const notifyUpdateAvailable = (description?: string) => {
    toast({
      variant: 'info',
      title: t('pwaUi.update.available'),
      description: description || t('pwaUi.update.installHint'),
      duration: 15000,
      action: {
        label: t('pwaUi.update.now'),
        onClick: () => {
          void reloadApp().catch((error) => {
            console.warn('PWA update failed:', error)
            toast({ variant: 'destructive', title: t('setting.updateFailed'), description: error.message })
          })
        },
      },
    })
  }

  return {
    isUpdating,
    isWaitingForOperations,
    updateStatus,
    clearAppShellCache,
    reloadApp,
    notifyUpdateAvailable,
  }
}

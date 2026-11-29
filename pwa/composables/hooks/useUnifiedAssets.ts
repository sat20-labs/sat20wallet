import { computed } from 'vue'
import { useL1Assets } from './useL1Assets'
import { useRgb11Assets } from './useRgb11Assets'

interface UseAssetQueryOptions {
  enabled?: boolean | { value: boolean }
}

export const useUnifiedAssets = (options: UseAssetQueryOptions = {}) => {
  const requestedEnabled = computed(() => {
    const enabled = options.enabled
    if (typeof enabled === 'boolean') return enabled
    return enabled?.value ?? true
  })

  const rgb11 = useRgb11Assets({ enabled: requestedEnabled })
  const l1 = useL1Assets({ enabled: requestedEnabled })

  const refreshUnifiedAssets = async (refreshOptions: any = {}) => {
    // RGB's detail view is independent of the indexer's balance summary.
    await Promise.all([
      l1.refreshL1Assets(refreshOptions),
      rgb11.refreshRGB11Assets().catch(error => {
        console.warn('Could not refresh the local RGB11 view:', error)
      }),
    ])
  }

  return {
    loading: computed(() => rgb11.loading.value || l1.loading.value),
    error: rgb11.error,
    refreshL1Assets: refreshUnifiedAssets,
    refreshUnifiedAssets,
  }
}

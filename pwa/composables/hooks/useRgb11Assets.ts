import { computed, onScopeDispose, watch } from 'vue'
import { useQuery } from '@tanstack/vue-query'
import { storeToRefs } from 'pinia'
import walletManager from '@/utils/sat20'
import { useGlobalStore, useRGB11Store, useWalletStore } from '@/store'
import { useAccountManagementStore } from '@/store/accountManagement'
import { parseRGB11AssetName, type RGBView, type RGBAssetView } from '@/utils/walletViews'

interface UseAssetQueryOptions {
  enabled?: boolean | { value: boolean }
}

export const decorateRGB11AssetItems = (items: RGBAssetView[]) => items.flatMap(item => {
  const name = parseRGB11AssetName(item.asset)
  if (!name) return []
  return [{ ...item, ...name, id: item.asset, key: item.asset, asset_key: item.asset,
    label: name.ticker, symbol: item.canonical_name || item.name || 'RGB', display_name: item.name,
    amount: item.available, balance: item.available, utxos: [], available_amount: item.available, pending_amount: item.pending }]
})

export const useRgb11Assets = (options: UseAssetQueryOptions = {}) => {
  const walletStore = useWalletStore()
  const globalStore = useGlobalStore()
  const rgb11Store = useRGB11Store()
  const { walletId, accountIndex, network, address } = storeToRefs(walletStore)
  const { env } = storeToRefs(globalStore)
  const { rgb11WriteAllowed } = storeToRefs(useAccountManagementStore())

  const queryEnabled = computed(() => {
    const enabled = options.enabled
    if (typeof enabled === 'boolean') return enabled
    return enabled?.value ?? true
  })

  const stateQuery = useQuery({
    queryKey: ['rgb11-state', walletId, accountIndex, network, address, env],
    networkMode: 'always', // getRGB11View reads the wallet's local records, including while offline.
    queryFn: async (): Promise<RGBView> => {
      const [err, result] = await walletManager.getRGB11View()
      if (err) throw err
      if (!result) throw new Error('RGB wallet state is unavailable')
      return result
    },
    enabled: computed(() => queryEnabled.value && !!walletId.value && !!address.value),
    staleTime: 0,
  })

  watch(
    () => stateQuery.data.value,
    (state) => {
      if (!state || state.lock_scope.network !== network.value ||
        String(state.lock_scope.wallet_id) !== String(walletId.value) ||
        state.lock_scope.account_index !== Number(accountIndex.value)) return
      rgb11Store.setState(state)
    },
    { deep: true, immediate: true }
  )

  watch(
    () => stateQuery.error.value,
    (error) => {
      rgb11Store.setError(error instanceof Error ? error.message : String(error || ''))
    },
    { immediate: true }
  )

  const refetchLocalState = () => {
    if (queryEnabled.value && walletId.value && address.value) {
      void stateQuery.refetch()
    }
  }
  watch([walletId, accountIndex, network, address, env], () => rgb11Store.reset(), { flush: 'sync' })
  window.addEventListener('sat20:l1-assets-updated', refetchLocalState)
  watch(rgb11WriteAllowed, refetchLocalState)
  onScopeDispose(() => {
    window.removeEventListener('sat20:l1-assets-updated', refetchLocalState)
  })

  return {
    loading: computed(() => stateQuery.isLoading.value),
    ready: computed(() => stateQuery.isSuccess.value),
    error: computed(() => stateQuery.error.value),
    refreshRGB11Assets: async () => {
      const result = await stateQuery.refetch()
      if (result.error) throw result.error
    },
  }
}

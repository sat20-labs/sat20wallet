import { useQuery, useQueryClient, type QueryClient } from '@tanstack/vue-query'
import { computed, watch, onScopeDispose } from 'vue'
import { storeToRefs } from 'pinia'
import walletManager from '@/utils/sat20'
import { useGlobalStore, useL1Store, useWalletStore } from '@/store'
import { assetContextKey, isSameAssetContext, type AssetContext } from '@/lib/assetContext'
import { decimalText } from '@/utils/assetAmount'
import { mergeL1LocalDisplay, type L1DisplayReply } from '@/lib/l1Display'
interface AssetItem {
  id: string
  key: string
  protocol: string
  type: string
  label: string
  ticker: string
  utxos: string[]
  amount: number | string
  precision: number
  available_amount?: string
  locked_amount?: string
}

// 定义刷新选项接口
interface RefreshOptions {
  resetState?: boolean
  refreshSummary?: boolean
  clearCache?: boolean
}

interface UseAssetQueryOptions {
  enabled?: boolean | { value: boolean }
}

type AssetQueryContext = AssetContext & { chain: 'btc' }

interface SummaryQueryResult {
  context: AssetQueryContext
  response: L1DisplayReply
  localEpoch: number
}

const l1RefreshPromises = new Map<string, Promise<void>>()
// Query results outlive each component. All observers of that cache must
// compare the same clock, including split/wallet pages and a later remount.
const localDisplayClocks = new WeakMap<QueryClient, { epoch: number; required: Map<string, number> }>()

function localDisplayClock(client: QueryClient) {
  let clock = localDisplayClocks.get(client)
  if (!clock) {
    clock = { epoch: 0, required: new Map() }
    localDisplayClocks.set(client, clock)
  }
  return clock
}

export const useL1Assets = (options: UseAssetQueryOptions = {}) => {
  const assetsStore = useL1Store()
  const walletStore = useWalletStore()
  const globalStore = useGlobalStore()
  const { address, network, walletId, accountIndex } = storeToRefs(walletStore)
  const { env } = storeToRefs(globalStore)
  const queryClient = useQueryClient()
  const localClock = localDisplayClock(queryClient)

  let displayedOnline: SummaryQueryResult | undefined
  let localLane: { context: AssetQueryContext; epoch: number; reply: L1DisplayReply } | undefined
  const localUnknown: L1DisplayReply = {
    data: [], total_sats: null, public_status: 'unavailable', local_status: 'unavailable',
  }

  const queryEnabled = computed(() => {
    const enabled = options.enabled
    if (typeof enabled === 'boolean') return enabled
    return enabled?.value ?? true
  })

  const currentContext = (): AssetQueryContext | null => {
    if (!address.value || !network.value) return null
    return {
      env: env.value,
      network: network.value,
      chain: 'btc',
      walletId: walletId.value,
      accountIndex: accountIndex.value,
      address: address.value,
    }
  }

  const isCurrentContext = (context: AssetQueryContext) => isSameAssetContext(context, currentContext())
  const requiredLocalEpoch = (context: AssetQueryContext) => localClock.required.get(assetContextKey(context)) ?? 0

  const loadSummary = async (context: AssetQueryContext, cachedOnly = false): Promise<SummaryQueryResult> => {
    const startedDuring = localClock.epoch
    const [error, result] = await walletManager.getAssetSummary(context.address, cachedOnly)
    if (error) throw error
    if (!result || !Array.isArray(result.assets)) throw new Error('Missing L1 display data')
    return { context, localEpoch: startedDuring, response: {
      data: result.assets, public_status: result.public_status, local_status: result.local_status, total_sats: result.total_sats,
      white_pending: result.white_pending,
    } }
  }
  const summaryKey = (context: AssetQueryContext) =>
    ['summary-l1', context.env, context.network, 'btc', context.walletId, context.accountIndex, context.address] as const
  const summaryQuery = useQuery({
    queryKey: ['summary-l1', env, network, 'btc', walletId, accountIndex, address],
    queryFn: async (): Promise<SummaryQueryResult | null> => {
      const context = currentContext()
      return context ? loadSummary(context) : null
    },
    enabled: computed(() => queryEnabled.value && !!address.value && !!network.value),
  })

  const parseAssetSummary = (assets: any[]) => {
    const list: AssetItem[] = []
    for (const item of assets) {
      const precision = Number(item.Precision ?? item.Amount?.Precision ?? 0)
      const amountText = decimalText(item.Amount, precision)
      const key = item.Name.Protocol
        ? `${item.Name.Protocol}:${item.Name.Type}:${item.Name.Ticker}`
        : '::'
      if (!list.find((v) => v?.key === key)) {
        let label = item.Name.Type === 'e'
        ? `${item.Name.Ticker}（raresats）`
        : item.Name.Ticker;
        if (item.Name.Protocol === 'ordx' && item.Name.Type === 'n') {
          continue
        }
        list.push({
          id: key,
          key,
          protocol: item.Name.Protocol,
          type: item.Name.Type,
          label: label,
          ticker: item.Name.Ticker,
          utxos: [],
          amount: amountText,
          precision,
          available_amount: item.available_amount,
          locked_amount: item.locked_amount,
        })
      }
    }
    return list
  }

  // Store Updates
  const updateStoreAssets = (list: AssetItem[], totalSats: number | null) => {
    assetsStore.setSat20List(list.filter((item) => item?.protocol === 'ordx'))
    assetsStore.setRunesList(list.filter((item) => item?.protocol === 'runes'))
    assetsStore.setBrc20List(list.filter((item) => item?.protocol === 'brc20'))
    assetsStore.setOrdList(list.filter((item) => item?.protocol === 'ord'))
    const rgb11 = list.filter(item => item.protocol === 'rgb11')
    assetsStore.setRGB11List(rgb11)

    const plain = list.filter((item) => item?.protocol === '')
    assetsStore.setPlainList(plain)
    assetsStore.setPlainUtxos(plain?.[0]?.utxos || [])

    const uniqueTypes = [
      ...(plain?.length ? [{ label: 'Btc', value: 'btc' }] : []),
      ...(list.some((item) => item?.protocol === 'ordx')
        ? [{ label: 'ORDX', value: 'ordx' }]
        : []),
      ...(list.some((item) => item?.protocol === 'runes')
        ? [{ label: 'Runes', value: 'runes' }]
        : []),
      ...(rgb11.length ? [{ label: 'RGB', value: 'rgb11' }] : []),
    ]
    assetsStore.setUniqueAssetList(uniqueTypes)
    assetsStore.setTotalSats(totalSats)
  }

  const snapshotInput = computed(() => queryEnabled.value ? currentContext() : null)

  const showSummary = (reply: L1DisplayReply) => {
    const { data, total_sats, public_status, local_status } = reply
    updateStoreAssets(parseAssetSummary(data), total_sats == null ? null : Number(total_sats))
    assetsStore.setAssetList(data)
    assetsStore.setPublicStatus(public_status)
    assetsStore.setLocalStatus(local_status)
  }

  const applyOnline = (payload?: SummaryQueryResult | null) => {
    if (!payload?.context || !isCurrentContext(payload.context) || !queryEnabled.value || payload === displayedOnline) return
    displayedOnline = payload
    // The online promise can have captured its local rows before an
    // overlapping IndexedDB-backed local event. Its public rows are
    // still new; completion order alone does not rank the local evidence.
    const required = requiredLocalEpoch(payload.context)
    if (required > payload.localEpoch) {
      const currentLane = localLane && localLane.epoch >= required &&
        isSameAssetContext(localLane.context, payload.context) ? localLane.reply : localUnknown
      showSummary(mergeL1LocalDisplay(payload.response, currentLane))
      if (currentLane.white_pending) void summaryQuery.refetch({ cancelRefetch: false })
    } else {
      showSummary(payload.response)
    }
  }

  let localRead = 0
  const readLocalDisplay = async (isEvent: boolean) => {
    const context = currentContext()
    if (!queryEnabled.value || !context) return
    const key = summaryKey(context)
    const onlineAtStart = queryClient.getQueryState<SummaryQueryResult>(key)
    const request = ++localRead
    if (isEvent) {
      localClock.required.set(assetContextKey(context), ++localClock.epoch)
      localLane = undefined
    }
    const startedDuring = localClock.epoch
    const publish = (reply: L1DisplayReply) => {
      const required = requiredLocalEpoch(context)
      if (request !== localRead || !isCurrentContext(context) || !queryEnabled.value || startedDuring < required) return
      const onlineState = queryClient.getQueryState<SummaryQueryResult>(key)
      const online = onlineState?.data
      const onlineAdvanced = online && (online !== onlineAtStart?.data || onlineState?.dataUpdateCount !== onlineAtStart?.dataUpdateCount)
      if (online && onlineAdvanced && online.localEpoch >= required) {
        applyOnline(online)
        return
      }
      localLane = { context, epoch: startedDuring, reply }
      displayedOnline = online
      showSummary(mergeL1LocalDisplay(online?.response, reply))
      if (reply.white_pending && reply.public_status === 'cached') void summaryQuery.refetch({ cancelRefetch: false })
    }
    try {
      const payload = await loadSummary(context, true)
      publish(payload.response)
    } catch {
      publish(localUnknown)
    }
  }
  const onLocalAssetUpdate = () => { void readLocalDisplay(true) }

  watch(snapshotInput, (context) => {
    localRead += 1
    displayedOnline = undefined
    localLane = undefined
    assetsStore.reset()
    if (!context) return
    applyOnline(queryClient.getQueryData<SummaryQueryResult>(summaryKey(context)))
    // The SDK's local asset view is the source, independent of browser
    // snapshots and of how long the public summary query takes.
    void readLocalDisplay(false)
  }, { immediate: true, flush: 'sync' })
  watch(() => summaryQuery.data.value, applyOnline, { immediate: true })

  /**
   * 刷新所有资产数据
   * @param {RefreshOptions} options - 刷新选项
   * @param {boolean} options.resetState - 是否重置状态，默认为 true
   * @param {boolean} options.refreshSummary - 是否刷新摘要数据，默认为 true
   * @param {boolean} options.clearCache - 是否清除缓存，默认为 true
   * @returns {Promise<void>}
   */
  const refreshL1Assets = async (options: RefreshOptions = {}) => {
    const context = currentContext()
    if (!context) return
    const refreshKey = assetContextKey(context)
    const existing = l1RefreshPromises.get(refreshKey)
    if (existing) return existing

    const refreshPromise = (async () => {
      const {
        resetState = true,
        refreshSummary = true,
        clearCache = true,
      } = options

      if (clearCache && refreshSummary) {
        await queryClient.invalidateQueries({ queryKey: ['summary-l1'], refetchType: 'none' })
      }

      if (resetState) {
        await readLocalDisplay(true)
      }

      if (queryEnabled.value && refreshSummary && isCurrentContext(context)) {
        await summaryQuery.refetch()
      }
    })().finally(() => {
      l1RefreshPromises.delete(refreshKey)
    })

    l1RefreshPromises.set(refreshKey, refreshPromise)
    return refreshPromise
  }

  if (typeof window !== 'undefined') {
    window.addEventListener('sat20:l1-assets-updated', onLocalAssetUpdate)
    onScopeDispose(() => {
      localRead += 1
      window.removeEventListener('sat20:l1-assets-updated', onLocalAssetUpdate)
    })
  }

  return {
    loading: computed(() => summaryQuery.isLoading.value),
    refreshL1Assets,
  }
}

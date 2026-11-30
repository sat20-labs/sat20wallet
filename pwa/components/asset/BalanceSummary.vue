<template>
  <div class="space-y-4 relative mt-2">
    <!-- Total Balance -->
    <div v-if="!publicChannel" class="text-center relative group">
      <p class="text-base font-bold text-zinc-500">{{ $t(selectedChain === 'channel' ? 'walletChannel.shareLabel' : 'balanceSummary.totalBalance') }}</p>
      <h2 class="text-3xl font-semibold text-zinc-300" @mouseenter="balanceMouseEnter"
        @mouseleave="showDetails = false">
        {{ selectedChain === 'channel'
          ? (channel ? formatMaybeHidden(`${formatBalance(btcBalance.total, network, false)} / ${formatBalance(channelStore.channelSats, network)}`) : '—')
          : formatMaybeHidden(formatBalance(btcBalance.total, network)) }}
      </h2>

      <!-- Balance Details (显示在悬停时) -->
      <div v-if="showDetails && selectedChain !== 'channel'"
        class="absolute left-1/2 transform -translate-x-1/2 w-60 mt-2 p-4 bg-zinc-800 border border-zinc-700 rounded-lg shadow-lg space-y-2 z-10">
        <div class="flex justify-between">
          <span class="text-sm text-muted-foreground">{{ $t('balanceSummary.available') }}</span>
          <span class="text-sm text-zinc-400">{{ formatMaybeHidden(formatBalance(abailableSats.availableAmt, network))
          }}</span>
        </div>
        <div class="flex justify-between">
          <span class="text-sm text-muted-foreground">{{ $t('balanceSummary.unavailable') }}</span>
          <span class="text-sm text-zinc-400">{{ formatMaybeHidden(formatBalance(btcBalance.total - Number(abailableSats.availableAmt), network)) }}</span>

        </div>
        <div class="flex justify-between">
          <span class="text-sm text-muted-foreground">{{ $t('balanceSummary.total') }}</span>
          <span class="text-sm text-zinc-400">{{ formatMaybeHidden(formatBalance(btcBalance.total, network)) }}</span>
        </div>

      </div>

      <!-- Action Buttons -->
      <div class="grid grid-cols-4 gap-2 mt-4">
        <Button v-for="button in filteredButtons" :key="button.label" :disabled="selectedChain === 'channel' && (button.action === 'history' ? !props.mempoolUrl : !channel || channel.status !== 16 || !!channel.pendingSplicing)" variant="outline"
          class="h-auto min-h-16 min-w-0 rounded-lg border border-zinc-700 bg-zinc-700/40 px-1 py-2 text-xs text-zinc-300 hover:bg-zinc-700"
          @click="handleAction(button.action)">
          <ChannelActionLabel :action="button.action" :icon="button.icon" :label="$t(`balanceSummary.${button.label}`)" stacked />
        </Button>
      </div>

      <!-- Asset Operation Dialog -->
      <AssetOperationDialog v-model:open="showDialog" :title="$t('assetOperationDialog.sendAsset')"
        :description="operationDescription" :amount="operationAmount" :address="operationAddress" :chain="selectedChain"
        :max-amount="maxAmount" operation-type="send" :asset-type="selectedAsset?.type"
        :asset-ticker="selectedAsset?.label" :asset-key="selectedAsset?.key ?? '::'" :network-fee="sendNetworkFee"
        :total-spend="sendTotalSpend" @update:amount="operationAmount = $event"
        @update:address="operationAddress = $event" @confirm="handleOperationConfirm" />
    </div>

  </div>

</template>

<script setup lang="ts">
import { ref, computed, watch, nextTick } from 'vue'
import { storeToRefs } from 'pinia'
import { openLink } from '@/utils/browser'
import { Button } from '@/components/ui/button'
import { useChannelStore, useL1Store, useL2Store, useWalletStore } from '@/store'
import { useAssetActions } from '@/composables/useAssetActions'
import AssetOperationDialog from '@/components/wallet/AssetOperationDialog.vue'
import ChannelActionLabel from '@/components/asset/ChannelActionLabel.vue'
import { useToast } from '@/components/ui/toast-new'
import { useGlobalStore } from '@/store/global'
import { useI18n } from 'vue-i18n'
import sat20 from '@/utils/sat20'
import { useQuery } from '@tanstack/vue-query'
import { assetContextKey } from '@/lib/assetContext'
import { validateSendDispatch } from '@/utils/sendAmount'

const { t } = useI18n()
const { toast } = useToast()
const l1Store = useL1Store()
const l2Store = useL2Store()
const walletStore = useWalletStore()
const channelStore = useChannelStore()
const globalStore = useGlobalStore()

const { l1Send, l2Send, handleError } = useAssetActions()

// Props
const props = defineProps<{
  selectedChain: string | 'bitcoin' | 'channel' | 'satoshinet'
  mempoolUrl: string
}>()

// Dialog State
const showDialog = ref(false)
const operationAmount = ref('')
const operationAddress = ref('')
type CrossAction = 'deposit' | 'withdraw' | 'lock' | 'unlock' | 'splicing_in' | 'splicing_out'
type WalletAction = CrossAction | 'send' | 'history'
const emit = defineEmits<{ (event: 'asset-action', action: CrossAction, asset: any): void }>()
const selectedAsset = ref<any>(null)
const openedSendScope = ref('')
const { address, network, btcFeeRate, walletId, accountIndex } = storeToRefs(walletStore)
const { env, hideBalance } = storeToRefs(globalStore)
const abailableSats = ref<{
  availableAmt: string | number,
  lockedAmt: string | number
}>({
  availableAmt: 0,
  lockedAmt: 0
})
const { channel, fundingView } = storeToRefs(channelStore)
const publicChannel = computed(() => selectedChain.value === 'channel' && fundingView.value?.state === 'public')

// 按钮配置
const buttons: { label: string, icon?: string, action: WalletAction, chains: string[] }[] = [
  { label: 'Send', icon: 'lucide:send', action: 'send', chains: ['Bitcoin', 'SatoshiNet'] },
  { label: 'Splicing in', action: 'splicing_in', chains: ['Bitcoin'] },
  { label: 'Deposit', action: 'deposit', chains: ['Bitcoin'] },
  { label: 'Splicing out', action: 'splicing_out', chains: ['Channel'] },
  { label: 'Lock', icon: 'lucide:lock', action: 'lock', chains: ['SatoshiNet'] },
  { label: 'Withdraw', action: 'withdraw', chains: ['SatoshiNet'] },
  { label: 'Unlock', icon: 'lucide:unlock', action: 'unlock', chains: ['Channel'] },
  { label: 'History', icon: 'lucide:clock', action: 'history', chains: ['Bitcoin', 'Channel', 'SatoshiNet'] },
]

// 查询方法
const availableSatsContextKey = computed(() => assetContextKey({
  env: env.value,
  network: network.value,
  chain: props.selectedChain.toLowerCase(),
  walletId: walletId.value,
  accountIndex: accountIndex.value,
  address: address.value || '',
}))
const selectedChain = computed(() => (props.selectedChain || 'bitcoin').toLowerCase())
const sendScope = () => `${walletStore.rootAccountId}|${availableSatsContextKey.value}`
// This entry sends native sats only; other assets use AssetList's precision lookup.
const isNativeSats = (asset: any) => asset?.protocol === '' && asset.key === '::' && asset.id === '::' && asset.type === '*'
// The current SDK's CalcFee_SatsNet returns DEFAULT_FEE_SATSNET for native sends.
const SATOSHINET_NATIVE_SEND_FEE_SATS = 10n
const exactSats = (value: unknown) => {
  if (typeof value === 'number' && (!Number.isSafeInteger(value) || value < 0)) return undefined
  return (typeof value === 'string' || typeof value === 'number') && /^\d+$/.test(String(value))
    ? String(value) : undefined
}
const sendBalanceSnapshot = ref<{ scope: string, availableAmt: string } | null>(null)

const fetchAbailableSats = async () => {
  const contextKey = availableSatsContextKey.value
  const queryAddress = address.value
  if (!queryAddress) throw new Error(t('walletComponents.walletAddressUnavailable'))
  if (props.selectedChain.toLowerCase() === 'channel') {
    return { contextKey, balance: { availableAmt: channelStore.totalSats, lockedAmt: 0 } }
  }
  const handler = props.selectedChain.toLowerCase() === 'bitcoin' ? sat20.getAssetAmount : sat20.getAssetAmount_SatsNet
  const [err, res] = await handler.bind(sat20)(queryAddress, '::')
  console.log('fetchAbailableSats', err, res);
  if (err || !res) {
    throw err || new Error(t('walletComponents.emptyAmount'))
  }
  return {
    contextKey,
    balance: {
      availableAmt: res.availableAmt,
      lockedAmt: res.lockedAmt
    }
  }
}

// useQuery 低频获取，鼠标查看详情时会立即刷新一次。
const { data: abailableSatsQuery, refetch: refetchAbailableSats } = useQuery({
  queryKey: [
    'abailableSats',
    availableSatsContextKey,
  ],
  queryFn: fetchAbailableSats,
  refetchInterval: 60 * 1000,
  enabled: computed(() => !!address.value),
})
console.log('abailableSatsQuery', abailableSatsQuery);

watch(availableSatsContextKey, () => {
  abailableSats.value = { availableAmt: 0, lockedAmt: 0 }
  sendBalanceSnapshot.value = null
}, { flush: 'sync' })

watch(abailableSatsQuery, (val) => {
  console.log('abailableSatsQuery', val);
  if (val?.contextKey === availableSatsContextKey.value) {
    abailableSats.value = val.balance
    const availableAmt = exactSats(val.balance.availableAmt)
    if (availableAmt !== undefined) {
      sendBalanceSnapshot.value = { scope: sendScope(), availableAmt }
    }
  }
}, { immediate: true, deep: true })

// balanceMouseEnter 立即刷新
const balanceMouseEnter = async () => {
  await nextTick()
  showDetails.value = true;
  refetchAbailableSats()
}

const refreshSendBalance = async () => {
  const scope = sendScope()
  const result = await refetchAbailableSats()
  const payload = result?.data
  const availableAmt = payload?.contextKey === availableSatsContextKey.value
    ? exactSats(payload.balance.availableAmt) : undefined
  if (scope !== sendScope() || availableAmt === undefined) return undefined
  sendBalanceSnapshot.value = { scope, availableAmt }
  return availableAmt
}
const exactAvailableSendSats = computed(() => {
  const snapshot = sendBalanceSnapshot.value
  return snapshot?.scope === sendScope() ? snapshot.availableAmt : undefined
})
const availableSendSats = computed(() => {
  const value = exactAvailableSendSats.value
  if (value === undefined) return undefined
  if (selectedChain.value !== 'satoshinet') return value
  const available = BigInt(value)
  return available >= SATOSHINET_NATIVE_SEND_FEE_SATS
    ? String(available - SATOSHINET_NATIVE_SEND_FEE_SATS) : '0'
})
const sendNetworkFee = computed(() => selectedChain.value === 'satoshinet'
  ? String(SATOSHINET_NATIVE_SEND_FEE_SATS) : undefined)
const sendTotalSpend = computed(() => {
  if (sendNetworkFee.value === undefined || !/^\d+$/.test(operationAmount.value)) return undefined
  return String(BigInt(operationAmount.value) + SATOSHINET_NATIVE_SEND_FEE_SATS)
})
const filteredButtons = computed(() => buttons.filter(button =>
  button.chains.some(chain => chain.toLowerCase() === selectedChain.value) &&
  (!publicChannel.value || button.action === 'history')
))
const maxAmount = availableSendSats

const operationDescription = computed(() => {
  if (!selectedAsset.value) return ''
  const asset = selectedAsset.value
  if (asset.type === '*') {
    return `BTC: ${String(abailableSats.value.availableAmt)} ${asset.label || 'sats'}`
  }
  const type = asset.type || 'BTC'
  const amount = asset.amount || 0
  return `${type}: ${Number(amount).toString()} ${asset.label || 'sats'}`
})

// Handle Action
const handleAction = async (action: WalletAction) => {
  if (action === 'history') {
    if (props.mempoolUrl) {
      try {
        await openLink(props.mempoolUrl) // 使用统一的链接打开函数
      } catch (error) {
        console.error('打开历史记录链接失败:', error)
        handleError(t('walletComponents.historyFailed'))
      }
    } else {
      handleError(t('walletComponents.mempoolUnavailable'))
    }
    return
  }
  if (action !== 'send') {
    const amount = abailableSats.value.availableAmt
    emit('asset-action', action, {
      id: '::', key: '::', label: 'BTC', type: '*', protocol: '', precision: 0, amount,
    })
    return
  }
  const asset = btcBalance.value.assets[0]
  if (!isNativeSats(asset) || !['bitcoin', 'satoshinet'].includes(selectedChain.value)) {
    handleError(t('walletComponents.satsUnavailable'))
    return
  }
  if (sendBalanceSnapshot.value?.scope !== sendScope()) {
    try {
      if (await refreshSendBalance() === undefined) {
        handleError(t('assetOperationDialog.amountErrors.unavailable'))
        return
      }
    } catch {
      handleError(t('assetOperationDialog.amountErrors.unavailable'))
      return
    }
  }
  console.log('action', action);
  console.log('action', asset);

  selectedAsset.value = asset
  openedSendScope.value = sendScope()

  operationAmount.value = '' // 重置金额
  operationAddress.value = '' // 重置地址
  showDialog.value = true
}

// Handle Operation Confirm
const handleOperationConfirm = async () => {
  if (!selectedAsset.value || !operationAmount.value) {
    toast({ title: t('walletComponents.error'), description: t('walletComponents.validAmount'), variant: 'destructive', duration: 600 })
    return
  }

  if (!operationAddress.value) {
    handleError(t('walletComponents.validAddress'))
    return
  }
  try {
    if (await refreshSendBalance() === undefined) {
      handleError(t('assetOperationDialog.amountErrors.unavailable'))
      return
    }
    const error = !isNativeSats(selectedAsset.value) || !isNativeSats(btcBalance.value.assets[0])
      ? 'unavailable'
      : validateSendDispatch(operationAmount.value, 0, availableSendSats.value, openedSendScope.value, sendScope())
    if (error) { handleError(t(`assetOperationDialog.amountErrors.${error}`)); return }

    const send = selectedChain.value === 'bitcoin' ? l1Send : l2Send
    await send({ toAddress: operationAddress.value, asset_name: selectedAsset.value.id, amt: operationAmount.value })
    showDialog.value = false
    selectedAsset.value = null
    operationAmount.value = ''
    operationAddress.value = ''
  } catch (error) {
    console.error('Operation error:', error)
    handleError(t('walletComponents.operationFailed'))
  }
}

// BTC Balance
console.log('btcBalance', props.selectedChain);

const btcBalance = computed(() => {
  const store = props.selectedChain.toLowerCase() === 'bitcoin'
    ? l1Store
    : props.selectedChain.toLowerCase() === 'channel'
      ? channelStore
      : l2Store
  const btcAssets = store.plainList || []
  return { total: store.totalSats, assets: btcAssets }
})

// Format Balance
const formatBalance = (balance: number | string, network: string, showUnit = true) => {
  const numericBalance = typeof balance === 'string' ? parseFloat(balance) : balance
  const formattedBalance = (numericBalance / 1e8).toFixed(8)
  const unit = network === 'regtest' ? 'rBTC' : network === 'testnet' ? 'tBTC' : 'BTC'
  return showUnit ? `${formattedBalance} ${unit}` : formattedBalance
}


// 控制详细信息的显示
const showDetails = ref(false)
// watch(
//   () => props.assets,
//   (newAssets) => {
//     console.log('New assets:', newAssets)

//     const available = newAssets
//       .filter(asset => asset.status === 'available')
//       .reduce((sum, asset) => sum + asset.amount, 0)

//     const unavailable = newAssets
//       .filter(asset => asset.status === 'unavailable')
//       .reduce((sum, asset) => sum + asset.amount, 0)

//     availableBalance.value = available
//     unavailableBalance.value = unavailable
//     totalBalance.value = available + unavailable

//     console.log('Available Balance:', availableBalance.value)
//     console.log('Unavailable Balance:', unavailableBalance.value)
//     console.log('Total Balance:', totalBalance.value)
//   },
//   { immediate: true }
// )

const formatMaybeHidden = (value: string) => {
  return hideBalance.value ? '••••••••' : value
}

</script>

<style scoped>
.text-muted-foreground {
  color: rgba(255, 255, 255, 0.6);
}

.text-primary {
  color: #4f46e5;
}

.text-foreground {
  color: #ffffff;
}
</style>

<template>
  <div class="space-y-4 w-full">

    <Tabs defaultValue="l1" v-model="selectedChain" @update:model-value="handleTabChange" class="w-full">
      <TabsList
        :class="showEthereum ? 'grid-cols-4' : 'grid-cols-3'"
        class="mb-4 grid w-full bg-zinc-700/90"
      >
        <TabsTrigger value="l1" class="px-0 text-xs">
          <span class="flex flex-col items-center gap-0.5">
            <Icon icon="cryptocurrency:btc" class="size-4" aria-hidden="true" />
            <span>Bitcoin</span>
          </span>
        </TabsTrigger>
        <TabsTrigger value="channel" class="px-0 text-xs">
          <span class="flex flex-col items-center gap-0.5">
            <svg class="h-4 w-[22px]" viewBox="0 0 28 22"
              fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"
              aria-hidden="true" focusable="false">
              <path d="M2.5 6.5h6m11 0h6m-3-3 3 3-3 3M25.5 15.5h-6m-11 0h-6m3-3-3 3 3 3" />
              <path d="m15.5 2-6 10h4.25l-1.25 8 6-10h-4.25Z" fill="currentColor" fill-opacity=".2" />
            </svg>
            <span>{{ $t('wallet.channel') }}</span>
          </span>
        </TabsTrigger>
        <TabsTrigger value="l2" class="px-0 text-xs">
          <span class="flex flex-col items-center gap-0.5">
            <Icon icon="lucide:globe-lock" class="size-4" aria-hidden="true" />
            <span>SatoshiNet</span>
          </span>
        </TabsTrigger>
        <TabsTrigger v-if="showEthereum" value="eth" class="px-0 text-xs">
          <span class="flex flex-col items-center gap-0.5">
            <Icon icon="cryptocurrency:eth" class="size-4" aria-hidden="true" />
            Ethereum
          </span>
        </TabsTrigger>
      </TabsList>

      <TabsContent value="l1">
        <L1Card v-model:selectedType="selectedAssetType" :assets="filteredAssets"
          @splicing_in="handleSplicingIn" @send="handleSend" @send-invoice="handleRGB11InvoiceSend" @receive="handleRGB11Receive"
          @issue-rgb11="showRGB11Issue = true"
          @import-rgb11="showRGB11Import = true" @deposit="handleDeposit"
          @refresh="refreshL1Assets" />
      </TabsContent>

      <TabsContent value="channel">
        <ChannelCard v-model:selectedType="selectedAssetType" @splicing_out="handleSplicingOut"
          @unlock="handleUnlock" />
      </TabsContent>

      <TabsContent value="l2">
        <L2Card v-model:selectedType="selectedAssetType" :assets="filteredAssets"
          @lock="handleLock" @send="handleSend" @withdraw="handleWithdraw"
          @refresh="refreshL2Assets" />
      </TabsContent>
      <TabsContent v-if="showEthereum" value="eth">
        <EthereumCard v-if="selectedChain === 'eth'" :key="assetScope()" />
      </TabsContent>
    </Tabs>
    <XAPAssets v-if="showXAP && selectedChain !== 'channel'" :key="assetScope()"
      :chain="selectedChain === 'eth' ? xapETH : selectedChain === 'l2' ? xapSN : xapBTC" />

    <!-- Asset Operation Dialog -->
    <AssetOperationDialog v-if="selectedChain !== 'eth'" v-model:open="showDialog" :title="translatedOperationTitle"
      :description="operationDescription" :amount="operationAmount" :chain="selectedChain" :address="operationAddress"
      :operation-type="operationType" :max-amount="operationMaxAmount" :suggested-max-amount="operationSuggestedMax" :amount-precision="sendPrecision" :asset-type="selectedAsset?.type"
      :service-fee-sats="operationServiceFee" :exit-reserve-sats="operationExitReserve"
      :withdrawal-fee-notice="operationWithdrawalFeeNotice" :advanced-send="operationAdvancedSend"
      :asset-ticker="selectedAsset?.label" :asset-key="selectedAsset?.key"
      :prepare-send="prepareAssetSend" :discard-send-preview="discardAssetSendPreview" @update:amount="operationAmount = $event"
      @update:address="operationAddress = $event" @confirm="handleOperationConfirm" />
    <Dialog v-model:open="showChannelRequired">
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{{ t('walletChannel.requiredTitle') }}</DialogTitle>
          <DialogDescription>{{ t('walletChannel.requiredHelp') }}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" @click="showChannelRequired = false">{{ t('common.cancel') }}</Button>
          <Button @click="viewChannel">{{ t('walletChannel.viewChannel') }}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    <Dialog :open="!!transcendDeployment" @update:open="open => { if (!open && !loading) transcendDeployment = null }">
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{{ t('rgb11Transfer.deployTranscendTitle') }}</DialogTitle>
          <DialogDescription>{{ t(transcendDeployment?.fee === undefined
            ? 'rgb11Transfer.deployTranscendPrompt' : 'rgb11Transfer.deployTranscendFee', {
            asset: transcendDeployment?.asset, fee: transcendDeployment?.fee, networkFee: transcendDeployment?.networkFee,
          }) }}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" :disabled="loading" @click="transcendDeployment = null">{{ t('common.cancel') }}</Button>
          <Button :disabled="loading" @click="confirmTranscendDeployment">{{ t(transcendDeployment?.fee === undefined
            ? 'rgb11Transfer.deployTranscendReviewFee' : 'rgb11Transfer.deployTranscendConfirm') }}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    <LockWithExpandConfirmDialog v-if="pendingLockExpand" v-model:open="showLockExpandDialog"
      :asset-key="pendingLockExpand.assetName" :asset-ticker="pendingLockExpand.assetTicker"
      :requested-amount="pendingLockExpand.amount" :available-amount="pendingLockExpand.availableAmount"
      :btc-fee-rate="btcFeeRate" :busy="assetActionLoading" @confirm="confirmLockWithExpand" />
    <RGB11InvoiceDialog v-model:open="showRGB11Invoice" :asset="rgb11ReceiveAsset" />
    <RGB11SendDialog v-model:open="showRGB11Send" :asset="rgb11SendAsset" @completed="refreshRGB11Assets" />
    <RGB11IssueDialog v-model:open="showRGB11Issue" @completed="refreshRGB11Assets" />
    <RGB11ImportDialog v-model:open="showRGB11Import" @completed="refreshRGB11Assets" />
  </div>
</template>

<script setup lang="ts">
import EthereumCard from './EthereumCard.vue'
import XAPAssets from './XAPAssets.vue'
import { xapEnabled, xapETH, xapSN, xapBTC } from '@/utils/networkMode'
import { ref, computed, watch } from 'vue'
import { Icon } from '@iconify/vue'
import { Label } from '@/components/ui/label'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import L1Card from '@/components/wallet/L1Card.vue'
import L2Card from '@/components/wallet/L2Card.vue'
import ChannelCard from '@/components/wallet/ChannelCard.vue'
import walletManager from '@/utils/sat20'
import AssetOperationDialog from '@/components/wallet/AssetOperationDialog.vue'
import LockWithExpandConfirmDialog from '@/components/wallet/LockWithExpandConfirmDialog.vue'
import RGB11InvoiceDialog from '@/components/wallet/RGB11InvoiceDialog.vue'
import RGB11SendDialog from '@/components/wallet/RGB11SendDialog.vue'
import RGB11IssueDialog from '@/components/wallet/RGB11IssueDialog.vue'
import RGB11ImportDialog from '@/components/wallet/RGB11ImportDialog.vue'
import { useChannelStore, useL1Store, useL2Store, useGlobalStore } from '@/store'
import { useToast } from '@/components/ui/toast-new'
import { useWalletStore } from '@/store'
import { storeToRefs } from 'pinia'
import { useI18n } from 'vue-i18n'
import { validateSendDispatch } from '@/utils/sendAmount'
import { useAssetActions } from '@/composables/useAssetActions'
import { useRgb11Assets } from '@/composables/hooks/useRgb11Assets'
import { useQueryClient } from '@tanstack/vue-query'
import { walletRequestSessionGuard } from '@/lib/walletSession'

const queryClient = useQueryClient()
const walletStore = useWalletStore()
const globalStore = useGlobalStore()
const { toast } = useToast()
const channelStore = useChannelStore()
const {
  withdraw,
  splicingIn: runSplicingIn,
  splicingOut: runSplicingOut,
  unlockUtxo,
  lockUtxo,
  lockUtxoWithExpand,
  loading: assetActionLoading,
} = useAssetActions()

const props = defineProps({
  modelValue: {
    type: String,
    required: true,
  },
})

type OperationType =
  | 'send'
  | 'deposit'
  | 'withdraw'
  | 'lock'
  | 'unlock'
  | 'splicing_in'
  | 'splicing_out'

const loading = ref(false)
const showChannelRequired = ref(false)
const { address, btcFeeRate } = storeToRefs(walletStore)

const refreshL1Assets = () => {
  queryClient.invalidateQueries({ queryKey: ['summary-l1'] })
}

const refreshRGB11Assets = async () => {
  await queryClient.invalidateQueries({ queryKey: ['rgb11-state'] })
  await queryClient.invalidateQueries({ queryKey: ['summary-l1'] })
}

const refreshL2Assets = () => {
  queryClient.invalidateQueries({ queryKey: ['summary-l2'] })
}

// 状态管理
const showEthereum = computed(() => xapEnabled(walletStore.network))
const showXAP = computed(() => showEthereum.value && !!__XAP_DEV_INSTANCE__)
type ChainType = 'l1' | 'channel' | 'l2' | 'eth'

const selectedChain = ref<ChainType>('l1')
const selectedAssetType = ref('ORDX')

// 将父组件的 v-model 值与子组件内部的选项进行映射（统一使用 items 的 value）
const parentToChildTabMap: Record<string, ChainType> = {
  eth: 'eth',
  l1: 'l1',
  channel: 'channel',
  l2: 'l2',
}

// 同步父组件传入的当前 Tab 到本地 selectedChain（首次与后续变化均生效）
watch(
  () => props.modelValue,
  (newVal) => {
    const key = String(newVal || '').toLowerCase()
    const mapped = (parentToChildTabMap as Record<string, ChainType>)[key] || 'l1'
    if (selectedChain.value !== mapped) {
      selectedChain.value = mapped
    }
  },
  { immediate: true }
)

// Store
const l1Store = useL1Store()
const l2Store = useL2Store()
const { channel } = storeToRefs(channelStore)
// 资产列表
const filteredAssets = computed(() => {
  let assets: any[] = []

  // 获取当前链的资产列表
  const getChainAssets = (isMainnet: boolean) => {
    console.log('getChainAssets', isMainnet)

    const store = isMainnet ? l1Store : l2Store
    console.log('selectedAssetType.value', selectedAssetType.value)
    console.log(store);

    switch (selectedAssetType.value) {
      case 'BTC':
        return (store.plainList || []).map((asset) => ({
          ...asset,
          type: 'BTC',
        }))
      case 'ORDX':
        return (store.sat20List || []).map((asset) => ({
          ...asset,
          type: 'ORDX',
        }))
      case 'Runes':
        return (store.runesList || []).map((asset) => ({
          ...asset,
          type: 'Runes',
        }))
      case 'BRC20':
        return (store.brc20List || []).map((asset) => ({
          ...asset,
          type: 'BRC20',
        }))
      case 'RGB11':
        return store.rgb11List || []
      default:
        return []
    }
  }
  if (selectedChain.value === 'channel') {
    assets = []
  } else {
    const isMainnet = selectedChain.value === 'l1'
    assets = getChainAssets(isMainnet)
  }

  console.log('Filtered Assets:', assets)
  return assets
})

// Dialog State
const showDialog = ref(false)
const operationAmount = ref('')
const operationAddress = ref('')
const operationType = ref<OperationType | undefined>()
const selectedAsset = ref<any>(null)
const sendPrecision = ref<number | undefined>()
const operationSDKMaximum = ref<string | undefined>()
const operationSuggestedMax = ref<string | undefined>()
const operationServiceFee = ref<string | undefined>()
const operationExitReserve = ref<string | undefined>()
const operationWithdrawalFeeNotice = ref(false)
const operationAdvancedSend = ref(false)
const openedSendScope = ref('')
const assetScope = () => [globalStore.env, walletStore.rootAccountId, walletStore.walletId, walletStore.accountIndex, walletStore.network, walletStore.address, selectedChain.value].join('|')
const sendScope = () => `${assetScope()}|${channel.value?.channelId || ''}`
const currentSendAsset = computed(() => filteredAssets.value.find((item: any) => item.key === selectedAsset.value?.key))
const operationMaxAmount = computed(() => {
  const asset = currentSendAsset.value || selectedAsset.value
  return operationSDKMaximum.value ?? asset?.available_amount ?? asset?.amount
})

const showLockExpandDialog = ref(false)
const pendingLockExpand = ref<null | {
  chanid: string
  scope: string
  amount: string
  assetName: string
  assetTicker?: string
  availableAmount: string
}>(null)
const showRGB11Invoice = ref(false)
const rgb11ReceiveAsset = ref<any>(null)
const showRGB11Send = ref(false)
const rgb11SendAsset = ref<any>(null)
const showRGB11Issue = ref(false)
const showRGB11Import = ref(false)
// Detailed RGB state belongs to the RGB tab/actions, not the L1 balance refresh.
useRgb11Assets({ enabled: computed(() => selectedChain.value === 'l1' && (
  selectedAssetType.value === 'RGB11' || showRGB11Invoice.value || showRGB11Send.value ||
  showRGB11Issue.value || showRGB11Import.value
)) })


const { t } = useI18n()

const translatedOperationTitle = computed(() => {
  switch (operationType.value) {
    case 'send':
      return t('assetOperationDialog.sendAsset')
    case 'deposit':
      return t('assetOperationDialog.depositAsset')
    case 'withdraw':
      return t('assetOperationDialog.withdrawAsset')
    case 'lock':
      return t('assetOperationDialog.lockAsset')
    case 'unlock':
      return t('assetOperationDialog.unlockAsset')
    case 'splicing_in':
      return t('assetOperationDialog.splicingIn')
    case 'splicing_out':
      return t('assetOperationDialog.splicingOut')
    default:
      return t('assetOperationDialog.assetOperation')
  }
})

const operationDescription = computed(() => {
  if (!selectedAsset.value) return ''
  const asset = selectedAsset.value
  const type = asset.protocol === 'rgb11' ? 'RGB' : asset.type || 'BTC'
  const amount = asset.amount ?? (asset.protocol === 'rgb11' ? '—' : 0)
  if (asset.key === '::') return `BTC · ${amount} sats`
  return `${type}: ${asset.protocol === 'rgb11' ? String(amount) : Number(amount).toLocaleString()} ${asset.label || 'sats'}`
})

// 事件处理
const emit = defineEmits<{
  (e: 'send', asset: any): void
  (e: 'deposit', asset: any): void
  (e: 'withdraw', asset: any): void
  (e: 'lock', asset: any): void
  (e: 'unlock', asset: any): void
  (e: 'splicing_in', asset: any): void
  (e: 'splicing_out', asset: any): void
  (e: 'update:model-value', value: string): void
}>()

const changeTab = (newValue: string) => {
  emit('update:model-value', String(newValue)) // 触发事件以更新父组件的值
}

const handleTabChange = (value: string | number) => {
  changeTab(String(value)); // 调用 changeTab 函数来发出事件
}

const handleRGB11InvoiceSend = (asset: any) => {
  if (loading.value || assetActionLoading.value || selectedChain.value !== 'l1') return
  rgb11SendAsset.value = asset
  showRGB11Send.value = true
}

const handleSend = (asset: any) => openAssetOperation('send', asset)

const handleRGB11Receive = (asset: any) => {
  rgb11ReceiveAsset.value = asset
  showRGB11Invoice.value = true
}

const transcendDeployment = ref<{
  asset: string
  scope: string
  feeRate: string
  fee?: string
  networkFee?: string
  serviceFee?: string
} | null>(null)

const confirmTranscendDeployment = async () => {
  const pending = transcendDeployment.value
  if (!pending || loading.value) return
  const checkSession = walletRequestSessionGuard('quoteAssetMarket')
  const isCurrent = () => {
    checkSession()
    return sendScope() === pending.scope && transcendDeployment.value === pending &&
      selectedAsset.value?.key === pending.asset && operationType.value === 'deposit'
  }
  loading.value = true
  try {
    if (!isCurrent()) return
    if (pending.serviceFee === undefined) {
      const [error, quote] = await walletManager.quoteAssetMarket(pending.asset, pending.feeRate)
      if (!isCurrent()) return
      if (error || !quote) throw error || new Error(t('deployContractRemote.feeError'))
      pending.networkFee = quote.networkFee
      pending.fee = quote.totalFee
      pending.serviceFee = quote.serviceFee
      return
    }
    const [error, deployment] = await walletManager.deployAssetMarket(pending.asset, pending.feeRate, pending.serviceFee)
    if (!isCurrent()) return
    if (error || !deployment?.txId) throw error || new Error(t('approvalUi.deployInvalidResult'))
    transcendDeployment.value = null
    toast({
      title: t('common.success'),
      description: t('rgb11Transfer.deployTranscendSubmitted', { txid: deployment.txId }),
      variant: 'success',
    })
  } catch (error) {
    if (sendScope() === pending.scope) handleError(error instanceof Error ? error.message : String(error))
  } finally {
    loading.value = false
  }
}

const needsChannel = (operation: OperationType) =>
  operation === 'lock' || operation === 'unlock' || operation === 'splicing_in' || operation === 'splicing_out'

const viewChannel = () => {
  showChannelRequired.value = false
  changeTab('channel')
}

const openAssetOperation = async (type: OperationType, asset: any) => {
  if (loading.value || assetActionLoading.value) return
  operationType.value = type
  selectedAsset.value = asset
  operationAmount.value = ''
  operationAddress.value = ''
  sendPrecision.value = undefined
  operationSDKMaximum.value = undefined
  operationSuggestedMax.value = undefined
  operationServiceFee.value = undefined
  operationExitReserve.value = undefined
  operationWithdrawalFeeNotice.value = false
  operationAdvancedSend.value = false
  openedSendScope.value = sendScope()
  let scope = openedSendScope.value
  loading.value = true
  try {
    const checkSession = walletRequestSessionGuard('prepareAssetOperation')
    if (needsChannel(type)) {
      // Read current UI context; SDK decides whether the channel is usable.
      const before = assetScope()
      await channelStore.getCurrentChannel()
      checkSession()
      if (assetScope() !== before) return
      scope = openedSendScope.value = sendScope()
    }
    const [error, view] = await walletManager.prepareAssetOperation(type, selectedChain.value, asset.key, channel.value?.channelId || '')
    checkSession()
    if (sendScope() !== scope || selectedAsset.value?.key !== asset.key || operationType.value !== type) return
    if (error || !view) throw error || new Error(t('walletComponents.operationFailed'))
    switch (view.status) {
      case 'channel_required':
        showChannelRequired.value = true
        return
      case 'market_required':
        transcendDeployment.value = { asset: asset.key, scope, feeRate: String(btcFeeRate.value) }
        return
      case 'ready':
        sendPrecision.value = view.precision
        operationSDKMaximum.value = view.maximumAmount || undefined
        operationSuggestedMax.value = view.suggestedMaxAmount || undefined
        operationServiceFee.value = view.serviceFeeSats || undefined
        operationExitReserve.value = view.exitReserveSats || undefined
        operationWithdrawalFeeNotice.value = view.withdrawalFeeNotice === true
        operationAdvancedSend.value = view.advancedSend === true
        operationAddress.value = type === 'send' ? '' : view.destination
        showDialog.value = true
        return
      default:
        throw new Error(t('walletComponents.operationFailed'))
    }
  } catch (error) {
    if (sendScope() === scope) handleError(error instanceof Error ? error.message : String(error))
  } finally {
    loading.value = false
  }
}

defineExpose({ openAssetOperation })

const handleSplicingIn = (asset: any) => openAssetOperation('splicing_in', asset)
const handleDeposit = (asset: any) => openAssetOperation('deposit', asset)
const handleWithdraw = (asset: any) => openAssetOperation('withdraw', asset)

const handleLock = (asset: any) => openAssetOperation('lock', asset)
const handleUnlock = (asset: any) => openAssetOperation('unlock', asset)
const handleSplicingOut = (asset: any) => openAssetOperation('splicing_out', asset)


// 错误处理函数
const handleError = (message: string) => {
  toast({
    title: t('walletComponents.error'),
    description: message,
    variant: 'destructive'
  })
}

const prepareAssetSend = async (destination: string, asset: string, amount: string, feeRate: string) => {
  if (/^(sp1|tsp1)/i.test(destination.trim())) {
    if (asset !== '::') throw new Error(t('walletComponents.silentBtcOnly'))
    return {}
  }
  const [error, preview] = await walletManager.previewAssetSend(destination, asset, amount, feeRate)
  if (error) throw error
  if (!preview || !['basic', 'exact'].includes(preview.mode) ||
      (preview.mode === 'exact' && (!preview.previewId || !/^\d+$/.test(preview.feeSats || ''))) ||
      (preview.mode === 'basic' && preview.previewId)) {
    if (preview?.previewId) discardAssetSendPreview(preview.previewId)
    throw new Error(t('assetOperationDialog.sendPreviewUnavailable'))
  }
  return preview
}

const discardAssetSendPreview = (id: string) => {
  void walletManager.discardAssetSendPreview(id).catch(() => {})
}

// L1 发送操作
const l1Send = async ({ toAddress, asset_name, amt, previewId }: any) => {
  loading.value = true

  // BIP352 is BTC-only. Do not let a generic asset transfer or ordinary
  // Bitcoin-address parser interpret a silent payment address.
  let err: Error | undefined
  if (/^(sp1|tsp1)/i.test(String(toAddress).trim())) {
    if (asset_name !== '::') {
      err = new Error(t('walletComponents.silentBtcOnly'))
    } else {
      [err] = await walletManager.sendSilentPayment(toAddress, amt, btcFeeRate.value)
    }
  } else {
    [err] = await walletManager.sendAssets(toAddress, asset_name, amt, btcFeeRate.value, previewId)
  }
  if ((err as (Error & { code?: string }) | undefined)?.code === 'ASSET_SEND_PENDING') {
    loading.value = false
    refreshL1Assets()
    toast({ description: t('assetOperationDialog.sendPending'), duration: 4500 })
    return
  }
  if (err) {
    toast({
      title: t('walletComponents.error'),
      description: err.message,
      variant: 'destructive',
      duration: 1500,
    })
    loading.value = false
    return
  }

  loading.value = false
  refreshL1Assets()
  toast({
    title: t('walletComponents.success'),
    description: t('walletComponents.sendSuccess'),
    variant: 'success',
    duration: 1500,
  })
}

// L2 发送操作
const l2Send = async ({ toAddress, asset_name, amt }: any) => {
  loading.value = true
  const [err] = await walletManager.sendAssets_SatsNet(
    toAddress,
    asset_name,
    amt
  )
  if (err) {
    toast({
      title: t('walletComponents.error'),
      description: err.message,
      variant: 'destructive',
      duration: 1500,
    })
    loading.value = false
    return
  }

  loading.value = false
  refreshL2Assets()
  toast({
    title: t('walletComponents.success'),
    description: t('walletComponents.sendSuccess'),
    variant: 'success',
    duration: 1500,
  })
}

// Deposit 操作
const deposit = async ({
  toAddress,
  asset_name,
  amt,
  utxos = [],
  fees = [],
}: any) => {
  loading.value = true
  const [err] = await walletManager.deposit(
    toAddress,
    asset_name,
    amt,
    utxos,
    fees,
    btcFeeRate.value
  )
  if (err) {
    toast({
      title: t('walletComponents.error'),
      description: err.message,
      variant: 'destructive',
      duration: 1500,
    })
    loading.value = false
    return
  }
  loading.value = false
  refreshL1Assets()
  refreshL2Assets()
  toast({
    title: t('walletComponents.success'),
    description: t('pwaUi.assetActions.depositSubmitted'),
    variant: 'success',
    duration: 1500,
  })
}

// 更新 handleOperationConfirm 函数
const handleOperationConfirm = async (previewId?: string) => {
  try {
    await submitOperation(previewId)
  } finally {
    if (previewId) discardAssetSendPreview(previewId)
  }
}

const submitOperation = async (previewId?: string) => {
  if (!selectedAsset.value || !operationAmount.value || loading.value || assetActionLoading.value) return
  const type = operationType.value
  const scope = openedSendScope.value
  if (scope !== sendScope()) {
    handleError(t('rgb11Transfer.scopeChanged'))
    return
  }
  if (type === 'send' && !operationAddress.value) {
    toast({
      title: t('walletComponents.error'),
      description: t('walletComponents.enterAddress'),
      variant: 'destructive'
    })
    return
  }

  if (type) {
    const error = validateSendDispatch(operationAmount.value, sendPrecision.value, operationMaxAmount.value, openedSendScope.value, sendScope())
    if (error) { handleError(t(`assetOperationDialog.amountErrors.${error}`)); return }
  }
  const asset = selectedAsset.value
  const amount = operationAmount.value
  const chanid = channel.value?.channelId
  const toAddress =
    type === 'send' ? operationAddress.value : address.value

  try {
    switch (type) {
      case 'send':
        if (selectedChain.value === 'l1') {
          await l1Send({
            toAddress,
            asset_name: asset.key,
            amt: amount,
            previewId,
          })
        } else {
          await l2Send({
            toAddress,
            asset_name: asset.key,
            amt: amount,
          })
        }
        break
      case 'deposit':
        await deposit({
          toAddress: address.value,
          asset_name: asset.key,
          amt: amount,
          utxos: [],
          fees: [],
        })
        break
      case 'withdraw':
        await withdraw({
          toAddress: address.value,
          asset_name: asset.key,
          amt: amount,
          utxos: [],
          fees: [],
        })
        break
      case 'splicing_in':
        await runSplicingIn({
          chanid,
          amt: amount,
          asset_name: asset.key,
        })
        break
      case 'splicing_out':
        await runSplicingOut({
          chanid,
          toAddress,
          amt: amount,
          asset_name: asset.key,
        })
        break
      case 'lock':
        const lockResult = await lockUtxo({
          chanid,
          amt: amount,
          asset_name: asset.key,
        })
        if (!lockResult.ok) {
          if (lockResult.expandRequiredAmount !== undefined && chanid && scope === sendScope()) {
            pendingLockExpand.value = {
              chanid,
              scope,
              amount,
              assetName: asset.key,
              assetTicker: asset.label,
              availableAmount: lockResult.expandRequiredAmount,
            }
            showDialog.value = false
            showLockExpandDialog.value = true
          }
          return
        }
        break
      case 'unlock':
        await unlockUtxo({
          chanid,
          amt: amount,
          asset_name: asset.key,
        })
        break
    }

    // 重置状态
    selectedAsset.value = null
    operationType.value = undefined
    operationAmount.value = ''
    operationAddress.value = ''
    showDialog.value = false
  } catch (error) {
    console.error('Operation error:', error)
    handleError(error instanceof Error ? error.message : t('walletComponents.operationFailed'))
  }
}

const confirmLockWithExpand = async () => {
  const pending = pendingLockExpand.value
  if (!pending || pending.scope !== sendScope()) return
  const succeeded = await lockUtxoWithExpand({
    chanid: pending.chanid,
    amt: pending.amount,
    asset_name: pending.assetName,
    feeRate: btcFeeRate.value,
  })
  if (!succeeded?.ok) return
  showLockExpandDialog.value = false
  pendingLockExpand.value = null
  selectedAsset.value = null
  operationType.value = undefined
  operationAmount.value = ''
  operationAddress.value = ''
}

watch(showLockExpandDialog, (open) => {
  if (!open && !assetActionLoading.value) pendingLockExpand.value = null
})

watch(assetScope, () => {
  showDialog.value = false
  selectedAsset.value = null
  operationType.value = undefined
  operationAmount.value = ''
  operationAddress.value = ''
  showLockExpandDialog.value = false
  pendingLockExpand.value = null
  showRGB11Send.value = false
  showRGB11Invoice.value = false
}, { flush: 'sync' })

watch(assetScope, () => {
  showDialog.value = false
  showLockExpandDialog.value = false
  pendingLockExpand.value = null
  showChannelRequired.value = false
  transcendDeployment.value = null
})
</script>

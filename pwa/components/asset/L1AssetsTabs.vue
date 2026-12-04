<template>
  <div class="space-y-4">
    <BitcoinAssetTabs v-model="selectedType">
      <Button size="icon" variant="ghost" class="size-11" :aria-label="$t('common.refresh')" @click="handlerRefresh">
        <Icon icon="lets-icons:refresh-2-light" aria-hidden="true" class="text-muted-foreground" />
      </Button>
      <Button v-if="mempoolUrl" size="icon" variant="ghost" as-child>
        <a :href="mempoolUrl" target="_blank" class="mb-[1px] hover:text-primary"
          :title="$t('l1AssetsTabs.viewTradeHistory')">
          <Icon icon="quill:link" class="text-zinc-400 hover:text-primary/90" />
        </a>
      </Button>
    </BitcoinAssetTabs>

    <!-- Asset Lists -->
    <div class="space-y-2">
      <RGBVersion v-if="selectedType === 'RGB11'" />
      <div v-if="selectedType === 'RGB11'" class="rounded-lg border border-zinc-700 p-3 text-xs space-y-3">
        <p v-if="rgb11State.error_code || rgb11Error" class="text-red-400">{{ rgb11State.error_code || rgb11Error }}</p>
        <Button size="sm" variant="outline" @click="emit('issue-rgb11')">{{ $t('rgb11Transfer.issue') }}</Button>
        <Button size="sm" variant="outline" @click="emit('import-rgb11')">{{ $t('rgb11Transfer.import') }}</Button>
        <section v-if="actionTransfers.length" class="space-y-2">
          <h3 class="font-medium">{{ $t('rgb11Transfer.actionTransfers') }}</h3>
          <div v-for="task in actionTransfers" :key="task.id" class="space-y-2 rounded border border-zinc-700 p-2">
            <p class="font-medium">{{ $t(task.needs_receipts ? 'walletComponents.states_awaiting_receipts' : 'walletComponents.states_prepared') }}</p>
            <p class="leading-relaxed text-amber-300">
              {{ $t(task.needs_receipts ? 'rgb11Transfer.taskReceiptHint' : 'rgb11Transfer.taskResumeHint') }}
            </p>
            <p class="break-all font-mono text-muted-foreground">{{ task.id }}</p>
            <p v-for="(recipient, index) in task.recipients" :key="index" class="break-all">{{ recipient.amount.amount }} · {{ assetNameLabel(recipient.amount.asset, rgb11Store.state.assets) }}</p>
            <p v-if="task.tx_id" class="break-all font-mono text-muted-foreground">{{ task.tx_id }}</p>
            <p v-if="task.error_code" class="break-words text-red-400">{{ task.error_code }}</p>
            <Button size="sm" variant="outline" @click="resumeRGB11Task(task)">
              {{ $t('rgb11Transfer.retryTask') }}
            </Button>
          </div>
        </section>
        <details v-if="exportableTransfers.length" class="space-y-2">
          <summary class="cursor-pointer font-medium">{{ $t('rgb11Transfer.completedFiles') }}</summary>
          <div v-for="task in exportableTransfers" :key="task.id" class="space-y-2 rounded border border-zinc-700 p-2">
            <p v-for="(recipient, index) in task.recipients" :key="index" class="break-all">{{ recipient.amount.amount }} · {{ assetNameLabel(recipient.amount.asset, rgb11Store.state.assets) }}</p>
            <p class="break-all font-mono text-muted-foreground">{{ task.tx_id || task.id }}</p>
            <Button size="sm" variant="outline" @click="resumeRGB11Task(task)">{{ $t('rgb11Transfer.viewTransfer') }}</Button>
          </div>
        </details>
      </div>
      <BitcoinAssetCard v-for="asset in filteredAssets" :key="asset.id" :data-asset-key="asset.key"
        :label="asset.protocol === 'rgb11' ? asset.label : asset.label.toLocaleUpperCase()" :amount="formatAmount(asset)">
        <template #details>
          <div v-if="asset.protocol === 'rgb11' && asset.display_name && asset.display_name !== asset.label"
            class="truncate text-xs text-zinc-400" :title="asset.display_name">
            {{ asset.display_name }}
          </div>
          <button v-if="asset.protocol === 'rgb11' && asset.contract_id" type="button" aria-haspopup="dialog"
            class="rounded-sm py-1 text-left font-mono text-[11px] leading-4 text-primary underline underline-offset-2 break-all focus-visible:outline focus-visible:outline-2 focus-visible:outline-ring"
            :title="asset.contract_id" @click="detailAsset = rgbAsset(asset) || null">
            {{ asset.contract_id }}
          </button>
        </template>
        <template #balance>
          <div v-if="asset.protocol === 'rgb11'" class="mt-1 text-[10px] font-normal text-zinc-500">
            {{ $t('rgb11Transfer.availableAmount') }}: {{ formatRGB11Amount(asset.available_amount) }}
          </div>
          <div v-if="isPositiveAmount(asset.locked_amount)"
            class="text-[10px] font-normal text-amber-400">
            {{ $t('rgb11Transfer.lockedAmount') }}: {{ hideBalance ? '••••••' : formatExactAmount(asset.locked_amount || '0') }}
          </div>
          <div v-else-if="asset.protocol === 'rgb11' && isPositiveAmount(asset.pending_amount)"
            class="text-[10px] font-normal text-amber-400">
            {{ $t('rgb11Transfer.pendingAmount') }}: {{ hideBalance ? '••••••' : formatExactAmount(asset.pending_amount || '0') }}
          </div>
        </template>
        <template #actions>
          <Button size="sm" variant="outline" @click="handleSend(asset)"
            class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700 gap-[1px]">
            <Icon icon="lucide:send" class="w-4 h-4 mr-1" />
            {{ $t('l1AssetsTabs.send') }}
          </Button>
          <Button v-if="asset.protocol === 'rgb11'" size="sm" variant="outline"
            :disabled="!rgb11State.can_write || !!rgb11Error || !hasAvailableRGB11(asset)"
            @click="emit('send-invoice', asset)">
            {{ $t('rgb11Transfer.invoiceMode') }}
          </Button>
          <Button v-if="asset.protocol === 'rgb11'" size="sm" variant="outline" @click="handleReceive(asset)"
            class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700 gap-[1px]">
            <Icon icon="lucide:qr-code" class="w-4 h-4 mr-1" />
            {{ $t('l1AssetsTabs.receive') }}
          </Button>
          <Button size="sm" variant="outline" @click="handleSplicingIn(asset)"
            class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700">
            <ChannelActionLabel action="splicing_in" :label="$t('l1AssetsTabs.splicingIn')" />
          </Button>
          <Button size="sm" variant="outline" @click="handleDeposit(asset)"
            class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700">
            <ChannelActionLabel action="deposit" :label="$t('l1AssetsTabs.deposit')" />
          </Button>
          <Button v-if="asset.protocol === 'rgb11' && asset.type === 'f' && hasIFAControl(asset)"
            size="sm" variant="outline" :disabled="!rgb11State.can_write || !!rgb11Error"
            @click="inflationAsset = asset; showInflation = true">
            {{ $t('rgb11Transfer.inflate') }}
          </Button>
        </template>
      </BitcoinAssetCard>
      <div v-if="selectedType === 'RGB11' && !filteredAssets.length"
        class="rounded-lg border border-dashed border-zinc-700 px-3 py-8 text-center text-xs text-zinc-500">
        {{ $t('rgb11Transfer.noAssets') }}
      </div>
      <div v-if="selectedType !== 'RGB11' && !filteredAssets.length" data-testid="asset-empty-state"
        class="rounded-lg border border-dashed border-zinc-700 px-3 py-8 text-center text-xs text-zinc-500">
        {{ $t('l1AssetsTabs.noAssets', { type: $t(`l1AssetsTabs.assetType.${selectedType}`), network }) }}
      </div>
    </div>
    <RGB11ContractDialog v-if="detailAsset" :key="detailAsset.asset" :asset="detailAsset" @close="detailAsset = null" />
    <RGB11SendDialog v-if="resumeTaskId" :key="resumeTaskId" v-model:open="showResumeTask"
      :asset="resumeTaskAsset" :resume-transfer-id="resumeTaskId" @completed="readRGB11TaskState(false)" />
    <RGB11SendDialog v-if="inflationAsset" :key="inflationAsset.id" v-model:open="showInflation"
      :asset="inflationAsset" inflation @completed="readRGB11TaskState(false)" />
  </div>
</template>

<script setup lang="ts">
import { decorateRGB11AssetItems } from '@/composables/hooks/useRgb11Assets'
import { ref, computed, watch, onUnmounted } from 'vue'
import RGB11ContractDialog from '@/components/wallet/RGB11ContractDialog.vue'
import RGB11SendDialog from '@/components/wallet/RGB11SendDialog.vue'
import RGBVersion from '@/components/asset/RGBVersion.vue'
import BitcoinAssetCard from '@/components/asset/BitcoinAssetCard.vue'
import BitcoinAssetTabs from '@/components/asset/BitcoinAssetTabs.vue'
import { Button } from '@/components/ui/button'
import ChannelActionLabel from '@/components/asset/ChannelActionLabel.vue'
import { Icon } from '@iconify/vue'
import { useL1Store, useRGB11Store, useWalletStore } from '@/store'
import { storeToRefs } from 'pinia'
import { Chain } from '@/types/index'
import { generateMempoolUrl, formatLargeNumber } from '@/utils'
import { useGlobalStore } from '@/store/global'
import walletManager from '@/utils/sat20'
import type { RGBAssetView, RGBTransferView } from '@/utils/walletViews'
import { assetNameLabel } from '@/utils/walletViews'
import { useI18n } from 'vue-i18n'
import { formatExactAmount } from '@/utils/assetAmount'
import { knownRGBDisplayAmount } from '@/lib/l1Display'
// 类型定义
interface Asset {
  id: string
  key?: string
  asset_key?: string
  ticker: string
  label: string
  amount?: number | string
  precision?: number
  type?: string
  protocol?: string
  canonical_name?: string
  contract_id?: string
  display_name?: string
  symbol?: string
  available_amount?: string
  locked_amount?: string
  pending_amount?: string
}

// Props定义
const props = defineProps<{
  modelValue?: string,
  assets: Asset[],
}>()

const emit = defineEmits<{
  (e: 'update:modelValue', value: string): void
  (e: 'splicing_in', asset: any): void
  (e: 'send', asset: any): void
  (e: 'send-invoice', asset: any): void
  (e: 'receive', asset: any): void
  (e: 'deposit', asset: any): void
  (e: 'refresh'): void
  (e: 'issue-rgb11'): void
  (e: 'import-rgb11'): void
}>()

const walletStore = useWalletStore()
const rgb11Store = useRGB11Store()
const globalStore = useGlobalStore()
const { address, network, walletId, accountIndex } = storeToRefs(walletStore)
const { env, hideBalance } = storeToRefs(globalStore)
const { state: rgb11State, error: rgb11Error } = storeToRefs(rgb11Store)
const { localStatus } = storeToRefs(useL1Store())
const rgbScopeMatches = computed(() => {
  const scope = rgb11State.value.lock_scope
  return !!address.value && !!walletId.value && scope?.network === network.value &&
    String(scope.wallet_id) === String(walletId.value) && scope.account_index === Number(accountIndex.value)
})
const rgbAbsenceKnown = computed(() => localStatus.value === 'known' && rgbScopeMatches.value &&
  !rgb11Error.value && !rgb11State.value.error_code && !rgb11State.value.syncing &&
  !rgb11State.value.locks.some(lock => lock.scope === 'current' && (lock.damaged || lock.verification_pending)))
const { t } = useI18n()
const actionTransfers = computed(() => rgbScopeMatches.value ? rgb11State.value.transfers.filter(task =>
  task.can_confirm && (task.needs_receipts || task.status === 'prepared')
) : [])
const exportableTransfers = computed(() => rgbScopeMatches.value ? rgb11State.value.transfers.filter(task =>
  task.status === 'completed' && task.can_export
) : [])

const mempoolUrl = computed(() => {
  return generateMempoolUrl({
    network: network.value,
    path: `address/${address.value}`,
  })
})

const selectedType = ref(props.modelValue || 'ORDX')
watch(() => props.modelValue, (value) => { if (value) selectedType.value = value })

// 过滤资产
const filteredAssets = computed(() => {
  if (selectedType.value !== 'RGB11') return props.assets.filter(Boolean)
  // Detail-only metadata and imported zero-balance contracts appear only on
  // the RGB tab. The ordinary L1 amounts still come from the SDK summary.
  const byKey = new Map(props.assets.filter(Boolean).map(asset => [asset.key || asset.id, asset]))
  const details = rgbScopeMatches.value ? decorateRGB11AssetItems(rgb11State.value.assets) : []
  for (const detail of details) {
    const item = byKey.get(detail.key)
    byKey.set(detail.key, item
      ? { ...detail, ...item, label: detail.label, display_name: detail.display_name, contract_id: detail.contract_id }
      : { ...detail, amount: undefined, available_amount: undefined, locked_amount: undefined, pending_amount: undefined })
  }
  return [...byKey.values()]
})

// 事件处理函数
const handleSend = (asset: any) => {
  // console.log('L1AssetsTabs - Send:', asset)
  emit('send', asset)
}

const handleReceive = (asset: any) => {
  emit('receive', asset)
}

const handleSplicingIn = (asset: any) => {
  // console.log('L1AssetsTabs - Splicing In:', asset)
  emit('splicing_in', asset)
}

const handleDeposit = (asset: any) => {
  // console.log('L1AssetsTabs - Deposit:', asset)
  emit('deposit', asset)
}

const showResumeTask = ref(false)
const resumeTaskId = ref('')
const resumeTaskAsset = ref<Asset | null>(null)
const showInflation = ref(false)
const inflationAsset = ref<Asset | null>(null)
const detailAsset = ref<RGBAssetView | null>(null)
const rgbAsset = (asset: Asset) => rgb11State.value.assets.find(item => item.asset === (asset.key || asset.id))
const hasIFAControl = (asset: Asset) => rgbAsset(asset)?.can_inflate === true
const resumeRGB11Task = (task: RGBTransferView) => {
  resumeTaskId.value = task.id
  resumeTaskAsset.value = props.assets.find(asset => (asset.key || asset.id) === task.recipients[0]?.amount.asset) || null
  showResumeTask.value = true
}
const rgbRequestScope = () => [network.value, walletId.value, accountIndex.value, address.value, env.value].join('|')
const readRGB11TaskState = async (checkNetwork: boolean) => {
  const scope = rgbRequestScope()
  const [error, value] = checkNetwork
    ? await walletManager.refreshRGB11State()
    : await walletManager.getRGB11View()
  if (scope !== rgbRequestScope()) return
  if (error || !value) throw error || new Error(t('rgb11Transfer.taskRefreshFailed'))
  rgb11Store.setState(value); emit('refresh')
}
watch(selectedType, value => emit('update:modelValue', value), {immediate: true})
watch(() => [walletStore.walletId, walletStore.accountIndex, walletStore.network], () => {
  detailAsset.value = null
  showResumeTask.value = false; resumeTaskAsset.value = null; resumeTaskId.value = ''
  showInflation.value = false; inflationAsset.value = null
})

// 格式化金额显示
const isPositiveAmount = (amount: number | string | undefined) => {
  const value = String(amount || '0').trim()
  return value !== '' && !/^0*(?:\.0*)?$/.test(value)
}

const hasAvailableRGB11 = (asset: Asset) => rgbAsset(asset)?.can_send === true

const formatRGB11Amount = (value: string | number | undefined) => {
  if (hideBalance.value) return '••••••'
  const amount = knownRGBDisplayAmount(value == null ? undefined : String(value), rgbAbsenceKnown.value)
  return amount === undefined ? '—' : formatExactAmount(amount)
}

const formatAmount = (asset: Asset) => {
  if (hideBalance.value) {
    return '••••••'
  }
  if (asset.protocol === 'rgb11') {
    return formatRGB11Amount(asset.amount)
  }
  if (selectedType.value === 'BTC') {
    return `${Number(asset.amount)} sats`
  }
  return `${formatLargeNumber(Number(asset.amount))}`
}

const handlerRefresh = async () => {
  if (selectedType.value === 'RGB11') {
    const scope = rgbRequestScope()
    try { await readRGB11TaskState(true) }
    catch (error) {
      if (scope === rgbRequestScope()) rgb11Store.setError(error instanceof Error ? error.message : String(error))
    }
  } else emit('refresh')
}
</script>

<style scoped>
.router-link-active {
  text-decoration: none;
}
</style>

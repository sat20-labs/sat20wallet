<template>
  <Dialog :open="isOpen" @update:open="isOpen = $event">
    <DialogContent class="max-h-[calc(100dvh_-_1.5rem)] w-[calc(100%_-_1.5rem)] max-w-md grid-cols-[minmax(0,1fr)] overflow-y-auto rounded-xl bg-background">
      <DialogHeader v-if="dialogStage === 'form'" class="flex flex-row items-center justify-between">
        <div>
          <DialogTitle>{{ title }}</DialogTitle>
          <DialogDescription>
            <hr class="mb-4 mt-2 border-t-1 border-zinc-900">
            {{ description }}
          </DialogDescription>
        </div>
      </DialogHeader>

      <!-- 当前操作资产信息 -->
      <div v-if="dialogStage === 'form' && (props.assetKey || props.assetTicker)" class="mb-4 p-3 bg-zinc-800 rounded-lg border border-zinc-700">
        <div class="flex items-center gap-3">
          <!-- 资产图标 -->
          <div
            class="w-10 h-10 flex items-center justify-center rounded-full bg-zinc-700 text-zinc-200 font-bold text-lg">
            <span>{{ getAssetIcon() }}</span>
          </div>

          <!-- 资产信息 -->
          <div class="flex-1">
            <div class="flex items-center justify-between">
              <div class="font-medium text-zinc-300">
                {{ getAssetDisplayName() }}
              </div>
              <div class="text-sm text-zinc-400">
                {{ getAssetType() }}
              </div>
            </div>
            <div class="flex items-center justify-between mt-1">
              <div class="text-sm text-zinc-500">
                {{ $t('assetOperationDialog.currentBalance') }}
              </div>
              <div class="text-sm font-semibold text-zinc-300">
                {{ formatAssetAmount() }}
              </div>
            </div>
            <!-- 操作提示 -->
            <div v-if="getOperationHint()" class="mt-2 text-xs text-blue-400 flex items-center gap-1">
              <span>{{ getOperationHint() }}</span>
            </div>
          </div>
        </div>
      </div>

      <!-- Tabs -->
      <div v-if="dialogStage === 'form' && props.operationType === 'send'">
        <div class="tabs gap-1 border-b-2 border-zinc-700/50">
          <button :class="[
            'w-full py-2 px-1 font-sans font-semibold text-base border border-b-transparent hover:text-primary relative rounded-t-lg',
            selectedTab === 'normal'
              ? 'bg-zinc-700/30 text-primary/80 border-zinc-600'
              : 'bg-transparent text-muted-foreground  border-zinc-700/50 hover:bg-zinc-700/50'
          ]" @click="selectedTab = 'normal'">
            {{ $t('assetOperationDialog.normalSend') }}
          </button>
          <button :class="[
            'w-full py-2 px-1 font-sans font-semibold text-base border border-b-transparent hover:text-primary relative rounded-t-lg',
            selectedTab === 'advanced'
              ? 'bg-zinc-700/30 text-primary/80 border-zinc-600'
              : 'bg-transparent text-muted-foreground  border-zinc-700/50 hover:bg-zinc-700/50'
          ]" :disabled="!isBitcoinChain || props.advancedSend === false"
            @click="selectedTab = 'advanced'">
            {{ $t('assetOperationDialog.advancedSend') }}
          </button>
        </div>
      </div>

      <!-- Tab Content -->
      <div v-if="dialogStage === 'form'" class="tab-content">
        <div v-if="selectedTab === 'normal'">
          <!-- 普通发送内容 -->
          <div class="space-y-4">
            <div class="space-y-2">
              <Label :for="fieldId + '-amount'">{{ $t('assetOperationDialog.amount') }}</Label>
              <div class="flex items-center gap-2">
                <Input :id="fieldId + '-amount'" :model-value="amount" :type="preciseAmount ? 'text' : 'number'" :inputmode="preciseAmount ? 'decimal' : undefined" :placeholder="$t('assetOperationDialog.enterAmount')"
                  class="h-12 bg-zinc-800" @update:modelValue="handleAmountUpdate" />
                <Button variant="outline" class="h-12 px-4 text-sm border border-zinc-600 hover:bg-zinc-700"
                  @click="setMaxAmount">
                  {{ $t('assetOperationDialog.max') }}
                </Button>
              </div>
            </div>
            <p v-if="sendAmountError" role="alert" class="text-sm text-red-400">{{ $t(`assetOperationDialog.amountErrors.${sendAmountError}`) }}</p>
            <div v-if="needsAddress" class="space-y-2">
              <Label :for="fieldId + '-address'">{{ $t('assetOperationDialog.address') }}</Label>
              <Input :id="fieldId + '-address'" :model-value="address" type="text" :placeholder="$t('assetOperationDialog.enterAddress')"
                class="h-12 bg-zinc-800" @update:modelValue="handleAddressUpdate" />
              <p v-if="isPreparingSend" role="status" class="text-sm text-muted-foreground">{{ $t('loading') }}</p>
        <p v-if="sendPreviewError" role="alert" class="text-sm text-red-400">{{ sendPreviewError }}</p>
        <!-- 域名解析失败错误提示 -->
              <div v-if="resolvedInfo && resolvedInfo.isDomain && !resolvedInfo.resolvedAddress"
                class="text-sm text-red-400 flex items-center gap-2">
                <Icon icon="lucide:alert-circle" class="w-4 h-4" />
                {{ $t('assetOperationDialog.domainNotFound', { name: resolvedInfo.domainName }) }}
              </div>
            </div>
          </div>
        </div>
        <div v-else-if="selectedTab === 'advanced'">
          <!-- 高级发送内容 -->
          <SplitSend :assetName="props.assetKey || ''" embedded @completed="isOpen = false" />
        </div>
      </div>

      <DialogFooter v-if="dialogStage === 'form' && selectedTab === 'normal'">
        <Button class="w-full h-11 mb-2"
          :disabled="isPreparingSend || !!sendAmountError || (needsAddress && (!address || (resolvedInfo && resolvedInfo.isDomain && !resolvedInfo.resolvedAddress)))"
          @click="confirmOperation">
          {{ $t('assetOperationDialog.confirm') }}
        </Button>
        <!-- 域名解析失败错误提示 -->
        <div v-if="resolvedInfo && !resolvedInfo.isDomain && !resolvedInfo.resolvedAddress"
          class="text-sm text-red-400 flex items-center justify-center gap-2 mb-2">
          <Icon icon="lucide:alert-circle" class="w-4 h-4" />
          {{ $t('assetOperationDialog.domainNotFound', { name: resolvedInfo.originalInput }) }}
        </div>
      </DialogFooter>

      <template v-if="dialogStage === 'confirm'">
      <DialogTitle class="pr-7 text-lg font-semibold">{{ $t('assetOperationDialog.pleaseConfirm') }}</DialogTitle>
      <!-- 域名解析状态显示 -->
      <div v-if="isResolving" class="flex justify-center items-center py-4">
        <div class="text-sm text-blue-400 flex items-center gap-2">
          <Icon icon="lucide:loader-2" class="w-4 h-4 animate-spin" />
          {{ $t('assetOperationDialog.resolvingDomain') }}
        </div>
      </div>

      <DialogDescription v-if="!isResolving" class="text-left">
        {{ title }} · {{ $t('assetOperationDialog.confirmOperation') }}
      </DialogDescription>

      <dl class="space-y-3 rounded-xl border border-border bg-card p-4 text-sm">
        <div class="grid gap-3" :class="{ 'grid-cols-2': !channelAction }">
          <div><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.reviewNetwork') }}</dt><dd>{{ review?.network ?? network }}</dd></div>
          <div>
            <dt class="text-xs text-muted-foreground">{{ $t(channelAction ? 'channelAction.fundsPath' : 'assetOperationDialog.reviewChain') }}</dt>
            <dd class="break-words">{{ review?.chain || operationChain }}</dd>
            <dd v-if="channelAction" class="mt-1 text-xs leading-relaxed text-muted-foreground">
              {{ $t(`channelAction.${channelAction.kind}Settlement`) }}
            </dd>
          </div>
        </div>
        <div v-if="review?.address || address"><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.address') }}</dt><dd class="break-all font-mono text-xs">{{ review?.address || address }}</dd></div>
        <div><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.amount') }}</dt><dd class="break-words text-base font-semibold tabular-nums">{{ review?.amount ?? amount }} {{ review?.unit ?? (isBTCAsset ? 'sats' : getAssetDisplayName()) }}</dd></div>
        <div v-if="review?.feeRate || (!review && needsBtcFeeRate)"><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.reviewFeeRate') }}</dt><dd>{{ review?.feeRate ?? btcFeeRate }} sats/vB</dd></div>
        <div v-if="review && review.networkFee !== null"><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.reviewNetworkFee') }}</dt><dd>{{ review.networkFee }} sats</dd></div>
        <div v-if="review && review.totalSpend !== null" class="border-t border-border pt-3"><dt class="text-xs text-muted-foreground">{{ $t('assetOperationDialog.reviewTotalSpend') }}</dt><dd class="font-semibold tabular-nums">{{ review.totalSpend }} sats</dd></div>
      </dl>

      <p v-if="review?.warning === 'recipient_carrier'" class="text-xs text-amber-400">
        {{ $t('rgb11Transfer.carrierWarning') }}
      </p>

      <!-- 显示域名和地址信息 -->
      <div v-if="!isResolving && resolvedInfo && resolvedInfo.isDomain && resolvedInfo.resolvedAddress"
        class="mt-4 p-3 bg-zinc-800 rounded-lg border border-zinc-700">
        <div class="space-y-2 text-sm">
          <div class="flex items-center justify-between">
            <span class="text-zinc-300">{{ $t('assetOperationDialog.domainName') }}:</span>
            <span class="text-primary font-semibold">{{ resolvedInfo.domainName }}</span>
          </div>
          <div class="flex items-center justify-between">
            <span class="text-zinc-300">{{ $t('assetOperationDialog.resolvedAddress') }}:</span>
            <span class="text-primary font-semibold">{{ hideAddress(resolvedInfo.resolvedAddress) }}</span>
          </div>
        </div>
      </div>

      <!-- 显示域名解析失败信息 -->
      <div v-if="!isResolving && resolvedInfo && resolvedInfo.isDomain && !resolvedInfo.resolvedAddress"
        class="mt-4 p-3 bg-red-900/20 rounded-lg border border-red-700">
        <div class="text-sm text-red-400 flex items-center gap-2">
          <Icon icon="lucide:alert-circle" class="w-4 h-4" />
          {{ $t('assetOperationDialog.domainNotFound', { name: resolvedInfo.domainName }) }}
        </div>
      </div>

      <div v-if="!isResolving && serviceFeeSats !== undefined" class="flex items-center justify-between gap-3 text-sm">
        <span class="text-zinc-300">{{ $t('assetOperationDialog.fixedFee') }}</span>
        <span class="font-semibold">{{ serviceFeeSats }} sats</span>
      </div>

      <p v-if="!isResolving && withdrawalFeeNotice" class="text-sm text-blue-400">
        {{ $t('assetOperationDialog.withdrawalFeeInfo') }}
      </p>
      <p v-if="!isResolving && exitReserveSats" class="text-sm text-amber-400">
        {{ $t('assetOperationDialog.unlockNotice', { sats: exitReserveSats }) }}
      </p>

      <DialogFooter class="sticky bottom-0 grid grid-cols-2 gap-2 border-t border-border bg-background py-3">
        <Button variant="outline" class="min-h-11" @click="cancelReview" :disabled="isResolving">{{ $t('assetOperationDialog.cancel')
        }}</Button>
        <Button class="min-h-11" @click="handleConfirm"
          :disabled="!!sendAmountError || isResolving || (resolvedInfo && resolvedInfo.isDomain && !resolvedInfo.resolvedAddress)">
          {{ isResolving ? $t('assetOperationDialog.resolvingDomain') : $t('assetOperationDialog.confirm') }}
        </Button>
      </DialogFooter>
      </template>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
const { t } = useI18n()
import { computed, ref, watch, toRefs, nextTick, useId, onBeforeUnmount } from 'vue'
import { storeToRefs } from 'pinia'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Icon } from '@iconify/vue'
import { validateSendAmount } from '@/utils/sendAmount'
import { getChannelAction } from '@/utils/channelAction'
import SplitSend from '@/entrypoints/popup/pages/wallet/split.vue'
import { useWalletStore } from '@/store'
import { useGlobalStore } from '@/store/global'
import { validateAndResolveAddress, hideAddress } from '@/utils'

interface Props {
  title: string
  description: string
  amount: string
  address: string
  maxAmount?: string | number
  suggestedMaxAmount?: string | number
  amountPrecision?: number
  networkFee?: string
  totalSpend?: string
  serviceFeeSats?: string
  exitReserveSats?: string
  withdrawalFeeNotice?: boolean
  advancedSend?: boolean
  prepareSend?: (address: string, asset: string, amount: string, feeRate: string) => Promise<{ previewId?: string, feeSats?: string, warning?: string }>
  discardSendPreview?: (previewId: string) => void
  assetType?: string
  assetTicker?: string
  assetKey?: string
  chain?: string
  operationType?: 'send' | 'deposit' | 'withdraw' | 'lock' | 'unlock' | 'splicing_in' | 'splicing_out'
}

const props = withDefaults(defineProps<Props>(), {
  address: '',
  operationType: undefined,
  chain: 'bitcoin'
})
const { maxAmount } = toRefs(props)
const channelAction = computed(() => getChannelAction(props.operationType))
const fieldId = useId()
console.log('assetType: ', props.assetType)
console.log('props', props);

const selectedTab = ref('normal') // 默认选中普通发送

const isOpen = defineModel('open', { type: Boolean })

const dialogStage = ref<'form' | 'confirm'>('form')

watch(isOpen, (open) => {
  if (!open) dialogStage.value = 'form'
})

// 获取钱包 store 中的 btcFeeRate 和 network
const walletStore = useWalletStore()
const globalStore = useGlobalStore()
const { btcFeeRate, network } = storeToRefs(walletStore)
const review = ref<Readonly<{
  fingerprint: string, amount: string, unit: string, address: string,
  chain: string, network: string, feeRate: string | null,
  networkFee: string | null, totalSpend: string | null, previewId?: string, warning?: string
}> | null>(null)
const isPreparingSend = ref(false)
const sendPreviewError = ref('')
let reviewAttempt = 0
let submitted = false
const reviewFingerprint = (address = props.address) => JSON.stringify([
  props.amount, address, props.assetKey, props.assetType, props.assetTicker,
  props.amountPrecision, props.operationType, props.chain, network.value, btcFeeRate.value,
  props.networkFee, props.totalSpend, props.serviceFeeSats, props.exitReserveSats, props.withdrawalFeeNotice,
  globalStore.env, walletStore.rootAccountId, walletStore.walletId, walletStore.accountIndex, walletStore.address,
])
const cancelReview = () => {
  reviewAttempt++
  const previewId = review.value?.previewId
  review.value = null
  sendPreviewError.value = ''
  dialogStage.value = 'form'
  if (previewId) props.discardSendPreview?.(previewId)
}
onBeforeUnmount(cancelReview)
watch(reviewFingerprint, () => {
  sendPreviewError.value = ''
  if (review.value) cancelReview()
}, { flush: 'sync' })
watch(isOpen, () => {
  cancelReview()
  submitted = false
})

// 域名解析相关状态
const isResolving = ref(false)
const resolvedInfo = ref<{
  isDomain: boolean
  resolvedAddress: string | null
  originalInput: string
  domainName: string | null
} | null>(null)

const needsAddress = computed(() => {
  return props.operationType === 'send'
})

const isSatoshiNetSend = computed(() => {
  const chain = String(props.chain || '').toLowerCase()
  return chain === 'satoshinet' || chain === 'l2' || chain === 'satnet'
})

const isBitcoinChain = computed(() => ['bitcoin', 'l1'].includes(String(props.chain || '').toLowerCase()))

// 判断当前资产是否为BTC
const isBTCAsset = computed(() => {
  return props.assetType === '*' ||
    props.assetKey === '::' ||
    props.assetTicker === '::'
})

// 判断哪些操作需要显示 btcFeeRate
const needsBtcFeeRate = computed(() => {
  const operationsNeedingBtcFeeRate = ['send', 'deposit', 'withdraw', 'splicing_in', 'splicing_out']
  return (isBitcoinChain.value || props.chain === 'channel' || props.operationType === 'withdraw') && operationsNeedingBtcFeeRate.includes(props.operationType || '')
})

const emit = defineEmits<{
  'update:amount': [value: string]
  'update:address': [value: string]
  'confirm': [previewId?: string]
}>()

const handleAmountUpdate = (value: string | number) => {
  emit('update:amount', value.toString())
}

const handleAddressUpdate = (value: string | number) => {
  const addressValue = value.toString()
  emit('update:address', addressValue)

  // 当用户修改地址时，清除之前的解析结果
  resolvedInfo.value = null
}

// 域名解析函数
const resolveAddress = async (input: string) => {
  if (!input.trim() || !network.value) return null
  if (/^(sp1|tsp1)/i.test(input.trim()) && isBitcoinChain.value && isBTCAsset.value) {
    // SP is validated against BIP352 checksum + network in the SDK,
    // never passed through btcutil.DecodeAddress or a name resolver.
    return { isDomain: false, resolvedAddress: input.trim(), originalInput: input, domainName: null }
  }
  console.log('input', input);

  isResolving.value = true
  try {
    const result = await validateAndResolveAddress(input, network.value, isSatoshiNetSend.value ? 'satoshinet' : 'bitcoin')
    return result
  } catch (error) {
    console.error('Error resolving address:', error)
    return null
  } finally {
    isResolving.value = false
  }
}

// Native amounts are always sats. Unknown token precision remains fail-closed.
const nativeSats = computed(() => props.assetKey === '::' && props.assetType === '*')
const preciseAmount = computed(() => props.operationType === 'send' || props.amountPrecision !== undefined)
const sendAmountError = computed(() => preciseAmount.value ? validateSendAmount(props.amount, nativeSats.value ? 0 : props.amountPrecision, props.maxAmount) : null)

const confirmOperation = async () => {
  if (sendAmountError.value || isResolving.value || isPreparingSend.value) return
  const attempt = ++reviewAttempt
  const fingerprint = reviewFingerprint()
  if (needsAddress.value && (!props.address || !network.value)) return
  // 在确认时进行域名解析
  if (needsAddress.value && props.address) {
    const result = await resolveAddress(props.address)
    if (attempt !== reviewAttempt || !isOpen.value || fingerprint !== reviewFingerprint()) return
    resolvedInfo.value = result
    if (!result?.resolvedAddress) return

    // 如果解析成功且是域名，更新地址为解析后的地址
    if (result?.isDomain && result.resolvedAddress) {
      const resolvedFingerprint = reviewFingerprint(result.resolvedAddress)
      emit('update:address', result.resolvedAddress)
      await nextTick()
      if (attempt !== reviewAttempt || !isOpen.value || resolvedFingerprint !== reviewFingerprint()) return
    }
    console.log(result, result?.isDomain && !result.resolvedAddress);

    // 如果解析失败且不是有效的比特币地址，阻止进入下一步
    if (result && !result?.isDomain && !result.resolvedAddress) {
      // 不显示确认对话框，直接返回
      return
    }
  }

  if (sendAmountError.value) return
  if (preciseAmount.value) {
    if (!props.address) return
    let prepared: { previewId?: string, feeSats?: string, warning?: string } = {}
    const reviewedFingerprint = reviewFingerprint()
    if (props.operationType === 'send' && isBitcoinChain.value && props.prepareSend && props.assetKey) {
      isPreparingSend.value = true
      sendPreviewError.value = ''
      try {
        prepared = await props.prepareSend(props.address, props.assetKey, props.amount, String(btcFeeRate.value))
      } catch (error) {
        if (attempt === reviewAttempt && isOpen.value && reviewedFingerprint === reviewFingerprint()) {
          sendPreviewError.value = error instanceof Error ? error.message : String(error)
        }
        return
      } finally {
        isPreparingSend.value = false
      }
    }
    if (attempt !== reviewAttempt || !isOpen.value || reviewedFingerprint !== reviewFingerprint()) {
      if (prepared.previewId) props.discardSendPreview?.(prepared.previewId)
      return
    }
    review.value = Object.freeze({
      fingerprint: reviewedFingerprint, amount: props.amount,
      unit: nativeSats.value ? 'sats' : getAssetDisplayName(),
      address: props.address,
      chain: operationChain.value,
      network: String(network.value),
      feeRate: needsBtcFeeRate.value ? String(btcFeeRate.value) : null,
      networkFee: prepared.feeSats || props.networkFee || null,
      totalSpend: props.totalSpend ?? null,
      previewId: prepared.previewId || undefined,
      warning: prepared.warning || undefined,
    })
  }
  dialogStage.value = 'confirm'
}

const handleConfirm = () => {
  if (submitted || dialogStage.value !== 'confirm' || sendAmountError.value) return
  if (preciseAmount.value && (!review.value || review.value.fingerprint !== reviewFingerprint())) {
    cancelReview()
    return
  }
  submitted = true
  const previewId = review.value?.previewId
  review.value = null // ownership passes to the submit handler, not the close watcher
  emit('confirm', previewId)
  isOpen.value = false
}

// 设置最大值
const setMaxAmount = () => {
  const suggested = props.suggestedMaxAmount ?? maxAmount.value
  if (suggested !== undefined) emit('update:amount', String(suggested))
}

// 获取资产图标
const getAssetIcon = () => {
  if (props.assetTicker) {
    return props.assetTicker.charAt(0).toUpperCase()
  }
  if (props.assetKey) {
    return props.assetKey.charAt(0).toUpperCase()
  }
  return 'A'
}

// 获取资产显示名称
const getAssetDisplayName = () => {
  if (props.assetTicker) {
    const ticker = props.assetTicker.toUpperCase()
    return ticker === '::' ? 'BTC' : ticker
  }
  if (props.assetKey) {
    const key = props.assetKey.toUpperCase()
    return key === '::' ? 'BTC' : key
  }
  return t('walletComponents.unknownAsset')
}

// 获取资产类型
const getAssetType = () => {
  if (isBTCAsset.value) return 'BTC'
  if (props.assetKey?.startsWith('rgb11:')) return 'RGB'
  if (props.assetType) {
    return props.assetType.toUpperCase()
  }
  if (props.assetKey?.includes('runes')) {
    return 'RUNES'
  }
  if (props.assetKey?.includes('sat20')) {
    return 'SAT20'
  }
  return 'TOKEN'
}

// 格式化资产金额
const formatAssetAmount = () => {
  if (maxAmount.value != null && maxAmount.value !== '') {
    return maxAmount.value
  }
  return props.assetKey?.startsWith('rgb11:') ? '—' : '0'
}

// 获取操作提示
const getOperationHint = () => {
  if (channelAction.value) return t(`channelAction.${channelAction.value.path}`)
  if (props.operationType === 'lock') return t('channelAction.lockPath')
  if (props.operationType === 'unlock') return t('channelAction.unlockPath')
  return null
}

const operationChain = computed(() => {
  const hint = getOperationHint()
  if (hint) return hint
  if (props.chain === 'channel') return t('walletComponents.channel')
  return isSatoshiNetSend.value ? 'SatoshiNet' : 'Bitcoin'
})

// const goSplitAsset = () => {
//   router.push(`/wallet/split-asset?assetName=${props.assetKey}`)
// }

watch(
  () => isOpen.value,
  (newVal) => {
    if (newVal) {
      selectedTab.value = 'normal'; // 重置为默认选项
      // 重置解析状态
      resolvedInfo.value = null
      isResolving.value = false
    }
  }
);

</script>
<style scoped>
.tabs-container {
  position: relative;
  border-bottom: 1px solid var(--border-muted);
  margin-bottom: 1rem;
}

.tabs {
  display: flex;
  justify-content: space-around;
  position: relative;
}

.tab-button {
  flex: 1;
  text-align: center;
  padding: 0.5rem 0;
  font-weight: bold;
  font-size: larger;
  color: var(--text-muted);
  /* 非选中状态的文字颜色 */
  background: none;
  border: 1px solid #444;
  /* 默认透明边框 */
  border-bottom: 2px solid #333;
  /* 非选中状态的底部边框颜色 */
  cursor: pointer;
  transition: color 0.3s ease, border-color 0.3s ease;
  /* 添加颜色过渡效果 */
  border-radius: 4px 4px 0 0;
  /* 添加顶部圆角 */
}

.tab-button.active {
  color: var(--text-primary);
  /* 选中状态的文字颜色 */
  border-bottom: 2px solid #556677;
  /* 选中状态的底部边框颜色 */
  border-radius: 4px 4px 0 0;
  /* 添加顶部圆角 */
}

.tab-indicator {
  position: absolute;
  bottom: 0;
  left: 0;
  width: 50%;
  /* 每个 Tab 占一半宽度 */
  height: 2px;
  background-color: var(--text-primary);
  transition: left 0.3s ease;
}

button:disabled {
  cursor: not-allowed;
  /* 禁用状态的鼠标样式 */
  opacity: 0.5;
  /* 调低透明度 */
}

button:disabled:hover {
  background: none;
  /* 禁用状态下移除背景变化 */
  color: inherit;
  /* 保持文字颜色不变 */
  border-color: inherit;
  /* 保持边框颜色不变 */
}
</style>

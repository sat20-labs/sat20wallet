<template>
  <section class="space-y-3 rounded-xl border bg-card p-3" data-testid="channel-overview">
    <div class="flex items-center justify-between gap-3">
      <h2 class="text-base font-semibold text-foreground">{{ $t('walletChannel.address') }}</h2>
      <span v-if="channelStatusText" role="status" class="text-xs text-muted-foreground">{{ channelStatusText }}</span>
    </div>
    <div v-if="channelAddress" class="flex min-w-0 items-center gap-2">
      <a :href="channelExplorer" target="_blank" rel="noopener noreferrer"
        :title="channelAddress" :aria-label="channelAddress"
        class="min-w-0 flex-1 truncate text-sm text-muted-foreground hover:underline">{{ hideAddress(channelAddress, 10, '…') }}</a>
      <CopyButton :text="channelAddress" />
    </div>
    <div v-if="fundingView?.state === 'staked'" class="space-y-2 rounded-lg bg-muted p-3 text-sm">
      <p class="text-base font-semibold text-foreground">{{ $t('walletChannel.staked') }}</p>
      <p v-if="fundingView.stakeAsset" class="break-words">
        {{ hideBalance ? '••••••' : fundingView.stakeAmount }} {{ fundingView.stakeAsset }}
      </p>
      <p class="text-muted-foreground">{{ $t('walletChannel.stakeHelp') }}</p>
      <Button as-child variant="outline">
        <RouterLink to="/wallet/setting/node">{{ $t('nodeSetting.unstake') }}</RouterLink>
      </Button>
    </div>
    <div v-if="fundingLoading && !channelAddress" role="status" class="text-sm text-muted-foreground">
      {{ $t('walletChannel.checking') }}
    </div>
    <div v-if="fundingError" class="space-y-2" role="alert">
      <p class="break-words text-sm text-destructive">{{ fundingError }}</p>
      <Button variant="outline" size="sm" @click="channelStore.refreshChannelFunding()">{{ $t('common.refresh') }}</Button>
    </div>
    <template v-else-if="!channel && fundingView && !['closed', 'staked', 'active', 'public'].includes(fundingView.state)">
      <p v-if="!['open', 'unchecked', 'unanchored'].includes(fundingView.state)" class="text-sm text-muted-foreground" role="status">
        {{ fundingView.reason || $t(`walletChannel.${fundingView.state}`) }}
      </p>
      <Button v-if="fundingReviewLabel" :disabled="fundingLoading || loading" :aria-busy="loading" @click="reviewFunding">
        {{ fundingReviewLabel }}
      </Button>
      <Button v-else variant="outline" size="sm" :disabled="fundingLoading" @click="channelStore.refreshChannelFunding()">
        {{ $t('common.refresh') }}
      </Button>
    </template>
    <div v-if="showAmt && canOpen" class="flex items-end gap-2">
      <label class="min-w-0 flex-1 space-y-1 text-sm">
        <span>{{ $t('walletChannel.openAmount') }}</span>
        <Input v-model="channelAmt" inputmode="numeric" />
      </label>
      <Button :disabled="!channelAmt || fundingLoading || loading" @click="amtConfirm">
        {{ $t('walletComponents.confirm') }}
      </Button>
    </div>
  </section>

  <ClosedChannelRecovery v-if="fundingView?.state !== 'staked'" :closing-tx-id="fundingView?.closingTxId"
    :public-channel="publicChannel" />

  <ChannelAssetsTabs v-if="channelAddress && fundingView?.state !== 'staked'" v-model="selectedType"
    :assets="allAssetList" :address-assets="displayAddressAssets" :managed-known="!!channel && !publicChannel"
    :outside-known="fundingView?.state === 'active'" :address-url="channelExplorer" :l2-url="channelL2Explorer"
    :enabled="channelReady" :loading="fundingLoading" @refresh="channelStore.refreshChannelFunding()"
    @splicing_out="$emit('splicing_out', $event)" @unlock="$emit('unlock', $event)">
    <template #outside-action>
      <Button v-if="fundingView?.canReviewExpand" variant="outline"
        :disabled="!channelReady || fundingLoading || loading" @click="reviewExpand">
        {{ $t('walletChannel.expandAll') }}
      </Button>
    </template>
  </ChannelAssetsTabs>

  <Dialog :open="showExpand" @update:open="open => { if (!loading) showExpand = open }">
    <DialogContent class="max-h-[90dvh] overflow-y-auto" :class="{ '[&>.DialogClose]:hidden': loading }">
      <DialogHeader>
        <DialogTitle>{{ $t('walletChannel.expandAll') }}</DialogTitle>
        <DialogDescription>{{ $t(expandResult ? 'walletChannel.expandResult' : 'walletChannel.expandReview') }}</DialogDescription>
      </DialogHeader>
      <p v-if="loading" role="status" class="break-words text-sm">
        {{ expandProgress ? $t('walletChannel.expandProgress', expandProgress) : $t('walletChannel.expanding') }}
      </p>
      <div v-if="expandResult" class="space-y-3 text-sm">
        <div v-if="expandResult.txIds.length" class="space-y-1">
          <p class="font-medium">{{ $t('walletChannel.expandTxIds') }}</p>
          <ul class="space-y-1">
            <li v-for="txId in expandResult.txIds" :key="txId">
              <a :href="expandTxUrl(txId)" target="_blank" rel="noopener noreferrer"
                class="break-all font-mono text-xs text-primary underline underline-offset-2">{{ txId }}</a>
            </li>
          </ul>
        </div>
        <p v-if="expandResult.error" role="alert" class="whitespace-pre-line break-words text-destructive">{{ expandResult.error }}</p>
        <p v-else-if="!expandResult.txIds.length">{{ $t('walletChannel.noExpansion') }}</p>
      </div>
      <DialogFooter>
        <Button variant="outline" :disabled="loading" @click="showExpand = false">
          {{ $t(expandResult ? 'pwaUi.common.close' : 'common.cancel') }}
        </Button>
        <Button v-if="!expandResult" :disabled="loading || fundingLoading || !channelReady" @click="confirmExpand">
          {{ $t(loading ? 'walletChannel.expanding' : 'walletChannel.expandAll') }}
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>

  <Dialog :open="showRebuild && !publicChannel" @update:open="showRebuild = $event">
    <DialogContent>
      <DialogHeader>
        <DialogTitle>{{ $t('walletChannel.rebuildAction') }}</DialogTitle>
        <DialogDescription>{{ $t('walletChannel.rebuildReview') }}</DialogDescription>
      </DialogHeader>
      <p class="break-all font-mono text-xs">{{ channelAddress }}</p>
      <DialogFooter>
        <Button variant="outline" :disabled="loading" @click="showRebuild = false">{{ $t('common.cancel') }}</Button>
        <Button :disabled="loading || fundingLoading" @click="confirmRebuild">{{ $t('walletChannel.rebuildAction') }}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>

  <!-- Channel Confirmation Dialog -->
  <Dialog :open="showConfirmDialog && !publicChannel" @update:open="showConfirmDialog = $event">
    <DialogContent class="sm:max-w-md">
      <DialogHeader>
        <DialogTitle>{{ $t('walletComponents.confirmOpening') }}</DialogTitle>
        <DialogDescription>
          <hr class="mb-6 mt-1 border-t-1 border-accent">
          {{ $t('walletComponents.reviewOpening') }}
        </DialogDescription>
      </DialogHeader>
      <div class="space-y-4">
        <div class="space-y-2">
          <Label>{{ $t('walletComponents.channelDetails') }}</Label>
          <div class="rounded-lg border p-3 space-y-2">
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ reuseFunding ? (locale.startsWith('zh') ? '复用通道地址上的白聪' : 'Use existing channel BTC') : $t('walletComponents.fundingAmount') }}</span>
              <span class="font-medium">{{ confirmAmount }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.capacity') }}</span>
              <span class="font-medium">{{ channelCapacityDisplay }}</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.spendable') }}</span>
              <span class="font-medium">{{ initialSpendableDisplay }}</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.serviceFee') }}</span>
              <span class="font-medium">{{ feePreview?.feeToDao ?? '-' }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.commitmentReserve') }}</span>
              <span class="font-medium">{{ feePreview?.openFee?.commitmentFee ?? '-' }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.minimumReserve') }}</span>
              <span class="font-medium">{{ feePreview?.openFee?.minReserveSats ?? '-' }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.networkFee') }}</span>
              <span class="font-medium">{{ feePreview?.estimatedNetworkFee ?? (reuseFunding ? 0 : '-') }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.requiredInput') }}</span>
              <span class="font-medium">{{ feePreview?.requiredInputSats ?? (reuseFunding ? 0 : '-') }} sats</span>
            </div>
            <div v-if="feePreview?.validationError" class="text-sm text-destructive">
              {{ feePreview.validationError }}
            </div>
            <div v-if="!reuseFunding" class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.btcFeeRate') }}</span>
              <span class="font-medium">{{ btcFeeRate }} sat/vB</span>
            </div>
            <p v-if="!reuseFunding" class="text-xs text-muted-foreground">
              {{ $t('walletComponents.feeHelp') }}
            </p>

          </div>
        </div>
      </div>
      <DialogFooter>
        <Button variant="secondary" @click="showConfirmDialog = false" class="h-11 mt-2">
          {{ $t('walletComponents.cancel') }}
        </Button>
        <Button 
          :disabled="loading || !feePreview?.valid"
          @click="confirmOpenChannel" 
          class="h-11 mt-2"
        >
          <Icon v-if="loading" icon="lucide:loader-2" class="w-4 h-4 mr-2 animate-spin" />
          {{ $t(loading ? 'walletComponents.opening' : 'walletComponents.openChannel') }}
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script lang="ts" setup>
import { useI18n } from 'vue-i18n'
const { t, locale } = useI18n()
import { ref, computed, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Icon } from '@iconify/vue'
import { useChannelStore, useGlobalStore, useWalletStore } from '@/store'
import CopyButton from '@/components/common/CopyButton.vue'
import { generateMempoolUrl, hideAddress } from '@/utils'
import { Chain } from '@/types/index'
import { assertWalletIdentityReady } from '@/lib/identity-boundary'
import satsnetStp from '@/utils/stp'
import { useToast } from '@/components/ui/toast-new'
import { getChannelStatusText } from '@/composables'
import ChannelAssetsTabs from '@/components/asset/ChannelAssetsTabs.vue'
import ClosedChannelRecovery from '@/components/wallet/ClosedChannelRecovery.vue'
import type { ChannelOpenFeeInfo } from '@/utils/stp'

const selectedType = defineModel<string>('selectedType', { default: 'ORDX' })
defineEmits(['splicing_out', 'unlock'])

const walletStore = useWalletStore()
const { walletId, accountIndex, btcFeeRate, network } = storeToRefs(walletStore)
const { env, hideBalance } = storeToRefs(useGlobalStore())

const channelStore = useChannelStore()

const {
  channel, channelAddress, fundingView, fundingLoading, fundingError, addressAssets, allAssetList,
} = storeToRefs(channelStore)
const channelExplorer = computed(() => generateMempoolUrl({
  path: `address/${channelAddress.value}`, network: network.value, chain: Chain.BTC, env: env.value,
}))
const publicChannel = computed(() => fundingView.value?.state === 'public')
const channelL2Explorer = computed(() => channel.value && !publicChannel.value ? generateMempoolUrl({
  path: `address/${channel.value.channelId}`, network: network.value, chain: Chain.SATNET, env: env.value,
}) : '')
const displayAddressAssets = computed(() => fundingView.value && !fundingLoading.value && !fundingError.value
  ? addressAssets.value : null)
const channelReady = computed(() => channel.value?.assetActionsReady === true && !publicChannel.value)
const fundingAction = computed(() => !fundingError.value ? fundingView.value?.fundingAction : undefined)
const canOpen = computed(() => fundingAction.value === 'open')
const fundingReviewLabel = computed(() => {
  switch (fundingAction.value) {
    case 'review_open':
    case 'open': return t('walletComponents.openChannel')
    case 'review_rebuild':
    case 'rebuild': return t('walletChannel.rebuildAction')
    default: return ''
  }
})
const { toast } = useToast()

const loading = ref(false)
const showAmt = ref(false)
const channelAmt = ref('')
const showConfirmDialog = ref(false)
let openGeneration: number | undefined
let openAddress = ''
const feePreview = ref<ChannelOpenFeeInfo | null>(null)
const usesChannelFunds = (preview: ChannelOpenFeeInfo | null) =>
  !!preview?.valid && preview.feeToDao === 0 && !preview.requiredInputSats &&
  preview.channelCapacity != null && preview.channelCapacity >= preview.minCapacity
const reuseFunding = computed(() => usesChannelFunds(feePreview.value))
const confirmAmount = computed(() => (reuseFunding.value ? feePreview.value?.channelCapacity : feePreview.value?.amount) ?? 0)
const amountBelowMinimum = computed(() => Boolean(
  feePreview.value && !feePreview.value.valid &&
  /capacity must be at least/i.test(feePreview.value.validationError || '')
))
const initialSpendableSats = computed(() => {
  const preview = feePreview.value
  if (!preview || amountBelowMinimum.value || preview.channelCapacity == null) return null
  return Math.max(0, preview.channelCapacity - preview.openFee.commitmentFee - preview.openFee.minReserveSats)
})
const channelCapacityDisplay = computed(() => {
  if (!feePreview.value) return '-'
  if (amountBelowMinimum.value) return t('walletComponents.belowMinimum')
  return `${feePreview.value.channelCapacity} sats`
})
const initialSpendableDisplay = computed(() => {
  if (amountBelowMinimum.value) return t('walletComponents.belowMinimum')
  return initialSpendableSats.value == null ? '-' : `${initialSpendableSats.value} sats`
})

const showRebuild = ref(false)
const showExpand = ref(false)
const expandProgress = ref<{ asset: string, index: number, total: number } | null>(null)
const expandResult = ref<{ txIds: string[], error?: string } | null>(null)
const expandTxUrl = (txId: string) => generateMempoolUrl({
  path: `tx/${txId}`, network: network.value, chain: Chain.SATNET, env: env.value,
})
let reviewedAddress = ''
let reviewGeneration: number | undefined
const reviewExpand = () => {
  reviewGeneration = assertWalletIdentityReady()
  reviewedAddress = channelAddress.value
  expandProgress.value = null
  expandResult.value = null
  showExpand.value = true
}
const confirmExpand = async () => {
  if (loading.value || fundingLoading.value || !channelReady.value || !fundingView.value?.canReviewExpand || !channel.value) return
  const channelId = channel.value.channelId
  const generation = reviewGeneration
  loading.value = true
  try {
    assertWalletIdentityReady(generation)
    await channelStore.refreshChannelFunding()
    assertWalletIdentityReady(generation)
    if (channelId !== channel.value?.channelId || reviewedAddress !== channelAddress.value ||
        !channelReady.value || fundingError.value || !fundingView.value?.canReviewExpand) {
      throw new Error(t('walletChannel.fundingChanged'))
    }
    const [error, result] = await satsnetStp.expandAllAssets(channelId, (asset, index, total) => {
      try { assertWalletIdentityReady(generation) } catch { return }
      expandProgress.value = { asset: asset === '::' ? 'BTC' : asset, index, total }
    })
    assertWalletIdentityReady(generation)
    expandResult.value = { txIds: result?.txIds ?? [], error: error?.message }
  } catch (error) {
    if (showExpand.value) expandResult.value = { txIds: [], error: error instanceof Error ? error.message : String(error) }
  } finally {
    loading.value = false
    expandProgress.value = null
    void channelStore.refreshChannelFunding()
  }
}
const checkFunding = async (generation: number | undefined, address: string) => {
  const [error, view] = await satsnetStp.previewChannelFunding()
  assertWalletIdentityReady(generation)
  if (error || !view || view.address !== address || channelAddress.value !== address) {
    throw error || new Error(t('walletChannel.fundingChanged'))
  }
  fundingView.value = view
  return view
}
const previewOpen = async (generation: number | undefined, address: string, amount: number) => {
  const [error, preview] = await satsnetStp.previewOpenChannel(btcFeeRate.value, amount)
  assertWalletIdentityReady(generation)
  if (error || !preview) throw error || new Error(t('walletComponents.feeUnavailable'))
  if (!canOpen.value || channelAddress.value !== address) throw new Error(t('walletChannel.fundingChanged'))
  return preview
}

const reviewOpen = (generation: number | undefined, address: string, preview: ChannelOpenFeeInfo) => {
  openGeneration = generation
  openAddress = address
  feePreview.value = preview
  showConfirmDialog.value = true
}

const reviewFunding = async () => {
  if (loading.value || fundingLoading.value || !fundingReviewLabel.value) return
  if (showAmt.value && canOpen.value) {
    showAmt.value = false
    return
  }
  const generation = assertWalletIdentityReady()
  reviewedAddress = channelAddress.value
  loading.value = true
  try {
    const view = await checkFunding(generation, reviewedAddress)
    if (view.fundingAction === 'open') {
      if (view.state === 'unanchored') {
        // Preview requires a positive amount. Read the minimum before asking the SDK to select a full output.
        const { minCapacity, feeToDao } = await previewOpen(generation, view.address, 1)
        if (feeToDao === 0) {
          const preview = await previewOpen(generation, view.address, minCapacity)
          if (usesChannelFunds(preview)) {
            reviewOpen(generation, view.address, preview)
            return
          }
        }
      }
      showAmt.value = true
      return
    }
    if (view.fundingAction !== 'rebuild') return
    reviewGeneration = generation
    showRebuild.value = true
  } catch (error) {
    toast({ title: t('common.error'), description: error instanceof Error ? error.message : String(error), variant: 'destructive' })
  } finally {
    loading.value = false
  }
}
const confirmRebuild = async () => {
  if (loading.value || fundingLoading.value || fundingAction.value !== 'rebuild') return
  loading.value = true
  try {
    assertWalletIdentityReady(reviewGeneration)
    const view = await checkFunding(reviewGeneration, reviewedAddress)
    if (view.fundingAction !== 'rebuild') {
      throw new Error(t('walletChannel.fundingChanged'))
    }
    const [error, result] = await satsnetStp.rebuildChannel()
    assertWalletIdentityReady(reviewGeneration)
    if (error || !result?.txId) throw error || new Error(t('walletChannel.fundingChanged'))
    showRebuild.value = false
    toast({ title: t('walletChannel.rebuildSubmitted') })
    channelStore.invalidateCurrentChannel()
    void channelStore.refreshChannelFunding()
  } catch (error) {
    toast({ title: t('common.error'), description: String(error instanceof Error ? error.message : error), variant: 'destructive' })
  } finally {
    loading.value = false
  }
}

const clear = () => {
  showAmt.value = false
  channelAmt.value = ''
  showConfirmDialog.value = false
  feePreview.value = null
}

const amtConfirm = async () => {
  if (loading.value || fundingLoading.value || !canOpen.value) return
  const scope = assertWalletIdentityReady()
  const reviewedAddress = channelAddress.value
  const amt = Number(channelAmt.value)

  if (!Number.isSafeInteger(amt) || amt <= 0) {
    toast({
      title: t('walletComponents.error'),
      description: t('walletComponents.positiveAmount'),
      variant: 'destructive',
    })
    return
  }

  loading.value = true
  try {
    const preview = await previewOpen(scope, reviewedAddress, amt)
    reviewOpen(scope, reviewedAddress, preview)
  } catch (error) {
    toast({ title: t('walletComponents.error'), description: error instanceof Error ? error.message : String(error), variant: 'destructive' })
  } finally {
    loading.value = false
  }
}

const confirmOpenChannel = async () => {
  if (loading.value || fundingLoading.value || !canOpen.value || !feePreview.value?.valid || !confirmAmount.value) return
  loading.value = true
  try {
    assertWalletIdentityReady(openGeneration)
    await checkFunding(openGeneration, openAddress)
    if (!canOpen.value || channelAddress.value !== openAddress) throw new Error(t('walletChannel.fundingChanged'))
    if (reuseFunding.value) {
      const preview = await previewOpen(openGeneration, openAddress, confirmAmount.value)
      if (!usesChannelFunds(preview) || preview.channelCapacity !== confirmAmount.value) {
        clear()
        throw new Error(t('walletChannel.fundingChanged'))
      }
    }
    const [error] = await satsnetStp.openChannel(btcFeeRate.value, confirmAmount.value, [], '::open')
    assertWalletIdentityReady(openGeneration)
    if (error) throw error
    clear()
    channelStore.invalidateCurrentChannel()
    void channelStore.refreshChannelFunding()
    toast({ title: t('walletComponents.success'), description: t('walletComponents.openingStarted') })
  } catch (error) {
    toast({ title: t('walletComponents.error'), description: String(error instanceof Error ? error.message : error), variant: 'destructive' })
  } finally {
    loading.value = false
  }
}

const channelStatusText = computed(() => {
  if (publicChannel.value) return t('channelAction.public')
  if (fundingView.value?.state === 'closed') return t('walletChannel.forceClosed')
  if (fundingView.value?.state === 'staked') return t('walletChannel.staked')
  if (!channel.value) return ''
  const status = channel.value?.status
  if (status === 16 && channel.value.pendingSplicing === 'in') {
    return t('walletComponents.splicingIn')
  }
  if (status === 16 && channel.value.pendingSplicing === 'out') {
    return t('walletComponents.splicingOut')
  }
  if (status > 0 && status < 5) {
    return t('walletComponents.channelOpening')
  } else if (status >= 7 && status <= 15) {
    return t('walletComponents.channelClosing')
  } else {
    return getChannelStatusText(status, t)
  }
})

watch([walletId, accountIndex, network], () => {
  clear()
  showRebuild.value = false
  showExpand.value = false
  void channelStore.refreshChannelFunding()
}, { immediate: true })

watch(() => [channel.value?.address, channel.value?.status, channel.value?.pendingSplicing].join('|'), () => {
  void channelStore.refreshChannelFunding()
})
</script>

<style></style>

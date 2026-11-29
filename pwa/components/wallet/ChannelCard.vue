<template>
  <!-- <div class="flex  items-center flex-wrap gap-2 mb-2" v-if="channel">
    <CopyCard :text="channel.address" class="flex-1">
      <Button asChild size="sm" variant="link">
        <a
          :href="`https://mempool.space/zh/testnet4/address/${channel.address}`"
          target="_blank"
        >
          {{ hideAddress(channel.address) }}
        </a>
      </Button>
    </CopyCard>
    <Button asChild size="sm" variant="link">
      <a
        :href="`https://satstestnet-mempool.sat20.org/address/${channel.address}`"
        target="_blank"
      >
        Open L2
      </a>
    </Button>
  </div> -->
  <div class="relative" v-if="channel">
    <!-- <div class="relative" v-if="channel"></div> -->
    <div
      class="absolute w-full h-full z-10 flex justify-center items-center bg-gray-900 bg-opacity-95 left-0 top-0"
      v-if="channel.status !== 16 || channel.pendingSplicing"
    >
      <p>{{ channelStatusText }}</p>
    </div>
    <ChannelAssetsTabs @update:model-value="updateSelectedType" v-model="selectedType" :assets="channelAssets" @splicing_out="$emit('splicing_out', $event)" @unlock="$emit('unlock', $event)" />
    <!-- <Progress :value="progressValue" class="w-full" /> -->
  </div>
  <div>
    <Button @click="openHandler" v-if="!channel" class="w-full"> {{ $t('walletComponents.open') }} </Button>
    <div v-if="showAmt">
      <div class="flex w-full mt-2">
        <div class="flex-1 relative">
          <Input v-model="channelAmt" class="pr-12" />
          <span
            class="absolute right-3 top-1/2 transform -translate-y-1/2 text-gray-500 dark:text-gray-400 text-xs"
            >sats</span
          >
        </div>
        <Button
          :disabled="!channelAmt"
          @click="amtConfirm"
          :class="{ 'opacity-50 pointer-events-none': loading }"
          class="ml-2"
        >
          {{ $t('walletComponents.confirm') }}
        </Button>
      </div>
    </div>
  </div>

  <!-- Channel Confirmation Dialog -->
  <Dialog :open="showConfirmDialog" @update:open="showConfirmDialog = $event">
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
              <span class="text-muted-foreground">{{ $t('walletComponents.fundingAmount') }}</span>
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
              <span class="font-medium">{{ feePreview?.estimatedNetworkFee ?? '-' }} sats</span>
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.requiredInput') }}</span>
              <span class="font-medium">{{ feePreview?.requiredInputSats ?? '-' }} sats</span>
            </div>
            <div v-if="feePreview?.validationError" class="text-sm text-destructive">
              {{ feePreview.validationError }}
            </div>
            <div class="flex justify-between text-sm">
              <span class="text-muted-foreground">{{ $t('walletComponents.btcFeeRate') }}</span>
              <span class="font-medium">{{ btcFeeRate }} sat/vB</span>
            </div>
            <p class="text-xs text-muted-foreground">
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
const { t } = useI18n()
import { ref, computed, onMounted, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import Progress from '@/components/ui/progress/index.vue'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Icon } from '@iconify/vue'
import { useChannelStore, useWalletStore } from '@/store'
import satsnetStp from '@/utils/stp'
import { useToast } from '@/components/ui/toast-new'
import { getChannelStatusText } from '@/composables'
import ChannelAssetsTabs from '@/components/asset/ChannelAssetsTabs.vue'
import type { ChannelOpenFeeInfo } from '@/utils/stp'

const selectedType = defineModel<string>('selectedType')
const emit = defineEmits(['splicing_out', 'unlock', 'update:selectedType'])

const walletStore = useWalletStore()
const { walletId, accountIndex, btcFeeRate } = storeToRefs(walletStore)

const channelStore = useChannelStore()

const { channel, plainList, sat20List, brc20List, runesList, rgb11List } = storeToRefs(channelStore)
const { toast } = useToast()

const loading = ref(false)
const showAmt = ref(false)
const channelAmt = ref('')
const showConfirmDialog = ref(false)
const confirmAmount = ref(0)
const feePreview = ref<ChannelOpenFeeInfo | null>(null)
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

// 通道状态进度
const progressValue = computed(() => {
  if (!channel.value) return 0
  const status = channel.value.status
  // 根据状态返回进度值
  switch (status) {
    case 1: return 20  // 初始化
    case 2: return 40  // 等待确认
    case 3: return 60  // 确认中
    case 4: return 80  // 即将完成
    case 16: return 100 // 已完成
    default: return 0
  }
})

const channelAssets = computed(() => {
  console.log('channelAssets');
  console.log(selectedType.value);
  console.log(plainList.value);
  console.log(sat20List.value);
  console.log(runesList.value);
  console.log(brc20List.value);
  
  switch (selectedType.value) {
    case 'BTC':
      return (plainList.value).map(asset => ({ ...asset, type: 'BTC' }))
    case 'ORDX':
      return (sat20List.value).map(asset => ({ ...asset, type: 'ORDX' }))
    case 'Runes':
      console.log('Runes');
      console.log(runesList.value);
      const list = (runesList.value).map(asset => ({ ...asset, type: 'Runes' }))
      console.log('list');
      console.log(list);
      return list
    case 'BRC20':
      return (brc20List.value).map(asset => ({ ...asset, type: 'BRC20' }))
    case 'RGB11':
      return rgb11List.value
    default:
      return []
  }
})

console.log('channelAssets 11');
console.log(channelAssets);


const openHandler = () => {
  showAmt.value = !showAmt.value
}

const updateSelectedType = (value: string) => {
  console.log('updateSelectedType', value)
  emit('update:selectedType', value)
}

const clear = () => {
  showAmt.value = false
  channelAmt.value = ''
  showConfirmDialog.value = false
  feePreview.value = null
}

const amtConfirm = async () => {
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
	const [previewErr, preview] = await satsnetStp.previewOpenChannel(btcFeeRate.value, amt)
	loading.value = false
	if (previewErr || !preview) {
	  toast({
	    title: t('walletComponents.error'),
	    description: previewErr?.message || t('walletComponents.feeUnavailable'),
	    variant: 'destructive',
	  })
	  return
	}

  // 设置确认对话框的数据
  confirmAmount.value = amt
  feePreview.value = preview
  
  // 显示确认对话框
  showConfirmDialog.value = true
}

const confirmOpenChannel = async () => {
	if (!feePreview.value?.valid) {
	  return
	}
  loading.value = true
  showConfirmDialog.value = false

  const memo = '::open'
  const [err, result] = await satsnetStp.openChannel(btcFeeRate.value, confirmAmount.value, [], memo)

  if (err) {
    toast({
      title: t('walletComponents.error'),
      description: err.message,
      variant: 'destructive',
    })
    loading.value = false
    return
  }
  
  channelStore.invalidateCurrentChannel()
  void channelStore.getCurrentChannel().catch((error) => {
    console.warn('Channel refresh failed after opening:', error)
  })
  clear()
  loading.value = false
  
  toast({
    title: t('walletComponents.success'),
    description: t('walletComponents.openingStarted'),
  })
}

const channelStatusText = computed(() => {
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

const checkChannel = async (force: boolean) => {
  const chanid = channel.value!.chanid

  const [err, result] = await satsnetStp.getChannelStatus(chanid)
  if (err) {
    return false
  }
  if (force && result >= 16) {
    return true
  }
  if (result !== 16) {
    return false
  }
  return true
}

const closeChannel = async (closeHanlder: any, force: boolean = false) => {
  loading.value = true
  console.log('close')

  const chanid = channel.value!.chanid
  const status = await checkChannel(force)
  if (!status) {
    toast({
      title: t('walletComponents.error'),
      description: t('walletComponents.unconfirmedChannel'),
      variant: 'destructive',
    })
    loading.value = false
    return
  }
  const [err, result] = await satsnetStp.closeChannel(chanid, 0, force)
  closeHanlder()
  if (err) {
    toast({
      title: t('walletComponents.error'),
      description: err.message,
      variant: 'destructive',
    })
    loading.value = false
    return
  } else {
    toast({
      title: t('walletComponents.success'),
      description: t('walletComponents.closeSuccess'),
    })
  }
  loading.value = false
  // await store.setChannels([])
  await channelStore.getCurrentChannel()
  // btcStore.retry()
}
onMounted(() => {
  channelStore.getCurrentChannel()
})

watch([walletId, accountIndex], async () => {
  await channelStore.getCurrentChannel()
})


</script>

<style></style>

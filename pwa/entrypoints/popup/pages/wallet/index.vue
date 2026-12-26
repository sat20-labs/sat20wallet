<template>
  <LayoutHome class="">
    <WalletHeader show-sync-status />

    <AccountAutopayReminder />


    <!-- 没有名字时的提醒区域 -->
    <div v-if="!currentUserName"
      class="flex items-center justify-between p-3 rounded-lg bg-muted/50 border border-muted mb-3">
      <div class="flex items-center space-x-2">
        <Icon icon="lucide:user-plus" class="w-4 h-4 text-muted-foreground" />
        <span class="text-sm text-muted-foreground">{{ $t('wallet.noNameSet') }}</span>
      </div>
      <Button variant="outline" size="sm" @click="editUserName" class="text-primary hover:text-primary">
        <Icon icon="lucide:plus" class="w-4 h-4" />
        <span class="ml-1 text-xs">{{ $t('wallet.setName') }}</span>
      </Button>
    </div>

    <!-- 钱包地址 -->
    <div class="flex items-center justify-between p-2 rounded-lg bg-muted/80 hover:bg-muted transition-all gap-2">
      <!-- 圆形背景 + 居中 Icon -->
      <span
        class="w-9 h-9 flex items-center justify-center bg-gradient-to-tr from-[#6600cc] to-[#a0076d] text-foreground rounded-full">
        <Icon icon="lucide:user-round" class="w-5 h-5 text-white/80 flex-shrink-0" />
      </span>

      <!-- 账户信息区域 -->
      <div class="flex min-w-0 flex-1 flex-col">
        <!-- 用户名（如果有） -->
        <div v-if="currentUserName" class="flex items-center space-x-2 mb-1">
          <span class="text-sm font-medium text-foreground truncate max-w-[120px]">{{ currentUserName }}</span>
          <Button variant="ghost" size="sm" @click="editUserName"
            class="h-auto p-0 text-muted-foreground hover:text-foreground flex-shrink-0">
            <Icon icon="lucide:edit-3" class="w-3 h-3" />
          </Button>
        </div>

        <!-- 账户地址 -->
        <span v-if="isETH" class="text-xs text-muted-foreground">{{ xapEthLabel }}</span>
        <a v-else :href="accountExplorerUrl" target="_blank" rel="noopener noreferrer" :title="$t('wallet.viewTradeHistory')"
          :class="currentUserName ? 'text-xs' : ''" class="truncate text-muted-foreground hover:underline">
          {{ hideAddress(showAddress) }}
        </a>
      </div>

      <div class="flex shrink-0 items-center">
        <Button v-if="!isChannelActive && !isETH" variant="ghost" size="icon" class="min-h-10 min-w-10 text-foreground/50"
          :aria-label="$t('balanceSummary.Receive')" :title="$t('balanceSummary.Receive')"
          :disabled="!showAddress" @click="showReceiveDialog = true">
          <Icon icon="lucide:qr-code" aria-hidden="true" class="size-4" />
        </Button>
        <CopyButton v-if="!isETH" :text="showAddress" class="text-foreground/50" />
        <SubWalletSelector />
      </div>
    </div>
    <ReceiveQRCode v-if="showReceiveDialog && showAddress && !isChannelActive && !isETH" :key="balanceSummaryKey"
      :address="showAddress" :account-name="receiveAccountName" :chain="selectedChainLabel"
      @close="showReceiveDialog = false" />
    <!-- 资产余额 -->
    <BalanceSummary v-if="!isETH" :key="balanceSummaryKey" :selectedChain="selectedChainLabel" :mempool-url="mempoolUrl"
      @asset-action="(action, asset) => assetList?.openAssetOperation(action, asset)" />

    <!-- 资产列表 -->
    <AssetList ref="assetList" class="mt-4" v-model:model-value="selectTab" @update:model-value="tabChange">
    </AssetList>

  </LayoutHome>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { ref, computed, onMounted, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { Icon } from '@iconify/vue'
import { hideAddress } from '@/utils'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import LayoutHome from '@/components/layout/LayoutHome.vue'
import WalletHeader from '@/components/wallet/HomeHeader.vue'
import AccountAutopayReminder from '@/components/account/AccountAutopayReminder.vue'
import { assertWalletIdentityReady } from '@/lib/identity-boundary'
import { wireWalletIdToStoreId } from '@/lib/wire-wallet-id'
import L1Card from '@/components/wallet/L1Card.vue'
import L2Card from '@/components/wallet/L2Card.vue'

import SubWalletSelector from '@/components/wallet/SubWalletSelector.vue'
import { xapEnabled, xapEthLabel } from '@/utils/networkMode'
import CopyButton from '@/components/common/CopyButton.vue'
import ReceiveQRCode from '@/components/wallet/ReceiveQRCode.vue'
import { useChannelStore, useWalletStore, useL1Store } from '@/store'
import { useL1Assets, useL2Assets } from '@/composables'
import { useAssetOperations } from '@/composables/useAssetOperations'
import { useRouter, useRoute } from 'vue-router'
import { useToast } from '@/components/ui/toast-new'
import walletManager from '@/utils/sat20'
import satsnetStp from '@/utils/stp'
import AssetList from '@/components/wallet/AssetList.vue'
import BalanceSummary from '@/components/asset/BalanceSummary.vue'
import { Chain } from '@/types/index'
import { useGlobalStore } from '@/store/global'
import { generateMempoolUrl } from '@/utils'
import { useNameManager } from '@/composables/useNameManager'

const { t } = useI18n()

console.log('Debug: This is index.vue')

// 钱包数据
const walletStore = useWalletStore()
const l1Store = useL1Store()
const channelStore = useChannelStore()
const router = useRouter()
const route = useRoute()

// 名字管理
const {
  currentName,
} = useNameManager()


let { address, network } = storeToRefs(walletStore)
const { channel } = storeToRefs(channelStore)
const { accountIndex, walletId } = storeToRefs(walletStore)
const { plainList, sat20List, brc20List, runesList } = storeToRefs(l1Store)

const normalizeTab = (value: unknown) => {
  const tab = String(value || 'l1')
  if (xapEnabled(network.value) && tab === 'eth') return tab
  return ['l1', 'channel', 'l2'].includes(tab) ? tab : 'l1'
}

const routeTab = () => {
  return normalizeTab(route.query?.tab)
}

// 状态管理
const selectTab = ref(routeTab())
const assetList = ref<InstanceType<typeof AssetList> | null>(null)
const isL1AssetsActive = computed(() => selectTab.value === 'l1')
const isL2AssetsActive = computed(() => selectTab.value === 'l2')
const isETH = computed(() => selectTab.value === 'eth')
const isChannelActive = computed(() => selectTab.value === 'channel')
const assetQueriesReady = ref(false)
const { refreshL1Assets } = useL1Assets({
  enabled: computed(() => assetQueriesReady.value && isL1AssetsActive.value),
})
const { refreshL2Assets } = useL2Assets({
  enabled: computed(() => assetQueriesReady.value && isL2AssetsActive.value),
})
//const selectedType = ref('BTC')
const selectedType = ref('ORDX')

const globalStore = useGlobalStore()
const { env } = storeToRefs(globalStore)

// 当前用户名
const currentUserName = computed(() => currentName.value)

// 编辑用户名
const editUserName = () => {
  router.push('/wallet/name-select')
}
const selectedChainLabel = computed(() => {
  const selectedItem = items.find(item => item.value === selectTab.value)
  return selectedItem ? selectedItem.label.toLowerCase() : 'unknown'
})
const balanceSummaryKey = computed(() => [
  env.value || '',
  network.value || '',
  selectedChainLabel.value,
  walletId.value || '',
  accountIndex.value ?? '',
  address.value || '',
].join(':'))
const showReceiveDialog = ref(false)
const receiveAccountName = computed(() => {
  const account = walletStore.accounts?.find(item => item.index === accountIndex.value)
  return account?.did || account?.name || ''
})
console.log('selectTab', selectTab)
console.log('selectedChainLabel', selectedChainLabel)
console.log('address', address)
const showAddress = address
const accountExplorerUrl = computed(() => generateMempoolUrl({
  network: network.value, env: env.value,
  chain: isL2AssetsActive.value ? Chain.SATNET : Chain.BTC,
  path: `address/${address.value}`,
}))

const mempoolUrl = computed(() => {
  if (selectedChainLabel.value === 'bitcoin') {
    return generateMempoolUrl({
      network: network.value,
      chain: Chain.BTC,
      path: `address/${address.value}`,
    })
  } else if (selectedChainLabel.value === 'channel') {
    if (!channelStore.channelAddress) return ''
    return generateMempoolUrl({
      network: network.value,
      chain: Chain.BTC,
      path: `address/${channelStore.channelAddress}`,
      env: env.value,
    })
  } else if (selectedChainLabel.value === 'satoshinet') {
    return generateMempoolUrl({
      network: network.value,
      path: `address/${address.value}`,
      chain: Chain.SATNET,
      env: env.value,
    })
  }
  return '' // 默认返回空字符串，防止未匹配的情况
})

const refreshActiveWalletView = async () => {
  if (isL1AssetsActive.value) {
    await refreshL1Assets()
    return
  }
  if (isL2AssetsActive.value) {
    await refreshL2Assets()
    return
  }
  if (isChannelActive.value) {
    await channelStore.getCurrentChannel()
  }
}

const l1Assets = computed(() => {
  switch (selectedType.value) {
    case 'BTC':
      return plainList.value || []
    case 'ORDX':
      return sat20List.value || []
    case 'Runes':
      return runesList.value || []
    case 'BRC20':
      return brc20List.value || []
    default:
      return []
  }
})

// 导航项
const items = [
  { label: 'Ethereum', value: 'eth' },
  {
    label: 'Bitcoin',
    value: 'l1',
  },
  {
    label: 'Channel',
    value: 'channel',
  },
  {
    label: 'SatoshiNet',
    value: 'l2',
  },
]
watch(balanceSummaryKey, () => { showReceiveDialog.value = false })




const { toast } = useToast()


// 资产操作
const {
  handleSend,
  handleDeposit,
  handleWithdraw,
  handleLock,
  handleUnlock,
  handleSplicingIn,
  handleSplicingOut,
} = useAssetOperations()

// 处理通道回调
const channelCallback = async (e: any, value?: unknown) => {
  console.log('channel callback')
  let msg = ''
  const channelHandler = async () => {
    if (isChannelActive.value) await channelStore.refreshChannelFunding()
    else await channelStore.getCurrentChannel()
  }
  switch (e) {
    case 'channelrebuildfundingrequired': {
      try {
        const notificationGeneration = assertWalletIdentityReady()
        const notice: unknown = typeof value === 'string' ? JSON.parse(value) : value
        if (!notice || typeof notice !== 'object' || !('walletId' in notice) || !('accountIndex' in notice) ||
          !('channelId' in notice) || !('message' in notice)) return
        // Capture primitive fields before awaiting: an object callback payload
        // can otherwise change under us even without a wallet transition.
        const noticeWalletId = wireWalletIdToStoreId(notice.walletId)
        const noticeAccountIndex = notice.accountIndex
        const noticeChannelId = notice.channelId
        const noticeMessage = notice.message
        if (noticeWalletId === null || noticeWalletId !== walletId.value ||
          typeof noticeAccountIndex !== 'number' || !Number.isSafeInteger(noticeAccountIndex) || noticeAccountIndex < 0 ||
          noticeAccountIndex !== accountIndex.value || typeof noticeChannelId !== 'string' || typeof noticeMessage !== 'string') return
        await channelStore.getCurrentChannel()
        assertWalletIdentityReady(notificationGeneration)
        if (noticeWalletId !== walletId.value || noticeAccountIndex !== accountIndex.value) return
        channelStore.setClosedRebuildFundingNotice({ walletId: noticeWalletId, accountIndex: noticeAccountIndex,
          channelId: noticeChannelId, message: noticeMessage, assetRestorationOnly: channelStore.channel?.status === 16, identityGeneration: notificationGeneration })
        toast({ title: t('pwaUi.home.recoveryPaused'), description: noticeMessage })
      } catch { /* A malformed or stale notice never authorizes a transfer. */ }
      return
    }
    case 'splicingin':
      msg = t('pwaUi.home.splicingIn')
      await channelHandler()
      await refreshL1Assets()
      break
    case 'expanded':
      msg = t('pwaUi.home.splicingIn')
      await channelHandler()
      await refreshL1Assets()
      break

    case 'splicingout':
      msg = t('pwaUi.home.splicingOut')
      await channelHandler()
      await refreshL1Assets()
      break
    case 'channelopened':
      msg = t('pwaUi.home.opened')
      await channelHandler()
      await refreshL1Assets()
      break
    case 'channelrestored':
      await channelStore.getCurrentChannel()
      await refreshL1Assets()
      break
    case 'channelclosedforcely':
    case 'channelclosed':
      msg = t('pwaUi.home.closed')
      channelStore.invalidateCurrentChannel()
      await channelHandler()
      await refreshL1Assets()
      break
    case 'utxounlockedorlocked':
      msg = t('pwaUi.home.utxoChanged')
      // This event only changes SatoshiNet balances; outside Bitcoin
      // funding is unchanged and does not need another overview request.
      await channelStore.getCurrentChannel()
      await refreshL2Assets()
      break
    default:
      await refreshActiveWalletView()
      break
  }
  if (msg) {
    toast({
      title: t('common.success'),
      description: msg,
      variant: 'success'
    })
  }
}

// 监听路由变化
const handleRouteChange = () => {
  console.log('route.query', route.query)
  const tabQuery = route.query?.tab
  if (tabQuery) {
    const tab = normalizeTab(tabQuery)
    selectTab.value = tab
    if (String(tabQuery) !== tab) {
      router.replace({ path: '/wallet', query: { tab } })
    }
  }
}

watch(() => route.query.tab, handleRouteChange, { immediate: true })

const tabChange = (value: string) => {
  console.log('tabChange', value)
  const tab = normalizeTab(value)
  selectTab.value = tab
  router.replace({ path: '/wallet', query: { tab } })
}



// 生命周期钩子
onMounted(() => {
  assetQueriesReady.value = true
  walletManager.registerCallback(channelCallback)
  satsnetStp.registerCallback(channelCallback)

})
</script>

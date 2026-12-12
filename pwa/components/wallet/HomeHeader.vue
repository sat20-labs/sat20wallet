<template>
  <header class="mb-5 flex flex-wrap items-center justify-between gap-2">
    <!-- 左侧钱包选择 -->
    <div class="flex min-w-0 items-center gap-2">
      <WalletSelector @wallet-changed="handleWalletChange" @wallet-created="handleWalletCreated" />
      <RouterLink
        v-if="showSyncStatus && syncStatus"
        to="/wallet/setting/account-management"
        class="inline-flex min-h-10 shrink-0 items-center rounded px-1 text-xs font-medium hover:underline"
        :class="syncStatus === 'error' ? 'text-destructive' : 'text-muted-foreground'"
        :aria-label="$t('accountManagement.syncLabel', { status: $t(`accountManagement.syncBadge.${syncStatus}`) })"
      >
        {{ $t(`accountManagement.syncBadge.${syncStatus}`) }}
      </RouterLink>
    </div>

    <!-- 右侧功能按钮 -->
    <div class="flex flex-wrap items-center gap-1.5">
      <BtcFeeSelect @change="walletStore.setBtcFeeRate" />
      <SatsnetFeeSelect @change="walletStore.setSatsnetFeeRate" />
      <NetworkSelect />
    </div>
  </header>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import BtcFeeSelect from '@/components/common/BtcFeeSelect.vue'
import SatsnetFeeSelect from '@/components/common/SatsnetFeeSelect.vue'
import NetworkSelect from '@/components/common/NetworkSelect.vue'
import WalletSelector from './WalletSelector.vue'
import { useWalletStore } from '@/store'
import { useAccountManagementStore } from '@/store/accountManagement'

// 状态管理
defineProps<{ showSyncStatus?: boolean }>()
const walletStore = useWalletStore()
const account = useAccountManagementStore()
const syncStatus = computed(() => {
  if (!account.sessionReady) return ''
  const state = account.status?.state
  const backup = account.status?.backup_state
  if (account.readinessError || account.moduleIssues.length || backup === 'error' || backup === 'conflict') return 'error'
  if (state === 'local' || state === 'locked') return state
  if (state === 'ready' && backup === 'backed_up') return 'synced'
  if (state || account.loading) return 'syncing'
  return ''
})

// 事件处理
const handleWalletChange = (wallet: any) => {
  console.log('Wallet changed:', wallet)
  // TODO: 实现钱包切换逻辑
}

const handleWalletCreated = (wallet: any) => {
  console.log('New wallet created:', wallet)
  // TODO: 实现新钱包创建后的逻辑
}
</script>

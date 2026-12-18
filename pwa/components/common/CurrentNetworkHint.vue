<template>
  <p v-if="networkKey" class="text-sm text-muted-foreground">
    {{ $t('networkSelect.currentNetwork') }} {{ $t(networkKey) }}
  </p>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useWalletStore } from '@/store'
import { Network } from '@/types'

const walletStore = useWalletStore()
const networkKey = computed(() => {
  switch (walletStore.network) {
    case Network.MAINNET:
      return 'networkSelect.Mainnet'
    case Network.TESTNET:
      return 'networkSelect.Testnet'
    case Network.REGTEST:
      return 'networkSelect.Regtest'
    default:
      return undefined
  }
})
</script>

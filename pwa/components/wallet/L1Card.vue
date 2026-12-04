<template>
  <div class="space-y-4">
    <L1AssetsTabs
      :model-value="selectedType"
      :assets="assets"
      @update:model-value="$emit('update:selectedType', $event)"
      @splicing_in="$emit('splicing_in', $event)"
      @send="$emit('send', $event)"
      @send-invoice="$emit('send-invoice', $event)"
      @receive="$emit('receive', $event)"
      @refresh="$emit('refresh')"
      @issue-rgb11="$emit('issue-rgb11')"
      @import-rgb11="$emit('import-rgb11')"
      @deposit="$emit('deposit', $event)"
    />
  </div>
</template>

<script setup lang="ts">
import { PropType, watch } from 'vue'
import L1AssetsTabs from '@/components/asset/L1AssetsTabs.vue'

interface Asset {
  id: string
  ticker: string
  label: string
  amount: number | string
  precision?: number
  type?: string
}

const props = defineProps({
  selectedType: {
    type: String,
    required: true
  },
  assets: {
    type: Array as PropType<Asset[]>,
    required: true,
    default: () => []
  }
})

// 监听资产变化
watch(() => props.assets, (newAssets) => {
  console.log('L1Card - Assets changed:', newAssets)
}, { deep: true })

// 监听选中类型变化
watch(() => props.selectedType, (newType) => {
  console.log('L1Card - Selected type changed:', newType)
})

defineEmits(['update:selectedType', 'splicing_in', 'send', 'send-invoice', 'receive', 'deposit', 'refresh', 'issue-rgb11', 'import-rgb11'])
</script>

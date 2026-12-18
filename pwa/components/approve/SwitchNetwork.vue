<template>
  <LayoutApprove @confirm="approveStore.confirmNetwork(requestId)" @cancel="emit('cancel')">
    <div class="space-y-3 p-6 text-center">
      <h2 class="text-2xl font-semibold">{{ $t('switchNetwork.title') }}</h2>
      <p>{{ data.network }}</p>
    </div>
  </LayoutApprove>
</template>

<script setup lang="ts">
import LayoutApprove from '@/components/layout/LayoutApprove.vue'
import { useApproveStore } from '@/store/approve'

defineProps<{ data: { network: string }; requestId: string }>()
const approveStore = useApproveStore()
const emit = defineEmits(['confirm', 'cancel'])
</script>

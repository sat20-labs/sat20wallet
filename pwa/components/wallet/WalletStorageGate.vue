<template>
  <slot v-if="state === 'granted'" />
  <WelcomePage v-else-if="state !== 'checking'">
    <p role="alert" class="rounded-lg border border-border bg-card p-4 text-sm leading-relaxed text-foreground">
      {{ $t(messageKey) }}
    </p>
    <Button v-if="canInstall" class="w-full" size="lg" variant="outline" @click="$emit('install')">
      {{ $t('pwaUi.install.title') }}
    </Button>
  </WelcomePage>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { Button } from '@/components/ui/button'
import WelcomePage from '@/entrypoints/popup/pages/Index.vue'
import { checkWalletPersistence } from '@/lib/walletPersistence'

const props = defineProps<{ canInstall: boolean }>()
defineEmits<{ install: [] }>()

const state = ref<'checking' | 'granted' | 'denied' | 'unsupported'>('checking')
const messageKey = computed(() => {
  if (state.value === 'denied') {
    return props.canInstall ? 'unlock.storageRequired' : 'pwaUi.onboarding.storageDeniedInstalled'
  }
  return 'pwaUi.onboarding.storageUnsupported'
})

onMounted(async () => {
  state.value = await checkWalletPersistence()
})
</script>

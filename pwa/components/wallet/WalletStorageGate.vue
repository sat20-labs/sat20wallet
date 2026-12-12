<template>
  <slot v-if="state === 'granted'" />
  <div v-else-if="state === 'best-effort'" class="h-full flex flex-col">
    <div role="status" class="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-card px-3 py-2 text-sm text-foreground">
      <span>{{ $t('pwaUi.onboarding.storageBestEffort') }}</span>
      <Button v-if="canInstall" size="sm" variant="outline" @click="$emit('install')">
        {{ $t('pwaUi.install.title') }}
      </Button>
    </div>
    <div class="min-h-0 flex-1 overflow-y-auto">
      <slot />
    </div>
  </div>
  <WelcomePage v-else-if="state === 'unavailable'">
    <p role="alert" class="rounded-lg border border-border bg-card p-4 text-sm leading-relaxed text-foreground">
      {{ $t('pwaUi.onboarding.storageUnavailable') }}
    </p>
    <Button class="w-full" size="lg" variant="outline" @click="retry">
      {{ $t('startup.retry') }}
    </Button>
  </WelcomePage>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { Button } from '@/components/ui/button'
import WelcomePage from '@/entrypoints/popup/pages/Index.vue'
import { probeWalletStorage } from '@/lib/storage-adapter'
import { checkWalletStorage, type WalletStorageAccess } from '@/lib/walletPersistence'

defineProps<{ canInstall: boolean }>()
defineEmits<{ install: [] }>()

const state = ref<WalletStorageAccess | 'checking'>('checking')
const retry = () => window.location.reload()

onMounted(async () => {
  state.value = await checkWalletStorage(probeWalletStorage)
})
</script>

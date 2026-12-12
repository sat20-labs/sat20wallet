<template>
  <div class="flex justify-between border-b border-zinc-700 mb-4">
    <nav class="-mb-px flex min-w-0 flex-wrap gap-x-2 sm:gap-x-4" :aria-label="$t('walletChannel.assetProtocols')">
      <button v-for="type in assetTypes" :key="type" type="button" @click="selectedType = type"
        :aria-pressed="selectedType === type" class="relative min-h-11 px-1 font-mono text-sm font-semibold"
        :class="selectedType === type ? 'text-foreground/90' : 'text-muted-foreground'">
        {{ $t(`l1AssetsTabs.assetType.${type}`) }}
        <span aria-hidden="true" class="absolute bottom-0 left-0 right-0 h-0.5 transition-all"
          :class="selectedType === type ? 'bg-gradient-to-r from-primary to-primary/50 scale-x-100' : 'scale-x-0'" />
      </button>
    </nav>
    <div class="flex items-center">
      <slot />
    </div>
  </div>
</template>

<script setup lang="ts">
const selectedType = defineModel<string>()
const assetTypes = ['ORDX', 'Runes', 'BRC20', 'RGB11']
</script>

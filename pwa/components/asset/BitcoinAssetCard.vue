<template>
  <div class="flex min-w-0 overflow-hidden pl-1 pr-3 py-3 rounded-lg bg-muted border hover:border-primary/40 transition-colors">
    <div class="w-12 h-10 shrink-0 flex items-center justify-center rounded-full bg-zinc-700 text-zinc-300 font-medium text-lg"
      :class="{ 'mt-3': $slots.actions }" aria-hidden="true">
      {{ label.charAt(0).toUpperCase() }}
    </div>
    <div class="flex min-w-0 flex-1 flex-col justify-between h-full ml-3">
      <div class="flex min-w-0 justify-between gap-3" :class="$slots.actions ? 'items-start' : 'min-h-10 items-center'">
        <div class="min-w-0 flex-1">
          <div class="truncate font-medium text-zinc-400" :title="label">{{ label }}</div>
          <slot name="details" />
        </div>
        <div class="shrink-0 text-right text-sm font-semibold text-zinc-300">
          {{ amount }}
          <slot name="balance" />
        </div>
      </div>
      <div v-if="$slots.actions" class="mt-2 flex flex-wrap justify-end gap-2">
        <slot name="actions" />
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
defineProps<{ label: string, amount: string }>()
</script>

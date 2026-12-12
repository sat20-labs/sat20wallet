<template>
  <span class="inline-flex min-w-0 items-center justify-center"
    :class="stacked ? 'flex-col gap-1 text-center' : 'gap-1.5'">
    <span v-if="channelAction" class="inline-flex shrink-0 items-center gap-0.5" aria-hidden="true">
      <Globe v-if="channelAction.kind === 'public'" class="!size-4" />
      <Zap v-else class="!size-4" />
      <ArrowRightToLine v-if="channelAction.direction === 'in'" class="!size-3" />
      <ArrowLeftFromLine v-else class="!size-3" />
    </span>
    <Icon v-else-if="icon" :icon="icon" class="!size-5" aria-hidden="true" />
    <span class="min-w-0 whitespace-normal leading-tight">
      <span class="block">{{ label }}</span>
      <span v-if="stacked && caption" class="mt-0.5 block text-xs font-normal text-muted-foreground">
        {{ $t(`channelAction.${caption}`) }}
      </span>
    </span>
  </span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { Icon } from '@iconify/vue'
import { ArrowLeftFromLine, ArrowRightToLine, Globe, Zap } from 'lucide-vue-next'
import { getChannelAction } from '@/utils/channelAction'

const props = defineProps<{ action: string, label: string, icon?: string, stacked?: boolean }>()
const channelAction = computed(() => getChannelAction(props.action))
const caption = computed(() => {
  if (props.action === 'lock') return 'lockCaption'
  if (props.action === 'unlock') return 'unlockCaption'
  return channelAction.value?.kind
})
</script>

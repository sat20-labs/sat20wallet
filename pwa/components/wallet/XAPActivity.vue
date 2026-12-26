<template>
  <div class="border-t border-zinc-800 pt-2 text-sm">
    <div class="flex items-center justify-between">
      <Button variant="ghost" size="sm" :disabled="busy || loading" @click="toggle">
        {{ t('xapActivity.title') }} {{ open ? '−' : '+' }}
      </Button>
      <Button v-if="open" variant="ghost" size="sm" :disabled="busy || loading" @click="load">{{ t('devWallet.refresh') }}</Button>
    </div>
    <template v-if="open">
      <p class="my-2 text-xs text-muted-foreground">{{ t('xapActivity.note') }}</p>
      <p v-if="loading" role="status">{{ t('devWallet.loading') }}</p>
      <p v-else-if="failed" class="text-amber-300" role="alert">{{ t('devWallet.lookupFailed') }}</p>
      <template v-else>
        <div class="mb-2 flex gap-2">
          <Button v-for="item in ['tasks', 'all']" :key="item" size="sm" :variant="tab === item ? 'secondary' : 'ghost'"
            @click="tab = item; start = 0">{{ t('xapActivity.' + item) }} {{ item === 'tasks' ? tasks.length : rows.length }}</Button>
        </div>
        <p v-if="!list.length">{{ t('xapActivity.empty') }}</p>
        <div v-for="row in list.slice(start, start + size)" :key="row.txid + '/' + row.index" class="space-y-1 border-t border-zinc-800 py-2">
          <div class="flex flex-wrap justify-between gap-1">
            <span>{{ t('xapActivity.' + row.action) }} <template v-if="row.destination">→ {{ xapNames[row.destination] }}</template></span>
            <span class="text-xs tabular-nums">#{{ row.height }} · {{ row.position }}</span>
          </div>
          <div class="flex items-center gap-2 text-xs">
            <span class="break-all font-mono">{{ row.txid }}{{ row.index === undefined ? '' : ':' + row.index }}</span>
            <CopyButton :text="row.txid" />
          </div>
          <p v-if="row.anchor" class="break-all text-xs">SatoshiNet · {{ row.anchor }}</p>
          <p class="text-xs text-muted-foreground">{{ t((row.state === 'unregistered' ? 'xapActivity.' : 'devWallet.') + row.state) }}</p>
          <Button v-if="row.index !== undefined && pending(row)" :disabled="busy" variant="outline" size="sm"
            @click="emit('track', row.txid, row.index)">{{ t('xapActivity.track') }}</Button>
        </div>
        <div v-if="list.length > size" class="flex justify-between">
          <Button variant="outline" size="sm" :disabled="start === 0" @click="start -= size">{{ t('xapActivity.previous') }}</Button>
          <Button variant="outline" size="sm" :disabled="start + size >= list.length" @click="start += size">{{ t('xapActivity.next') }}</Button>
        </div>
      </template>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, shallowRef } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import CopyButton from '@/components/common/CopyButton.vue'
import sdk, { type XAPActivity } from '@/utils/sat20'
import { xapNames } from '@/utils/networkMode'

const props = defineProps<{ chain: number; busy: boolean }>()
const emit = defineEmits<{ track: [id: string, index: number] }>()
const { t } = useI18n()
const rows = shallowRef<XAPActivity[]>([])
const open = ref(false)
const failed = ref(false)
const loading = ref(false)
const tab = ref('all')
const size = 10
const start = ref(0)
const pending = (a: XAPActivity) => ['unregistered', 'waitingActivation', 'registered', 'exiting'].includes(a.state)
const tasks = computed(() => rows.value.filter(pending))
const list = computed(() => tab.value === 'tasks' ? tasks.value : rows.value)
function toggle() {
  open.value = !open.value
  if (open.value) void load()
  else rows.value = []
}
async function load() {
  if (loading.value || props.busy) return
  loading.value = true
  failed.value = true
  rows.value = []
  start.value = 0
  try {
    const [e, result] = await sdk.getXAPActivity(props.chain)
    if (e || !Array.isArray(result)) return
    rows.value = result
    tab.value = tasks.value.length ? 'tasks' : 'all'
    failed.value = false
  } finally { loading.value = false }
}
</script>

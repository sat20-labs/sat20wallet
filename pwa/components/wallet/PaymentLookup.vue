<template>
  <details class="text-sm">
    <summary class="cursor-pointer text-muted-foreground">{{ t('devWallet.lookup') }}</summary>
    <form class="mt-2 flex gap-2" @submit.prevent="lookup">
      <Input v-model="id" class="min-w-0 font-mono" :placeholder="native ? 'TxID' : '0x…'" :aria-label="t('devWallet.lookup')" :disabled="busy" autocomplete="off" />
      <Button type="submit" variant="outline" :disabled="busy || !valid">{{ t('devWallet.check') }}</Button>
    </form>
  </details>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'

const props = defineProps<{ busy: boolean; native?: boolean }>()
const emit = defineEmits<{ lookup: [id: string] }>()
const { t } = useI18n()
const id = ref('')
const valid = computed(() => (props.native ? /^[0-9a-f]{64}$/i : /^0x[0-9a-f]{64}$/i).test(id.value.trim()))
function lookup() {
  if (valid.value && !props.busy) emit('lookup', id.value.trim().toLowerCase())
}
</script>

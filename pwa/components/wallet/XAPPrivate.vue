<template>
  <section class="mt-3 space-y-3 rounded-xl border border-zinc-700 p-4 text-sm">
    <div class="flex items-center justify-between gap-2">
      <span class="font-medium">{{ t('devWallet.private') }}</span>
      <Button v-if="open" variant="ghost" size="sm" @click="hide">{{ t('devWallet.hide') }}</Button>
    </div>
    <p v-if="!configured" class="text-muted-foreground">{{ t('devWallet.noVerifiers') }}</p>
    <template v-else>
      <div v-if="!asset" class="grid grid-cols-3 gap-2">
        <Button v-for="key in modes" :key="key" size="sm" :variant="open && key === mode ? 'default' : 'outline'"
          :aria-pressed="open && key === mode" :disabled="busy" @click="select(key)">{{ key }}</Button>
      </div>
      <template v-if="open">
        <p class="text-muted-foreground">{{ t('devWallet.mode' + mode) }}</p>
        <form v-if="!asset" class="space-y-2" @submit.prevent="load(false)">
          <label v-if="named" class="block">{{ t('devWallet.publicTicker') }}
            <Input v-model="ticker" :disabled="busy" autocomplete="off" autocapitalize="off" spellcheck="false"
              class="mt-1" @update:model-value="clear" />
          </label>
          <div class="grid grid-cols-2 gap-2">
            <Button type="submit" :disabled="busy || (named && !ticker.trim())">{{ t('devWallet.recover') }}</Button>
            <Button type="button" variant="outline" :disabled="busy" @click="load(true)">{{ t('devWallet.receive') }}</Button>
          </div>
          <Button v-if="chain === xapBTC && mode === 'M'" type="button" variant="outline" class="w-full" :disabled="busy" @click="load(true, true)">
            {{ t('devWallet.receiveCross') }}
          </Button>
        </form>
        <div aria-live="polite" class="space-y-2">
          <p v-if="busy" class="text-muted-foreground">{{ t('devWallet.reading') }}</p>
          <p v-else-if="failed" role="alert" class="text-amber-300">{{ t('devWallet.privateFailed') }}</p>
          <template v-else-if="result?.recipient">
            <p v-if="cross" class="text-amber-300">{{ t('devWallet.keepPoint') }}</p>
            <p>{{ t('devWallet.share') }}</p>
            <div class="flex items-center gap-2">
              <code class="max-h-24 flex-1 overflow-auto break-all rounded-md bg-muted p-2 text-xs">{{ result.recipient }}</code>
              <CopyButton :text="result.recipient" />
            </div>
          </template>
          <template v-else-if="asset">
            <XAPPrivateSend :chain="chain" :mode="mode" :ticker="asset" :merge="merge" :snapshot="merge ? undefined : result?.snapshot"
              @cancel="asset = ''" @submitted="payment => emit('submitted', payment)" />
          </template>
          <template v-else-if="result?.assets">
            <p v-if="!result.assets.length" class="text-muted-foreground">{{ t('devWallet.privateEmpty') }}</p>
            <div v-for="row in result.assets" :key="row.ticker" class="border-t border-zinc-800 pt-2">
              <div class="flex justify-between gap-3"><span>{{ row.ticker }}</span><span class="break-all tabular-nums">{{ row.spendable }}</span></div>
              <Button v-if="row.spendable !== '0'" size="sm" variant="outline" @click="merge = false; asset = row.ticker">
                {{ t('devWallet.send') }}
              </Button>
              <Button v-if="!named && row.spendable !== '0'" size="sm" variant="outline" class="ml-2" @click="merge = true; asset = row.ticker">
                {{ t('devWallet.merge') }}
              </Button>
              <p v-if="row.immature !== '0'" class="text-xs text-muted-foreground">{{ t('devWallet.immature') }} {{ row.immature }}</p>
            </div>
            <p v-if="result.assets.length" class="text-xs text-muted-foreground">{{ t('devWallet.beforeLocks') }}</p>
          </template>
        </div>
      </template>
    </template>
  </section>
</template>

<script setup lang="ts">
import { xapBTC, xapSN, isXapBuild } from '@/utils/networkMode'
import { computed, inject, ref, onBeforeUnmount, onMounted, onDeactivated } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import XAPPrivateSend from './XAPPrivateSend.vue'
import sdk, { type DevPaymentView, type PrivateView, type XAPMode } from '@/utils/sat20'

const props = defineProps<{ chain: number }>()
const emit = defineEmits<{ submitted: [payment: DevPaymentView] }>()
const asset = ref('')
const merge = ref(false)
const { t } = useI18n()
const configured = !!__XAP_DEV_VERIFY__.proofs
// Balance recovery never waits for the prover or requests a proving key.
const warmProofs = isXapBuild ? inject<(() => void) | null>('xapWarmProofs', null) : null
const modes: XAPMode[] = ['C', 'M', 'F']
const mode = ref<XAPMode>('C')
const named = computed(() => mode.value === 'C' && props.chain !== xapSN)
const ticker = ref('')
const result = ref<PrivateView>()
const open = ref(false)
const busy = ref(false)
const failed = ref(false)
const cross = ref(false)
let generation = 0
function clear() {
  asset.value = ''
  if (result.value?.snapshot) void sdk.discardDevPayment(result.value.snapshot)
  result.value = undefined
  failed.value = false
}
function hide() {
  generation++
  clear()
  busy.value = open.value = false
  ticker.value = ''
}
function select(key: XAPMode) {
  hide()
  mode.value = key
  open.value = true
  if (key === 'M' || key === 'F') warmProofs?.()
}
async function load(receive: boolean, crossBTC = false) {
  if (busy.value || !open.value) return
  const current = ++generation
  clear()
  busy.value = true
  try {
    const name = named.value && !receive ? ticker.value.trim() : ''
    const [error, data] = await sdk.getDevPrivate(props.chain, mode.value, name, receive, crossBTC)
    if (current !== generation) {
      if (data?.snapshot) void sdk.discardDevPayment(data.snapshot)
      return
    }
    if (error || !data || data.mode !== mode.value || data.chain !== props.chain ||
        (receive ? !data.recipient : !Array.isArray(data.assets))) {
      failed.value = true
      return
    }
    cross.value = crossBTC
    result.value = data
  } catch {
    if (current === generation) failed.value = true
  } finally {
    if (current === generation) busy.value = false
  }
}
function visibility() { if (document.hidden) hide() }
onMounted(() => document.addEventListener('visibilitychange', visibility))
onDeactivated(hide)
onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', visibility)
  hide()
})
</script>

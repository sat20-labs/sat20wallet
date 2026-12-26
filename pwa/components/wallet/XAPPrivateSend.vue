<template>
  <form class="space-y-3" @submit.prevent="prepare">
    <p class="font-medium">{{ networks[chain] }} · {{ mode }} → {{ networks[destination] }} · {{ target }} · {{ ticker }}</p>
    <p v-if="target === 'T' || mode === 'T'" class="text-xs text-amber-300">{{ t('devWallet.publicSide') }}</p>
    <p v-if="chain !== destination" class="text-xs text-muted-foreground">{{ t(chain === xapSN ? 'devWallet.exitNote' : 'devWallet.crossNote') }}</p>
    <p v-if="chain !== xapBTC && destination === xapBTC && target === 'M'" class="text-xs text-amber-300">{{ t('devWallet.needPoint') }}</p>
    <p v-if="merge" class="text-sm">{{ t('devWallet.mergeNote') }}</p>
    <template v-if="!review">
      <template v-if="!merge">
        <div class="grid grid-cols-2 gap-2">
          <label>{{ t('devWallet.target') }}
            <select v-model="destination" class="mt-1 w-full rounded-md border bg-background p-2" :disabled="busy" @change="clearTarget">
              <option v-for="id in chains" :key="id" :value="id">{{ networks[id] }}</option>
            </select>
          </label>
          <label>{{ t('devWallet.targetMode') }}
            <select v-model="target" class="mt-1 w-full rounded-md border bg-background p-2" :disabled="busy" @change="clearTarget">
              <option v-for="key in modes" :key="key" :value="key">{{ key }}</option>
            </select>
          </label>
        </div>
        <p v-if="target !== 'T'" class="text-xs text-muted-foreground">{{ t('devWallet.mode' + target) }}</p>
        <label class="block">{{ t(target === 'T' ? 'devWallet.to' : 'devWallet.code') }}
          <Input v-if="target === 'T'" v-model="to" :disabled="busy" :placeholder="destination === xapETH ? '0x…' : xapAddressHint" />
          <textarea v-else v-model.trim="to" rows="3" maxlength="2048" autocomplete="off" spellcheck="false"
            class="mt-1 w-full rounded-md border bg-background p-2 font-mono text-xs" :disabled="busy" />
        </label>
        <label class="block">{{ t('devWallet.amount') }}
          <Input v-model="amount" inputmode="decimal" :disabled="busy" />
        </label>
      </template>
      <p v-if="chain === xapSN && destination === chain" class="text-xs text-muted-foreground">{{ t('devWallet.privateSats') }}</p>
      <label v-if="chain === xapBTC" class="block">{{ t('devWallet.btcBudget') }}
        <Input v-model="sat" inputmode="numeric" :disabled="busy" />
      </label>
    </template>
    <div v-else class="space-y-2 rounded-lg bg-muted p-3">
      <p class="text-xl">{{ review.payment.amount }} {{ ticker }}</p>
      <p v-if="merge">{{ t('devWallet.selfPayment') }}</p>
      <p v-else class="break-all font-mono text-xs">{{ review.payment.to }}</p>
      <p>{{ t('devWallet.inputs') }} · {{ review.payment.inputCount }}</p>
      <p v-if="review.payment.changeAssets">{{ t('devWallet.changeAssets') }} · {{ review.payment.changeAssets }} ({{ mode }})</p>
      <p>{{ t('devWallet.protocolFee') }} · {{ review.payment.gasFee }} T GAS</p>
      <p v-if="review.payment.satFee">{{ t('devWallet.satFee') }} · {{ review.payment.satFee }} sat</p>
      <p v-if="review.payment.recipientSat">{{ t('devWallet.recipientSat') }} · {{ review.payment.recipientSat }} sat</p>
      <p v-if="chain === xapETH">{{ t('devWallet.cap') }} · {{ review.payment.maxFee }} ETH</p>
    </div>
    <p v-if="staging && !busy" role="status">{{ t('devWallet.preparing') }}</p>
    <p v-else-if="busy" role="status">{{ t(loadingKey ? 'devWallet.loadingKey' : 'devWallet.working') }}</p>
    <p v-if="uncached && review" role="status" class="text-xs text-muted-foreground">{{ t('devWallet.uncachedKey') }}</p>
    <p v-if="issue" role="alert" class="text-amber-300">{{ issue }}</p>
    <div class="grid grid-cols-2 gap-2">
      <Button type="button" variant="outline" :disabled="busy" @click="emit('cancel')">{{ t('common.cancel') }}</Button>
      <Button v-if="review" type="button" :disabled="busy" @click="confirm">{{ t(merge ? 'devWallet.confirmMerge' : 'devWallet.confirm') }}</Button>
      <Button v-else type="submit" :disabled="busy || (!merge && (!to || !amount)) || (chain === xapBTC && !/^[1-9][0-9]{0,15}$/.test(sat))">{{ t('devWallet.preview') }}</Button>
    </div>
  </form>
</template>

<script setup lang="ts">
import { xapBTC, xapSN, xapETH, xapAddressHint, xapNames, isXapBuild } from '@/utils/networkMode'
import { inject, nextTick, onBeforeUnmount, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { loadXapProof } from '@/lib/xapProofs'
import { withXapGpu, type WarmProofs } from '@/lib/xapGpu'
import sdk, { type XAPMode, type DevPaymentView } from '@/utils/sat20'

const props = defineProps<{ chain: number; mode: XAPMode | 'T'; ticker: string; deployId?: string; merge?: boolean; snapshot?: string }>()
const emit = defineEmits<{ cancel: []; submitted: [payment: DevPaymentView] }>()
const { t } = useI18n()
const to = ref('')
const networks = xapNames
const chains = [props.chain, ...[xapBTC, xapSN, xapETH].filter(id => id !== props.chain)]
const destination = ref(props.chain)
const target = ref<XAPMode | 'T'>(props.mode === 'T' ? 'C' : props.mode)
const modes = props.mode === 'T' ? ['C', 'M', 'F'] : [props.mode, 'T']
function clearTarget() {
  to.value = ''
  issue.value = ''
}
const sat = ref('')
const amount = ref('')
const busy = ref(false)
const issue = ref('')
const loadingKey = ref(false)
const staging = ref(false)
const uncached = ref(false)
const lifetime = new AbortController()
const review = ref<{ id: string; payment: DevPaymentView }>()
const warm = isXapBuild ? inject<WarmProofs | null>('xapWarmProofs', null) : null
let hardware: Awaited<ReturnType<WarmProofs>> = null
let preparation: Promise<boolean> | undefined
let closed = false
function preview(proof = '', bytes?: Uint8Array) {
  return sdk.previewDevPrivate(props.chain, props.mode, destination.value, target.value, props.deployId ?? '',
    props.ticker, amount.value.trim(), to.value.trim(), Number(sat.value), !!props.merge, proof, bytes, props.snapshot)
}
async function prepare() {
  if (busy.value || review.value) return
  busy.value = true
  issue.value = ''
  uncached.value = false
  preparation = undefined
  hardware = null
  const failure = props.merge ? 'mergeUnavailable' : 'privateInvalid'
  try {
    const privateMode = props.mode === 'T' ? target.value : props.mode
    const ready = privateMode === 'M' || privateMode === 'F' ? warm?.() : null
    const [err, data] = await preview()
    if (closed) {
      if (data?.id) void sdk.discardDevPayment(data.id)
      return
    }
    if (data?.issue) { issue.value = t('devWallet.' + data.issue); return }
    if (err || !data?.relation) throw new Error()
    if (props.snapshot) {
      if (!data.id || !data.payment) throw new Error()
      review.value = { id: data.id, payment: data.payment }
      staging.value = true
      preparation = loadPlan(data.relation, ready, data.id, data.reuse)
    } else {
      await loadPlan(data.relation, ready)
    }
  } catch {
    if (!closed) issue.value = t('devWallet.' + failure)
  } finally {
    busy.value = false
  }
}

async function loadPlan(relation: string, ready: ReturnType<WarmProofs> | null | undefined, id?: string, reuse = false) {
  let failure = 'keyFailed'
  try {
    // Let Vue display the local quote before starting any network I/O.
    if (id) await nextTick()
    if (closed) return false
    const start = performance.now()
    loadingKey.value = !reuse
    const key = reuse ? undefined : await loadXapProof(relation, lifetime.signal)
    loadingKey.value = false
    if (closed) return false
    if (key === null) { failure = 'proofTooLarge'; throw new Error() }
    if (id) {
      failure = 'prepareFailed'
      const loaded = performance.now()
      const [problem, receipt] = await sdk.prepareDevPrivate(id, key?.bytes)
      if (problem || receipt?.id !== id) throw new Error()
      const prepared = performance.now()
      if (key) uncached.value = !await key.saved
      hardware = await ready ?? null
      if (!closed && import.meta.env.MODE === 'regtest') {
        performance.clearMeasures('xap-prepare')
        performance.measure('xap-prepare', { start, detail: {
          reuse, bytes: key?.bytes.byteLength ?? 0, loadMs: loaded - start, sdkMs: prepared - loaded,
        } })
      }
      return !closed
    }
    if (!key) throw new Error()
    uncached.value = !await key.saved
    if (closed) return false
    failure = 'proofFailed'
    const [problem, result] = await preview(relation, key.bytes)
    if (result?.id && !closed) hardware = await ready ?? null
    if (closed) {
      if (result?.id) void sdk.discardDevPayment(result.id)
      return false
    }
    if (result?.issue) { issue.value = t('devWallet.' + result.issue); return false }
    if (problem || !result?.payment || !result.id) throw new Error()
    review.value = { id: result.id, payment: result.payment }
    return true
  } catch {
    if (!closed) {
      if (id) void sdk.discardDevPayment(id)
      review.value = undefined
      issue.value = t('devWallet.' + failure)
    }
    return false
  } finally {
    loadingKey.value = staging.value = false
  }
}
async function confirm() {
  if (busy.value || !review.value || closed) return
  busy.value = true
  const id = review.value.id
  try {
    if (preparation && !await preparation) return
    if (closed || review.value?.id !== id) return
    review.value = undefined
    const [err, payment] = await withXapGpu(hardware, () => sdk.confirmDevPayment(id))
    if (err || !payment?.txid) { issue.value = t('devWallet.changed'); return }
    emit('submitted', payment)
  } finally { busy.value = false }
}
onBeforeUnmount(() => {
  closed = true
  lifetime.abort()
  if (review.value) void sdk.discardDevPayment(review.value.id)
})
</script>

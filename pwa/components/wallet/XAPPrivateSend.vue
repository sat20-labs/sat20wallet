<template>
  <form class="space-y-3" @submit.prevent="prepare">
    <p class="font-medium">{{ networks[chain] }} · {{ mode }} → {{ networks[destination] }} · {{ target }} · {{ ticker }}</p>
    <p v-if="target === 'T' || mode === 'T'" class="text-xs text-amber-300">{{ t('devWallet.publicSide') }}</p>
    <p v-if="chain !== destination" class="text-xs text-muted-foreground">{{ t(chain === 258 ? 'devWallet.exitNote' : 'devWallet.crossNote') }}</p>
    <p v-if="chain !== 2 && destination === 2 && target === 'M'" class="text-xs text-amber-300">{{ t('devWallet.needPoint') }}</p>
    <p v-if="merge" class="text-sm">{{ t('devWallet.mergeNote') }}</p>
    <template v-if="!review">
      <template v-if="!merge">
        <div class="grid grid-cols-2 gap-2">
          <label>{{ t('devWallet.target') }}
            <select v-model="destination" class="mt-1 w-full rounded-md border bg-background p-2" :disabled="busy || !!fileName" @change="clearTarget">
              <option v-for="id in chains" :key="id" :value="id">{{ networks[id] }}</option>
            </select>
          </label>
          <label>{{ t('devWallet.targetMode') }}
            <select v-model="target" class="mt-1 w-full rounded-md border bg-background p-2" :disabled="busy || !!fileName" @change="clearTarget">
              <option v-for="key in modes" :key="key" :value="key">{{ key }}</option>
            </select>
          </label>
        </div>
        <p v-if="target !== 'T'" class="text-xs text-muted-foreground">{{ t('devWallet.mode' + target) }}</p>
        <label class="block">{{ t(target === 'T' ? 'devWallet.to' : 'devWallet.code') }}
          <Input v-if="target === 'T'" v-model="to" :disabled="busy || !!fileName" :placeholder="destination === 514 ? '0x…' : 'bcrt1p…'" />
          <textarea v-else v-model.trim="to" rows="3" maxlength="2048" autocomplete="off" spellcheck="false"
            class="mt-1 w-full rounded-md border bg-background p-2 font-mono text-xs" :disabled="busy || !!fileName" />
        </label>
        <label class="block">{{ t('devWallet.amount') }}
          <Input v-model="amount" inputmode="decimal" :disabled="busy || !!fileName" />
        </label>
      </template>
      <p v-if="chain === 258 && destination === chain" class="text-xs text-muted-foreground">{{ t('devWallet.privateSats') }}</p>
      <label v-if="chain === 2" class="block">{{ t('devWallet.btcBudget') }}
        <Input v-model="sat" inputmode="numeric" :disabled="busy || !!fileName" />
      </label>
      <template v-if="fileName">
        <p class="text-xs text-muted-foreground">{{ t('devWallet.bundle') }}</p>
        <div class="flex items-center gap-2">
          <code class="break-all text-xs">{{ fileName }}</code>
          <CopyButton :text="fileName" />
        </div>
        <input type="file" accept=".params" class="w-full text-xs" :disabled="busy" @change="choose" />
      </template>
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
      <p v-if="chain === 514">{{ t('devWallet.cap') }} · {{ review.payment.maxFee }} ETH</p>
    </div>
    <p v-if="busy" role="status">{{ t('devWallet.working') }}</p>
    <p v-if="issue" role="alert" class="text-amber-300">{{ issue }}</p>
    <div class="grid grid-cols-2 gap-2">
      <Button type="button" variant="outline" :disabled="busy" @click="emit('cancel')">{{ t('common.cancel') }}</Button>
      <Button v-if="review" type="button" :disabled="busy" @click="confirm">{{ t(merge ? 'devWallet.confirmMerge' : 'devWallet.confirm') }}</Button>
      <Button v-else-if="fileName" type="button" :disabled="busy" @click="edit">{{ t('devWallet.edit') }}</Button>
      <Button v-else type="submit" :disabled="busy || (!merge && (!to || !amount)) || (chain === 2 && !/^[1-9][0-9]{0,15}$/.test(sat))">{{ t('devWallet.preview') }}</Button>
    </div>
  </form>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import sdk, { type XAPMode, type DevPaymentView } from '@/utils/sat20'

const props = defineProps<{ chain: number; mode: XAPMode | 'T'; ticker: string; deployID?: string; merge?: boolean }>()
const emit = defineEmits<{ cancel: []; submitted: [payment: DevPaymentView] }>()
const { t } = useI18n()
const to = ref('')
const networks: Record<number, string> = { 2: 'Bitcoin', 258: 'SatoshiNet', 514: 'Ethereum' }
const chains = [props.chain, ...[2, 258, 514].filter(id => id !== props.chain)]
const destination = ref(props.chain)
const target = ref<XAPMode | 'T'>(props.mode === 'T' ? 'C' : props.mode)
const modes = props.mode === 'T' ? ['C', 'M', 'F'] : [props.mode, 'T']
function clearTarget() {
  to.value = ''
  edit()
}
const sat = ref('')
const amount = ref('')
const busy = ref(false)
const issue = ref('')
const fileName = ref('')
const review = ref<{ id: string; payment: DevPaymentView }>()
let relation = ''
let closed = false
function edit() {
  relation = fileName.value = issue.value = ''
}
function preview(proof = '', bytes?: Uint8Array) {
  return sdk.previewDevPrivate(props.chain, props.mode, destination.value, target.value, props.deployID ?? '',
    props.ticker, amount.value.trim(), to.value.trim(), Number(sat.value), !!props.merge, proof, bytes)
}
async function prepare() {
  if (busy.value || fileName.value || review.value) return
  busy.value = true
  issue.value = ''
  try {
    const [err, data] = await preview()
    if (closed) return
    if (data?.issue) { issue.value = t('devWallet.' + data.issue); return }
    if (err || !data?.relation) throw new Error()
    const catalog = JSON.parse(atob(__XAP_DEV_VERIFY__.files['parameters.json']))
    const entry = catalog.Keys.find((row: { Relation: string }) => row.Relation === data.relation)
    if (!Number.isSafeInteger(entry?.BundleBytes) || entry.BundleBytes < 1) throw new Error()
    if (entry.BundleBytes > 64 * 1024 * 1024) {
      issue.value = t('devWallet.proofTooLarge')
      return
    }
    const bundle = entry.Bundle
    if (!bundle || !/^[0-9a-f]{64}$/.test(bundle)) throw new Error()
    relation = data.relation
    fileName.value = bundle + '.params'
  } catch { issue.value = t(props.merge ? 'devWallet.mergeUnavailable' : 'devWallet.privateInvalid') }
  finally { busy.value = false }
}
async function choose(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file || busy.value || !relation) return
  busy.value = true
  issue.value = ''
  try {
    if (file.name !== fileName.value || file.size < 1 || file.size > 64 * 1024 * 1024) throw new Error()
    const bytes = new Uint8Array(await file.arrayBuffer())
    if (closed) return
    const [err, data] = await preview(relation, bytes)
    if (data?.issue) { edit(); issue.value = t('devWallet.' + data.issue); return }
    if (err || !data?.payment || !data.id) throw new Error()
    if (closed) { void sdk.discardDevPayment(data.id); return }
    review.value = { id: data.id, payment: data.payment }
  } catch { issue.value = t('devWallet.proofFailed') }
  finally { busy.value = false }
}
async function confirm() {
  if (busy.value || !review.value || closed) return
  busy.value = true
  const id = review.value.id
  review.value = undefined
  try {
    const [err, payment] = await sdk.confirmDevPayment(id)
    if (err || !payment?.txid) { edit(); issue.value = t('devWallet.changed'); return }
    emit('submitted', payment)
  } finally { busy.value = false }
}
onBeforeUnmount(() => {
  closed = true
  if (review.value) void sdk.discardDevPayment(review.value.id)
})
</script>

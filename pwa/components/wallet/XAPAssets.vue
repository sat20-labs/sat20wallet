<template>
  <section class="space-y-3 rounded-xl border border-zinc-700 p-4">
    <div class="flex items-center justify-between font-medium">
      <span>XAP · {{ t('devWallet.public') }}</span>
      <Button variant="ghost" size="icon" :disabled="busy" :aria-label="t('devWallet.refresh')" @click="load">
        <Icon icon="lucide:refresh-cw" class="size-4" :class="{ 'animate-spin': busy }" />
      </Button>
    </div>
    <p v-if="busy" class="text-sm text-muted-foreground">{{ t('devWallet.loading') }}</p>
    <p v-else-if="!view?.ready" class="text-sm text-amber-300">{{ t('devWallet.xapOffline') }} {{ view?.reason }}</p>
    <p v-else-if="!view.assets.length" class="text-sm text-muted-foreground">{{ t('devWallet.empty') }}</p>
    <div v-else v-for="row in view.assets" :key="row.deploy_id" class="space-y-1 border-t border-zinc-800 pt-3">
      <div class="flex items-center justify-between gap-3"><span>{{ row.ticker }}</span><span class="break-all tabular-nums">{{ row.spendable }}</span></div>
      <p v-if="row.immature !== '0'" class="text-xs text-muted-foreground">{{ t('devWallet.immature') }} {{ row.immature }}</p>
      <p v-if="row.incoming && row.incoming !== '0'" class="text-xs text-muted-foreground">{{ t('devWallet.incoming') }} {{ row.incoming }}</p>
      <Button v-if="canSend && row.spendable !== '0' && !asset && !receipt" size="sm" variant="outline" @click="asset = row">
        {{ t('devWallet.send') }}
      </Button>
    </div>
    <form v-if="asset && !review" class="space-y-3 text-sm" @submit.prevent="preview">
      <label class="block">{{ t('devWallet.target') }}
        <select v-model="destination" class="mt-1 w-full rounded-md border bg-background px-3 py-2" :disabled="busy" @change="to = ''">
          <option v-for="tag in targets" :key="tag" :value="tag">{{ networks[tag] }}</option>
        </select>
      </label>
      <label class="block">{{ t('devWallet.to') }}
        <Input v-model="to" class="mt-1" :disabled="busy" :placeholder="destination === 514 ? '0x…' : 'bcrt1p…'" />
      </label>
      <label class="block">{{ t('devWallet.amount') }} · {{ asset.ticker }}
        <Input v-model="amount" inputmode="decimal" class="mt-1" :disabled="busy" />
      </label>
      <div class="grid grid-cols-2 gap-2">
        <Button type="button" variant="outline" :disabled="busy" @click="reset">{{ t('common.cancel') }}</Button>
        <Button type="submit" :disabled="busy || !amount || !to">{{ t('devWallet.preview') }}</Button>
      </div>
    </form>
    <div v-if="review && asset" class="space-y-2 rounded-lg bg-zinc-800 p-3 text-sm">
      <p>{{ networks[chain] }} → {{ networks[destination] }} · XAP T</p>
      <p class="text-xl font-medium">{{ review.payment.amount }} {{ asset.ticker }}</p>
      <p class="break-all font-mono">{{ review.payment.to }}</p>
      <p v-if="!native">{{ t('devWallet.cap') }} · {{ review.payment.maxFee }} ETH</p>
      <p>{{ t('devWallet.protocolFee') }} · {{ review.payment.gasFee }} T GAS</p>
      <p v-if="native" class="text-xs text-muted-foreground">{{ t('devWallet.exitNote') }}</p>
      <p v-else-if="destination !== 514" class="text-xs text-muted-foreground">{{ t('devWallet.crossNote') }}</p>
      <div class="grid grid-cols-2 gap-2">
        <Button variant="outline" :disabled="busy" @click="review = undefined">{{ t('devWallet.edit') }}</Button>
        <Button :disabled="busy" @click="confirm">{{ t('devWallet.confirm') }}</Button>
      </div>
    </div>
    <div v-if="receipt" class="space-y-2 text-sm" aria-live="polite">
      <p>{{ t('devWallet.' + receipt.state) }}</p>
      <div class="flex items-center gap-2">
        <span class="break-all font-mono text-xs">{{ receipt.txid }}</span>
        <CopyButton :text="receipt.txid" />
      </div>
      <p v-if="receipt.anchor" class="break-all text-xs">SatoshiNet · {{ receipt.anchor }}</p>
      <Button variant="outline" :disabled="busy" @click="track(false)">{{ t('devWallet.check') }}</Button>
      <Button v-if="receipt.state === 'canRegister'" :disabled="busy" @click="track(true)">{{ t('devWallet.register') }}</Button>
      <Button variant="ghost" :disabled="busy" @click="reset">{{ t('devWallet.close') }}</Button>
    </div>
    <PaymentLookup v-else-if="canSend && !asset" :native="native" :busy="busy" @lookup="id => track(false, id)" />
    <p v-if="issue" role="alert" class="text-sm text-amber-300">{{ issue }}</p>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Icon } from '@iconify/vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import PaymentLookup from './PaymentLookup.vue'
import sdk, { type DevPaymentView, type XAPTAccount } from '@/utils/sat20'

const props = defineProps<{ chain: number }>()
const { t } = useI18n()
const view = ref<XAPTAccount>()
const busy = ref(false)
const native = props.chain === 258
const canSend = native || (props.chain === 514 && !!__ETH_DEV_GENESIS__)
const targets = native ? (__ETH_DEV_GENESIS__ ? [2, 514] : [2]) : [514, 2, 258]
const networks: Record<number, string> = { 2: 'Bitcoin', 258: 'SatoshiNet', 514: 'Ethereum' }
const destination = ref(targets[0])
const to = ref('')
const amount = ref('')
const issue = ref('')
const asset = ref<XAPTAccount['assets'][number]>()
const review = ref<{ id: string; payment: DevPaymentView }>()
const receipt = ref<DevPaymentView>()
function reset() {
  receipt.value = review.value = asset.value = undefined
  to.value = amount.value = issue.value = ''
  destination.value = targets[0]
}
async function preview() {
  if (!asset.value || busy.value) return
  busy.value = true
  issue.value = ''
  try {
    const { ticker, deploy_id } = asset.value
    const [err, result] = await sdk.previewDevXAPT(props.chain, ticker, deploy_id, destination.value, to.value.trim(), amount.value.trim())
    if (err || !result || result.payment.address !== view.value?.address) {
      issue.value = t(native ? 'devWallet.exitInvalid' : 'devWallet.xapInvalid')
      return
    }
    review.value = result
  } finally { busy.value = false }
}
async function confirm() {
  if (!review.value || busy.value) return
  busy.value = true
  try {
    const [err, result] = await sdk.confirmDevPayment(review.value.id)
    review.value = undefined
    if (err || !result?.txid) { issue.value = t('devWallet.changed'); return }
    asset.value = undefined
    receipt.value = result
  } finally { busy.value = false }
  await track(false)
}
async function track(register: boolean, id = receipt.value?.txid) {
  if (busy.value || !id) return
  busy.value = true
  issue.value = ''
  try {
    const [err, result] = await sdk.trackDevXAPT(props.chain, id, register)
    if (err || !result || result.txid !== id) { issue.value = t('devWallet.lookupFailed'); return }
    receipt.value = result
  } finally { busy.value = false }
  await load()
}
async function load() {
  if (busy.value) return
  busy.value = true
  try {
    const [err, data] = await sdk.getDevXAPT(props.chain)
    view.value = !err && data?.chain === props.chain ? data : undefined
  } finally { busy.value = false }
}
onMounted(load)
</script>

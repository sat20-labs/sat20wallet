<template>
  <section class="space-y-3 rounded-xl border border-zinc-700 p-4">
    <div class="flex items-center justify-between font-medium">
      <span>XAP · {{ t('devWallet.public') }}</span>
      <Button variant="ghost" size="icon" :disabled="busy" :aria-label="t('devWallet.refresh')" @click="load">
        <Icon icon="lucide:refresh-cw" class="size-4" :class="{ 'animate-spin': busy }" />
      </Button>
    </div>
    <div v-if="view?.address" class="flex items-center gap-2">
      <span class="break-all font-mono text-xs">{{ view.address }}</span>
      <CopyButton :text="view.address" />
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
      <Button v-if="canSend && configured && row.spendable !== '0' && !asset && !receipt" size="sm" variant="outline" class="ml-2" @click="convert = true; asset = row">
        {{ t('devWallet.convert') }}
      </Button>
      <Button v-if="native && row.spendable !== '0' && !asset && !receipt" size="sm" variant="outline" class="ml-2" @click="startMerge(row)">
        {{ t('devWallet.merge') }}
      </Button>
    </div>
    <XAPManage v-if="view?.ready && !asset && !receipt && (chain === xapBTC || configured)"
      :chain="chain" :address="view.address" :holdings="view.assets" :proofs="configured" @submitted="submitted" />
    <XAPPrivateSend v-if="asset && convert" :chain="chain" mode="T" :ticker="asset.ticker" :deploy-id="asset.deploy_id"
      class="text-sm" @cancel="reset" @submitted="submitted" />
    <form v-else-if="asset && !review" class="space-y-3 text-sm" @submit.prevent="preview">
      <p v-if="merge">{{ t('devWallet.mergeNote') }}</p>
      <label v-if="!merge" class="block">{{ t('devWallet.target') }}
        <select v-model="destination" class="mt-1 w-full rounded-md border bg-background px-3 py-2" :disabled="busy" @change="to = ''">
          <option v-for="tag in targets" :key="tag" :value="tag">{{ networks[tag] }}</option>
        </select>
      </label>
      <label class="block">{{ t('devWallet.to') }}
        <Input v-model="to" class="mt-1" :disabled="busy || merge" :placeholder="destination === xapETH ? '0x…' : xapAddressHint" />
      </label>
      <label class="block">{{ t('devWallet.amount') }} · {{ asset.ticker }}
        <Input v-model="amount" inputmode="decimal" class="mt-1" :disabled="busy || merge" />
      </label>
      <div class="grid grid-cols-2 gap-2">
        <Button type="button" variant="outline" :disabled="busy" @click="reset">{{ t('common.cancel') }}</Button>
        <Button type="submit" :disabled="busy || !amount || !to">{{ t('devWallet.preview') }}</Button>
      </div>
    </form>
    <div v-if="review && asset" class="space-y-2 rounded-lg bg-zinc-800 p-3 text-sm">
      <p>{{ networks[chain] }} → {{ networks[destination] }} · XAP T</p>
      <p v-if="merge">{{ t('devWallet.selfPayment') }} · {{ t('devWallet.inputs') }} {{ review.payment.inputCount }}</p>
      <p class="text-xl font-medium">{{ review.payment.amount }} {{ asset.ticker }}</p>
      <p class="break-all font-mono">{{ review.payment.to }}</p>
      <p v-if="review.payment.satFee">{{ t('devWallet.satFee') }} · {{ review.payment.satFee }} sat</p>
      <p v-if="review.payment.recipientSat">{{ t('devWallet.recipientSat') }} · {{ review.payment.recipientSat }} sat</p>
      <p v-if="chain === xapETH">{{ t('devWallet.cap') }} · {{ review.payment.maxFee }} ETH</p>
      <p>{{ t('devWallet.protocolFee') }} · {{ review.payment.gasFee }} T GAS</p>
      <p v-if="native && destination !== chain" class="text-xs text-muted-foreground">{{ t('devWallet.exitNote') }}</p>
      <p v-else-if="destination !== chain" class="text-xs text-muted-foreground">{{ t('devWallet.crossNote') }}</p>
      <div class="grid grid-cols-2 gap-2">
        <Button variant="outline" :disabled="busy" @click="review = undefined">{{ t('devWallet.edit') }}</Button>
        <Button :disabled="busy" @click="confirm">{{ t(merge ? 'devWallet.confirmMerge' : 'devWallet.confirm') }}</Button>
      </div>
    </div>
    <div v-if="receipt" class="space-y-2 text-sm" aria-live="polite">
      <p>{{ t('devWallet.' + receipt.state) }}</p>
      <div class="flex items-center gap-2">
        <span class="break-all font-mono text-xs">{{ receipt.txid }}{{ ordinal == null ? '' : ':' + ordinal }}</span>
        <CopyButton :text="receipt.txid" />
      </div>
      <p v-if="receipt.anchor" class="break-all text-xs">SatoshiNet · {{ receipt.anchor }}</p>
      <Button variant="outline" :disabled="busy" @click="track(false)">{{ t('devWallet.check') }}</Button>
      <Button v-if="receipt.state === 'canRegister' || receipt.state === 'maturing'" :disabled="busy" @click="track(true)">
        {{ t(receipt.state === 'maturing' ? 'devWallet.registerEarly' : 'devWallet.register') }}
      </Button>
      <Button variant="ghost" :disabled="busy" @click="reset">{{ t('devWallet.close') }}</Button>
    </div>
    <PaymentLookup v-else-if="canSend && !asset" :native="chain !== xapETH" :busy="busy" @lookup="id => track(false, id)" />
    <XAPMarket v-if="native && configured && view?.ready && !asset && !receipt" :busy="busy" @submitted="submitted" />
    <XAPActivity v-if="view?.ready && !asset && !receipt" :chain="chain" :busy="busy"
      @track="(id, n) => track(false, id, n)" />
    <p v-if="issue" role="alert" class="text-sm text-amber-300">{{ issue }}</p>
  </section>
  <XAPPrivate v-if="!asset && !receipt" :chain="chain" @submitted="submitted" />
</template>

<script setup lang="ts">
import { xapBTC, xapSN, xapETH, xapAddressHint, xapNames } from '@/utils/networkMode'
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Icon } from '@iconify/vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import XAPMarket from './XAPMarket.vue'
import XAPActivity from './XAPActivity.vue'
import XAPPrivateSend from './XAPPrivateSend.vue'
import XAPManage from './XAPManage.vue'
import XAPPrivate from './XAPPrivate.vue'
import PaymentLookup from './PaymentLookup.vue'
import sdk, { type DevPaymentView, type XAPTAccount } from '@/utils/sat20'

const props = defineProps<{ chain: number }>()
const { t } = useI18n()
const view = ref<XAPTAccount>()
const busy = ref(false)
const configured = !!__XAP_DEV_VERIFY__.proofs
const convert = ref(false)
const native = props.chain === xapSN
const canSend = native || props.chain === xapBTC || (props.chain === xapETH && !!__ETH_DEV_GENESIS__)
const targets = [props.chain, ...[xapBTC, xapSN, xapETH].filter(n => n !== props.chain && (n !== xapETH || !!__ETH_DEV_GENESIS__))]
const networks = xapNames
const destination = ref(targets[0])
const to = ref('')
const amount = ref('')
const issue = ref('')
const asset = ref<XAPTAccount['assets'][number]>()
const review = ref<{ id: string; payment: DevPaymentView }>()
const receipt = ref<DevPaymentView>()
const ordinal = ref<number>()
const merge = ref(false)
function startMerge(row: XAPTAccount['assets'][number]) {
  if (!view.value?.address) return
  reset()
  merge.value = true
  asset.value = row
  to.value = view.value.address
  amount.value = row.spendable
}
function reset() {
  ordinal.value = undefined
  if (review.value) void sdk.discardDevPayment(review.value.id)
  merge.value = false
  convert.value = false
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
    const [err, result] = await sdk.previewDevXAPT(props.chain, ticker, deploy_id, destination.value, to.value.trim(), amount.value.trim(), merge.value)
    if (err || !result || result.payment.address !== view.value?.address) {
      issue.value = t(merge.value ? 'devWallet.mergeUnavailable' : props.chain === xapBTC ? 'devWallet.btcInvalid' : native ? destination.value === xapSN ? 'devWallet.nativeInvalid' : 'devWallet.exitInvalid' : 'devWallet.xapInvalid')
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
    reset()
    receipt.value = result
  } finally { busy.value = false }
  await track(false)
}
async function submitted(payment: DevPaymentView) {
  reset()
  receipt.value = payment
  issue.value = ''
  await track(false)
}
async function track(register: boolean, id = receipt.value?.txid, index = ordinal.value) {
  if (busy.value || !id) return
  busy.value = true
  issue.value = ''
  try {
    const [err, result] = await sdk.trackDevXAPT(props.chain, id, register, index)
    if (err || !result || result.txid !== id) { issue.value = t('devWallet.lookupFailed'); return }
    ordinal.value = index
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

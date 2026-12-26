<template>
  <section class="space-y-4 rounded-xl border border-zinc-700 bg-zinc-900 p-4">
    <div class="flex items-center justify-between">
      <div class="flex items-center gap-2">
        <Icon icon="cryptocurrency:eth" class="size-6 text-indigo-300" />
        <span class="text-sm font-medium">Ethereum</span>
        <span class="rounded bg-indigo-400/10 px-2 py-1 text-xs text-indigo-200">{{ isXapTestnet ? 'Sepolia' : t('devWallet.local') }}</span>
      </div>
      <Button variant="ghost" size="icon" :disabled="busy" :aria-label="t('devWallet.refresh')" @click="load">
        <Icon icon="lucide:refresh-cw" class="size-4" :class="{ 'animate-spin': busy }" />
      </Button>
    </div>
    <p class="break-all text-2xl font-semibold tabular-nums">{{ balance ?? '—' }} ETH</p>
    <div v-if="address" class="flex items-center gap-2">
      <span class="break-all font-mono text-xs text-muted-foreground">{{ address }}</span>
      <CopyButton :text="address" />
    </div>
    <div class="grid grid-cols-2 gap-2">
      <Button variant="outline" :disabled="busy || !address || !!review" @click="toggleReceive">{{ t('devWallet.receive') }}</Button>
      <Button :disabled="busy || !balance || balance === '0' || !!receipt || !!review" @click="panel='send'">{{ t('devWallet.send') }}</Button>
    </div>
    <div v-if="panel === 'receive'" class="space-y-2 text-center">
      <QrcodeVue :value="address" :size="158" :margin="2" class="mx-auto" />
      <p class="text-xs text-muted-foreground">{{ isXapTestnet ? xapEthLabel : t('devWallet.network') }}</p>
    </div>
    <form v-if="panel === 'send' && !review && !receipt" class="space-y-3" @submit.prevent="preview">
      <label class="block text-sm">{{ t('devWallet.to') }}
        <Input v-model="to" class="mt-1 font-mono" placeholder="0x…" :disabled="busy" autocomplete="off" />
      </label>
      <label class="block text-sm">{{ t('devWallet.amount') }} · ETH
        <Input v-model="amount" class="mt-1" inputmode="decimal" placeholder="0.00" :disabled="busy" />
      </label>
      <Button type="submit" :disabled="busy || !to || !amount" class="w-full">{{ t('devWallet.preview') }}</Button>
    </form>
    <div v-if="review" class="space-y-3 rounded-lg bg-zinc-800 p-3 text-sm">
      <p>{{ t('devWallet.to') }}</p>
      <p class="break-all font-mono">{{ review.payment.to }}</p>
      <p class="text-xl font-medium">{{ review.payment.amount }} ETH</p>
      <p>{{ t('devWallet.cap') }} · {{ review.payment.maxFee }} ETH</p>
      <p class="text-xs text-muted-foreground">{{ isXapTestnet ? xapEthLabel : t('devWallet.network') }}</p>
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
      <p v-if="receipt.height">#{{ receipt.height }} · {{ t('devWallet.fee') }} {{ receipt.fee }} ETH</p>
      <Button variant="outline" :disabled="busy" @click="load">{{ t('devWallet.check') }}</Button>
      <Button variant="ghost" :disabled="busy" @click="receipt = undefined">{{ t(receipt.height ? 'devWallet.done' : 'devWallet.close') }}</Button>
    </div>
    <PaymentLookup v-else-if="address && !review && panel !== 'send'" :busy="busy" @lookup="lookup" />
    <p v-if="issue" class="text-sm text-amber-300" role="alert">{{ issue }}</p>
  </section>
</template>

<script setup lang="ts">
import { isXapTestnet, xapEthLabel } from '@/utils/networkMode'
import { onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import QrcodeVue from 'qrcode.vue'
import { Icon } from '@iconify/vue'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import PaymentLookup from './PaymentLookup.vue'
import sdk, { type DevPaymentView } from '@/utils/sat20'

const { t } = useI18n()
const address = ref('')
const balance = ref<string>()
const panel = ref<'receive' | 'send' | ''>('')
const amount = ref('')
const to = ref('')
const busy = ref(false)
const issue = ref('')
const review = ref<{ id: string; payment: DevPaymentView }>()
const receipt = ref<DevPaymentView>()

function toggleReceive() {
  if (review.value) return
  panel.value = panel.value === 'receive' ? '' : 'receive'
}

async function lookup(txid: string) {
  if (busy.value || review.value) return
  busy.value = true
  issue.value = ''
  try {
    const [err, status] = await sdk.getDevETH(txid)
    if (err || status?.address !== address.value || status.txid !== txid) {
      issue.value = t('devWallet.lookupFailed')
      return
    }
    receipt.value = status
    panel.value = ''
  } finally { busy.value = false }
}

async function load() {
  if (busy.value) return
  busy.value = true
  issue.value = ''
  balance.value = undefined
  try {
    const [err, identity] = await sdk.getDevETHAddress()
    if (err || !identity) { address.value = ''; panel.value = ''; issue.value = t('devWallet.unavailable'); return }
    address.value = identity.address
    if (!__ETH_DEV_GENESIS__) { issue.value = t('devWallet.notConfigured'); return }
    const [error, view] = await sdk.getDevETH()
    if (error || view?.address !== address.value) { issue.value = t('devWallet.offline'); return }
    balance.value = view.balance
    if (receipt.value?.txid) {
      const [failure, status] = await sdk.getDevETH(receipt.value.txid)
      if (failure || status?.address !== address.value) { issue.value = t('devWallet.offline'); return }
      receipt.value = status
    }
  } finally { busy.value = false }
}
async function preview() {
  if (busy.value || review.value || receipt.value) return
  busy.value = true
  issue.value = ''
  try {
    const [err, result] = await sdk.previewDevETH(to.value.trim(), amount.value.trim())
    if (err || result?.payment.address !== address.value) { issue.value = t('devWallet.invalid'); return }
    review.value = result
  } finally { busy.value = false }
}
async function confirm() {
  if (busy.value || !review.value) return
  busy.value = true
  const id = review.value.id
  try {
    const [err, result] = await sdk.confirmDevPayment(id)
    review.value = undefined
    if (err || !result?.txid) { issue.value = t('devWallet.changed'); return }
    receipt.value = result
    panel.value = ''
    amount.value = ''
    to.value = ''
  } finally { busy.value = false }
  await load()
}
onMounted(load)
</script>

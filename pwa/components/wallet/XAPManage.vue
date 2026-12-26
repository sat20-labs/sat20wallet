<template>
  <div class="border-t pt-2 text-sm">
    <Button v-if="!mode" variant="ghost" size="sm" @click="select(chain === xapBTC ? 'mint' : 'reveal')">
      {{ t('xapManage.manage') }}
    </Button>
    <form v-else class="space-y-3" @submit.prevent="run">
      <div class="flex items-center justify-between gap-2">
        <select class="bg-background rounded border px-2 py-1.5" :value="mode" :disabled="locked || !!review"
          :aria-label="t('xapManage.manage')" @change="select(($event.target as HTMLSelectElement).value as Mode)">
          <option v-for="name in actions" :key="name" :value="name">{{ t('xapManage.' + name) }}</option>
        </select>
        <Button type="button" variant="ghost" size="sm" :disabled="locked" @click="close">{{ t('devWallet.done') }}</Button>
      </div>
      <template v-if="mode === 'verify' || mode === 'reveal'">
        <template v-if="!opening">
          <template v-if="mode === 'reveal'">
            <label class="block">{{ t('xapManage.point') }}
              <Input v-model="point" required placeholder="txid:vout" :disabled="locked" />
            </label>
            <label class="flex gap-2"><input v-model="incoming" type="checkbox" :disabled="locked" />{{ t('xapManage.direction') }}</label>
            <p class="text-xs text-amber-500">{{ t('xapManage.share') }}</p>
          </template>
          <label v-else class="block">{{ t('xapManage.proof') }}
            <textarea v-model="proof" class="w-full rounded border bg-background p-2" :disabled="locked" required maxlength="8192" />
          </label>
          <Button type="submit" :disabled="locked">{{ t('xapManage.' + mode) }}</Button>
        </template>
        <div v-else class="space-y-2">
          <p class="break-all font-mono text-xs">{{ opening.point }}</p>
          <p class="text-lg">{{ opening.amount }} {{ opening.ticker }}</p>
          <p class="text-xs">{{ t('xapManage.valid') }}</p>
          <div v-if="mode === 'reveal'" class="space-y-1">
            <div class="flex items-center gap-2"><span>{{ t('xapManage.proof') }}</span><CopyButton :text="opening.proof" /></div>
            <textarea readonly :aria-label="t('xapManage.proof')" class="w-full rounded border bg-background p-2 text-xs" :value="opening.proof" />
          </div>
        </div>
      </template>
      <template v-else>
        <p class="text-muted-foreground">{{ t('xapManage.btc') }}</p>
        <fieldset v-if="!review" :disabled="locked" class="space-y-2">
          <label class="block">{{ t('xapManage.name') }}
            <select v-if="mode === 'burn'" v-model="ticker" required class="block w-full rounded border bg-background p-2">
              <option v-for="row in holdings" :key="row.ticker" :value="row.ticker" :disabled="row.spendable === '0'">
                {{ row.ticker }} · {{ row.spendable }}
              </option>
            </select>
            <Input v-else v-model="ticker" required autocapitalize="none" autocomplete="off" />
          </label>
          <template v-if="mode === 'deploy'">
            <label class="block">{{ t('xapManage.precision') }}<Input v-model="precision" type="number" required min="0" max="18" step="1" /></label>
            <label class="block">{{ t('xapManage.supply') }}<Input v-model="supply" inputmode="decimal" required /></label>
            <label class="flex gap-2"><input v-model="selfMint" type="checkbox" />{{ t('xapManage.issuer') }}</label>
          </template>
          <p v-if="mode === 'mint'" class="text-xs">{{ t('xapManage.mintHint') }}</p>
          <label v-else class="block">{{ t(mode === 'deploy' ? 'xapManage.batch' : 'devWallet.amount') }}
            <Input v-model="amount" inputmode="decimal" required />
          </label>
          <Button type="submit" :disabled="locked">{{ t('xapManage.check') }}</Button>
        </fieldset>
        <div v-else class="space-y-2">
          <p class="text-lg">{{ review.payment.amount }} {{ ticker.trim() }}</p>
          <template v-if="mode === 'deploy'">
            <p>{{ t('xapManage.supply') }} · {{ supply }} · {{ t('xapManage.precision') }} {{ precision }}</p>
            <p>{{ t(selfMint ? 'xapManage.issuer' : 'xapManage.public') }}</p>
          </template>
          <p class="break-all font-mono text-xs">{{ review.payment.address }}</p>
          <p>{{ t('devWallet.satFee') }} · {{ review.payment.satFee }} sat</p>
          <p v-if="review.payment.recipientSat">{{ t('devWallet.recipientSat') }} · {{ review.payment.recipientSat }} sat</p>
          <p>{{ t('devWallet.protocolFee') }} · {{ review.payment.gasFee }} T GAS</p>
          <p v-if="mode === 'burn'" class="text-amber-500">{{ t('xapManage.warning') }}</p>
          <div class="grid grid-cols-2 gap-2">
            <Button type="button" variant="outline" :disabled="locked" @click="discard">{{ t('devWallet.edit') }}</Button>
            <Button type="button" :disabled="locked" @click="confirm">{{ t('xapManage.authorize', { action: t('xapManage.' + mode) }) }}</Button>
          </div>
        </div>
      </template>
      <p v-if="locked" role="status">{{ t('devWallet.working') }}</p>
      <p v-if="issue" role="alert" class="text-amber-500">{{ issue }}</p>
    </form>
  </div>
</template>

<script setup lang="ts">
import { xapBTC } from '@/utils/networkMode'
import { computed, onBeforeUnmount, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import sdk, { type AssetAction, type DevPaymentView, type MOpening, type XAPTAccount } from '@/utils/sat20'

type Mode = AssetAction['action'] | 'reveal' | 'verify'
const props = defineProps<{ chain: number; address: string; holdings: XAPTAccount['assets']; proofs: boolean }>()
const emit = defineEmits<{ submitted: [DevPaymentView] }>()
const { t } = useI18n()
const actions = computed(() => [...(props.chain === xapBTC ? ['mint', 'deploy', 'burn'] : []), ...(props.proofs ? ['reveal', 'verify'] : [])])
const mode = ref<Mode>()
const locked = ref(false)
const issue = ref('')
const ticker = ref('')
const amount = ref('')
const supply = ref('')
const precision = ref<string | number>(0)
const selfMint = ref(true)
const point = ref('')
const proof = ref('')
const incoming = ref(true)
const opening = ref<MOpening>()
const review = ref<{ id: string; payment: DevPaymentView }>()
let active = true
function discard() {
  if (review.value) void sdk.discardDevPayment(review.value.id)
  review.value = undefined
}
function close() {
  discard()
  mode.value = opening.value = undefined
  issue.value = ticker.value = amount.value = supply.value = point.value = proof.value = ''
  precision.value = 0
  selfMint.value = incoming.value = true
}
onBeforeUnmount(() => { active = false; close() })
function select(action: Mode) { close(); mode.value = action }
async function run() {
  const action = mode.value
  if (locked.value || review.value || opening.value || !action) return
  locked.value = true
  issue.value = ''
  try {
    if (action === 'verify' || action === 'reveal') {
      const [err, result] = await sdk.devDisclosure(props.chain, point.value.trim(), incoming.value, proof.value.trim())
      if (err || !result) issue.value = t('xapManage.badProof')
      else if (active) opening.value = result
      return
    }
    const [err, result] = await sdk.previewDevAsset({ action, ticker: ticker.value.trim(), amount: amount.value.trim(),
      supply: supply.value.trim(), selfMint: selfMint.value, precision: Number(precision.value) })
    if (!active || err || !result || result.payment.address !== props.address) {
      if (result?.id) void sdk.discardDevPayment(result.id)
      issue.value = t('xapManage.actionFailed')
    } else review.value = result
  } finally { locked.value = false }
}
async function confirm() {
  if (locked.value || !review.value) return
  locked.value = true
  try {
    const [err, result] = await sdk.confirmDevPayment(review.value.id)
    review.value = undefined
    if (err || !result?.txid) issue.value = t('devWallet.changed')
    else emit('submitted', result)
  } finally { locked.value = false }
}
</script>

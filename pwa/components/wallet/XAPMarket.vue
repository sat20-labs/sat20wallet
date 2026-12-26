<template>
  <section class="space-y-3 border-t border-zinc-800 pt-2 text-sm">
    <div class="flex items-center justify-between gap-2">
      <Button variant="ghost" size="sm" :disabled="busy || working" :aria-expanded="open" @click="toggle">
        {{ t('market.title') }} {{ open ? '−' : '+' }}
      </Button>
      <Button v-if="open && !review" variant="ghost" size="sm" :disabled="busy || working" @click="load">
        {{ t('devWallet.refresh') }}
      </Button>
    </div>
    <template v-if="open">
      <div v-if="review" class="space-y-3">
        <h3 class="font-medium">{{ label(review.Action) }} · {{ review.Ticker }} / {{ label('sat') }}</h3>
        <p class="break-all text-xs">{{ label('contract') }} · {{ review.ContractID }}</p>
        <p class="break-all text-xs">{{ label('owner') }} · {{ review.Owner }}</p>
        <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 rounded-lg bg-muted p-3 tabular-nums">
          <template v-for="[name, value] in details" :key="name">
            <dt class="text-muted-foreground">{{ name }}</dt>
            <dd class="break-all text-right">{{ value }}</dd>
          </template>
        </dl>
        <p v-if="review.Action === 'deploy' && amm">{{ label('initial') }}</p>
        <p v-if="review.Action === 'close'" class="text-amber-300">{{ label('closing') }}</p>
        <p v-if="['buy', 'sell'].includes(review.Action)" class="text-xs">{{ label('tradingFee') }}</p>
        <p v-if="review.Action === 'add'" class="text-xs">{{ label('poolMode') }}</p>
        <label class="flex items-start gap-2 rounded-lg border border-amber-500/50 p-3">
          <input v-model="ack" type="checkbox" class="mt-1 size-4 shrink-0" :disabled="working">
          <span>{{ label('disclose') }} {{ review.Mode !== 'T' ? label('private') : '' }}</span>
        </label>
        <p v-if="preparing" role="status" class="text-xs">{{ label('preparing') }}</p>
        <div class="flex gap-2">
          <Button class="flex-1" :disabled="busy || working || !ack || preparing" @click="confirm">{{ label('sign') }}</Button>
          <Button variant="outline" :disabled="working" @click="discard">{{ label('back') }}</Button>
        </div>
      </div>
      <template v-else-if="loaded">
        <div class="flex flex-wrap items-center gap-2">
          <Button v-for="kind in kinds" :key="kind" size="sm" :variant="kind === use ? 'secondary' : 'ghost'"
            :disabled="working" @click="choose(kind)">{{ kind === 'amm.tc' ? 'AMM' : label('limit') }}</Button>
          <span class="ml-auto text-xs text-muted-foreground">#{{ height }}</span>
        </div>
        <select :value="contract" class="w-full rounded-md border border-input bg-background p-2" :aria-label="label('select')" :disabled="working"
          @change="selectMarket(($event.target as HTMLSelectElement).value)">
          <option v-for="row in markets" :value="row.Contract" :key="row.Contract">{{ row.Ticker }} / {{ label('sat') }} · {{ row.Contract.slice(-8) }}</option>
          <option value="">{{ label('deploy') }}</option>
        </select>
        <div v-if="market" class="space-y-2">
          <div class="flex items-center gap-2 text-xs text-muted-foreground">
            <span class="break-all font-mono">{{ market.Contract }}</span><CopyButton :text="market.Contract" />
          </div>
          <div v-if="amm" class="space-y-1 rounded-lg border border-zinc-800 p-3 tabular-nums">
            <p>{{ label('reserves') }} · {{ market.Reserve || '0' }} {{ market.Ticker }} / {{ market.Sats || '0' }} {{ label('sat') }}</p>
            <p>{{ label('myLP') }} · {{ market.Owned || '0' }} / {{ market.Shares || '0' }} {{ market.Mode }}</p>
          </div>
          <div v-else class="space-y-2">
            <p v-if="!orders.length" class="text-muted-foreground">{{ label('empty') }}</p>
            <template v-else>
              <label class="flex items-center gap-2"><input type="checkbox" v-model="mine">{{ label('mine') }}</label>
              <div class="max-h-52 divide-y divide-zinc-800 overflow-auto">
                <div v-for="o in visibleOrders" :key="o.Order" class="flex items-center justify-between gap-2 py-2 tabular-nums">
                  <div class="min-w-0 break-all">
                    <p :class="o.Side === 'buy' ? 'text-emerald-400' : 'text-orange-300'">
                      {{ label(o.Side) }} · {{ o.Amount }} {{ o.Ticker }} × {{ o.Price }} {{ label('sat') }}
                    </p>
                    <p class="text-xs text-muted-foreground">#{{ o.Order }} {{ o.Mode }}</p>
                  </div>
                  <Button v-if="o.Mine && enabled" size="sm" variant="outline" :disabled="working || busy"
                    @click="cancelOrder(o)">{{ label('cancel') }}</Button>
                </div>
                <p v-if="!visibleOrders.length" class="text-xs">{{ label('empty') }}</p>
              </div>
            </template>
          </div>
          <div v-if="enabled" class="flex flex-wrap gap-1">
            <Button v-for="key in actions" :key="key" size="sm" :disabled="working"
              :variant="action === key ? 'secondary' : 'ghost'" @click="start(key)">{{ label(key) }}</Button>
          </div>
        </div>
        <p v-if="!enabled" role="status">{{ label('readonly') }}</p>
        <form v-else-if="action !== 'cancel'" class="space-y-3" @submit.prevent="preview()">
          <fieldset :disabled="working || busy" class="space-y-2">
            <label v-if="!market" class="block">{{ t('xapManage.name') }}
              <Input v-model.trim="ticker" required autocomplete="off" />
            </label>
            <p v-if="amm && !market" class="text-xs text-muted-foreground">{{ label('initial') }}</p>
            <label v-for="field in fields" :key="field.key" class="block">{{ field.name }}
              <Input v-model="values[field.key]" required inputmode="decimal" autocomplete="off" />
            </label>
            <div v-if="canRoute" class="space-y-1">
              <p>{{ label(action === 'add' || action === 'sell' ? 'source' : 'destination') }}</p>
              <div class="flex gap-2">
                <Button v-for="m in ['T','C','M']" :key="m" type="button" class="flex-1" size="sm" :aria-pressed="mode === m"
                  :variant="mode === m ? 'secondary' : 'outline'" @click="mode = m">{{ m }}</Button>
              </div>
            </div>
            <p v-if="action === 'close'" class="text-amber-300">{{ label('closing') }}</p>
            <Button type="submit" class="w-full" :disabled="canRoute && !mode">{{ t('xapManage.check') }} · {{ label(action) }}</Button>
          </fieldset>
        </form>
      </template>
      <p v-if="working" role="status">{{ label('checking') }}</p>
      <p v-if="issue" role="alert" class="text-amber-300">{{ issue }}</p>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, inject, onBeforeUnmount, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/common/CopyButton.vue'
import { loadXapProof } from '@/lib/xapProofs'
import { withXapGpu, type WarmProofs } from '@/lib/xapGpu'
import sdk, { type MarketOrder, type MarketRow, type MarketReview, type DevPaymentView } from '@/utils/sat20'

const props = defineProps<{ busy: boolean }>()
const emit = defineEmits<{ submitted: [payment: DevPaymentView] }>()
const { t } = useI18n()
const label = (name: string) => t('market.' + name)
const warm = inject<WarmProofs | null>('xapWarmProofs', null)
const kinds = ['amm.tc', 'limitorder.tc'] as const
type Action = MarketOrder['Action']
type Field = 'Amount' | 'Price' | 'Minimum' | 'Sats'
const working = ref(false)
const enabled = ref(false)
const loaded = ref(false)
const open = ref(false)
const mine = ref(false)
const height = ref(0)
const issue = ref('')
const rows = ref<MarketRow[]>([])
const use = ref<MarketOrder['Template']>('amm.tc')
const contract = ref('')
const amm = computed(() => use.value === 'amm.tc')
const markets = computed(() => rows.value.filter(r => !r.Order && !r.Closed && r.Template === use.value))
const market = computed(() => markets.value.find(r => r.Contract === contract.value))
const orders = computed(() => rows.value.filter(r => r.Contract === contract.value && r.Order))
const visibleOrders = computed(() => orders.value.filter(r => !mine.value || r.Mine))
const actions = computed(() => {
  const keys: Action[] = []
  if (!amm.value || market.value?.Ready) keys.push('buy', 'sell')
  if (amm.value) {
    keys.push('add')
    if (market.value?.Owned && market.value.Owned !== '0') keys.push('remove')
  }
  if (market.value?.Creator) keys.push('close')
  return keys
})
const mode = ref('')
const ticker = ref('')
const action = ref<Action>('deploy')
const canRoute = computed(() => ['buy','sell','add','remove'].includes(action.value))
const empty = () => ({ Amount: '', Price: '', Minimum: '', Sats: '' })
const values = ref(empty())
const fields = computed(() => {
  const a = action.value
  const list: { key: Field; name: string }[] = []
  if (a === 'remove') list.push({ key: 'Amount', name: label('shares') })
  if (a === 'sell' || a === 'add' || (a === 'buy' && !amm.value) || (amm.value && a === 'deploy'))
    list.push({ key: 'Amount', name: label('tokens') })
  if (amm.value && ['deploy', 'buy', 'add'].includes(a)) list.push({ key: 'Sats', name: label('sats') })
  if (a === 'buy' || a === 'sell') {
    if (amm.value) list.push({ key: 'Minimum', name: label(a === 'buy' ? 'minTokens' : 'minSats') })
    else list.push({ key: 'Price', name: label('price') })
  }
  return list
})
const review = ref<MarketReview>()
const details = computed(() => {
  const r = review.value
  if (!r) return []
  const list = fields.value.map(f => [f.name, r[f.key]])
  if (r.Order) {
    list.push([label('order'), '#' + r.Order], [label(r.Side), r.Remaining + ' ' + r.Ticker], [label('price'), r.UnitPrice])
  }
  if (r.Action !== 'deploy' && r.Action !== 'close') list.push([label('mode'), r.Mode])
  if (r.FundingSats !== '0') list.push([label('funding'), r.FundingSats + ' ' + label('sat')])
  if (r.ServiceSats !== '0') list.push([label('service'), r.ServiceSats + ' ' + label('sat')])
  list.push([label('network'), r.NetworkGas + ' GAS'], [label('execution'), r.ExecutionGas + ' GAS'], [label('result'), r.ResultGas + ' GAS'])
  return list
})
const preparing = ref(false)
const ack = ref(false)
let token = ''
let closed = false
let lifetime: AbortController | undefined
let gpu: Awaited<ReturnType<WarmProofs>> = null

function start(key: Action) {
  action.value = key
  mode.value = ''
  issue.value = ''
  values.value = empty()
}
function selectMarket(id: string) {
  contract.value = id
  start(market.value ? actions.value[0] ?? 'add' : 'deploy')
}
function choose(kind: MarketOrder['Template']) {
  use.value = kind
  selectMarket(markets.value[0]?.Contract ?? '')
}
function discard() {
  lifetime?.abort()
  if (token) void sdk.discardDevPayment(token)
  token = ''
  gpu = null
  review.value = undefined
  preparing.value = ack.value = false
  if (action.value === 'cancel') selectMarket(contract.value)
}
onBeforeUnmount(() => { closed = true; discard() })
function toggle() {
  open.value = !open.value
  if (open.value) void load()
  else discard()
}
async function load() {
  if (working.value || props.busy) return
  loaded.value = false
  working.value = true
  issue.value = ''
  try {
    const [err, result] = await sdk.getXAPMarkets()
    if (err || !result || closed) throw new Error()
    rows.value = result.rows
    height.value = result.height
    enabled.value = result.enabled
    selectMarket(market.value?.Contract ?? markets.value[0]?.Contract ?? '')
    loaded.value = true
  } catch {
    issue.value = t('devWallet.lookupFailed')
  } finally { working.value = false }
}
function cancelOrder(row: MarketRow) {
  start('cancel')
  mode.value = row.Mode
  void preview(row.Order)
}
async function preview(order = '') {
  if (closed || working.value || props.busy || !enabled.value || review.value) return
  issue.value = ''
  working.value = true
  try {
    const q: MarketOrder = {
      Template: use.value, Ticker: market.value?.Ticker ?? ticker.value.trim(), Contract: contract.value,
      Mode: canRoute.value || order ? mode.value : 'T', Action: action.value, Order: order, ...empty()
    }
    for (const field of fields.value) q[field.key] = values.value[field.key].trim()
    const [err, data] = await sdk.previewXAPMarket(q)
    if (data?.issue === 'funds') { issue.value = label('funds'); return }
    if (err || !data?.id || !data.review) throw new Error()
    if (closed) { void sdk.discardDevPayment(data.id); return }
    token = data.id
    review.value = data.review
    if (data.relation) {
      lifetime = new AbortController()
      preparing.value = true
      void prepare(token, data.relation, !!data.reuse, lifetime.signal)
    }
  } catch {
    issue.value = label('failed')
  } finally {
    if (!review.value && order) action.value = 'buy'
    working.value = false
  }
}
async function prepare(id: string, relation: string, reuse: boolean, signal: AbortSignal) {
  try {
    const ready = warm?.()
    const key = reuse ? undefined : await loadXapProof(relation, signal)
    if (closed || token !== id) return
    if (key === null) throw new Error()
    const [err, data] = await sdk.prepareDevPrivate(id, key?.bytes)
    if (err || data?.id !== id) throw new Error()
    const hardware = await ready
    if (id === token) gpu = hardware ?? null
  } catch {
    if (id === token) { discard(); issue.value = t('devWallet.prepareFailed') }
  } finally { if (id === token) preparing.value = false }
}
async function confirm() {
  if (!token || !review.value || !ack.value || working.value || props.busy || preparing.value || closed) return
  working.value = true
  const id = token
  token = ''
  try {
    const [err, payment] = await withXapGpu(gpu, () => sdk.confirmDevPayment(id))
    if (err || !payment?.txid) throw new Error()
    if (!closed) emit('submitted', payment)
  } catch {
    issue.value = t('devWallet.changed')
  } finally {
    discard()
    working.value = false
  }
}
</script>

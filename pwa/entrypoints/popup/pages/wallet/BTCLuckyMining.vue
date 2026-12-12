<template>
  <LayoutHome>
    <WalletHeader />

    <div class="space-y-4 px-1 pb-4">
      <div class="flex items-center justify-between">
        <Button variant="ghost" size="icon" class="size-11" :aria-label="$t('common.back')" @click="router.back()">
          <Icon icon="lucide:arrow-left" class="h-4 w-4" />
        </Button>
        <h1 class="text-center text-lg font-semibold">{{ $t('pwaUi.mining.title') }}</h1>
        <Button variant="ghost" size="icon" class="size-11" :disabled="loading" :aria-label="$t('pwaUi.mining.refresh')" data-testid="mining-refresh" @click="refreshPage">
          <Icon icon="lucide:refresh-cw" class="h-4 w-4" :class="{ 'animate-spin': loading }" />
        </Button>
      </div>

      <MiningDashboard
        :status="status"
        :sample-at="sampleAt"
        :network-stats="networkStats"
        :network-key="network"
        :template-difficulty="currentDifficulty"
      >
        <template #controls>
          <div class="rounded-xl border border-border bg-card p-4">
            <div class="grid gap-2 min-[385px]:grid-cols-3" role="group" :aria-label="$t('pwaUi.mining.presets')">
              <button
                v-for="preset in presets"
                :key="preset.key"
                type="button"
                class="rounded-lg border p-3 text-left text-xs transition-colors"
                :class="selectedPreset === preset.key ? 'border-emerald-500/60 bg-emerald-500/10' : 'border-border hover:bg-muted'"
                :aria-pressed="selectedPreset === preset.key"
                :data-testid="'mining-preset-' + preset.key"
                @click="choosePreset(preset)"
              >
                <Icon :icon="preset.icon" class="mb-2 h-4 w-4 text-emerald-600 dark:text-emerald-400" />
                <div class="font-medium">{{ $t('pwaUi.mining.' + preset.key) }}</div>
                <div class="mt-1 text-[10px] text-muted-foreground">{{ $t('pwaUi.mining.' + preset.key + 'Hint') }}</div>
              </button>
            </div>
            <p class="mb-3 mt-2 text-[11px] text-muted-foreground">{{ $t('pwaUi.mining.nextStartOnly') }}</p>
            <div class="grid grid-cols-2 gap-3">
              <Button :disabled="status.running || loading" @click="startMining">
                <Icon icon="lucide:play" class="h-4 w-4" />
                {{ $t('pwaUi.mining.start') }}
              </Button>
              <Button variant="secondary" :disabled="!status.running || loading" @click="stopMining">
                <Icon icon="lucide:square" class="h-4 w-4" />
                {{ $t('pwaUi.mining.stop') }}
              </Button>
            </div>
          </div>
        </template>
      </MiningDashboard>

      <Card>
        <CardHeader class="space-y-1">
          <CardTitle class="text-base">{{ $t('pwaUi.mining.status') }}</CardTitle>
          <CardDescription>{{ status.running ? $t('pwaUi.mining.running') : $t('pwaUi.mining.stopped') }}</CardDescription>
        </CardHeader>
        <CardContent class="space-y-3 text-sm">
          <div class="grid grid-cols-2 gap-3">
            <div class="rounded-sm border border-border p-3">
              <div class="text-xs text-muted-foreground">{{ $t('pwaUi.mining.difficulty') }}</div>
              <div class="mt-1 font-medium">{{ formatDifficulty(currentDifficulty) }}</div>
              <div v-if="networkStats.currentDifficulty > 0" class="mt-1 text-[11px] text-muted-foreground">
                {{ $t('pwaUi.mining.networkDifficulty') }} {{ formatDifficulty(networkStats.currentDifficulty) }}
              </div>
            </div>
            <div class="rounded-sm border border-border p-3">
              <div class="text-xs text-muted-foreground">{{ $t('pwaUi.mining.jobs') }}</div>
              <div class="mt-1 font-medium">{{ status.jobs || form.jobs }}</div>
            </div>
          </div>
          <div v-if="networkStats.lastError" class="break-all text-xs text-muted-foreground">{{ networkStats.lastError }}</div>
          <div class="space-y-1">
            <div class="text-xs text-muted-foreground">{{ $t('pwaUi.mining.rewardAddress') }}</div>
            <div class="break-all rounded-sm bg-muted/70 p-2 text-xs">{{ rewardAddress || '-' }}</div>
          </div>
          <div class="rounded-sm border border-border p-3 text-xs">
            <div class="text-muted-foreground">{{ $t('pwaUi.mining.revenueSplit') }}</div>
            <div class="mt-2 grid grid-cols-3 gap-2 text-center">
              <div>
                <div class="font-medium">85%</div>
                <div class="mt-1 text-muted-foreground">{{ $t('pwaUi.mining.user') }}</div>
              </div>
              <div>
                <div class="font-medium">10%</div>
                <div class="mt-1 text-muted-foreground">{{ $t('pwaUi.mining.serviceCore') }}</div>
              </div>
              <div>
                <div class="font-medium">5%</div>
                <div class="mt-1 text-muted-foreground">{{ $t('pwaUi.mining.bootstrap') }}</div>
              </div>
            </div>
          </div>
          <div class="grid grid-cols-2 gap-3 text-xs">
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.btcHeight') }}</div>
              <div class="mt-1">{{ status.btcHeight || '-' }}</div>
            </div>
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.templateId') }}</div>
              <div class="mt-1 truncate" :title="status.templateId">{{ status.templateId || '-' }}</div>
            </div>
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.bestShare') }}</div>
              <div class="mt-1 truncate" :title="status.bestShare">{{ shortHash(status.bestShare) }}</div>
            </div>
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.target') }}</div>
              <div class="mt-1 truncate" :title="status.currentTarget">{{ shortHash(status.currentTarget) }}</div>
            </div>
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.lastTemplate') }}</div>
              <div class="mt-1">{{ formatTime(status.lastTemplateTime) }}</div>
            </div>
            <div>
              <div class="text-muted-foreground">{{ $t('pwaUi.mining.lastSubmit') }}</div>
              <div class="mt-1 truncate">{{ status.lastSubmitResult || '-' }}</div>
            </div>
          </div>
          <div v-if="status.lastError" class="rounded-sm border border-destructive/40 bg-destructive/10 p-2 text-xs text-destructive">
            {{ status.lastError }}
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle class="text-base">{{ $t('pwaUi.mining.configuration') }}</CardTitle>
          <CardDescription>{{ $t('pwaUi.mining.nextStartOnly') }}</CardDescription>
        </CardHeader>
        <CardContent class="space-y-3">
          <div class="space-y-1">
            <Label for="mining-receiving-address">{{ $t('pwaUi.mining.rewardAddress') }}</Label>
            <Input id="mining-receiving-address" v-model="form.rewardAddress" autocomplete="off" spellcheck="false"
              data-testid="mining-receiving-address" :disabled="status.running || loading"
              :placeholder="status.walletRewardAddress || $t('pwaUi.mining.walletAddressDefault')" @change="refreshRewards(true)" />
            <div class="flex flex-wrap items-center justify-between gap-1">
              <p class="text-[11px] text-muted-foreground">{{ $t('pwaUi.mining.rewardAddressHint') }}</p>
              <Button v-if="form.rewardAddress" size="sm" variant="ghost" :disabled="status.running || loading"
                data-testid="mining-use-wallet-address" @click="useWalletRewardAddress">{{ $t('pwaUi.mining.useWalletAddress') }}</Button>
            </div>
          </div>
          <div class="grid grid-cols-2 gap-3">
            <div class="space-y-1">
              <Label>{{ $t('pwaUi.mining.jobs') }}</Label>
              <Select v-model="form.jobs">
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="1">1</SelectItem>
                  <SelectItem value="auto">{{ $t('pwaUi.mining.auto') }}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div class="space-y-1">
              <Label>{{ $t('pwaUi.mining.sleep') }}</Label>
              <Input v-model="form.lowPrioritySleepMs" type="number" min="0" step="1" inputmode="numeric" />
            </div>
          </div>
          <label class="flex items-center gap-3 rounded-sm border border-border p-3 text-sm">
            <input v-model="form.lowPriority" type="checkbox" class="h-4 w-4" />
            <span>{{ $t('pwaUi.mining.lowPriority') }}</span>
          </label>
          <p class="text-[11px] text-muted-foreground">{{ $t('pwaUi.mining.autoJobsHint') }}</p>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle class="text-base">{{ $t('pwaUi.mining.foundBlocks') }}</CardTitle>
        </CardHeader>
        <CardContent class="space-y-2">
          <div v-if="!status.foundBlocks?.length" class="text-sm text-muted-foreground">{{ $t('pwaUi.mining.noRecords') }}</div>
          <div
            v-for="block in status.foundBlocks"
            :key="block.blockHash"
            class="space-y-1 rounded-sm border border-border p-3 text-xs"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="font-medium">{{ block.submitted ? $t('pwaUi.mining.submitted') : $t('pwaUi.mining.notSubmitted') }}</span>
              <span class="text-muted-foreground">{{ block.submitResult || '-' }}</span>
            </div>
            <div class="break-all text-muted-foreground">{{ block.blockHash }}</div>
          </div>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle class="text-base">{{ $t('pwaUi.mining.rewards') }}</CardTitle>
          <CardDescription>{{ $t('pwaUi.mining.rewardsDescription') }}</CardDescription>
        </CardHeader>
        <CardContent class="space-y-3">
          <div v-if="rewardError" class="break-all text-xs text-destructive">{{ rewardError }}</div>
          <div v-if="!rewards.length && !rewardError" class="text-sm text-muted-foreground">{{ $t('pwaUi.mining.noRewards') }}</div>
          <div v-for="reward in rewards" :key="reward.fundingUtxo" class="space-y-2 rounded-sm border border-border p-3 text-xs" data-testid="mining-reward">
            <div class="font-medium" data-testid="mining-reward-status">{{ rewardState(reward.status) }}</div>
            <div class="break-all">{{ $t('pwaUi.mining.bitcoinTransaction') }} {{ reward.fundingUtxo }}</div>
            <div v-if="reward.status !== 'error'" class="text-muted-foreground">{{ $t('pwaUi.mining.grossReward', { amount: reward.amount }) }}</div>
            <div v-if="reward.status !== 'settled' && reward.status !== 'error' && reward.maturity > 0" class="text-muted-foreground">
              {{ $t('pwaUi.mining.confirmations', { confirmations: reward.confirmations, maturity: reward.maturity }) }}
            </div>
            <div v-if="reward.status === 'settled' && reward.receivedAmount !== undefined" data-testid="mining-reward-received">
              {{ $t('pwaUi.mining.receivedAmount', { amount: reward.receivedAmount }) }}
            </div>
            <div v-if="reward.error" class="break-all text-destructive">{{ reward.error }}</div>
            <div v-if="reward.anchorTxId" class="break-all text-muted-foreground" data-testid="mining-reward-anchor">
              {{ $t('pwaUi.mining.anchorTransaction') }} {{ reward.anchorTxId }}
            </div>
          </div>
        </CardContent>
      </Card>
    </div>
  </LayoutHome>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { storeToRefs } from 'pinia'
import { Icon } from '@iconify/vue'
import LayoutHome from '@/components/layout/LayoutHome.vue'
import WalletHeader from '@/components/wallet/HomeHeader.vue'
import MiningDashboard from '@/components/wallet/MiningDashboard.vue'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { useWalletStore } from '@/store'
import { Network } from '@/types'
import walletManager from '@/utils/sat20'

const { t } = useI18n()

const router = useRouter()
const walletStore = useWalletStore()
const { network } = storeToRefs(walletStore)
const storageKey = 'btcLuckyMiningConfig'
const loading = ref(false)
const sampleAt = ref(0)
const networkStatsLoading = ref(false)
const networkStatsFetchedAt = ref(0)
interface MiningReward {
  fundingUtxo: string
  amount: number
  receivedAmount?: number
  confirmations: number
  maturity: number
  anchorTxId?: string
  status: string
  error?: string
}
const rewards = ref<MiningReward[]>([])
const rewardError = ref('')
const status = reactive<any>({
  enabled: false,
  running: false,
  jobs: 0,
  hashesPerSecond: 0,
  foundBlocks: [],
})
const form = reactive({
  rewardAddress: '',
  jobs: '1',
  lowPriority: true,
  lowPrioritySleepMs: '100',
})
const rewardAddress = computed<string>(() => (status.running ? status.rewardAddress : form.rewardAddress.trim())
  || status.walletRewardAddress || '')
const walletScope = computed(() => [network.value, walletStore.walletId, walletStore.accountIndex].join('/'))
const presets = [
  { key: 'light', icon: 'lucide:leaf', lowPriority: true, sleep: '100' },
  { key: 'balanced', icon: 'lucide:gauge', lowPriority: true, sleep: '20' },
  { key: 'performance', icon: 'lucide:zap', lowPriority: false, sleep: '0' },
]
const selectedPreset = computed(() => presets.find(p => form.jobs === '1' && form.lowPriority === p.lowPriority && Number(form.lowPrioritySleepMs) === Number(p.sleep))?.key)
const choosePreset = (preset: typeof presets[number]) => {
  form.jobs = '1'
  form.lowPriority = preset.lowPriority
  form.lowPrioritySleepMs = preset.sleep
}
const networkStats = reactive({
  currentHashrate: 0,
  currentDifficulty: 0,
  source: '',
  lastError: '',
  updatedAt: 0,
})
let timer: number | undefined

const difficultyOneTarget = BigInt('0x00000000ffff0000000000000000000000000000000000000000000000000000')

const saved = localStorage.getItem(storageKey)
if (saved) {
  try {
    const parsed = JSON.parse(saved)
    form.jobs = parsed.jobs === 'auto' ? 'auto' : '1'
    form.lowPriority = typeof parsed.lowPriority === 'boolean' ? parsed.lowPriority : true
    if (parsed.lowPrioritySleep && !parsed.lowPrioritySleepMs) {
      form.lowPrioritySleepMs = durationToMs(parsed.lowPrioritySleep)
    } else if (parsed.lowPrioritySleepMs) {
      form.lowPrioritySleepMs = durationToMs(String(parsed.lowPrioritySleepMs))
    }
  } catch {}
}

const applyStatus = (next: any) => {
  Object.assign(status, next || { enabled: false, running: false, foundBlocks: [] })
  status.foundBlocks = Array.isArray(next?.foundBlocks) ? next.foundBlocks : []
  sampleAt.value = Date.now()
}

let readingStatus = false
let readingRewards = false
let forceRewards = false
let rewardGeneration = 0
let rewardTimer: number | undefined
let mounted = true

const refreshStatus = async () => {
  if (readingStatus) return
  const scope = walletScope.value
  readingStatus = true
  try {
    const [err, data] = await walletManager.getBTCLuckyMiningStatus()
    if (!mounted || scope !== walletScope.value) return
    if (err) status.lastError = err.message
    else applyStatus(data)
  } finally {
    readingStatus = false
    if (mounted && scope !== walletScope.value) void refreshStatus()
  }
}

const refreshRewards = async (force = false) => {
  if (readingRewards) {
    forceRewards ||= force
    return
  }
  const generation = rewardGeneration
  const address = rewardAddress.value
  const matches = () => mounted && generation === rewardGeneration
  readingRewards = true
  try {
    const [err, data] = await walletManager.getBTCLuckyRewards(address)
    if (!matches()) return
    rewardError.value = err?.message || ''
    if (!err) rewards.value = Array.isArray(data) ? data : []
  } catch (error: any) {
    if (matches()) rewardError.value = error?.message || String(error)
  } finally {
    readingRewards = false
    if (forceRewards && mounted) {
      forceRewards = false
      void refreshRewards(true)
    }
  }
}

const refreshPage = async () => {
  void refreshNetworkStats(true)
  await refreshStatus()
  if (mounted) void refreshRewards(true)
}

const rewardState = (state: string) => ({
  confirmed: t('pwaUi.mining.bitcoinConfirmed'),
  immature: t('pwaUi.mining.immature'),
  settling: t('pwaUi.mining.awaitAnchor'),
  settled: t('pwaUi.mining.rewardSettled'),
  error: t('pwaUi.mining.sourceError'),
}[state] || state)

const useWalletRewardAddress = () => {
  form.rewardAddress = ''
}

const startMining = async () => {
  const scope = walletScope.value
  loading.value = true
  const { jobs, lowPriority, lowPrioritySleepMs } = form
  localStorage.setItem(storageKey, JSON.stringify({ jobs, lowPriority, lowPrioritySleepMs }))
  try {
    const [err, data] = await walletManager.startBTCLuckyMining({
      jobs,
      lowPriority,
      lowPrioritySleep: `${normalizedSleepMs.value}ms`,
      ...(form.rewardAddress.trim() ? { rewardAddress: form.rewardAddress.trim() } : {}),
    })
    if (!mounted || scope !== walletScope.value) return
    if (err) status.lastError = err.message
    else applyStatus(data)
  } finally {
    loading.value = false
  }
}

const stopMining = async () => {
  const scope = walletScope.value
  loading.value = true
  try {
    const [err, data] = await walletManager.stopBTCLuckyMining()
    if (!mounted || scope !== walletScope.value) return
    if (err) status.lastError = err.message
    else applyStatus(data)
  } finally {
    loading.value = false
  }
}

const normalizedSleepMs = computed(() => {
  const n = Number(form.lowPrioritySleepMs)
  return Number.isFinite(n) && n >= 0 ? Math.floor(n) : 100
})

const currentDifficulty = computed(() => difficultyFromTarget(status.currentTarget))

async function refreshNetworkStats(force = false) {
  const now = Date.now()
  if (!force && now - networkStatsFetchedAt.value < 120_000) return
  if (networkStatsLoading.value) return
  networkStatsLoading.value = true
  const requestedNetwork = network.value
  try {
    const data = await fetchNetworkStats()
    if (requestedNetwork !== network.value) return
    networkStats.currentHashrate = data.hashrate
    networkStats.currentDifficulty = data.difficulty
    networkStats.source = data.source
    networkStats.lastError = ''
    networkStats.updatedAt = Date.now()
    networkStatsFetchedAt.value = now
  } catch (error: any) {
    if (requestedNetwork !== network.value) return
    networkStats.lastError = error?.message || String(error)
    networkStatsFetchedAt.value = now
  } finally {
    networkStatsLoading.value = false
  }
}

async function fetchNetworkStats() {
  if (network.value === Network.REGTEST) {
    throw new Error(t('pwaUi.mining.regtestStatsUnavailable'))
  }
  const errors: string[] = []
  const mempoolURL = network.value === Network.MAINNET
    ? 'https://mempool.space/api/v1/mining/hashrate/3d'
    : 'https://mempool.space/testnet4/api/v1/mining/hashrate/3d'
  try {
    const data = await fetchJSON(mempoolURL)
    const hashrate = Number(data?.currentHashrate || latestHashrate(data?.hashrates) || 0)
    const difficulty = Number(data?.currentDifficulty || latestDifficulty(data?.difficulty) || 0)
    if (hashrate > 0 || difficulty > 0) return { hashrate, difficulty, source: 'mempool.space' }
    errors.push(t('pwaUi.mining.mempoolStatsEmpty'))
  } catch (error: any) {
    errors.push(`mempool.space: ${error?.message || String(error)}`)
  }

  if (network.value !== Network.MAINNET) {
    throw new Error(errors.join('; '))
  }

  try {
    const data = await fetchJSON('https://api.blockchair.com/bitcoin/stats')
    const hashrate = Number(data?.data?.hashrate_24h || 0)
    const difficulty = Number(data?.data?.difficulty || 0)
    if (hashrate > 0 || difficulty > 0) return { hashrate, difficulty, source: 'blockchair.com' }
    errors.push(t('pwaUi.mining.blockchairStatsEmpty'))
  } catch (error: any) {
    errors.push(`blockchair.com: ${error?.message || String(error)}`)
  }

  try {
    const data = await fetchJSON('https://api.blockchain.info/charts/hash-rate?timespan=1days&format=json')
    const last = Array.isArray(data?.values) ? data.values[data.values.length - 1] : undefined
    const hashrate = Number(last?.y || 0) * 1_000_000_000_000
    if (hashrate > 0) return { hashrate, difficulty: 0, source: 'blockchain.info' }
    errors.push(t('pwaUi.mining.blockchainStatsEmpty'))
  } catch (error: any) {
    errors.push(`blockchain.info: ${error?.message || String(error)}`)
  }

  throw new Error(errors.join('; '))
}

async function fetchJSON(url: string) {
  const resp = await fetch(url, { cache: 'no-store', signal: AbortSignal.timeout(10_000) })
  if (!resp.ok) throw new Error(`HTTP ${resp.status}`)
  return resp.json()
}

function latestHashrate(items: any[] = []) {
  for (let i = items.length - 1; i >= 0; i -= 1) {
    const value = Number(items[i]?.avgHashrate || 0)
    if (value > 0) return value
  }
  return 0
}

function latestDifficulty(items: any[] = []) {
  for (let i = items.length - 1; i >= 0; i -= 1) {
    const value = Number(items[i]?.difficulty || 0)
    if (value > 0) return value
  }
  return 0
}

function difficultyFromTarget(targetHex?: string) {
  const hex = String(targetHex || '').replace(/^0x/i, '').trim()
  if (!hex) return 0
  try {
    const target = BigInt(`0x${hex}`)
    if (target <= 0n) return 0
    return Number(difficultyOneTarget) / Number(target)
  } catch {
    return 0
  }
}

function formatDifficulty(value: number) {
  if (!Number.isFinite(value) || value <= 0) return '-'
  if (value >= 1_000_000_000_000) return `${(value / 1_000_000_000_000).toFixed(2)} T`
  if (value >= 1_000_000_000) return `${(value / 1_000_000_000).toFixed(2)} B`
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(2)} M`
  if (value >= 1_000) return `${(value / 1_000).toFixed(2)} K`
  if (value < 0.0001) return value.toExponential(2)
  return value.toFixed(value >= 10 ? 2 : 4)
}

function shortHash(value?: string) {
  const text = String(value || '')
  if (!text) return '-'
  return text.length > 20 ? `${text.slice(0, 10)}...${text.slice(-8)}` : text
}

function formatTime(value?: string) {
  if (!value) return '-'
  const t = new Date(value)
  if (Number.isNaN(t.getTime())) return '-'
  return t.toLocaleTimeString()
}

function durationToMs(value: string) {
  const text = String(value || '').trim()
  const match = text.match(/^([0-9]+(?:\.[0-9]+)?)(ms|s|m)?$/i)
  if (!match) return '100'
  const amount = Number(match[1])
  if (!Number.isFinite(amount) || amount < 0) return '100'
  const unit = (match[2] || 'ms').toLowerCase()
  if (unit === 'm') return String(Math.round(amount * 60_000))
  if (unit === 's') return String(Math.round(amount * 1_000))
  return String(Math.round(amount))
}

watch(network, () => {
  Object.assign(networkStats, { currentHashrate: 0, currentDifficulty: 0, source: '', lastError: '', updatedAt: 0 })
  networkStatsFetchedAt.value = 0
  void refreshNetworkStats(true)
})

watch(walletScope, () => {
  form.rewardAddress = ''
  Object.assign(status, { enabled: false, running: false, rewardAddress: '', walletRewardAddress: '', foundBlocks: [],
    jobs: 0, hashesPerSecond: 0, bestShare: '', currentTarget: '', templateId: '', btcHeight: 0, lastTemplateTime: '', lastSubmitResult: '', lastError: '' })
  void refreshPage()
})

watch([walletScope, rewardAddress], () => {
  rewardGeneration++
  rewards.value = []
  rewardError.value = ''
}, { flush: 'sync' })

onMounted(() => {
  void refreshPage()
  timer = window.setInterval(() => {
    if (status.running) void refreshStatus()
    void refreshNetworkStats()
  }, 2000)
  rewardTimer = window.setInterval(() => void refreshRewards(), 15000)
})

onUnmounted(() => {
  mounted = false
  window.clearInterval(timer)
  window.clearInterval(rewardTimer)
})
</script>

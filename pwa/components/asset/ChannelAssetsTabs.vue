<template>
  <div class="space-y-5">
    <BitcoinAssetCard v-if="managedKnown || addressAssets" data-asset-key="::" label="BTC" :amount="btcAmount">
      <template #details>
        <p class="text-xs text-muted-foreground">
          {{ $t(managedKnown ? 'walletChannel.shareLabel' : 'walletChannel.btcAddressTotal') }}
        </p>
      </template>
      <template v-if="managedKnown && addressAssets" #balance>
        <p class="mt-1 text-xs font-normal text-muted-foreground">
          {{ $t(outsideKnown ? 'walletChannel.btcUnmanaged' : 'walletChannel.btcAddressTotal') }}
          {{ formatBalance(btcAtAddress, ' sats') }}
        </p>
      </template>
    </BitcoinAssetCard>
    <BitcoinAssetTabs v-model="selectedType">
      <Button size="icon" variant="ghost" class="size-11" :aria-label="$t('common.refresh')" :disabled="loading"
        @click="$emit('refresh')">
        <Icon icon="lets-icons:refresh-2-light" aria-hidden="true" class="text-muted-foreground" />
      </Button>
      <Button v-if="addressUrl" size="icon" variant="ghost" as-child>
        <a :href="addressUrl" target="_blank" rel="noopener noreferrer" :title="$t('l1AssetsTabs.viewTradeHistory')">
          <Icon icon="quill:link" aria-hidden="true" class="text-zinc-400 hover:text-primary/90" />
        </a>
      </Button>
      <Button v-if="l2Url" size="icon" variant="ghost" as-child>
        <a :href="l2Url" target="_blank" rel="noopener noreferrer" :title="$t('channelAssetsTabs.viewL2History')">L2</a>
      </Button>
    </BitcoinAssetTabs>
    <RGBVersion v-if="selectedType === 'RGB11'" />

    <section class="space-y-2" aria-labelledby="channel-managed">
      <h2 id="channel-managed" class="text-base font-semibold">{{ $t('walletChannel.managedAssets') }}</h2>
      <p v-if="!managedKnown" class="text-sm text-muted-foreground">{{ $t('walletChannel.managedUnavailable') }}</p>
      <template v-else>
        <p class="text-xs text-muted-foreground">{{ $t('walletChannel.shareLabel') }}</p>
        <BitcoinAssetCard v-for="asset in managedRows" :key="asset.id" :data-asset-key="asset.key"
          :label="assetLabel(asset)" :amount="formatShare(asset.amount, asset.totalAmount)">
          <template v-if="enabled && /[1-9]/.test(asset.amount)" #actions>
            <Button v-if="asset.protocol !== 'rgb11' || asset.type === 'f'" size="sm" variant="outline"
              class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700" @click="$emit('splicing_out', asset)">
              <ChannelActionLabel action="splicing_out" :label="$t('channelAssetsTabs.splicingOut')" />
            </Button>
            <Button size="sm" variant="outline" class="text-zinc-400 border border-zinc-700/50 hover:bg-zinc-700 gap-[1px]"
              @click="$emit('unlock', asset)">
              <Icon icon="lucide:unlock" class="w-4 h-4 mr-1" />
              {{ $t('channelAssetsTabs.unlock') }}
            </Button>
          </template>
        </BitcoinAssetCard>
        <p v-if="!managedRows.length" class="rounded-lg border border-dashed border-zinc-700 px-3 py-8 text-center text-xs text-zinc-500">
          {{ $t('walletChannel.noManagedAssets', { type: $t(`l1AssetsTabs.assetType.${selectedType}`) }) }}
        </p>
      </template>
    </section>

    <section v-if="addressAssets" class="space-y-2" aria-labelledby="channel-outside">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h2 id="channel-outside" class="text-base font-semibold">
          {{ $t(outsideKnown ? 'walletChannel.outsideAssets' : 'walletChannel.bitcoinAssets') }}
        </h2>
        <slot name="outside-action" />
      </div>
      <p v-if="!outsideKnown" class="text-xs text-muted-foreground">{{ $t('walletChannel.addressTotalHelp') }}</p>
      <BitcoinAssetCard v-for="asset in addressRows" :key="asset.id" :data-asset-key="asset.key"
        :label="assetLabel(asset)" :amount="formatBalance(asset.amount)" />
      <p v-if="!addressRows.length" class="rounded-lg border border-dashed border-zinc-700 px-3 py-8 text-center text-xs text-zinc-500">
        {{ $t(outsideKnown ? 'walletChannel.noOutsideAssets' : 'walletChannel.noAddressAssets',
          { type: $t(`l1AssetsTabs.assetType.${selectedType}`) }) }}
      </p>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { storeToRefs } from 'pinia'
import { Icon } from '@iconify/vue'
import { Button } from '@/components/ui/button'
import BitcoinAssetCard from '@/components/asset/BitcoinAssetCard.vue'
import BitcoinAssetTabs from '@/components/asset/BitcoinAssetTabs.vue'
import ChannelActionLabel from '@/components/asset/ChannelActionLabel.vue'
import RGBVersion from '@/components/asset/RGBVersion.vue'
import { useGlobalStore } from '@/store/global'
import { formatExactAmount } from '@/utils/assetAmount'
import type { ChannelAsset } from '@/utils/stp'
import { parseRGB11AssetName } from '@/utils/walletViews'

interface AssetRow {
  id: string
  key: string
  label: string
  protocol: string
  amount: string
}

interface ManagedAsset extends AssetRow {
  type: string
  totalAmount: string
}

const selectedType = defineModel<string>({ required: true })
const props = defineProps<{
  assets: ManagedAsset[]
  addressAssets: ChannelAsset[] | null
  managedKnown: boolean
  outsideKnown: boolean
  enabled: boolean
  loading: boolean
  addressUrl: string
  l2Url: string
}>()
defineEmits(['refresh', 'splicing_out', 'unlock'])

const { hideBalance } = storeToRefs(useGlobalStore())
const matchesTab = (protocol: string) => protocol === selectedType.value.toLowerCase()
const managedRows = computed(() => props.assets.filter(asset => matchesTab(asset.protocol)))
const btcManaged = computed(() => props.assets.find(asset => !asset.protocol))
const btcAtAddress = computed(() => props.addressAssets?.find(({ Name }) => !Name.Protocol)?.Amount ?? '0')
const addressRows = computed(() => (props.addressAssets ?? [])
  .filter(({ Name }) => matchesTab(Name.Protocol))
  .map(({ Name, Amount }) => {
    const key = `${Name.Protocol}:${Name.Type}:${Name.Ticker}`
    const label = Name.Protocol === 'rgb11' ? (parseRGB11AssetName(key)?.ticker ?? 'RGB')
      : Name.Type === 'e' ? `${Name.Ticker}（raresats）` : Name.Ticker
    return { id: key, key, label, protocol: Name.Protocol, amount: Amount }
  }))

const assetLabel = (asset: AssetRow) => asset.protocol === 'rgb11' ? asset.label : asset.label.toLocaleUpperCase()
const formatBalance = (amount: string, unit = '') => hideBalance.value ? '••••••' : `${formatExactAmount(amount)}${unit}`
const formatShare = (amount: string, total: string, unit = '') => hideBalance.value ? '••••••'
  : `${formatExactAmount(amount)} / ${formatExactAmount(total)}${unit}`
const btcAmount = computed(() => props.managedKnown
  ? formatShare(btcManaged.value?.amount ?? '0', btcManaged.value?.totalAmount ?? '0', ' sats')
  : formatBalance(btcAtAddress.value, ' sats'))
</script>

import satsnetStp, { type ChannelAsset, type ChannelFundingView } from '@/utils/stp'
import walletManager from '@/utils/sat20'
import { satnetApi } from '@/apis'
import { useWalletStore } from './wallet'
import { parseRGB11AssetName } from '@/utils/walletViews'
import { decimalText } from '@/utils/assetAmount'
import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
export interface ClosedRebuildFundingNotice {
  walletId: string
  accountIndex: number
  channelId: string
  message: string
  // Derived from this PWA current-channel read, not an expanded SDK payload.
  assetRestorationOnly?: boolean
  identityGeneration?: number
}

interface OutPoint {
  hash: string
  index: number
}

interface OutValue {
  value: number
  pkScript: string
  assets: any | null
}

interface Sat {
  start: number
  size: number
}

interface FundingUtxo {
  outPoint: OutPoint
  outValue: OutValue
  sats: Sat[]
  assets: any
}

interface LocalChanCfg {
  initialBalance: number
  paymentKey: object
  revocationBasePoint: object
}

interface RemoteChanCfg {
  initialBalance: number
  paymentKey: object
  revocationBasePoint: object
}

interface TxIn {
  previousOutPoint: OutPoint
  signatureScript: string | null
  witness: (string | null)[]
  sequence: number
}

interface TxOut {
  value: number
  pkScript: string
}

interface CommitTx {
  version: number
  txIn: TxIn[]
  txOut: TxOut[]
  lockTime: number
}

interface Commitment {
  version: number
  txIn: TxIn[]
  txOut: TxOut[]
  lockTime: number
}

interface Channel {
  version: number
  chanid: string
  shortchanid: number
  channelId: string
  initiator: boolean
  fundingutxos: FundingUtxo[]
  address: string
  status: number
  pendingSplicing?: 'in' | 'out'
  csvdelay: number
  peer: string
  capacity: number
  localbalanceL1?: ChannelAsset[] | null
  remotebalanceL1?: ChannelAsset[] | null
  commitheight: number
  lastpaymentid: string
  totalsent: number
  totalrecv: number
  localutxo_L2: any
  localunhandledutxos_L2: any[]
  remoteutxo_L2: any
  remoteunhandledutxos_L2: any[]
  localcommitment: Commitment
  remotecommitment: Commitment
  localDeAnchorTx: CommitTx
  remoteDeAnchorTx: CommitTx
}
const assetKey = ({ Protocol, Type, Ticker }: ChannelAsset['Name']) =>
  Protocol ? `${Protocol}:${Type}:${Ticker}` : '::'

const combineAmounts = (left: string, right: string) => {
  const [li, lf = ''] = left.split('.')
  const [ri, rf = ''] = right.split('.')
  const scale = Math.max(lf.length, rf.length)
  const a = BigInt(li + lf.padEnd(scale, '0'))
  const b = BigInt(ri + rf.padEnd(scale, '0'))
  const value = a + b
  if (value <= 0n) return '0'
  const units = value.toString().padStart(scale + 1, '0')
  if (!scale) return units
  const fraction = units.slice(-scale).replace(/0+$/, '')
  return fraction ? `${units.slice(0, -scale)}.${fraction}` : units.slice(0, -scale)
}

export const useChannelStore = defineStore('channel', () => {

  const channel = ref<Channel | null>(null)
  const closedRebuildFundingNotice = ref<ClosedRebuildFundingNotice | null>(null)
  const setClosedRebuildFundingNotice = (notice: ClosedRebuildFundingNotice) => {
    closedRebuildFundingNotice.value = notice
  }
  const clearClosedRebuildFundingNotice = () => {
    closedRebuildFundingNotice.value = null
  }
  const allAssetList = ref<any[]>([])
  const plainBalance = ref(0)
  const totalSats = ref(0)
  const channelSats = ref('0')
  const fundingView = ref<ChannelFundingView | null>(null)
  const addressAssets = ref<ChannelAsset[]>([])
  const fundingLoading = ref(false)
  const fundingError = ref('')
  const channelAddress = computed(() => channel.value?.address || fundingView.value?.address || '')
  let fundingRequest = 0
  let channelRequestGeneration = 0
  let getCurrentChannelPromise: {
    generation: number
    promise: Promise<void>
  } | null = null

  const clearChannelState = () => {
    channel.value = null
    totalSats.value = 0
    channelSats.value = '0'
    plainBalance.value = 0
    allAssetList.value = []
  }

  const invalidateCurrentChannel = () => {
    channelRequestGeneration += 1
    fundingRequest += 1
    fundingView.value = null
    addressAssets.value = []
    fundingLoading.value = false
    fundingError.value = ''
    clearChannelState()
  }

  const isMissingCurrentChannelError = (error: Error) => {
    const message = error.message.toLowerCase()
    return message.includes('channel is nil') || message.includes('channel not found')
  }

  const getCurrentChannel = async () => {
    const generation = channelRequestGeneration
    if (getCurrentChannelPromise?.generation === generation) {
      return getCurrentChannelPromise.promise
    }

    const promise = (async () => {
      const [currentError, currentChannel] = await satsnetStp.getCurrentChannel()
      console.log('currentChannel', currentChannel)

      if (currentError) {
        if (isMissingCurrentChannelError(currentError)) {
          if (generation === channelRequestGeneration) {
            clearChannelState()
          }
          return
        }
        throw currentError
      }

      if (generation !== channelRequestGeneration) {
        return
      }

      if (currentChannel?.json) {
        const c: Channel = JSON.parse(currentChannel.json)
        if (generation !== channelRequestGeneration) return
        if (!c.channelId || !c.address || !Number.isInteger(c.status)) throw new Error('Invalid channel response')
        if (c.status <= 0) {
          clearChannelState()
          return
        }
        if (c.status === 16 && !closedRebuildFundingNotice.value?.assetRestorationOnly && c.channelId === closedRebuildFundingNotice.value?.channelId) {
          clearClosedRebuildFundingNotice()
        }
        channel.value = c
      } else {
        clearChannelState()
      }
    })().finally(() => {
      if (getCurrentChannelPromise?.generation === generation) {
        getCurrentChannelPromise = null
      }
    })
    getCurrentChannelPromise = { generation, promise }

    return promise
  }

  const refreshChannelFunding = async () => {
    const request = ++fundingRequest
    fundingLoading.value = true
    fundingError.value = ''
    try {
      await getCurrentChannel()
      if (request !== fundingRequest) return
      const [error, view] = await satsnetStp.getChannelOverview()
      if (request !== fundingRequest) return
      if (error || !view?.address || (channel.value && view.address !== channel.value.address)) {
        throw error || new Error('Channel address is unavailable')
      }
      fundingView.value = view
      const address = view.address
      const readSummary = async () => {
        if (view.state === 'active') {
          if (!Array.isArray(view.outsideAssets)) throw new Error('Channel assets are unavailable')
          addressAssets.value = view.outsideAssets
            .map(({ Name, Amount }) => ({ Name, Amount: decimalText(Amount) }))
            .filter(item => /^\d+(?:\.\d+)?$/.test(item.Amount) && /[1-9]/.test(item.Amount))
          return
        }
        const [summaryError, summary] = await walletManager.getAssetSummary(address)
        if (request !== fundingRequest || address !== channelAddress.value) return
        if (summaryError || !Array.isArray(summary?.assets)) throw summaryError || new Error('Bitcoin assets are unavailable')
        const assets: ChannelAsset[] = summary.assets.filter(item =>
          /^\d+(?:\.\d+)?$/.test(String(item.Amount)) && /[1-9]/.test(String(item.Amount)))
        const btc = assets.find(item => !item.Name.Protocol && item.Name.Type === '*')
          ?? assets.find(item => !item.Name.Protocol && !item.Name.Type)
        addressAssets.value = [...(btc ? [btc] : []), ...assets.filter(item => item.Name.Protocol)]
      }
      const readStake = async () => {
        if (view.state !== 'unchecked') return
        const { publicKey, network } = useWalletStore()
        if (!publicKey) throw new Error('Channel payment key is unavailable')
        const result = await satnetApi.getMinerInfo({ pubkey: publicKey, network })
        if (request !== fundingRequest || address !== channelAddress.value) return
        if (result?.code === -1 && result.msg === 'not found') return
        if (result?.code !== 0 || !result.data) throw new Error(result?.msg || 'Stake state is unavailable')
        if (result.data.ChannelAddr !== address) return
        fundingView.value = { ...view, state: 'staked', stakeAsset: result.data.AssetName, stakeAmount: result.data.AssetAmt }
      }
      const outcomes = await Promise.allSettled([readSummary(), readStake()])
      const failure = outcomes.find(result => result.status === 'rejected')
      if (failure?.status === 'rejected') throw failure.reason
    } catch (error) {
      if (request === fundingRequest) {
        addressAssets.value = []
        fundingError.value = String(error instanceof Error ? error.message : error)
      }
    } finally {
      if (request === fundingRequest) fundingLoading.value = false
    }
  }

  const parseChannel = (current: Channel | null) => {
    const assets = new Map<string, { name: ChannelAsset['Name'], local: string, remote: string }>()
    const readBalance = (balance: ChannelAsset[], side: 'local' | 'remote') => {
      for (const { Name, Amount } of balance) {
        if (!/^\d+(?:\.\d+)?$/.test(Amount)) continue
        const key = assetKey(Name)
        const asset = assets.get(key) || { name: Name, local: '0', remote: '0' }
        asset[side] = Amount
        assets.set(key, asset)
      }
    }
    readBalance(current?.localbalanceL1 || [], 'local')
    readBalance(current?.remotebalanceL1 || [], 'remote')
    totalSats.value = Number(assets.get('::')?.local || '0')
    channelSats.value = combineAmounts(assets.get('::')?.local || '0', assets.get('::')?.remote || '0')
    allAssetList.value = [...assets].map(([key, { name, local, remote }]) => ({
      id: key, key, protocol: name.Protocol, type: name.Type, ticker: name.Ticker,
      label: name.Protocol === 'rgb11' ? (parseRGB11AssetName(key)?.ticker ?? 'RGB')
        : name.Type === 'e' ? `${name.Ticker}（raresats）` : name.Ticker,
      utxos: [],
      amount: local,
      totalAmount: combineAmounts(local, remote),
    })).filter(asset => /[1-9]/.test(asset.totalAmount))
  }
  const plainList = computed(() => {
    //console.log('调试信息plainList:', allAssetList.value)
    return allAssetList.value.filter((item) => item?.protocol === '')
  })
  const sat20List = computed(() => {
    return allAssetList.value.filter((item) => item?.protocol === 'ordx')
  })
  const runesList = computed(() => {
    return allAssetList.value.filter((item) => item?.protocol === 'runes')
  })
  const brc20List = computed(() => {
    return allAssetList.value.filter((item) => item?.protocol === 'brc20')
  })
  const ordList = computed(() => {
    return allAssetList.value.filter((item) => item?.protocol === 'ord')
  })
  const rgb11List = computed(() => {
    return allAssetList.value.filter((item) => item?.protocol === 'rgb11')
  })
  const uniqueAssetList = computed(() => {
    const _assetTypes = []
    if (plainList.value?.length) {
      _assetTypes.push({
        label: 'Btc',
        value: 'btc',
      })
    }
    if (sat20List.value?.length) {
      _assetTypes.push({
        label: 'ORDX',
        value: 'ordx',
      })
    }
    if (runesList.value?.length) {
      _assetTypes.push({
        label: 'RUNES',
        value: 'runes',
      })
    }
    if (rgb11List.value?.length) {
      _assetTypes.push({ label: 'RGB', value: 'rgb11' })
    }
    return _assetTypes
  })

  watch(channel, parseChannel, { immediate: true })

  return {
    closedRebuildFundingNotice,
    setClosedRebuildFundingNotice,
    clearClosedRebuildFundingNotice,
    uniqueAssetList,
    sat20List,
    runesList,
    brc20List,
    ordList,
    rgb11List,
    plainList,
    allAssetList,
    plainBalance,
    channel,
    totalSats,
    channelSats,
    channelAddress,
    fundingView,
    addressAssets,
    fundingLoading,
    fundingError,
    refreshChannelFunding,
    invalidateCurrentChannel,
    getCurrentChannel,
  }
})

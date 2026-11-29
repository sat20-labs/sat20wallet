import { Storage } from './storage-adapter'
import { assetContextKey, type AssetContext } from './assetContext'

export interface AssetSnapshot {
  assetList: any[]
  uniqueAssetList: any[]
  sat20List: any[]
  plainList: any[]
  runesList: any[]
  brc20List: any[]
  ordList: any[]
  rgb11List: any[]
  totalSats: number
  updatedAt: number
}

export type SnapshotKeyInput = AssetContext

// These are display summaries. Never replay cached coin-selection inputs.
const withoutUtxos = (rows: any[] = []) => rows.map(row => {
  if (!row || typeof row !== 'object') return row
  const { utxos, Utxos, UTXOs, ...summary } = row
  return summary
})

const summaryOnly = (snapshot: AssetSnapshot): AssetSnapshot => ({
  assetList: withoutUtxos(snapshot.assetList),
  uniqueAssetList: snapshot.uniqueAssetList,
  sat20List: withoutUtxos(snapshot.sat20List),
  plainList: withoutUtxos(snapshot.plainList),
  runesList: withoutUtxos(snapshot.runesList),
  brc20List: withoutUtxos(snapshot.brc20List),
  ordList: withoutUtxos(snapshot.ordList),
  rgb11List: withoutUtxos(snapshot.rgb11List),
  totalSats: snapshot.totalSats,
  updatedAt: snapshot.updatedAt,
})

const snapshotsInMemory = new Map<string, AssetSnapshot>()
const pendingWrites = new Map<string, Promise<void>>()
const snapshotKey = (input: SnapshotKeyInput) =>
  `local:wallet_asset_snapshot:${assetContextKey(input)}`

export const peekAssetSnapshot = (input: SnapshotKeyInput): AssetSnapshot | null => (
  snapshotsInMemory.get(snapshotKey(input)) || null
)

export const loadAssetSnapshot = async (
  input: SnapshotKeyInput
): Promise<AssetSnapshot | null> => {
  try {
    const { value } = await Storage.get({ key: snapshotKey(input) })
    if (!value) return null
    const snapshot = summaryOnly(JSON.parse(value) as AssetSnapshot)
    snapshotsInMemory.set(snapshotKey(input), snapshot)
    return snapshot
  } catch (error) {
    console.warn('Could not load cached asset summary:', error)
    return null
  }
}

export const saveAssetSnapshot = async (
  input: SnapshotKeyInput,
  snapshot: Omit<AssetSnapshot, 'updatedAt'> & { updatedAt?: number }
) => {
  const value = summaryOnly({ ...snapshot, updatedAt: snapshot.updatedAt || Date.now() })
  const key = snapshotKey(input)
  // An in-flight write can finish, but only the most recent queued value
  // should run next. Compare it against the last successfully stored value.
  const write = (pendingWrites.get(key) ?? Promise.resolve()).then(async () => {
    if (pendingWrites.get(key) !== write) return
    try {
      const previous = snapshotsInMemory.get(key)
      const content = ({ updatedAt: _updatedAt, ...data }: AssetSnapshot) => JSON.stringify(data)
      if (previous && content(previous) === content(value)) return
      await Storage.set({ key, value: JSON.stringify(value) })
      snapshotsInMemory.set(key, value)
    } catch (error) {
      console.warn('Could not cache asset summary:', error)
    }
  })
  pendingWrites.set(key, write)
  try {
    await write
  } finally {
    if (pendingWrites.get(key) === write) pendingWrites.delete(key)
  }
}

export const buildAssetSnapshotFromAssets = (
  assetList: any[],
  parsedAssets: any[],
  totalSats: number
): AssetSnapshot => {
  const list = parsedAssets || []
  const plainList = list.filter((item) => item?.protocol === '')
  const sat20List = list.filter((item) => item?.protocol === 'ordx')
  const runesList = list.filter((item) => item?.protocol === 'runes')
  const brc20List = list.filter((item) => item?.protocol === 'brc20')
  const rgb11List = list.filter((item) => item?.protocol === 'rgb11')

  return {
    assetList: assetList || [],
    uniqueAssetList: [
      ...(plainList.length ? [{ label: 'Btc', value: 'btc' }] : []),
      ...(sat20List.length ? [{ label: 'ORDX', value: 'ordx' }] : []),
      ...(runesList.length ? [{ label: 'Runes', value: 'runes' }] : []),
      ...(rgb11List.length ? [{ label: 'RGB11', value: 'rgb11' }] : []),
    ],
    sat20List,
    plainList,
    runesList,
    brc20List,
    ordList: list.filter((item) => item?.protocol === 'ord'),
    rgb11List,
    totalSats: Number(totalSats || 0),
    updatedAt: Date.now(),
  }
}

export const applyAssetSnapshot = (
  store: {
    setAssetList: (list: any[]) => void
    setUniqueAssetList: (list: any[]) => void
    setSat20List: (list: any[]) => void
    setPlainList: (list: any[]) => void
    setPlainUtxos: (list: any[]) => void
    setRunesList: (list: any[]) => void
    setBrc20List: (list: any[]) => void
    setOrdList: (list: any[]) => void
    setRGB11List?: (list: any[]) => void
    setTotalSats: (total: number) => void
  },
  snapshot: AssetSnapshot
) => {
  store.setAssetList(snapshot.assetList || [])
  store.setUniqueAssetList(snapshot.uniqueAssetList || [])
  store.setSat20List(snapshot.sat20List || [])
  store.setPlainList(snapshot.plainList || [])
  store.setPlainUtxos([])
  store.setRunesList(snapshot.runesList || [])
  store.setBrc20List(snapshot.brc20List || [])
  store.setOrdList(snapshot.ordList || [])
  store.setRGB11List?.(snapshot.rgb11List || [])
  store.setTotalSats(Number(snapshot.totalSats || 0))
}

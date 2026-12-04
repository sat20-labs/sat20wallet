export enum Network {
  MAINNET = 'mainnet',
  TESTNET = 'testnet',
  REGTEST = 'regtest',
  // TESTNET4 = 'testnet4',
}
export type Env = 'dev' | 'test' | 'prd';
export enum Chain {
  BTC = 'btc',
  SATNET = 'satnet',
}

export type Language = 'en' | 'zh';

export type Balance = { confirmed: number; unconfirmed: number; total: number };

export interface WalletAccount {
  index: number
  name: string
  did?: string
  address: string
  pubKey: string
  accountId?: string
  spEnabled?: boolean
}

export interface WalletData {
  id: string
  name: string
  fingerprint?: string
  avatar?: string
  accounts: WalletAccount[]
}

// 导出节点质押相关类型
export type { NodeStakeData } from './nodeStake'

// --- UTXO Management for Ordinals ---
export interface FailedUtxoInfo {
  utxo: string
  reason: string
}

export interface UnlockOrdinalsResp {
  failedUtxos: FailedUtxoInfo[]
}

export interface LockedUtxoInfo {
  damaged?: boolean
  verificationPending?: boolean
  utxo: string
  txid: string
  vout: string
  reason?: string
  manualLabel?: string
  lockedTime?: number
  category?: 'manual' | 'rgb' | 'other'
  chain?: 'btc' | 'satsnet'
  scope?: 'current' | 'unknown'
  value?: number
  assets?: { asset: string; amount: string; precision: number }[]
  transferIDs?: string[]
}

// API Response types for locked UTXOs
export interface AssetName {
  Protocol: string
  Type: string
  Ticker: string
}

export interface AssetOffset {
  Start: number
  End: number
}

export interface Asset {
  Name: AssetName
  Amount: string
  Precision: number
  BindingSat: number
  Offsets: AssetOffset[]
}

export interface LockedUtxoApiResponse {
  UtxoId: number
  Outpoint: string
  Value: number
  PkScript: string
  Assets: Asset[]
}

export interface LockedUtxosApiResponse {
  code: number
  msg: string
  data: LockedUtxoApiResponse[]
}

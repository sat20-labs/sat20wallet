import { Network } from '@/types'

export const isRegtestBuild = import.meta.env.MODE === 'regtest'
export const isXapTestnet = import.meta.env.MODE === 'xap-testnet'
export const isXapBuild = isRegtestBuild || isXapTestnet
export const defaultWalletNetwork = isRegtestBuild ? Network.REGTEST : isXapTestnet ? Network.TESTNET : Network.MAINNET
export const defaultWalletEnv: 'dev' | 'prd' = isRegtestBuild ? 'dev' : 'prd'

export const xapEnabled = (network: string) => isXapBuild && network === defaultWalletNetwork
export const xapEthLabel = isXapTestnet ? 'Ethereum Sepolia · 11155111' : 'Ethereum · 1337'
export const xapBTC = isXapTestnet ? 1 : 2
export const xapSN = 0x100 | xapBTC
export const xapETH = 0x200 | xapBTC
export const xapAddressHint = isXapTestnet ? 'tb1p…' : 'bcrt1p…'
export const xapNames: Record<number, string> = {
  [xapBTC]: isXapTestnet ? 'Bitcoin Testnet4' : 'Bitcoin',
  [xapSN]: isXapTestnet ? 'SatoshiNet Testnet' : 'SatoshiNet',
  [xapETH]: isXapTestnet ? 'Ethereum Sepolia' : 'Ethereum',
}

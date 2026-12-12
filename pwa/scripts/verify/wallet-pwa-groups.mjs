// One grouping of the existing canonical case registries. No copied case names.
import { requiredPwaPosCases, optionalPwaEscapeCases } from './pos-pwa-e2e.mjs'
import { requiredPwaL1ProtocolCases } from './wallet-l1-assets-e2e.mjs'
import { requiredPwaWalletBasicCases } from './wallet-basic-e2e.mjs'
import { requiredPwaDappCases, requiredPwaRgbCases, requiredPwaBiometricCases } from './wallet-integrations-e2e.mjs'
import { requiredPwaToolsCases } from './wallet-tools-e2e.mjs'
import { requiredPwaMintCases } from './wallet-mint-e2e.mjs'
import { requiredPwaMiningCases } from './wallet-mining-e2e.mjs'
import { requiredPwaNodeCases } from './wallet-node-e2e.mjs'
export const walletPWARuntimeCases = ['Wallet PWA: all feature groups finish without unhandled browser errors']

export function regtestChannelCases(fixture) {
  if (!fixture?.realChannel) return []
  const cases = [0, 1, 14, 16, 20, 21, 22].map(index => requiredPwaPosCases[index])
  if (fixture.realBitcoinControl) cases.push(requiredPwaPosCases[23], requiredPwaPosCases[25])
  return cases
}

export const walletPWAGroups = [
  { name: 'pos', cases: requiredPwaPosCases, optional: optionalPwaEscapeCases },
  { name: 'l1-protocols', cases: requiredPwaL1ProtocolCases },
  { name: 'wallet-basic', cases: requiredPwaWalletBasicCases },
  { name: 'dapp', cases: requiredPwaDappCases },
  { name: 'rgb', cases: requiredPwaRgbCases },
  { name: 'biometric', cases: requiredPwaBiometricCases },
  { name: 'tools', cases: requiredPwaToolsCases },
  { name: 'mint', cases: requiredPwaMintCases },
  { name: 'mining', cases: requiredPwaMiningCases },
  { name: 'node', cases: requiredPwaNodeCases },
]

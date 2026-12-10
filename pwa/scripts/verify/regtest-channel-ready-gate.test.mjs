import test from 'node:test'
import assert from 'node:assert/strict'
import { requiredPwaPosCases as pos } from './pos-pwa-e2e.mjs'
import { regtestChannelCases } from './wallet-pwa-groups.mjs'

test('retained READY UI gate requires both a real channel and the real Bitcoin controller', () => {
  const name = 'POS PWA: existing READY channel survives page reload without a new funding'
  assert.equal(pos[25], name)
  const channelOnly = [0, 1, 14, 16, 20, 21, 22].map(index => pos[index])
  assert.deepEqual(regtestChannelCases(), [])
  assert.deepEqual(regtestChannelCases({ realBitcoinControl: true }), [])
  assert.deepEqual(regtestChannelCases({ realChannel: true }), channelOnly)
  assert.deepEqual(regtestChannelCases({ realChannel: true, realBitcoinControl: true }),
    [...channelOnly, pos[23], name])
})

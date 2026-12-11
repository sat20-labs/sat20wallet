//go:build darwin && xapnative

package xap_test

import (
	"testing"

	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func TestCompactNativeMFirstSpendRegtest(t *testing.T) {
	runETHSNFixture(t, "compact-native-m-first-report.json", func(x *ethSNStock, _ ethSNBlock, seed ethSNSeed,
		proofs etSemiProofs, conversion *txcore.SemiVerifier) map[string]any {
		c := x.owner
		ethSNFund(c)
		x.coreIndex.ethWallet, x.coreIndex.ethAddress = c.ethWallet, c.ethAddress
		funds, gas := c.fundETGas(1, false)
		seed.gas, seed.convertGas = gas, funds[0]
		c.fundETLocalT(c.etSemiActor(5).addr)
		in := x.fundNativeTToM(seed)
		m := x.createNativeM(in, seed.gas, conversion, routeTReceiver, false)
		defer clear(m.opening.Seed[:])
		exit, receipt := x.exitRouteMBTC(seed, proofs, ethSNMExitInput{
			receipt: ethSNMReceipt{tx: m.tx, block: m.block, view: m.view, keys: m.owner, opening: m.opening},
			parent:  m.child, owner: routeTReceiver,
			gas: snwire.OutPoint{Hash: m.block.txid, Index: 1}, gasOut: m.tx.TxOut[1],
		})
		defer clear(receipt.opening.Seed[:])
		parent := x.plain(int(exit.height+1), exit.hash)
		btc := c.chain(0)
		ids := []string{receipt.coins[0].id.String(), receipt.coins[1].id.String()}
		for _, side := range []*compactLive{c, x.coreIndex} {
			etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), parent.height, parent.hash, func(q indexapi.Query) bool {
				return mNativeActionAccepted(side, q, exit) &&
					nativeTD3InputOnChain(side, q, btc, ids, []bool{false, false})
			})
		}
		t.Logf("SatoshiNet M departure %s confirmed and BTC receipt %s unspent; attempting a direct first export to ETH", exit.txid, ids[0])
		r := ethSNMResult{deploy: in.deploy.Host.HostTxID, ethAmount: receipt.opening.Assets[0].Amount}
		host, reg, paid := x.exportRouteMBTC(seed, proofs, r, receipt, nativeTD3Sub, parent)
		for _, side := range []*compactLive{c, x.coreIndex} {
			side.waitHeads()
			status := side.etAccepted(btc, host)
			if len(status.Actions) != 1 || len(status.Actions[0].Inputs) != 2 ||
				status.Actions[0].Inputs[0] != ids[0] || status.Actions[0].Inputs[1] != ids[1] {
				t.Fatal("BTC export did not consume both original physical receipts")
			}
			side.readETSemiAt(proofs, paid, seed.gas, [2]bool{})
		}
		return map[string]any{"departure": exit.txid.String(), "btc_receipt": ids[0],
			"btc_first_spend": host, "registration": reg.txid.String(), "eth_spend": paid.host}
	})
}

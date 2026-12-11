//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	indexerdb "github.com/sat20-labs/indexer/common"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var btcTargetCase = flag.Bool("xap.btc-target", false, "Run the wallet-owned BTC D3 target fixture")

func TestCompactBTCTargetRegtest(t *testing.T) {
	if !*btcTargetCase || !checkETSemiSelection(t) || checkETFullMode(t) {
		t.Skip("requires the owned BTC D3 target runner")
	}
	runETHSNFixture(t, "compact-btc-target-report.json",
		func(x *ethSNStock, _ ethSNBlock, seed ethSNSeed, proofs etSemiProofs, convert *txcore.SemiVerifier) map[string]any {
			return x.runBTCTargets(seed, proofs, convert)
		})
}

func (x *ethSNStock) runBTCTargets(seed ethSNSeed, proofs etSemiProofs, convert *txcore.SemiVerifier) map[string]any {
	c := x.owner
	ethSNFund(c)
	funds, gas := c.fundETGas(1, false)
	seed.gas, seed.convertGas = gas, funds[0]
	const account uint32 = 0
	existing := c.fundETHBTCTarget(seed.btc.Genesis, account)
	oldChain := indexerdb.CHAIN
	indexerdb.CHAIN = "regtest"
	c.t.Cleanup(func() { indexerdb.CHAIN = oldChain })
	c.appDBPath = filepath.Join(c.dir, "wallet-xap-target-db")
	c.appWalletConfig = c.appManagerConfig(c.appDBPath)
	c.appWalletConfig.IndexerL1.Host = os.Getenv(ethSNLaunchEnv + "L1_HOST")
	c.appWalletConfig.IndexerL1.Proxy = "btc/regtest"
	c.openAppManager(true)
	address := c.appManager.GetWallet().GetAddress()
	first, second := c.fundTargetFees(address)
	fundingHeight := c.tip(0)
	waitFunds := func(height uint64, points ...btcwire.OutPoint) {
		c.boundaryWait(func() bool {
			l1 := c.appManager.GetIndexerRPCClient()
			if l1.GetSyncHeight() < int(height) {
				return false
			}
			coins, err := l1.GetUtxosWithAddress(address)
			compactOK(c.t, err)
			for _, point := range points {
				if coins[point.String()] == nil {
					return false
				}
			}
			return true
		})
	}
	waitFunds(fundingHeight, existing.id, first, second)
	ordinaryFunds := c.appManager.GetIndexerRPCClient().GetUtxoListWithTicker(address, &indexerdb.ASSET_PLAIN_SAT)
	plain := make(map[string]bool, len(ordinaryFunds))
	for _, coin := range ordinaryFunds {
		plain[coin.OutPoint] = true
	}
	if !plain[first.String()] || !plain[second.String()] {
		c.t.Fatal("the L1 Indexer must classify both fee inputs as plain sats")
	}
	config := satwallet.XAPConfig{Endpoint: c.endpoint, Instance: c.instance, Universe: indexapi.Hex(c.network.Policy.Instance().Universe)}
	chosen, err := c.appManager.XAPPrepareBTCTarget(c.ctx, config, existing.out().Value, 0, 1)
	compactOK(c.t, err)
	if chosen != existing.id {
		c.t.Fatal("wallet did not select the eligible existing confirmed BTC output")
	}
	const amount = 50_000
	created, err := c.appManager.XAPPrepareBTCTarget(c.ctx, config, amount, amount, 1)
	compactOK(c.t, err)
	if created == chosen || created.Hash == chosen.Hash {
		c.t.Fatal("wallet must create an independent BTC output when no eligible target exists")
	}
	confirm := c.mineBTC(created.Hash.String())
	c.etBTCDepth()
	var block struct{ Height uint64 }
	regtestRPC(c.t, c.btc, "getblock", []any{confirm, 1}, false, &block)
	waitFunds(block.Height, created)
	evidence, mined := nativeMBTCBlock(c, seed.btc.Genesis, block.Height, confirm)
	if len(mined) != 2 || mined[1].TxHash() != created.Hash || uint64(created.Index) >= uint64(len(mined[1].TxOut)) ||
		mined[1].TxOut[created.Index].Value != amount {
		c.t.Fatal("generated target does not identify the actual confirmed self-payment")
	}
	newCoin := nativeTD3Coin{id: created, tx: mined[1], slot: 1,
		birth: indexapi.Frontier{Height: int64(evidence.Height), Hash: evidence.Hash}}
	c.reopenAppManager()
	locks, err := c.appManager.GetLockedUtxoList(address)
	compactOK(c.t, err)
	for _, point := range []string{chosen.String(), created.String()} {
		lock := locks[point]
		if lock == nil || lock.Owner == nil || lock.Owner.Origin != "xap-btc-return" {
			c.t.Fatalf("missing persistent D3 reservation for %s", point)
		}
	}
	ordinary, _, _, err := c.appManager.BuildBatchSendTx_btc(address, address, 330, 1, nil, 1, nil, false)
	compactOK(c.t, err)
	if len(ordinary.TxIn) == 0 {
		c.t.Fatal("ordinary send did not select any real BTC input")
	}
	for _, in := range ordinary.TxIn {
		if in.PreviousOutPoint == chosen || in.PreviousOutPoint == created {
			c.t.Fatal("ordinary BTC selection reused a reserved D3 target")
		}
	}
	in := x.fundNativeTToM(seed)
	m := x.createNativeM(in, seed.gas, convert, routeTReceiver, false)
	defer clear(m.opening.Seed[:])
	c.waitHeads()
	coins := []nativeTD3Coin{existing, newCoin}
	dep, got := x.exitRouteMBTCTo(proofs, ethSNMExitInput{
		receipt: ethSNMReceipt{tx: m.tx, block: m.block, view: m.view, keys: m.owner, opening: m.opening},
		parent:  m.child, owner: routeTReceiver,
		gas: snwire.OutPoint{Hash: m.block.txid, Index: 1}, gasOut: m.tx.TxOut[1],
	}, coins, account, func(v txcore.View, private, gas txcore.SemiPrevious, spend, next txcore.SemiOpening) (*snwire.NativeXAPFrame, []byte, error) {
		return c.appManager.XAPPrepareSemiBTCReturn(c.ctx, config, v, proofs.move, private, gas, chosen, created, spend, next)
	})
	defer clear(got.opening.Seed[:])
	x.checkSharedD3Refs(seed.btc.Genesis, dep, coins)
	child := x.plain(int(dep.height+1), dep.hash)
	view := m.view
	view.Height = dep.height
	keys := compactHDIn(c.t, account, view.Context.Universe)
	defer clear(keys.ViewSecret[:])
	unrelated, err := xapsdk.NewHostWallet(c.root, 31)
	compactOK(c.t, err)
	for _, side := range []*compactLive{c, x.coreIndex} {
		side.waitHeads()
		etD3Wait(side, etD3Head(side, 0), etD3Head(side, 2), child.height, child.hash, func(q indexapi.Query) bool {
			found := make(map[string]indexapi.BTCAddressEntry)
			var after *indexapi.BTCAddressCursor
			for {
				page, err := side.client.BTCAddress(side.ctx, q, side.chain(0), address, 1, after)
				compactOK(side.t, err)
				for _, entry := range page.Entries {
					if entry.Source.Chain == side.chain(1) && entry.Source.Block.Hash == dep.hash.String() {
						if _, exists := found[entry.Target]; exists {
							side.t.Fatal("address query returned a duplicate source at either prepared target")
						}
						found[entry.Target] = entry
					}
				}
				after = page.Next
				if after == nil {
					break
				}
			}
			hidden, privateOK := found[chosen.String()]
			visible, publicOK := found[created.String()]
			if !privateOK || !publicOK || !hidden.Spendable || !visible.Spendable {
				return false
			}
			want := [2]indexapi.BTCAddressEntry{hidden, visible}
			for i, entry := range want {
				source := envelope.OutPoint{Hash: envelope.TxID(dep.txid), Index: uint32(i)}
				if entry.Source.Source != source.String() || entry.Source.Output.Tier != got.previous[i].Output.Tier {
					side.t.Fatal("address query changed the actual source coordinate or tier")
				}
			}
			if len(hidden.Source.Output.PublicAssets) != 0 || visible.Recovery != nil ||
				!reflect.DeepEqual(visible.Source.Output.PublicAssets, got.previous[1].Output.PublicAssets) {
				side.t.Fatal("address query must expose the exact T GAS basket and keep M assets private")
			}
			opened, err := xapsdk.OpenBTCNativeM(view, hidden, side.network, keys.ViewSecret)
			compactOK(side.t, err)
			defer clear(opened.Seed[:])
			if !reflect.DeepEqual(opened.Assets, got.opening.Assets) {
				side.t.Fatal("the recipient could not recover the actual M basket from address query data")
			}
			other, err := side.client.BTCAddress(side.ctx, q, side.chain(0), unrelated.Address(), 1, nil)
			compactOK(side.t, err)
			if len(other.Entries) != 0 || other.Next != nil {
				side.t.Fatal("an unrelated address discovered an output bound to the prepared targets")
			}
			return true
		})
	}
	// The local reservation alone must not conceal an occupied on-chain target.
	compactOK(c.t, c.appManager.UnlockUtxoForOwner(address, chosen.String(), *locks[chosen.String()].Owner))
	owned, err := c.appManager.GetIndexerRPCClient().GetUtxosWithAddress(address)
	compactOK(c.t, err)
	minSats := existing.out().Value
	if coin := owned[chosen.String()]; coin == nil || coin.Value != minSats {
		c.t.Fatal("the bound BTC carrier must still be a live wallet outpoint")
	}
	for point, coin := range owned {
		if point != chosen.String() && coin != nil && coin.Value >= minSats {
			c.t.Fatalf("unexpected alternative target %s for occupied carrier check", point)
		}
	}
	if got, err := c.appManager.XAPPrepareBTCTarget(c.ctx, config, minSats, 0, 1); !errors.Is(err, indexapi.ErrNotFound) {
		c.t.Fatalf("wallet must skip the BTC carrier that already holds XAP: selected=%s err=%v", got, err)
	}
	c.t.Logf("BTC_TARGET_PASS existing=%s created=%s departure=%s address_recovery=true", chosen, created, dep.txid)
	return map[string]any{"existing": chosen.String(), "created": created.String(), "departure": dep.txid.String(), "address_recovery": true}
}

func (c *compactLive) fundTargetFees(address string) (btcwire.OutPoint, btcwire.OutPoint) {
	c.t.Helper()
	// The L1 regtest profile classifies the entire subsidy through height
	// 1000 as vintage. Use a later subsidy and take coins from its interior.
	const rewardHeight = 1001
	if c.tip(0) < rewardHeight+100 {
		c.t.Fatal("funding fixture needs the first mature non-vintage reward")
	}
	var rewardBlock string
	regtestRPC(c.t, c.btc, "getblockhash", []any{rewardHeight}, false, &rewardBlock)
	var reward struct{ Tx []string }
	regtestRPC(c.t, c.btc, "getblock", []any{rewardBlock, 1}, false, &reward)
	if len(reward.Tx) != 1 {
		c.t.Fatal("target fees require a block with only its coinbase")
	}
	prev, err := indexapi.ParseOutPoint(reward.Tx[0] + ":0")
	compactOK(c.t, err)
	feeLock, err := satwallet.GetPkScriptFromAddress(address)
	compactOK(c.t, err)
	changeLock, err := satwallet.GetPkScriptFromAddress(c.mining)
	compactOK(c.t, err)
	tx := btcwire.NewMsgTx(2)
	tx.AddTxIn(btcwire.NewTxIn(&prev, nil, nil))
	tx.AddTxOut(btcwire.NewTxOut(1_000, changeLock)) // includes the uncommon first sat
	tx.AddTxOut(btcwire.NewTxOut(30_000, feeLock))
	tx.AddTxOut(btcwire.NewTxOut(30_000, feeLock))
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	var unlocked bool
	regtestRPC(c.t, c.btc, "lockunspent", []any{true, []map[string]any{{"txid": prev.Hash.String(), "vout": prev.Index}}}, true, &unlocked)
	if !unlocked {
		c.t.Fatal("the owned Bitcoin wallet did not release the fee subsidy for its designated spend")
	}
	var funded struct{ Hex string }
	regtestRPC(c.t, c.btc, "fundrawtransaction", []any{hex.EncodeToString(raw.Bytes()), map[string]any{
		"add_inputs": false, "changePosition": 3,
	}}, true, &funded)
	var signed struct {
		Hex      string
		Complete bool
	}
	regtestRPC(c.t, c.btc, "signrawtransactionwithwallet", []any{funded.Hex}, true, &signed)
	if !signed.Complete {
		c.t.Fatal("plain fee inputs must be signed by the real coinbase wallet")
	}
	var host string
	regtestRPC(c.t, c.btc, "sendrawtransaction", []any{signed.Hex}, false, &host)
	c.mineBTC(host)
	hash, err := indexapi.ParseTxID(host)
	compactOK(c.t, err)
	return btcwire.OutPoint{Hash: hash, Index: 1}, btcwire.OutPoint{Hash: hash, Index: 2}
}

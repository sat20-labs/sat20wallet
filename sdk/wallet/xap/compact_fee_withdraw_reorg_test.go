//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"math/big"
	"os"
	"os/exec"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
)

func (x *ethSNStock) testWithdrawReorg(w ethSNClaim, hits []withdrawOccurrence,
	independent *compactLive, reopen func()) map[string]any {
	c := x.owner
	c.t.Helper()
	if len(hits) != 2 {
		c.t.Fatal("withdrawal recovery requires confirmed claims from both actual source chains")
	}
	oldHead := x.matureWithdrawSpend(w, hits[1].spend)
	c.waitHeads()
	c.requireStable(c.chain(1), hits[1].spend.height)
	next := make([]indexapi.Frontier, len(hits))
	for i, hit := range hits {
		c.t.Logf("XAP fees: replace actual source cutoff chain=%d height=%d", hit.chain, hit.cut.Height)
		next[i] = c.replaceWithdrawCut(hit.chain, hit.cut)
		c.waitHeads()
		c.requireStable(hit.chain, uint64(next[i].Height))
		for j, check := range hits {
			for _, block := range []ethSNBlock{check.claim, check.spend} {
				for _, node := range []*nativeMNode{x.boot, x.core} {
					var active string
					regtestRPC(c.t, node.endpoint, "getblockhash", []any{block.height}, false, &active)
					if active != block.hash.String() {
						c.t.Fatal("source replacement also detached the SatoshiNet original")
					}
				}
				_, _, raw := nativeMSNBlock(c.t, x.boot, int(block.height), block.hash.String())
				if !bytes.Equal(raw, block.raw) {
					c.t.Fatal("source replacement also changed the SatoshiNet original")
				}
				c.checkWithdrawAction(block.txid, j > i)
			}
		}
		x.checkRestoredClaim(c, hit, next[i])
	}
	reopen()
	c.waitHeads()
	independent.waitHeads()
	for i, hit := range hits {
		for _, index := range []*compactLive{c, independent} {
			index.checkWithdrawAction(hit.claim.txid, false)
			index.checkWithdrawAction(hit.spend.txid, false)
			x.checkRestoredClaim(index, hit, next[i])
		}
	}

	c.t.Log("XAP fees: detach the real SatoshiNet payout and spend blocks")
	parent := hits[0].claim.parent
	target := int(hits[0].claim.height) - 1
	first := hits[0].claim.hash
	invalidateOwnedNativeF(c.t, c.ctx, x.core, first, target)
	invalidateOwnedNativeF(c.t, c.ctx, x.boot, first, target)
	var bootStart, coreStart int64
	x.boot, bootStart = restartWithdrawNode(c, x.boot)
	x.core, coreStart = restartWithdrawNode(c, x.core)
	ethSNWaitPOS(c.t, c.ctx, x.boot, bootStart, x.snGenesis, target, parent.String(), 1, true)
	ethSNWaitPOS(c.t, c.ctx, x.core, coreStart, x.snGenesis, target, parent.String(), 1, false)
	if height, tip := x.tip(); height != target || tip != parent {
		c.t.Fatal("SatoshiNet rollback did not reach the exact withdrawal parent")
	}
	replacement := x.plain(target+1, parent)
	for replacement.height <= oldHead.height {
		replacement = x.plain(int(replacement.height)+1, replacement.hash)
	}
	c.waitHeads()
	independent.waitHeads()
	for _, node := range []*nativeMNode{x.boot, x.core} {
		for _, hit := range hits {
			ethSNCheckRAt(c, node, hit.fund.id.Hash, hit.fund.id.Index, true)
		}
	}
	for i, hit := range hits {
		for _, index := range []*compactLive{c, independent} {
			index.checkWithdrawAction(hit.claim.txid, false)
			index.checkWithdrawAction(hit.spend.txid, false)
			x.checkRestoredClaim(index, hit, next[i])
		}
	}
	funds := [2]nativeM2Fund{hits[0].fund, hits[1].fund}
	newWithdrawals, _ := x.withdrawAtCut(w, next[0], next[1], funds)
	return map[string]any{"btc_replacement_cutoff": next[0], "eth_replacement_cutoff": next[1],
		"satoshinet_common_parent": parent.String(), "satoshinet_common_height": target,
		"satoshinet_replacement_head": replacement.hash.String(), "replacement_withdrawals": newWithdrawals}
}

// Use a normal native transfer to advance maturity. The node makes native
// undo durable before the legacy asset indexer exits at the reorg boundary.
func (x *ethSNStock) matureWithdrawSpend(w ethSNClaim, spend ethSNBlock) ethSNBlock {
	c := x.owner
	c.t.Helper()
	_, block, _ := nativeMSNBlock(c.t, x.boot, int(spend.height), spend.hash.String())
	previous := block.Transactions[spend.index].TxOut[0]
	q := c.etQuery()
	fact := etD3GasView(c, q, c.chain(1), w.seed.gas, 2).NativeDeployments["gas"]
	gas := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: fact.HostTxID},
		Precision:  uint8(previous.Assets[0].Amount.Precision),
	}
	height := spend.height + 1
	fee := c.withdrawFee(height, 1, gas.Precision)
	out := withdrawGasOut(previous, new(big.Int).Sub(previous.Assets[0].Amount.Value, fee))
	id := snwire.OutPoint{Hash: spend.txid}
	prev := withdrawPrev(id, previous, gas)
	ctx := snwire.NativeXAPContext{Universe: w.seed.old.universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeTransfer(ctx, height, []*snwire.TxIn{snwire.NewTxIn(&id, nil, nil)},
		[]*snwire.TxOut{out}, prev, &gas, fee, new(big.Int), 0, limit)
	compactOK(c.t, err)
	signer, err := xapsdk.NewHostWallet(c.root, 5)
	compactOK(c.t, err)
	mined, _ := x.mineFeeAction(signer, ctx, base, prev, limit)
	return mined
}

func (x *ethSNStock) checkRestoredClaim(c *compactLive, hit withdrawOccurrence, newCut indexapi.Frontier) {
	c.t.Helper()
	c.boundaryWait(func() bool {
		q := c.etQuery()
		next, err := c.client.FeeClaim(c.ctx, indexapi.FeeClaimRequest{Query: q, Chain: hit.chain, Height: uint64(newCut.Height)})
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if next.Hash != newCut.Hash || next.Amount != hit.paid {
			c.t.Fatalf("withdrawal fee pool did not reconcile at the replacement cutoff: chain=%d got=%+v want=%+v amount=%s",
				hit.chain, next, newCut, hit.paid)
		}
		return true
	})
}

func restartWithdrawNode(c *compactLive, old *nativeMNode) (*nativeMNode, int64) {
	c.t.Helper()
	info, err := os.Stat(old.logPath)
	compactOK(c.t, err)
	log, err := os.OpenFile(old.logPath, os.O_APPEND|os.O_WRONLY, 0600)
	compactOK(c.t, err)
	defer log.Close()
	cmd := exec.Command(old.cmd.Path, old.cmd.Args[1:]...)
	cmd.Dir, cmd.Env = old.cmd.Dir, old.cmd.Env
	cmd.Stdout, cmd.Stderr = log, log
	compactOK(c.t, cmd.Start())
	n := &nativeMNode{endpoint: old.endpoint, logPath: old.logPath, cmd: cmd, done: make(chan struct{})}
	go func() {
		n.err = cmd.Wait()
		close(n.done)
	}()
	return n, info.Size()
}

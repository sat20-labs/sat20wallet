//go:build darwin && xapnative

package xap_test

import (
	"crypto/sha256"
	"errors"
	"math/big"

	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type withdrawOccurrence struct {
	chain uint32
	cut   indexapi.Frontier
	fund  nativeM2Fund
	claim ethSNBlock
	spend ethSNBlock
	paid  string
}

func (x *ethSNStock) testFeeWithdraw(w ethSNClaim, btcPaid, ethPaid uint64) ([]map[string]any, []withdrawOccurrence) {
	c := x.owner
	c.t.Helper()
	c.t.Log("XAP fees: preparing independently matured BTC and ETH cutoffs")
	c.mineBTC()
	btc := etD3Head(c, 0)
	btcDepth, err := asset.MintDepth(c.chain(0))
	compactOK(c.t, err)
	c.reorgEmptyBTC(uint64(btc.Height) + btcDepth)
	who := etD3Actor(c, 5).addr
	eth := c.advanceWithdrawETH(who, uint64(etD3Head(c, 2).Height)+1)
	ethDepth, err := asset.MintDepth(c.chain(2))
	compactOK(c.t, err)
	c.advanceWithdrawETH(who, uint64(eth.Height)+ethDepth)
	c.waitHeads()
	c.requireStable(c.chain(0), uint64(btc.Height))
	c.requireStable(c.chain(2), uint64(eth.Height))
	x.checkFeeCutIncludesBlock(c.chain(0), btcPaid)
	x.checkFeeCutIncludesBlock(c.chain(2), ethPaid)
	return x.withdrawAtCut(w, btc, eth, x.splitWithdrawFund(w))
}

func (x *ethSNStock) checkFeeCutIncludesBlock(chain uint32, height uint64) {
	c := x.owner
	c.t.Helper()
	q := c.etQuery()
	single, err := c.client.FeeRange(c.ctx, indexapi.FeeRangeRequest{Query: q, Chain: chain, From: height, To: height})
	compactOK(c.t, err)
	if single.Mature == "0" || single.Immature != "0" {
		c.t.Fatalf("withdrawal inclusion check needs a real mature fee at chain=%d height=%d", chain, height)
	}
	p, err := c.client.FeeClaim(c.ctx, indexapi.FeeClaimRequest{Query: q, Chain: chain, Height: height})
	compactOK(c.t, err)
	want, err := p.Payout()
	compactOK(c.t, err)
	x.checkClaimFees(q, chain, height, want)
}

func (x *ethSNStock) splitWithdrawFund(w ethSNClaim) [2]nativeM2Fund {
	c := x.owner
	c.t.Helper()
	q := c.etQuery()
	parent, ok := q.ExpectedView.Tip(c.chain(1))
	if !ok {
		c.t.Fatal("withdrawal funding must bind to the exact SatoshiNet parent")
	}
	fact := etD3GasView(c, q, c.chain(1), w.seed.gas, 2).NativeDeployments["gas"]
	inputOut := ethSNCheckRBlock(c, w)[0]
	gas := snscript.NativeXAPRegisteredAsset{
		Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: fact.HostTxID},
		Precision:  uint8(inputOut.Assets[0].Amount.Precision),
	}
	height := uint64(parent.Height) + 1
	fee := c.withdrawFee(height, 2, gas.Precision)
	remaining := new(big.Int).Sub(inputOut.Assets[0].Amount.Value, fee)
	left := new(big.Int).Rsh(remaining, 1)
	right := new(big.Int).Sub(remaining, left)
	outs := []*snwire.TxOut{withdrawGasOut(inputOut, left), withdrawGasOut(inputOut, right)}
	prevID := snwire.OutPoint{Hash: w.r}
	prev := withdrawPrev(prevID, inputOut, gas)
	ctx := snwire.NativeXAPContext{Universe: w.seed.old.universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	base, err := xapsdk.PrepareNativeTransfer(ctx, height, []*snwire.TxIn{snwire.NewTxIn(&prevID, nil, nil)},
		outs, prev, &gas, fee, new(big.Int), 0, limit)
	compactOK(c.t, err)
	signer, err := xapsdk.NewHostWallet(c.root, 5)
	compactOK(c.t, err)
	_, id := x.mineFeeAction(signer, ctx, base, prev, limit)
	c.waitHeads()
	return [2]nativeM2Fund{
		{id: snwire.OutPoint{Hash: id}, out: outs[0]},
		{id: snwire.OutPoint{Hash: id, Index: 1}, out: outs[1]},
	}
}

func (x *ethSNStock) withdrawAtCut(w ethSNClaim, btc, eth indexapi.Frontier, funds [2]nativeM2Fund) ([]map[string]any, []withdrawOccurrence) {
	c := x.owner
	c.t.Helper()
	issued := c.withdrawGasIssued()
	signer, err := xapsdk.NewHostWallet(c.root, 5)
	compactOK(c.t, err)
	ctx := snwire.NativeXAPContext{Universe: w.seed.old.universe, ExecChain: [2]byte{1, 2}}
	limit := min(c.network.Budget.Bytes, indexapi.MaxSignedTransactionBytes)
	var report []map[string]any
	var seen []withdrawOccurrence
	for i, src := range []struct {
		chain uint32
		cut   indexapi.Frontier
	}{{c.chain(0), btc}, {c.chain(2), eth}} {
		fund := funds[i]
		fundOut := fund.out
		owner := sha256.Sum256(fundOut.PkScript)
		var p indexapi.FeeClaim
		q := c.etQuery()
		c.boundaryWait(func() bool {
			q = c.etQuery()
			var err error
			p, err = c.client.FeeClaim(c.ctx, indexapi.FeeClaimRequest{Query: q, Chain: src.chain, Height: uint64(src.cut.Height)})
			if routeTRetry(err) {
				return false
			}
			compactOK(c.t, err)
			return true
		})
		pay, err := p.Payout()
		compactOK(c.t, err)
		if p.Hash != src.cut.Hash || p.Owner != indexapi.Hex(owner) {
			c.t.Fatal("withdrawal quote changed the pinned source cutoff or authenticated pool owner")
		}
		x.checkClaimFees(q, src.chain, uint64(src.cut.Height), pay)
		parent, _ := q.ExpectedView.Tip(c.chain(1))
		fact := etD3GasView(c, q, c.chain(1), w.seed.gas, 2).NativeDeployments["gas"]
		gas := snscript.NativeXAPRegisteredAsset{
			Deployment: snscript.NativeXAPDeployment{Chain: [2]byte{0, 2}, HostTxID: fact.HostTxID},
			Precision:  uint8(fundOut.Assets[0].Amount.Precision),
		}
		fee := c.withdrawFee(uint64(parent.Height)+1, 2, gas.Precision)
		change := new(big.Int).Sub(fundOut.Assets[0].Amount.Value, fee)
		if change.Sign() <= 0 {
			c.t.Fatal("withdrawal test requires positive actual GAS change")
		}
		payoutOut, changeOut := withdrawGasOut(fundOut, pay), withdrawGasOut(fundOut, change)
		input := []*snwire.TxIn{snwire.NewTxIn(&fund.id, nil, nil)}
		prev := withdrawPrev(fund.id, fundOut, gas)
		hash, err := indexapi.ParseID(p.Hash)
		compactOK(c.t, err)
		c.t.Logf("XAP fees: draft source=%d cutoff=%d payout=%s fee=%s change=%s", p.Chain, p.Height, pay, fee, change)
		base, err := xapsdk.PrepareNativeWithdraw(ctx, uint64(parent.Height)+1, input,
			[]*snwire.TxOut{payoutOut, changeOut}, prev, &gas,
			xwire.Withdraw{Chain: p.Chain, Height: p.Height, Hash: hash, Fee: fee}, owner, pay, limit)
		compactOK(c.t, err)
		claim, id := x.mineFeeAction(signer, ctx, base, prev, limit)
		_, mined, _ := nativeMSNBlock(c.t, x.boot, int(claim.height), claim.hash.String())
		c.checkNativeFeePayout(mined, int32(claim.height), 0, fee)
		c.waitHeads()
		c.boundaryWait(func() bool {
			_, err := c.client.FeeClaim(c.ctx, indexapi.FeeClaimRequest{Query: c.etQuery(), Chain: p.Chain, Height: p.Height})
			if routeTRetry(err) {
				return false
			}
			if !errors.Is(err, indexapi.ErrNotFound) {
				c.t.Fatalf("same source cutoff remained claimable: %v", err)
			}
			return true
		})
		claimID := snwire.OutPoint{Hash: id}
		spendHeight := claim.height + 1
		spendFee := c.withdrawFee(spendHeight, 1, gas.Precision)
		spendOut := withdrawGasOut(payoutOut, new(big.Int).Sub(pay, spendFee))
		spendPrev := withdrawPrev(claimID, payoutOut, gas)
		move, err := xapsdk.PrepareNativeTransfer(ctx, spendHeight,
			[]*snwire.TxIn{snwire.NewTxIn(&claimID, nil, nil)}, []*snwire.TxOut{spendOut},
			spendPrev, &gas, spendFee, new(big.Int), 0, limit)
		compactOK(c.t, err)
		spend, moved := x.mineFeeAction(signer, ctx, move, spendPrev, limit)
		c.waitHeads()
		c.checkWithdrawAction(moved, true)
		c.boundaryWait(func() bool {
			q := c.etQuery()
			res, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: c.chain(1), IDs: []string{claimID.String()}})
			if routeTRetry(err) {
				return false
			}
			compactOK(c.t, err)
			if len(res.Items) != 1 || !res.Items[0].Spent {
				c.t.Fatal("real SatoshiNet successor did not consume the actual withdrawal output")
			}
			return true
		})
		seen = append(seen, withdrawOccurrence{src.chain, src.cut, fund, claim, spend, pay.String()})
		report = append(report, map[string]any{
			"source_chain": src.chain, "source_cutoff": src.cut, "amount": pay.String(), "network_gas_fee": fee.String(),
			"withdraw": id.String(), "withdraw_height": claim.height, "respend": moved.String(), "respend_height": spend.height,
		})
		c.t.Logf("XAP fees: source=%d cutoff=%d payout=%s withdrawal=%s respend=%s", src.chain, src.cut.Height, pay, id, moved)
	}
	if got := c.withdrawGasIssued(); got != issued {
		c.t.Fatalf("fee withdrawal changed GAS issued: %s -> %s", issued, got)
	}
	return report, seen
}

func (c *compactLive) withdrawGasIssued() string {
	c.t.Helper()
	var issued string
	c.boundaryWait(func() bool {
		q := c.etQuery()
		res, err := c.client.Assets(c.ctx, indexapi.IDsRequest{Query: q, IDs: []string{indexapi.Hex(c.network.Policy.AssetKey())}})
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if len(res.Items) != 1 || res.Items[0].Asset == nil || res.Items[0].Asset.Issued == "" {
			c.t.Fatal("the fixed GAS asset has no issued amount")
		}
		issued = res.Items[0].Asset.Issued
		return true
	})
	return issued
}

func (c *compactLive) checkWithdrawAction(id snhash.Hash, current bool) {
	c.t.Helper()
	c.boundaryWait(func() bool {
		_, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: c.etQuery(), TxID: id.String()})
		if routeTRetry(err) {
			return false
		}
		if current {
			compactOK(c.t, err)
		} else if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("orphaned withdrawal or descendant still has an effective origin: %s %v", id, err)
		}
		return true
	})
}

func (x *ethSNStock) checkClaimFees(q indexapi.Query, chain uint32, cut uint64, want *big.Int) {
	c := x.owner
	c.t.Helper()
	var total big.Int
	for start := uint64(0); start <= cut; {
		end := min(start+indexapi.MaxItems-1, cut)
		rangeFees, err := c.client.FeeRange(c.ctx, indexapi.FeeRangeRequest{Query: q, Chain: chain, From: start, To: end})
		compactOK(c.t, err)
		sum, ok := new(big.Int).SetString(rangeFees.Total, 10)
		if !ok || rangeFees.Immature != "0" {
			c.t.Fatal("pool cutoff did not cover only actual mature fees")
		}
		total.Add(&total, sum)
		start = end + 1
	}
	if total.Cmp(want) != 0 {
		c.t.Fatalf("withdrawal quote %s differs from actual block fees %s", want, &total)
	}
}

func (c *compactLive) withdrawFee(height uint64, outputs int, precision uint8) *big.Int {
	c.t.Helper()
	rates, err := amount.FeeRatesAt(c.chain(1), height)
	compactOK(c.t, err)
	quote := rates.NewFee()
	compactOK(c.t, quote.Add(amount.FeeTransparent, true))
	for range outputs {
		compactOK(c.t, quote.Add(amount.FeeTransparent, false))
	}
	fee, err := quote.Quote(precision, 0, new(big.Int))
	compactOK(c.t, err)
	return fee
}

func withdrawGasOut(previous *snwire.TxOut, units *big.Int) *snwire.TxOut {
	assets := previous.Assets.Clone()
	assets[0].Amount.Value = units
	return snwire.NewTxOut(0, assets, previous.PkScript)
}

func withdrawPrev(id snwire.OutPoint, out *snwire.TxOut, gas snscript.NativeXAPRegisteredAsset) map[snwire.OutPoint]snscript.NativeXAPPrevout {
	return map[snwire.OutPoint]snscript.NativeXAPPrevout{
		id: {Output: out, Assets: map[snwire.AssetName]snscript.NativeXAPRegisteredAsset{out.Assets[0].Name: gas}},
	}
}

func (x *ethSNStock) mineFeeAction(signer *xapsdk.HostWallet, ctx snwire.NativeXAPContext, base *snwire.NativeXAPFrame,
	prev map[snwire.OutPoint]snscript.NativeXAPPrevout, limit int) (ethSNBlock, snhash.Hash) {
	c := x.owner
	c.t.Helper()
	full, err := signer.SignNativeXAPTransparent(base, ctx, prev, snscript.SigHashDefault, limit)
	if err != nil {
		c.t.Fatalf("sign native fee action %s: %v", base.TxID(), err)
	}
	msg, _, err := snwire.ParseNativeXAPTransparentFull(full.FullBytes(), ctx, snwire.TxVersion, limit)
	if err != nil {
		c.t.Fatalf("decode signed native fee action %s: %v", full.TxID(), err)
	}
	height, parent := x.tip()
	result, err := c.client.BroadcastRaw(c.ctx, c.chain(1), full.FullBytes(), full.TxID().String())
	if err != nil {
		c.t.Fatalf("broadcast native fee action %s: %v", full.TxID(), err)
	}
	if result.Result != "submitted" || result.HostTxID != full.TxID().String() {
		c.t.Fatalf("ordinary wallet broadcast returned an unexpected result: %+v", result)
	}
	return x.mine(msg, height, parent), full.TxID()
}

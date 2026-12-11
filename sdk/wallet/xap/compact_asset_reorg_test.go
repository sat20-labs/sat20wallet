//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"slices"

	btcwire "github.com/btcsuite/btcd/wire"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (r assetRoute) reorgBTC(c *compactLive, seed ethSNSeed, reopen func()) (assetRoute, map[string]any) {
	c.t.Helper()
	btc := c.chain(0)
	h := r.btcExport
	host := h.tx.TxHash().String()
	witness := h.tx.WitnessHash().String()
	c.requireStable(btc, h.block.Height)
	receipt := c.etRegistration(host)
	if receipt.Registration == nil || receipt.Registration.RegistrationTxID != r.btcRegistration.txid.String() ||
		receipt.Registration.ConfirmationBlockHash != r.btcChild.hash.String() || receipt.Registration.OriginWTxID != witness ||
		receipt.Registration.XAPTxID != h.p.String() || receipt.Registration.XAPVout != h.out.Index {
		c.t.Fatal("stable BTC fork must leave an actual canonical SatoshiNet registration")
	}
	checkReceipt := func() {
		current := c.etRegistration(host)
		if current.Registration == nil || *current.Registration != *receipt.Registration || current.TipHash != receipt.TipHash {
			c.t.Fatal("the BTC fork changed the original SatoshiNet registration or its child")
		}
	}
	raw := c.etRawBitcoin(host)
	var signed bytes.Buffer
	compactOK(c.t, h.tx.Serialize(&signed))
	if !bytes.Equal(raw, signed.Bytes()) {
		c.t.Fatal("the archived BTC source differs from the original witnessed transaction")
	}
	checkReceipt()
	oldHash := h.block.Hash
	oldTip, replaced := c.replaceBTCSource(h.block, host, raw, func() {
		c.boundaryWait(func() bool {
			_, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: h.out.String(), RequireBTCImport: true})
			_, inputErr := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{SUTXOID: h.in.String()})
			return errors.Is(err, indexapi.ErrNotReady) && errors.Is(inputErr, indexapi.ErrNotReady)
		})
	})
	checkReceipt()
	missing := r.checkBTCHold(c, replaced, false)
	// Measure native mempool custody independently of XAP input selection.
	var chainOnly, includingPool any
	prev := []any{h.in.Hash.String(), h.in.Index, false}
	regtestRPC(c.t, c.btc, "gettxout", prev, false, &chainOnly)
	prev[2] = true
	regtestRPC(c.t, c.btc, "gettxout", prev, false, &includingPool)
	poolHolds := chainOnly != nil && includingPool == nil
	if !poolHolds {
		c.t.Error("the pending original did not retain exclusive BTC custody of its exact input")
	}
	c.requireBTCPoolRaw(host, raw)
	selection := r.checkBTCSelection(c, seed, missing)
	c.requireStable(btc, h.block.Height)
	c.requireStable(c.chain(1), r.btcRegistration.height)
	reopen()
	checkReceipt()
	reopenedSelection := r.checkBTCSelection(c, seed, missing)
	if reopenedSelection["epoch"] == selection["epoch"] {
		c.t.Fatal("pending input check did not reopen the held ledger")
	}
	var oldBlock string
	oldBlockRetained := regtestRPCOutcome(c.t, c.btc, "getblock", []any{oldHash, 0}, false, &oldBlock) == nil && oldBlock != ""
	c.requireBTCPoolRaw(host, raw)
	newBlock := c.remineBTCSource(seed.btc.Genesis, host, witness, raw, oldTip)
	height := newBlock.Height
	for range compactETBTCDepth - 1 {
		c.mineBTC()
	}
	frozen := r.checkBTCHold(c, replaced, true)
	if frozen.Height != int64(height+compactETBTCDepth-1) {
		c.t.Fatal("the replacement BTC source was not tested at its actual H+5")
	}
	c.mineBTC()
	if c.tip(0) != height+compactETBTCDepth {
		c.t.Fatal("the replacement BTC source did not reach its own exact H+6")
	}
	checkReceipt()
	r.btcExport.block = newBlock
	r.btcExport.slot = 1
	return r, map[string]any{"host": host, "witness": witness, "xap": h.p.String(), "input": h.in.String(), "output": h.out.String(),
		"orphaned_block": h.block, "replacement_at_old_height": replaced, "pending_btc_tip": missing, "new_h_plus_5": frozen,
		"btc_native_pool_holds_input": poolHolds, "xap_pending_input_selection": selection,
		"pending_same_database_reopen": reopenedSelection, "btc_old_block_retained": oldBlockRetained,
		"new_h_plus_6": etD3Head(c, 0), "new_source": r.btcExport.report(), "unchanged_registration": receipt.Registration,
		"ethereum_host": r.finalETH.host, "ethereum_block": r.finalETH.block, "ethereum_fee": r.finalETH.fee.String()}
}

func (c *compactLive) requireBTCPoolRaw(host string, raw []byte) {
	c.t.Helper()
	var pool []string
	regtestRPC(c.t, c.btc, "getrawmempool", []any{false}, false, &pool)
	if !slices.Contains(pool, host) || !bytes.Equal(c.etRawBitcoin(host), raw) {
		c.t.Fatal("the exact same BTC source is missing from the real host mempool", host)
	}
}

func (c *compactLive) replaceBTCSource(block indexapi.TransactionBlock, host string, raw []byte, checkWithdrawn func()) (indexapi.Frontier, string) {
	c.t.Helper()
	oldTip := etD3Head(c, 0)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{block.Hash}, false, &ignored)
	if c.tip(0) != block.Height-1 {
		c.t.Fatal("the exact original BTC production block was not detached")
	}
	c.requireBTCPoolRaw(host, raw)
	checkWithdrawn()
	c.reorgEmptyBTC(uint64(oldTip.Height) + 1)
	var replaced string
	regtestRPC(c.t, c.btc, "getblockhash", []any{block.Height}, false, &replaced)
	if replaced == block.Hash {
		c.t.Fatal("the replacement BTC branch still contains the original block")
	}
	return oldTip, replaced
}

func (c *compactLive) remineBTCSource(genesis, host, witness string, raw []byte, oldTip indexapi.Frontier) indexapi.TransactionBlock {
	c.t.Helper()
	hash := c.mineBTC(host)
	height := c.tip(0)
	_, txs := nativeMBTCBlock(c, genesis, height, hash)
	if int64(height) <= oldTip.Height || len(txs) != 2 || txs[1].TxHash().String() != host ||
		txs[1].WitnessHash().String() != witness || !bytes.Equal(c.etRawBitcoin(host), raw) {
		c.t.Fatal("the new BTC branch did not include the identical witnessed source in its actual new slot")
	}
	return indexapi.TransactionBlock{Height: height, Hash: hash}
}

func (r assetRoute) checkBTCSelection(c *compactLive, seed ethSNSeed, cut indexapi.Frontier) map[string]any {
	c.t.Helper()
	local := r.btcBranches[1].local
	if local.out != r.btcExport.in {
		c.t.Fatal("the competing wallet candidate must use the exact registered input")
	}
	btc, eth := c.chain(0), c.chain(2)
	wallet, err := xapsdk.NewHostWallet(c.root, 6)
	compactOK(c.t, err)
	receiver := etD3Actor(c, 4)
	if receiver.addr == r.finalETH.from {
		c.t.Fatal("the competing wallet candidate must have a different recipient")
	}
	lock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(receiver.addr))
	compactOK(c.t, err)
	var previous bytes.Buffer
	compactOK(c.t, local.tx.Serialize(&previous))
	funding := xapsdk.BitcoinFeeInput{PreviousTransaction: previous.Bytes(), OutputIndex: local.out.Index}
	var result map[string]any
	etD3Wait(c, cut, etD3Head(c, 2), r.btcChild.height, r.btcChild.hash, func(q indexapi.Query) bool {
		spent, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: []string{local.out.String()}})
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		if len(spent.Items) != 1 || spent.Items[0].ID != local.out.String() || !spent.View.Equal(*q.ExpectedView) {
			c.t.Fatal("the XAP spend query did not observe the same BTC input at the replacement cut")
		}
		p, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: local.out.String()})
		if errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		compactOK(c.t, err)
		v, err := etD3GasViewAt(c, q, btc, seed.gas, c.network.Policy.Precision())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		base := btcwire.NewMsgTx(2)
		base.AddTxIn(btcwire.NewTxIn(&local.out, nil, nil))
		native := local.tx.TxOut[local.out.Index]
		base.AddTxOut(btcwire.NewTxOut(native.Value-compactETFeeSat, native.PkScript))
		body := routeTBTCBody(c, v, local.out, base.TxIn[0].Sequence, eth, lock, local.basket)
		signed, source, err := c.client.SignBitcoinAssetExport(c.ctx, q, c.network, wallet, base, body, []uint64{0},
			[]xapsdk.BitcoinFeeInput{funding}, seed.gas, compactETFeeSat)
		if errors.Is(err, indexapi.ErrChanged) {
			return false
		}
		protected := errors.Is(err, xapsdk.ErrPersonalSpent) || errors.Is(err, xapsdk.ErrPersonalImmature) || errors.Is(err, indexapi.ErrNotReady)
		result = map[string]any{"ready": true, "epoch": q.ExpectedView.ReplayEpoch, "input": local.out.String(),
			"publication_current": p.Current, "spent": spent.Items[0].Spent, "stable_spent": spent.Items[0].StableSpent,
			"registration_pending":        spent.Items[0].RegistrationPending,
			"signing_preparation_blocked": protected}
		if err == nil {
			if signed == nil || signed.TxHash() == r.btcExport.tx.TxHash() || !slices.Equal(source.Inputs, []envelope.OutPoint{local.out}) {
				c.t.Fatal("wallet returned an unrelated competing transaction")
			}
			result["candidate_host"] = signed.TxHash().String()
		} else {
			result["preparation_error"] = err.Error()
		}
		if !p.Current || !spent.Items[0].RegistrationPending || spent.Items[0].Spent || spent.Items[0].StableSpent || !protected {
			c.t.Errorf("XAP wallet failed to protect the exact pending registration input: %+v", result)
		}
		return true
	})
	c.t.Logf("XAP pending BTC input selection: %+v", result)
	return result
}

func (r assetRoute) checkBTCHold(c *compactLive, replaced string, reminted bool) indexapi.Frontier {
	return c.checkBTCSourceHold(r.btcExport.block, r.btcExport.out, r.btcChild, r.finalETH.host, r.finalETH.block, replaced, reminted)
}

func (c *compactLive) checkBTCSourceHold(origin indexapi.TransactionBlock, output envelope.OutPoint,
	child ethSNBlock, ethHost string, ethBlock indexapi.TransactionBlock, replaced string, reminted bool) indexapi.Frontier {
	c.t.Helper()
	btc, eth := c.chain(0), c.chain(2)
	cut := etD3Head(c, 0)
	etD3Wait(c, cut, etD3Head(c, 2), child.height, child.hash, func(q indexapi.Query) bool {
		_, err := c.client.CompactBlock(c.ctx, indexapi.ScanRequest{Query: q, Chain: btc, Height: origin.Height,
			BlockHash: origin.Hash, Limit: 1})
		if errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		if !errors.Is(err, indexapi.ErrChanged) {
			c.t.Fatal("the old BTC block remains queryable after stable replacement", err)
		}
		page, ok := nativeTD3Page(c, q, btc, origin.Height, replaced)
		if !ok {
			return false
		}
		if len(page.Actions) != 0 || page.TotalFee != "0" || page.Fee != nil {
			c.t.Fatal("the replacement at the old BTC height retained orphan fees or effects")
		}
		_, err = c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: output.String(), RequireBTCImport: true})
		// The publication view can still be recovering while the replacement
		// block is already visible. Wait for absence to be established.
		if errors.Is(err, indexapi.ErrChanged) || !reminted && errors.Is(err, indexapi.ErrNotReady) {
			return false
		}
		if (!reminted && !errors.Is(err, indexapi.ErrNotFound)) || (reminted && !errors.Is(err, indexapi.ErrNotReady)) {
			c.t.Error("BTC export became consumable without a current mature source", err)
		}
		status, err := c.client.TransactionStatus(c.ctx, eth, ethHost)
		if routeTRetry(err) || err == nil && (status.View == nil || !status.View.Equal(*q.ExpectedView) || status.XAPState == "awaiting_index") {
			return false
		}
		compactOK(c.t, err)
		if status.HostState != "mined" || status.Block == nil || *status.Block != ethBlock || status.XAPState != "pending" {
			c.t.Error("the unchanged real Ethereum host failed to freeze its effect while the BTC source was unavailable", status.HostState, status.XAPState)
		}
		page, ok = nativeTD3Page(c, q, eth, ethBlock.Height, ethBlock.Hash)
		if ok && (len(page.Actions) != 0 || page.TotalFee != "0" || page.Fee != nil) {
			c.t.Error("the frozen Ethereum successor still generated an action or protocol fee")
		}
		return ok
	})
	return cut
}

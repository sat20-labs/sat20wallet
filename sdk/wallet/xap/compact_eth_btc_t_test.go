//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcutil"
	btcparams "github.com/btcsuite/btcd/chaincfg"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snjson "github.com/sat20-labs/satoshinet/btcjson"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Sign and mine a plain BTC funding transaction with the intended receiver
// at vout 2, independent of the position in the signed ETH outputs.
func (c *compactLive) fundETHBTCTarget(genesis string, target uint32) nativeTD3Coin {
	c.t.Helper()
	outputs := make([]map[string]float64, 0, 3)
	var targetScript []byte
	for _, sub := range []uint32{7, 8, target} {
		lock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(sub))
		compactOK(c.t, err)
		addr, err := btcutil.NewAddressTaproot(lock[2:], &btcparams.RegressionNetParams)
		compactOK(c.t, err)
		outputs = append(outputs, map[string]float64{addr.EncodeAddress(): 0.020})
		targetScript = lock
	}
	var raw string
	regtestRPC(c.t, c.btc, "createrawtransaction", []any{[]any{}, outputs}, true, &raw)
	var funded struct{ Hex string }
	regtestRPC(c.t, c.btc, "fundrawtransaction", []any{raw, map[string]any{"changePosition": 3}}, true, &funded)
	var signed struct {
		Hex      string
		Complete bool
	}
	regtestRPC(c.t, c.btc, "signrawtransactionwithwallet", []any{funded.Hex}, true, &signed)
	if !signed.Complete {
		c.t.Fatal("actual Bitcoin target funding signature is incomplete")
	}
	var id string
	regtestRPC(c.t, c.btc, "sendrawtransaction", []any{signed.Hex}, false, &id)
	hash := c.mineBTC(id)
	c.waitHeads()
	evidence, txs := nativeMBTCBlock(c, genesis, c.tip(0), hash)
	if len(txs) != 2 || txs[1].TxHash().String() != id || len(txs[1].TxOut) < 3 ||
		bytes.Equal(txs[1].TxOut[0].PkScript, targetScript) || !bytes.Equal(txs[1].TxOut[2].PkScript, targetScript) {
		c.t.Fatal("Bitcoin funding did not mine distinct vout 0 and recipient vout 2")
	}
	return nativeTD3Coin{id: envelope.OutPoint{Hash: txs[1].TxHash(), Index: 2},
		birth: indexapi.Frontier{Height: int64(evidence.Height), Hash: evidence.Hash}, slot: 1, tx: txs[1]}
}

func (x *ethSNStock) runETHMixedT(seed ethSNSeed, independent *compactLive,
	startCold func(*compactLive, bool), replayD3 func(*compactLive)) map[string]any {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	// Establish the mixed payer's basket through its own intact source
	// history. The preceding BTC reorg fixture has a different original.
	fundingHeight, fundingTip := x.tip()
	issued, fundingChild, received := x.receiveTickerT(seed, ethSNBlock{height: uint64(fundingHeight), hash: fundingTip}, seed.mixedGas, "mixedt")
	_, _, incoming := x.sendRouteETH(seed, issued.deploy, fundingChild, snwire.OutPoint{Hash: issued.reg.txid}, received, routeTReceiver)
	coin := c.fundETHBTCTarget(seed.btc.Genesis, nativeTD3Sub)
	btcDepth, err := asset.MintDepth(btc)
	compactOK(c.t, err)
	c.reorgEmptyBTC(uint64(coin.birth.Height) + btcDepth)
	c.waitHeads()
	c.requireStable(btc, uint64(coin.birth.Height))
	const snOwner, ethOwner = 8, 17
	sender := etD3Actor(c, ethOwner)
	handoff := c.postETLocalT("eth_mixed_fee_isolation", etD3Actor(c, 4), sender.addr,
		[]etLocalTNote{incoming.out}, seed.gas, 15)
	for _, side := range []*compactLive{c, x.coreIndex, independent} {
		side.readETLocalT(handoff, seed.gas)
	}
	// Geth may automatically reinsert orphaned transactions. Fund the
	// source's native gas in a withdrawal that can never enter its txpool.
	fundingParent := c.fundMixedETHPayer(sender.addr)
	c.waitHeads()
	q := c.etQuery()
	view := etD3GasView(c, q, eth, seed.gas, c.network.Policy.Precision())
	prev := handoff.out
	if prev.owner != sender.addr || len(prev.basket) != 2 || prev.basket[0].Ticker != "gas" {
		c.t.Fatal("ETH mixed departure requires the received asset and the actual owner's GAS")
	}
	ids := []envelope.OutPoint{prev.id}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, eth, view.Height, ids, etLocalTFeeInputs{
		prev.id: {Tier: txcore.TierTransparent, SpendChain: eth, Entries: 2},
	}, []txcore.TieredFeeRecord{
		{Tier: txcore.TierTransparent, SpendChain: eth, Entries: 2},
		{Tier: txcore.TierTransparent, SpendChain: btc, Entries: 2},
		{Tier: txcore.TierTransparent, SpendChain: sn, Entries: 2},
	}, new(big.Int))
	compactOK(c.t, err)
	ethLock, err := txcore.EncodeEthereumEOACondition(eth, [20]byte(sender.addr))
	compactOK(c.t, err)
	snLock, err := satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(snOwner))
	compactOK(c.t, err)
	change, snBasket, btcBasket := slices.Clone(prev.basket), slices.Clone(prev.basket), slices.Clone(prev.basket)
	change[0].Amount, change[1].Amount = c.etFixtureGas(100), big.NewInt(15)
	snBasket[0].Amount, snBasket[1].Amount = c.etFixtureGas(1000), big.NewInt(25)
	btcBasket[0].Amount = new(big.Int).Sub(prev.basket[0].Amount, fee)
	btcBasket[0].Amount.Sub(btcBasket[0].Amount, change[0].Amount).Sub(btcBasket[0].Amount, snBasket[0].Amount)
	btcBasket[1].Amount = new(big.Int).Sub(prev.basket[1].Amount, change[1].Amount)
	btcBasket[1].Amount.Sub(btcBasket[1].Amount, snBasket[1].Amount)
	transfer := txcore.TieredTransfer{Context: view.Context, Fee: fee, ExtraFee: new(big.Int),
		Inputs: []envelope.TxIn{{PreviousOutPoint: prev.id, Sequence: ^uint32(0)}},
		Outputs: []txcore.TieredTransferOutput{
			{Tier: txcore.TierTransparent, SpendChain: eth, PublicCondition: ethLock, PublicAssets: change},
			{Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: xwire.AppendOutPoint(nil, coin.id), PublicAssets: btcBasket},
			{Tier: txcore.TierTransparent, SpendChain: sn, PublicCondition: snLock, PublicAssets: snBasket},
		}}
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{sender.addr.Hex(), "pending"}, false, &nonce)
	intent, err := xapsdk.BuildETHTransparent(transfer, sender.addr, big.NewInt(1337), xapsdk.EthereumFeeBudget{
		Nonce: ethQuantity(c.t, nonce), GasLimit: 250000, MaxFeePerGas: big.NewInt(20e9),
		MaxPriorityFeePerGas: big.NewInt(1e9), MaxFeeWei: big.NewInt(etLocalTMaxFee)}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	wallet, err := xapsdk.NewHostWallet(c.root, ethOwner)
	compactOK(c.t, err)
	signed, err := wallet.SignEthereumIntent(c.ctx, intent, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	e, err := envelope.Decode(intent.Data(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, p, err := txcore.ReconstructEthereumBTCTransparentBase(e, view.Context, host, nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	note := envelope.OutPoint{Hash: p, Index: 1}
	local := envelope.OutPoint{Hash: p}
	reg, err := signed.BitcoinRegistration(view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	admission := map[string]map[string]mixedRegAdmission{
		"source_unpublished": x.checkMixedAdmission(reg, "development XAP registration evidence unavailable"),
	}
	c.etBroadcast(eth, signed.Bytes(), signed.HostTxID())
	ethBlock, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	observers := []*compactLive{c, x.coreIndex, independent}
	for _, side := range observers {
		side.waitHeads()
		checkETHBTCOrigin(side, p, host, ethBlock)
		side.etLocalTSpent(side.etQuery(), ids, []bool{true})
	}
	// The same source's ETH change is live before a registration even exists.
	ethSpend := c.postETLocalT("eth_mixed_change", sender, etD3Actor(c, 3).addr,
		[]etLocalTNote{{id: local, owner: sender.addr, basket: change}}, seed.gas, 15)
	for _, side := range observers {
		side.readETLocalT(ethSpend, seed.gas)
	}
	if !sncommon.IsDevETHBTCCombined(reg) || len(reg.TxOut) != 2 || !snwire.IsEmptyBTCXAPD3(reg.TxOut[1]) ||
		!bytes.Equal(reg.TxOut[0].PkScript, snLock) || len(reg.TxOut[0].Assets) != 2 ||
		reg.TxOut[0].Assets[0].Amount.Value.Cmp(snBasket[0].Amount) != 0 ||
		reg.TxOut[0].Assets[1].Amount.Value.Cmp(snBasket[1].Amount) != 0 {
		c.t.Fatal("expected one actual SatoshiNet output and one empty Bitcoin D3")
	}
	if _, err := signed.SatoshiNetAnchor(view.Context, c.network.Budget.Bytes); err == nil {
		c.t.Fatal("the wallet built a partial SatoshiNet-only registration for the mixed source")
	}
	wrongLock := reg.Copy()
	wrongLock.TxOut[0].PkScript, err = satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(snOwner + 1))
	compactOK(c.t, err)
	wrongAmount := reg.Copy()
	amount := wrongAmount.TxOut[0].Assets[1].Amount.Value
	amount.Add(amount, big.NewInt(1))
	const badOutput = "Ethereum source does not authorize the native Anchor outputs"
	admission["wrong_payment_lock"] = x.checkMixedAdmission(wrongLock, badOutput)
	admission["wrong_asset_amount"] = x.checkMixedAdmission(wrongAmount, badOutput)
	admission["valid_registration"] = x.checkMixedAdmission(reg, "")
	for _, side := range observers {
		q := side.etQuery()
		for _, absent := range []*snwire.MsgTx{wrongLock, wrongAmount, reg} {
			_, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: absent.TxHash().String()})
			if !errors.Is(err, indexapi.ErrNotFound) {
				side.t.Fatalf("unmined registration %s appeared in the ledger: %v", absent.TxHash(), err)
			}
		}
	}
	c.t.Logf("ETH mixed registration admission: unpublished source and wrong outputs rejected on both nodes; exact R=%s preflight admitted", reg.TxHash())
	var raw bytes.Buffer
	compactOK(c.t, reg.Serialize(&raw))
	height, tip := x.tip()
	registered := x.member(height+1, tip, reg.TxHash(), raw.Bytes())
	regPoint := indexapi.TransactionBlock{Height: registered.height, Hash: registered.hash.String()}
	snID := snwire.OutPoint{Hash: registered.txid}
	child := x.plain(int(registered.height)+1, registered.hash)
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		if q.ExpectedView.MatureBlock(eth, ethBlock) || !q.ExpectedView.MatureBlock(sn, regPoint) {
			side.t.Fatal("expected the SatoshiNet registration mature and its ETH source still immature")
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, eth, host, snID); !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("immature SatoshiNet output was offered for spending: %v", err)
		}
		checkMixedBTCReady(side, q, btc, coin.id, false)
	}
	depth, err := asset.MintDepth(eth)
	compactOK(c.t, err)
	matureETH := c.advanceWithdrawETH(sender.addr, ethBlock.Height+depth)
	checkReady := func(side *compactLive, block indexapi.TransactionBlock, mature indexapi.Frontier) *snwire.TxOut {
		side.waitHeads()
		out := routeAnchorT(side, etD3Head(c, 0), mature, child, eth, host, prev.id, snID)
		checkETHBTCOrigin(side, envelope.TxID(registered.txid), registered.txid.String(), regPoint)
		if !bytes.Equal(out.PkScript, snLock) || !out.Assets.Equal(reg.TxOut[0].Assets) {
			side.t.Fatal("independent Indexer changed the actual SatoshiNet receipt")
		}
		q := side.etQuery()
		checkMixedBTCReady(side, q, btc, coin.id, true)
		status, err := side.client.TransactionStatus(side.ctx, eth, host)
		compactOK(side.t, err)
		if status.XAPState != "accepted" || len(status.Actions) != 1 || status.Actions[0].TxID != p.String() ||
			!slices.Equal(status.Actions[0].Inputs, []string{prev.id.String()}) ||
			!slices.Equal(status.Actions[0].SUTXOIDs, []string{local.String(), note.String(), (envelope.OutPoint{Hash: p, Index: 2}).String()}) {
			side.t.Fatalf("source did not post one action with one debit and three signed outputs: %+v", status)
		}
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth, From: block.Height, To: block.Height})
		compactOK(side.t, err)
		if fees.Mature != fee.String() || fees.Immature != "0" {
			side.t.Fatalf("source fee did not settle once at its original ETH height: %+v", fees)
		}
		page, ok := nativeTD3Page(side, q, sn, regPoint.Height, regPoint.Hash)
		if !ok || page.TotalFee != "0" {
			side.t.Fatalf("registration charged a second XAP fee: %+v", page)
		}
		checkETHBTCOrigin(side, p, host, block)
		return out
	}
	for _, side := range observers {
		checkReady(side, ethBlock, matureETH)
	}
	c.t.Logf("ETH mixed destination T: detach the registered source %s from block %s", host, ethBlock.Hash)
	var rewindReply any
	regtestRPC(c.t, c.eth, "debug_setHead", []any{fmt.Sprintf("0x%x", fundingParent.Height)}, false, &rewindReply)
	if got := etD3Head(c, 2); got != fundingParent {
		c.t.Fatalf("Geth did not detach to the parent of the mixed payer funding: %+v", got)
	}
	replaced := c.advanceWithdrawETH(etD3Actor(c, 7).addr, ethBlock.Height)
	if replaced.Hash == ethBlock.Hash {
		c.t.Fatal("Geth did not replace the canonical mixed source block")
	}
	c.advanceWithdrawETH(etD3Actor(c, 7).addr, uint64(matureETH.Height))
	if balance := c.mixedETHBalance(sender.addr, "latest"); balance != 0 {
		c.t.Fatalf("replacement branch unexpectedly funded the mixed source payer: %d wei", balance)
	}
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		status, err := side.client.TransactionStatus(side.ctx, eth, host)
		compactOK(side.t, err)
		if status.Block != nil || len(status.Actions) != 0 {
			side.t.Fatalf("orphaned source still had a canonical occurrence: host state=%s block=%v actions=%d", status.HostState, status.Block, len(status.Actions))
		}
		for _, id := range []envelope.OutPoint{local, note, {Hash: p, Index: 2}} {
			pub, err := side.client.NotePublication(side.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
			if !errors.Is(err, indexapi.ErrNotFound) && (err != nil || pub.Current) {
				side.t.Fatalf("orphaned output %s was still current: %+v %v", id, pub, err)
			}
		}
		for _, id := range []envelope.TxID{envelope.TxID(registered.txid), ethSpend.p} {
			_, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: id.String()})
			if !errors.Is(err, indexapi.ErrNotFound) {
				side.t.Fatalf("dependent action %s remained accepted during the source fork: %v", id, err)
			}
		}
		if _, err := side.client.AnchorOutput(side.ctx, q, eth, host, snID); !errors.Is(err, indexapi.ErrNotFound) && !errors.Is(err, indexapi.ErrNotReady) {
			side.t.Fatalf("orphaned SatoshiNet output was offered for spending: %v", err)
		}
		side.etLocalTSpent(q, ids, []bool{false})
		fees, err := side.client.FeeRange(side.ctx, indexapi.FeeRangeRequest{Query: q, Chain: eth, From: ethBlock.Height, To: ethBlock.Height})
		compactOK(side.t, err)
		if fees.Mature != "0" || fees.Immature != "0" {
			side.t.Fatalf("orphaned source fee was retained: %+v", fees)
		}
		if _, ok := nativeTD3Page(side, q, sn, regPoint.Height, regPoint.Hash); !ok {
			side.t.Fatal("the original SatoshiNet registration block disappeared from the canonical chain")
		}
	}
	c.t.Logf("ETH mixed source frozen on all three routes: source=%s R=%s", host, registered.txid)
	c.fundMixedETHPayer(sender.addr)
	c.waitHeads()
	c.resubmitMixedETH(eth, signed.Bytes(), signed.HostTxID())
	recovered, _, _, _ := c.etLocalTNative(signed.HostTxID(), signed.Bytes())
	if recovered.Height <= ethBlock.Height || recovered.Hash == ethBlock.Hash {
		c.t.Fatal("the same signed source lacks a new canonical Ethereum occurrence")
	}
	c.waitHeads()
	q = c.etQuery()
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{Query: q, SUTXOID: local.String()})
	compactOK(c.t, err)
	if !pub.Current || pub.Block != recovered {
		c.t.Fatalf("ETH change did not return at the replacement source: %+v", pub)
	}
	c.resubmitMixedETH(eth, ethSpend.raw, ethSpend.host)
	ethSpend.block, ethSpend.parent, ethSpend.slot, ethSpend.nativeFee = c.etLocalTNative(ethSpend.host, ethSpend.raw)
	matureETH = c.advanceWithdrawETH(sender.addr, recovered.Height+depth)
	checkRecovered := func(side *compactLive) *snwire.TxOut {
		side.readETLocalT(ethSpend, seed.gas)
		req := indexapi.FeeRangeRequest{Query: side.etQuery(), Chain: eth, From: ethBlock.Height, To: ethBlock.Height}
		fees, err := side.client.FeeRange(side.ctx, req)
		compactOK(side.t, err)
		if fees.Mature != "0" || fees.Immature != "0" {
			side.t.Fatalf("replaying the original host credited its orphan fee again: %+v", fees)
		}
		return checkReady(side, recovered, matureETH)
	}
	for _, side := range observers {
		checkRecovered(side)
	}
	c.t.Logf("ETH mixed source recovered on all live routes; starting empty replay: source=%s R=%s", host, registered.txid)
	cold := *c
	startCold(&cold, false)
	defer func() { cold.stop() }()
	snPrev := checkRecovered(&cold)
	observers = append(observers, &cold)
	c.t.Logf("ETH mixed source empty replay recovered all three routes: source=%s R=%s", host, registered.txid)
	snSpend := x.spendRouteT(seed, issued.deploy, child, snID, snPrev, snOwner, []uint32{9})
	for _, side := range observers {
		etD3Wait(side, etD3Head(c, 0), matureETH, snSpend.height, snSpend.hash, func(q indexapi.Query) bool {
			return nativeTD3InputOnChain(side, q, sn, []string{snID.String()}, []bool{true})
		})
	}
	c.reorgEmptyBTC(uint64(etD3Head(c, 0).Height) + btcDepth)
	c.waitHeads()
	c.requireStable(sn, registered.height)
	checkETHBTCOrigin(c, envelope.TxID(registered.txid), registered.txid.String(), indexapi.TransactionBlock{Height: registered.height, Hash: registered.hash.String()})
	projection, err := txcore.ParseEthereumTransparentTransfer(e, view.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	common, err := projection.ReconstructTransaction(nil, c.network.Budget.Bytes)
	compactOK(c.t, err)
	paid := c.routeBTCSpend(seed, issued.deploy, coin, common.TxOut[1])
	if paid.in != coin.id || paid.in.Index != 2 || paid.in == note || paid.basket[1].Amount.Cmp(btcBasket[1].Amount) != 0 {
		c.t.Fatal("actual Bitcoin successor changed its receiving outpoint or business asset")
	}
	for _, side := range observers {
		side.waitHeads()
		if !paid.check(side, side.etQuery()) {
			side.t.Fatal("independent Indexer did not verify the Bitcoin recipient spend")
		}
	}
	var untouched any
	regtestRPC(c.t, c.btc, "gettxout", []any{coin.id.Hash.String(), 0, false}, false, &untouched)
	if untouched == nil {
		c.t.Fatal("the plain BTC vout 0 was consumed in place of vout 2")
	}
	original := paid.block
	oldSpend := paid.report()
	if etD3Head(c, 0).Hash != original.Hash {
		c.t.Fatal("Bitcoin spend reorg requires the actual spend at the active tip")
	}
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{original.Hash}, false, &ignored)
	c.reorgEmptyBTC(original.Height + 1)
	for _, side := range observers {
		side.waitHeads()
		q := side.etQuery()
		_, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: paid.p.String()})
		if !errors.Is(err, indexapi.ErrNotFound) || !nativeTD3InputOnChain(side, q, btc, []string{coin.id.String()}, []bool{false}) {
			side.t.Fatalf("Bitcoin reorg retained the orphaned action or spent target: %v", err)
		}
	}
	raw.Reset()
	compactOK(c.t, paid.tx.Serialize(&raw))
	paid.block = c.remineBTCSource(seed.btc.Genesis, paid.tx.TxHash().String(), paid.tx.WitnessHash().String(), raw.Bytes(), etD3Head(c, 0))
	paid.slot = 1
	for _, side := range observers {
		side.waitHeads()
		if !paid.check(side, side.etQuery()) {
			side.t.Fatal("independent Indexer did not replay the real Bitcoin spend after reorg")
		}
	}
	c.t.Logf("ETH mixed destination T PASS: source=%s registration=%s ETH spend=%s SatoshiNet spend=%s BTC spend=%s",
		host, registered.txid, ethSpend.host, snSpend.txid, paid.tx.TxHash())
	reopenD3 := func() {
		cold.stop()
		startCold(&cold, true)
	}
	invalidBTC := c.checkD3Reject(seed, coin, paid, observers, reopenD3, replayD3)
	return map[string]any{"ethereum_host": host, "ethereum_block": ethBlock, "ethereum_fee": fee.String(),
		"registration_admission": admission,
		"ethereum_source_reorg":  map[string]any{"replaced": replaced, "recovered": recovered, "fresh_replay": true},
		"ethereum_change":        local.String(), "ethereum_local": ethSpend.host, "ethereum_local_block": ethSpend.block,
		"satoshinet_registration": registered.txid.String(), "satoshinet_registration_block": regPoint,
		"satoshinet_receipt": snID.String(), "satoshinet_child": child.hash.String(), "satoshinet_local": snSpend.txid.String(),
		"bitcoin_source_output": note.String(), "bitcoin_target": coin.id.String(), "bitcoin_local": oldSpend,
		"bitcoin_invalid_spend": invalidBTC,
		"bitcoin_replacement":   paid.report(), "registration_chain": sn, "bitcoin_carrier_birth": coin.birth}
}

type mixedRegAdmission struct {
	TxID         string `json:"txid"`
	Allowed      bool   `json:"allowed"`
	RejectCode   int    `json:"reject_code,omitempty"`
	RejectReason string `json:"reject_reason,omitempty"`
}

func (x *ethSNStock) checkMixedAdmission(tx *snwire.MsgTx, reject string) map[string]mixedRegAdmission {
	c := x.owner
	c.t.Helper()
	var raw bytes.Buffer
	compactOK(c.t, tx.Serialize(&raw))
	id, encoded := tx.TxHash().String(), fmt.Sprintf("%x", raw.Bytes())
	_, parent := x.tip()
	result := make(map[string]mixedRegAdmission, 2)
	for i, node := range []*nativeMNode{x.boot, x.core} {
		var checked []snjson.TestMempoolAcceptResult
		regtestRPC(c.t, node.endpoint, "testmempoolaccept", []any{[]string{encoded}, 0}, false, &checked)
		if len(checked) != 1 || checked[0].Txid != id || checked[0].Wtxid != id ||
			checked[0].Allowed != (reject == "") || !strings.Contains(checked[0].RejectReason, reject) {
			c.t.Fatalf("unexpected registration preflight for %s, want rejection %q, got %+v", id, reject, checked)
		}
		observation := mixedRegAdmission{TxID: id, Allowed: checked[0].Allowed}
		if reject != "" {
			var accepted string
			denied := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction", []any{encoded}, false, &accepted)
			if denied == nil || accepted != "" || !strings.Contains(denied.Message, reject) {
				c.t.Fatalf("unexpected registration submission for %s, want rejection %q, got %+v", id, reject, denied)
			}
			observation.RejectCode, observation.RejectReason = denied.Code, denied.Message
		}
		var pool []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pool)
		var best string
		regtestRPC(c.t, node.endpoint, "getbestblockhash", []any{}, false, &best)
		if best != parent.String() || slices.Contains(pool, id) {
			c.t.Fatalf("preflight or rejection changed the parent or admitted %s", id)
		}
		result[[]string{"bootstrap", "core"}[i]] = observation
	}
	return result
}

func (c *compactLive) mixedETHBalance(who ethcommon.Address, block string) uint64 {
	c.t.Helper()
	var raw string
	regtestRPC(c.t, c.eth, "eth_getBalance", []any{who.Hex(), block}, false, &raw)
	return ethQuantity(c.t, raw)
}

func (c *compactLive) fundMixedETHPayer(who ethcommon.Address) indexapi.Frontier {
	c.t.Helper()
	if balance := c.mixedETHBalance(who, "latest"); balance != 0 {
		c.t.Fatalf("the mixed fixture requires an unfunded Ethereum payer, got %d wei", balance)
	}
	parent := etD3Head(c, 2)
	w := ethtypes.Withdrawal{Index: uint64(parent.Height + 1), Address: who, Amount: 100_000_000}
	h := fmt.Sprintf("0x%x", w.Index)
	var ignored any
	regtestRPC(c.t, c.eth, "dev_addWithdrawal", []any{w}, false, &ignored)
	c.boundaryWait(func() bool {
		var block *struct {
			ParentHash  string
			Withdrawals []*ethtypes.Withdrawal
		}
		regtestRPC(c.t, c.eth, "eth_getBlockByNumber", []any{h, false}, false, &block)
		if block == nil {
			return false
		}
		if block.ParentHash != "0x"+parent.Hash || len(block.Withdrawals) != 1 || block.Withdrawals[0] == nil || *block.Withdrawals[0] != w {
			c.t.Fatalf("mixed payer funding withdrawal was not on the expected fork at height %d", w.Index)
		}
		if balance := c.mixedETHBalance(who, h); balance != w.Amount*1_000_000_000 {
			c.t.Fatalf("mixed payer withdrawal balance is %d wei at height %d", balance, w.Index)
		}
		return true
	})
	return parent
}

func (c *compactLive) resubmitMixedETH(chain uint32, raw []byte, host string) {
	c.t.Helper()
	var known *struct{ Hash string }
	regtestRPC(c.t, c.eth, "eth_getTransactionByHash", []any{host}, false, &known)
	if known == nil {
		c.etBroadcast(chain, raw, host)
	} else if known.Hash != host {
		c.t.Fatal("Geth returned a different transaction while restoring the mixed source")
	}
}

func checkMixedBTCReady(c *compactLive, q indexapi.Query, chain uint32, id envelope.OutPoint, ready bool) {
	c.t.Helper()
	r, err := c.client.Spent(c.ctx, indexapi.SpentRequest{Query: q, Chain: chain, IDs: []string{id.String()}})
	compactOK(c.t, err)
	if len(r.Items) != 1 || r.Items[0].ID != id.String() || r.Items[0].Spent || r.Items[0].RegistrationPending == ready {
		c.t.Fatalf("BTC credit readiness = %+v, expected ready=%v", r.Items, ready)
	}
}

func checkETHBTCOrigin(c *compactLive, id envelope.TxID, host string, block indexapi.TransactionBlock) {
	c.t.Helper()
	var lastErr error
	defer func() {
		if lastErr != nil {
			c.t.Logf("waiting for origin %s at %s:%d (%s): %v", id, block.Hash, block.Height, host, lastErr)
		}
	}()
	c.boundaryWait(func() bool {
		o, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: c.etQuery(), TxID: id.String()})
		lastErr = err
		if routeTRetry(err) || errors.Is(err, indexapi.ErrNotFound) {
			return false
		}
		compactOK(c.t, err)
		if o.HostTxID != host || o.Block != block || o.System {
			c.t.Fatalf("wrong direct route origin for %s: %+v", id, o)
		}
		return true
	})
}

//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"slices"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	walletcommon "github.com/sat20-labs/sat20wallet/sdk/common"

	satwallet "github.com/sat20-labs/sat20wallet/sdk/wallet"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func (x *ethSNStock) runBTCMixedFRegistration(r ethSNFullResult, seed ethSNSeed) (map[string]any, func(*compactLive)) {
	c := x.owner
	c.t.Helper()
	btc, sn, eth := c.chain(0), c.chain(1), c.chain(2)
	feeTargets := []uint32{eth, sn, eth, sn}
	accounts := []uint32{25, 26, 27, 28}
	conditions := make([][]byte, len(accounts))
	for i, account := range accounts {
		var err error
		if feeTargets[i] == sn {
			conditions[i], err = satwallet.GetP2TRpkScript(c.root.GetPubKeyByIndex(account))
		} else {
			actor := etD3Actor(c, account)
			c.fundETLocalNative(actor.addr)
			conditions[i], err = txcore.EncodeEthereumEOACondition(eth, [20]byte(actor.addr))
		}
		compactOK(c.t, err)
	}
	c.waitHeads()
	feeSource, feeReg := x.fundBTCMixedTargets(seed.btcMixedGas, feeTargets, conditions)
	feeIDs := make([]string, len(accounts))
	feeCheck := func(observer *compactLive, spent bool) {
		observer.waitHeads()
		held := observer.etQuery()
		for i, target := range feeTargets {
			id := feeSource.Outputs[i+1].ID
			if target == sn {
				actual := snwire.OutPoint{Hash: feeReg.txid, Index: uint32(i / 2)}
				out, err := observer.client.AnchorOutput(observer.ctx, held, btc, feeSource.HostTxID.String(), actual)
				if spent {
					if out != nil || !errors.Is(err, xapsdk.ErrPersonalSpent) {
						c.t.Fatalf("F wallet %d GAS funding %s must be recognized as spent: %v", i, actual, err)
					}
				} else {
					compactOK(c.t, err)
					if out == nil || !bytes.Equal(out.PkScript, conditions[i]) || len(out.Assets) != 1 ||
						out.Assets[0].Name.Ticker != "gas" || out.Assets[0].Amount.Value.Cmp(c.etFixtureGas(200)) != 0 {
						c.t.Fatalf("F wallet %d did not receive its exact SatoshiNet GAS funding", i)
					}
				}
				id = envelope.OutPoint{Hash: envelope.TxID(actual.Hash), Index: actual.Index}
			} else {
				pub, err := observer.client.NotePublication(observer.ctx, indexapi.PublicationRequest{
					Query: held, SUTXOID: id.String(), RequireBTCImport: true,
				})
				compactOK(c.t, err)
				route := feeSource.Outputs[i+1].Descriptor
				if !pub.Current || pub.HostTxID != feeSource.HostTxID.String() || pub.Registration == nil ||
					pub.Registration.Hash != feeReg.hash.String() || !bytes.Equal(route.PublicCondition, conditions[i]) ||
					len(route.PublicAssets) != 1 || route.PublicAssets[0].Amount.Cmp(c.etFixtureGas(200)) != 0 {
					c.t.Fatalf("F wallet %d did not receive its exact Ethereum GAS funding", i)
				}
			}
			if !nativeTD3InputOnChain(observer, held, target, []string{id.String()}, []bool{spent}) {
				c.t.Fatalf("F wallet %d has the wrong GAS funding spend state", i)
			}
			feeIDs[i] = id.String()
		}
	}
	feeCheck(c, false)
	c.t.Logf("BTC mixed F 2+2: separately registered mature destination GAS %v", feeIDs)
	targets := append(feeTargets, btc)
	coin := nativeTD3Fund(c, seed.btc.Genesis, false)[0]
	var prevRaw bytes.Buffer
	compactOK(c.t, coin.tx.Serialize(&prevRaw))
	funding := xapsdk.BitcoinFeeInput{PreviousTransaction: prevRaw.Bytes(), OutputIndex: coin.id.Index}
	btcBase, _, _ := c.etFundedBase(funding)
	c.etBTCDepth()
	c.waitHeads()
	q := c.etQuery()
	view := ethSNFullView(c, q, btc, r)
	q = c.etQuery()
	source := r.finalOutputs[0]
	pub, err := c.client.NotePublication(c.ctx, indexapi.PublicationRequest{
		Query: q, SUTXOID: source.id.String(),
	})
	compactOK(c.t, err)
	if !pub.Current || pub.Chain != btc || source.chain != btc {
		c.t.Fatal("the mixed F source requires the untouched mature BTC output from branch A")
	}
	previous := txcore.FullNativePrevious{ID: source.id, Birth: view.Context,
		HostTxID: pub.HostTxID, Carrier: pub.Envelope, Base: pub.Base, Slots: c.network.Slots}
	owner := compactHDIn(c.t, 22, view.Context.Universe)
	carrier, err := envelope.Decode(previous.Carrier, c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, routes, err := envelope.DecodeTransactionPrefix(carrier.Data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if !bytes.Equal(routes, []byte{0}) {
		c.t.Fatal("BTC F branch A must keep its one virtual output allocation")
	}
	ownerRecipient, err := xapsdk.CompactRecipient(owner)
	compactOK(c.t, err)
	opening, err := txcore.OpenFullNativeOutputAt(view, carrier.Data[:len(carrier.Data)-len(routes)],
		c.network.Budget.Bytes, source.id.Index, owner.ViewSecret, ownerRecipient.OwnerRoot)
	if err != nil {
		c.t.Fatalf("recover BTC F export predecessor %s: %v", source.id, err)
	}
	defer clear(opening.Seed[:])
	if len(opening.Assets) != 2 || ethSNFullAmount(c.t, opening, r.ticker).Cmp(big.NewInt(50)) != 0 {
		c.t.Fatal("BTC mixed F requires the actual 50-unit business asset and its hidden GAS balance")
	}
	outputs := make([]txcore.TieredTransferOutput, len(targets))
	records := make([]txcore.TieredFeeRecord, len(targets))
	for i, target := range targets {
		outputs[i] = txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: target, Group: uint32(i)}
		records[i] = txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: target, Entries: 1}
	}
	ids := []envelope.OutPoint{source.id}
	fee, err := view.Policy.QuoteTiered(envelope.Transfer, btc, view.Height, ids,
		etLocalTFeeInputs{source.id: {Tier: txcore.TierFullyHidden, SpendChain: btc, Entries: 2}}, records, new(big.Int))
	compactOK(c.t, err)
	if fee.Cmp(c.etFixtureGas(1150)) != 0 {
		c.t.Fatalf("BTC mixed F fee is %s, want exactly 1150 GAS", fee)
	}
	change := new(big.Int).Sub(ethSNFullAmount(c.t, opening, "gas"), fee)
	if change.Sign() <= 0 {
		c.t.Fatal("BTC mixed F fixture requires retained GAS change")
	}
	keys := make([]*xapsdk.PersonalKeys, len(targets))
	for i, account := range accounts {
		keys[i] = compactHDIn(c.t, account, view.Context.Universe)
	}
	keys[len(keys)-1] = owner
	recipients := make([]txcore.DevNativeFRecipient, len(keys))
	tickers := []string{r.ticker, r.ticker, r.ticker, r.ticker, "gas"}
	amounts := []*big.Int{big.NewInt(11), big.NewInt(12), big.NewInt(13), big.NewInt(14), change}
	for i, personal := range keys {
		to, err := xapsdk.CompactRecipient(personal)
		compactOK(c.t, err)
		var field txcore.FullNativeFields
		copy(field.Ticker[:], tickers[i])
		amounts[i].FillBytes(field.Amount[:])
		recipients[i] = txcore.DevNativeFRecipient{SpendChain: targets[i], Recipient: to,
			Seed: etFullSeed(c.t), Assets: []txcore.FullNativeFields{field}}
		defer clear(recipients[i].Seed[:])
	}
	body := txcore.TieredTransfer{Context: view.Context, Inputs: etFullRefs(ids), Outputs: outputs, Fee: fee, ExtraFee: new(big.Int)}
	proof := c.ethFull.BTCMixed()
	data, err := proof.BuildBitcoinFullMixed(view, previous, body, opening, owner.SpendSecret, owner.SenderRecovery, recipients)
	if err != nil {
		c.t.Fatalf("build BTC F multi-target proof: %v", err)
	}
	wallet, err := xapsdk.NewHostWallet(c.root, nativeTD3Sub)
	compactOK(c.t, err)
	signed, err := c.client.SignBitcoinFullExport(c.ctx, q, c.network, wallet, btcBase, view, previous,
		proof, data, []xapsdk.BitcoinFeeInput{funding}, compactETFeeSat)
	if err != nil {
		c.t.Fatalf("sign BTC F multi-target source: %v", err)
	}
	host := signed.TxHash()
	var raw bytes.Buffer
	compactOK(c.t, signed.Serialize(&raw))
	c.etBroadcast(btc, raw.Bytes(), host.String())
	c.mineBTC(host.String())
	if !bytes.Equal(raw.Bytes(), c.etRawBitcoin(host.String())) {
		c.t.Fatal("Bitcoin did not confirm the wallet's exact witnessed F export")
	}
	c.waitHeads()
	accepted := c.etAccepted(btc, host.String())
	p, err := indexapi.ParseTxID(accepted.Actions[0].TxID)
	compactOK(c.t, err)
	c.t.Logf("BTC mixed F 2+2: Bitcoin confirmed source %s with P=%s", host, p)
	frame, err := xapsdk.BitcoinMixedFRegistration(view.Context, signed, 1, c.network)
	if err != nil {
		c.t.Fatalf("construct BTC F registration from %s: %v", host, err)
	}
	var receipt snwire.MsgTx
	compactOK(c.t, receipt.DeserializeBytes(frame.BaseBytes()))
	if len(receipt.TxOut) != 4 || snwire.BTCETHFullD3Start(receipt.TxOut) != 2 || len(accepted.Actions[0].SUTXOIDs) != 5 {
		c.t.Fatal("BTC F must have two actual registration receipts, two commitment D3 outputs, and BTC change")
	}
	e, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	terms, err := txcore.DecodeTieredTransfer(e.Data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	for i, out := range receipt.TxOut[2:] {
		target, commitment, err := xwire.ParseFullD3Script(out.PkScript)
		if err != nil || target != eth || commitment != terms.Outputs[2*i].Commitment {
			c.t.Fatalf("F marker %d changed its original ETH commitment", i)
		}
	}
	wrong := receipt.Copy()
	wrong.TxOut[2], wrong.TxOut[3] = wrong.TxOut[3], wrong.TxOut[2]
	x.checkMixedAdmission(wrong, "Bitcoin source does not authorize the native F Anchor outputs")
	x.checkMixedAdmission(&receipt, "")
	c.t.Logf("BTC mixed F 2+2: both nodes accepted registration preflight %s and rejected reversed D3", frame.TxID())
	height, parent := x.tip()
	reg := x.member(height+1, parent, frame.TxID(), frame.BaseBytes())
	x.plain(int(reg.height)+1, reg.hash)
	c.etBTCDepth()
	c.waitHeads()
	regPoint := indexapi.TransactionBlock{Height: reg.height, Hash: reg.hash.String()}
	originalPoint := *accepted.Block
	changeID := envelope.OutPoint{Hash: p, Index: 4}
	var spends []mixedFSpend
	check := func(observer *compactLive) {
		feeCheck(observer, len(spends) != 0)
		observer.boundaryWait(func() bool {
			origin, err := observer.client.ActionOrigin(observer.ctx, indexapi.ActionOriginRequest{
				Query: observer.etQuery(), TxID: reg.txid.String(),
			})
			if errors.Is(err, indexapi.ErrNotFound) || routeTRetry(err) {
				return false
			}
			compactOK(c.t, err)
			if origin.System || origin.Chain != sn || origin.HostTxID != reg.txid.String() || origin.Block != regPoint {
				c.t.Fatalf("F registration %s changed its original SatoshiNet occurrence", reg.txid)
			}
			return true
		})
		held := observer.etQuery()
		for i := uint32(0); i < 2; i++ {
			actual := snwire.OutPoint{Hash: reg.txid, Index: i}
			got, err := observer.client.AnchorOutput(observer.ctx, held, btc, host.String(), actual)
			if len(spends) != 0 {
				if got != nil || !errors.Is(err, xapsdk.ErrPersonalSpent) {
					c.t.Fatalf("F receipt %s must be recognized as spent: %v", actual, err)
				}
			} else {
				compactOK(c.t, err)
				if got == nil || got.SAssets == nil {
					c.t.Fatalf("F receipt %s is missing its private output", actual)
				}
				lock, err := snwire.ExtractNativeXAPFullLock(got.PkScript)
				compactOK(c.t, err)
				if lock != terms.Outputs[2*i+1].Commitment ||
					!bytes.Equal(got.SAssets.Recovery, receipt.TxOut[i].SAssets.Recovery) {
					c.t.Fatalf("F receipt %s changed the original commitment or recovery", actual)
				}
			}
			foreign := envelope.OutPoint{Hash: p, Index: 2 * i}
			found, err := observer.client.NotePublication(observer.ctx, indexapi.PublicationRequest{
				Query: held, SUTXOID: foreign.String(), RequireBTCImport: true,
			})
			if err != nil {
				c.t.Fatalf("read registered Ethereum F receipt %s: %v", foreign, err)
			}
			if !found.Current || found.HostTxID != host.String() || found.Block != *accepted.Block ||
				found.Registration == nil || *found.Registration != regPoint {
				c.t.Fatalf("F receipt %s did not mature from the same original BTC H and SatoshiNet R", foreign)
			}
		}
		local, err := observer.client.NotePublication(observer.ctx, indexapi.PublicationRequest{Query: held, SUTXOID: changeID.String()})
		compactOK(c.t, err)
		if !local.Current || local.Block != *accepted.Block {
			c.t.Fatal("BTC did not keep the original F GAS change")
		}
		btcFees, err := observer.client.FeeRange(observer.ctx, indexapi.FeeRangeRequest{
			Query: held, Chain: btc, From: accepted.Block.Height, To: accepted.Block.Height,
		})
		compactOK(c.t, err)
		snBlock, ok := nativeTD3Page(observer, held, sn, reg.height, reg.hash.String())
		if !ok || snBlock.TotalFee != "0" || btcFees.Mature != fee.String() || btcFees.Immature != "0" {
			c.t.Fatal("F registration must accrue one fee at its actual BTC source and zero at R")
		}
		if *accepted.Block != originalPoint {
			old, err := observer.client.FeeRange(observer.ctx, indexapi.FeeRangeRequest{
				Query: held, Chain: btc, From: originalPoint.Height, To: originalPoint.Height,
			})
			compactOK(c.t, err)
			if old.Mature != "0" || old.Immature != "0" {
				c.t.Fatal("the replaced BTC F source block retained a fee")
			}
		}
		for _, next := range spends {
			next.check(observer)
		}
	}
	check(c)
	check(x.coreIndex)
	c.t.Logf("BTC mixed F 2+2: confirmed source %s, registration %s, and all four receipts", host, reg.txid)
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{originalPoint.Hash}, false, &ignored)
	c.requireBTCPoolRaw(host.String(), raw.Bytes())
	c.reorgEmptyBTC(originalPoint.Height + compactETBTCDepth + 1)
	for _, observer := range []*compactLive{c, x.coreIndex} {
		observer.waitHeads()
		held := observer.etQuery()
		pending := func(err error) bool {
			return errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound)
		}
		for i := uint32(0); i < 2; i++ {
			if _, err := observer.client.AnchorOutput(observer.ctx, held, btc, host.String(),
				snwire.OutPoint{Hash: reg.txid, Index: i}); !pending(err) {
				c.t.Fatalf("detached F source left SatoshiNet receipt R:%d available: %v", i, err)
			}
			foreign := envelope.OutPoint{Hash: p, Index: 2 * i}
			if _, err := observer.client.NotePublication(observer.ctx, indexapi.PublicationRequest{
				Query: held, SUTXOID: foreign.String(), RequireBTCImport: true,
			}); !pending(err) {
				c.t.Fatalf("detached F source left ETH receipt %s available: %v", foreign, err)
			}
		}
	}
	recovered := c.mineBTC(fmt.Sprintf("%x", raw.Bytes()))
	c.etBTCDepth()
	c.waitHeads()
	accepted = c.etAccepted(btc, host.String())
	if accepted.Block.Hash != recovered || *accepted.Block == originalPoint || accepted.Actions[0].TxID != p.String() ||
		!bytes.Equal(c.etRawBitcoin(host.String()), raw.Bytes()) {
		c.t.Fatal("the BTC replacement did not confirm the exact original F export")
	}
	check(c)
	check(x.coreIndex)
	for i, personal := range keys {
		received, err := txcore.OpenFullNativeOutputAt(view, e.Data, c.network.Budget.Bytes,
			uint32(i), personal.ViewSecret, recipients[i].Recipient.OwnerRoot)
		compactOK(c.t, err)
		if received.Index != uint32(i) || len(received.Assets) != 1 || received.Assets[0].Name.Ticker != tickers[i] ||
			received.Assets[0].Amount.Cmp(amounts[i]) != 0 {
			c.t.Fatalf("F receiver %d did not recover its original one-asset basket", i)
		}
		wrong := (i + 1) % len(keys)
		if _, err := txcore.OpenFullNativeOutputAt(view, e.Data, c.network.Budget.Bytes,
			uint32(i), keys[wrong].ViewSecret, recipients[wrong].Recipient.OwnerRoot); err == nil {
			c.t.Fatalf("the wrong F wallet recovered output %d", i)
		}
		if i < len(accounts) {
			original := envelope.OutPoint{Hash: p, Index: uint32(i)}
			gas := feeSource.Outputs[i+1]
			f := btcFRecipient{account: accounts[i], host: host.String(), raw: accepted.Actions[0].Envelope,
				base: accepted.Actions[0].Base, source: original, opening: received, owner: personal}
			if targets[i] == sn {
				f.local = snwire.OutPoint{Hash: reg.txid, Index: uint32(i / 2)}
				gasID := snwire.OutPoint{Hash: feeReg.txid, Index: f.local.Index}
				spends = append(spends, x.spendMixedFSN(r, f, gasID, feeSource.HostTxID.String(), gas.Descriptor.PublicCondition))
			} else {
				spends = append(spends, x.spendMixedFETH(seed, r, f, gas.ID, gas.Descriptor))
			}
			c.t.Logf("BTC mixed F 2+2 recipient %d actually spent in %s", i+1, spends[len(spends)-1].host)
		}
		clear(received.Seed[:])
	}
	for _, observer := range []*compactLive{c, x.coreIndex} {
		observer.waitHeads()
		for _, next := range spends {
			next.check(observer)
		}
	}
	actual := make([]string, len(spends))
	for i, next := range spends {
		actual[i] = next.host
	}
	c.t.Logf("BTC mixed F 2+2 registration: source=%s P=%s R=%s", host, p, frame.TxID())
	return map[string]any{"host": host.String(), "xap": p.String(), "registration": frame.TxID().String(), "fee": fee.String(),
		"source_block": originalPoint, "replacement_block": accepted.Block, "destination_gas": feeIDs, "spends": actual}, check
}

type btcFRecipient struct {
	account   uint32
	host      string
	raw, base []byte
	source    envelope.OutPoint
	local     snwire.OutPoint
	opening   txcore.FullNativeOpening
	owner     *xapsdk.PersonalKeys
}

type mixedFSpend struct {
	chain        uint32
	host         string
	block        indexapi.TransactionBlock
	sn           ethSNBlock
	inputs, outs []string
	fee          *big.Int
}

func (s mixedFSpend) check(c *compactLive) {
	c.t.Helper()
	c.boundaryWait(func() bool {
		q := c.etQuery()
		if s.chain == c.chain(1) {
			if !mNativeActionAccepted(c, q, s.sn) {
				return false
			}
		} else {
			tx, err := c.client.TransactionStatus(c.ctx, s.chain, s.host)
			if routeTRetry(err) || err == nil && (tx.XAPState == "pending" || tx.XAPState == "awaiting_index") {
				return false
			}
			compactOK(c.t, err)
			if tx.XAPState != "accepted" || tx.Block == nil || *tx.Block != s.block || len(tx.Actions) != 1 ||
				!slices.Equal(tx.Actions[0].Inputs, s.inputs) || !slices.Equal(tx.Actions[0].SUTXOIDs, s.outs) {
				c.t.Fatalf("Ethereum funded F successor %s not accepted with the exact source and GAS: %+v", s.host, tx.Actions)
			}
			page, ok := nativeTD3Page(c, q, s.chain, s.block.Height, s.block.Hash)
			if !ok || page.TotalFee != s.fee.String() {
				return false
			}
		}
		return nativeTD3InputOnChain(c, q, s.chain, s.inputs, []bool{true, true}) &&
			nativeTD3InputOnChain(c, q, s.chain, s.outs, []bool{false, false})
	})
}

func mixedFPlan(c *compactLive, v txcore.View, id, gasID envelope.OutPoint, entries int,
	asset txcore.TieredPublicAsset, change []byte) txcore.TieredTransfer {
	c.t.Helper()
	ids := []envelope.OutPoint{id, gasID}
	f := txcore.TieredFeeRecord{Tier: txcore.TierFullyHidden, SpendChain: v.Context.Chain, Entries: entries}
	t := txcore.TieredFeeRecord{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, Entries: 1}
	fee, err := v.Policy.QuoteTiered(envelope.Transfer, v.Context.Chain, v.Height, ids, etLocalTFeeInputs{id: f, gasID: t},
		[]txcore.TieredFeeRecord{f, t}, new(big.Int))
	compactOK(c.t, err)
	asset.Amount = new(big.Int).Sub(asset.Amount, fee)
	if fee.Cmp(c.etFixtureGas(165)) != 0 || asset.Amount.Sign() <= 0 {
		c.t.Fatal("funded F must preserve the exact GAS change after 165 GAS", fee, asset.Amount)
	}
	return txcore.TieredTransfer{Context: v.Context, Inputs: etFullRefs(ids), Fee: fee, ExtraFee: new(big.Int),
		Outputs: []txcore.TieredTransferOutput{{Tier: f.Tier, SpendChain: v.Context.Chain},
			{Tier: t.Tier, SpendChain: v.Context.Chain, PublicCondition: change, PublicAssets: []txcore.TieredPublicAsset{asset}}}}
}

func mixedFPay(c *compactLive, v txcore.View, account uint32, assets []txcore.FullNativeAsset) (*xapsdk.PersonalKeys, txcore.DevNativeFRecipient) {
	c.t.Helper()
	keys := compactHDIn(c.t, account, v.Context.Universe)
	rec, err := xapsdk.CompactRecipient(keys)
	compactOK(c.t, err)
	p := txcore.DevNativeFRecipient{SpendChain: v.Context.Chain, Recipient: rec, Seed: etFullSeed(c.t)}
	for _, a := range assets {
		var field txcore.FullNativeFields
		copy(field.Ticker[:], a.Name.Ticker)
		a.Amount.FillBytes(field.Amount[:])
		p.Assets = append(p.Assets, field)
	}
	return keys, p
}

func (x *ethSNStock) spendMixedFSN(r ethSNFullResult, f btcFRecipient, gasID snwire.OutPoint, gasHost string, change []byte) mixedFSpend {
	c := x.owner
	height, hash := x.tip()
	parent := ethSNBlock{height: uint64(height), hash: hash}
	var v txcore.View
	var previous, gas *snwire.TxOut
	etD3Wait(c, etD3Head(c, 0), etD3Head(c, 2), parent.height, parent.hash, func(q indexapi.Query) bool {
		var err error
		v, err = etD3GasViewAt(c, q, c.chain(1), r.gasRef, c.network.Policy.Precision())
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		previous, err = c.client.AnchorOutput(c.ctx, q, c.chain(0), f.host, f.local)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		gas, err = c.client.AnchorOutput(c.ctx, q, c.chain(0), gasHost, gasID)
		if routeTRetry(err) {
			return false
		}
		compactOK(c.t, err)
		return true
	})
	v.NativeDeployments[r.ticker] = r.deployment
	v.NativeAssets[r.ticker] = r.asset
	v.Height = parent.height + 1
	lock, err := snwire.ExtractNativeXAPFullLock(previous.PkScript)
	compactOK(c.t, err)
	id := envelope.OutPoint{Hash: envelope.TxID(f.local.Hash), Index: f.local.Index}
	fuel := envelope.OutPoint{Hash: envelope.TxID(gasID.Hash), Index: gasID.Index}
	source := txcore.NativeFSource{ID: id, Commitment: lock, Rho: f.opening.Rho, Entries: len(f.opening.Assets)}
	plan := mixedFPlan(c, v, id, fuel, source.Entries, txcore.TieredPublicAsset{Ticker: "gas",
		Precision: v.Policy.Gas.Precision, Amount: gas.Assets[0].Amount.Value}, change)
	private, pay := mixedFPay(c, v, f.account+10, f.opening.Assets)
	wallet, err := xapsdk.NewHostWallet(c.root, f.account)
	compactOK(c.t, err)
	proof := c.ethFull.NativeFConversion(txcore.FundedFKind(source.Entries))
	prevs := map[snwire.OutPoint]snscript.NativeXAPPrevout{f.local: {Output: previous}, gasID: nativeSemiPrevout(v, gas)}
	full, err := wallet.BuildNativeFundedF(v, c.network.Slots, proof, source, prevs, plan, f.opening, f.owner, pay)
	compactOK(c.t, err)
	x.waitConversionInputs(parent, id.String(), fuel.String())
	next, out, _ := x.mineNativeConversion(v, parent, full, plan.Fee, "F+T→F+T", id, 0)
	got, err := txcore.OpenNativeFundedF(v, full.BaseBytes(), c.network.Slots, c.network.Budget, private.ViewSecret, pay.Recipient.OwnerRoot)
	compactOK(c.t, err)
	checkMixedFBalance(c, got, f.opening.Assets)
	if out.SAssets == nil || !bytes.Equal(out.PkScript, fullFOutputLock(c, full.BaseBytes())) {
		c.t.Fatal("SatoshiNet did not mine the exact successor F output")
	}
	return mixedFSpend{chain: v.Context.Chain, host: next.block.txid.String(), sn: next.block,
		inputs: []string{id.String(), fuel.String()}, outs: []string{next.id.String(), next.block.txid.String() + ":1"}, fee: plan.Fee}
}

func fullFOutputLock(c *compactLive, base []byte) []byte {
	c.t.Helper()
	t, err := xwire.ParseBase(base, c.network.Budget.Bytes, false)
	compactOK(c.t, err)
	return t.TxOut[0].PkScript
}

func (x *ethSNStock) spendMixedFETH(seed ethSNSeed, r ethSNFullResult, f btcFRecipient, gasID envelope.OutPoint,
	gas txcore.TieredTransferOutput) mixedFSpend {
	c := x.owner
	c.waitHeads()
	q := c.etQuery()
	v := ethSNFullView(c, q, c.chain(2), r)
	plan := mixedFPlan(c, v, f.source, gasID, len(f.opening.Assets), gas.PublicAssets[0], gas.PublicCondition)
	private, pay := mixedFPay(c, v, f.account+10, f.opening.Assets)
	actor := etD3Actor(c, f.account)
	backend, ok := actor.wallet.(walletcommon.Wallet)
	if !ok {
		c.t.Fatal("F funded recipient needs an ordinary Ethereum wallet")
	}
	wallet, err := xapsdk.NewHostWallet(backend, f.account)
	compactOK(c.t, err)
	previous := txcore.FullNativePrevious{ID: f.source, Birth: envelope.Context{Universe: v.Context.Universe, Chain: c.chain(0)},
		HostTxID: f.host, Carrier: f.raw, Base: f.base, Slots: c.network.Slots}
	public := txcore.FullNativePublicInput{ID: gasID, Context: v.Context, Output: gas,
		Deployments: []txcore.NativeDeployment{v.NativeDeployments["gas"]}}
	proof := c.ethFull.NativeFConversion(txcore.FundedFKind(len(f.opening.Assets)))
	data, err := wallet.BuildETHFundedF(v, proof, previous, public, plan, f.opening, f.owner, pay)
	compactOK(c.t, err)
	ids := []string{f.source.String(), gasID.String()}
	c.boundaryWait(func() bool {
		current := currentWalletCut(c, q)
		if !nativeTD3InputOnChain(c, current, v.Context.Chain, ids, []bool{false, false}) {
			return false
		}
		q = current
		return true
	})
	h := postFundedF(c, seed, q, wallet, actor, data)
	e, err := envelope.Decode(data, c.network.Budget.Bytes)
	compactOK(c.t, err)
	projection, err := txcore.ParseEthereumLocalFull(e, v.Context, c.network.Budget.Bytes)
	compactOK(c.t, err)
	_, _, outputs, err := projection.CanonicalBase(h.hash, c.network.Slots,
		map[string]uint8{"gas": v.Policy.Gas.Precision}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	got, err := txcore.OpenFullNativeOutput(v, e.Data, c.network.Budget.Bytes, private.ViewSecret, pay.Recipient.OwnerRoot)
	compactOK(c.t, err)
	checkMixedFBalance(c, got, f.opening.Assets)
	return mixedFSpend{chain: v.Context.Chain, host: h.hash, block: h.block,
		inputs: ids, outs: etLocalTIDs(outputs), fee: plan.Fee}
}

func postFundedF(c *compactLive, seed ethSNSeed, q indexapi.Query, wallet *xapsdk.HostWallet, actor etLocalTActor, data []byte) ethSNHost {
	c.t.Helper()
	var nonce string
	regtestRPC(c.t, c.eth, "eth_getTransactionCount", []any{actor.addr.Hex(), "pending"}, false, &nonce)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: ethQuantity(c.t, nonce),
		Gas: 250000, GasFeeCap: big.NewInt(20e9), GasTipCap: big.NewInt(1e9), To: &actor.addr, Value: new(big.Int), Data: data})
	signed, err := wallet.SignEthereumIntent(c.ctx, unsigned, big.NewInt(etLocalTMaxFee))
	compactOK(c.t, err)
	h := ethSNPublish(c, q, unsigned, actor.addr, signed.Bytes())
	ethSNHostProof(c, seed.src, h)
	return h
}

func checkMixedFBalance(c *compactLive, got txcore.FullNativeOpening, expected []txcore.FullNativeAsset) {
	c.t.Helper()
	if len(got.Assets) != len(expected) {
		c.t.Fatal("funded F successor changed asset count")
	}
	for i, a := range got.Assets {
		b := expected[i]
		if a.Name != b.Name || a.Deploy != b.Deploy || a.Precision != b.Precision || a.Amount.Cmp(b.Amount) != 0 {
			c.t.Fatalf("funded F successor changed asset %s", b.Name.Ticker)
		}
	}
}

//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg"

	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// SignNativeMToETH exports one asset to an ETH M output. An explicit
// allocation returns change in the source T, C, M or F mode at native vout 1.
// Without an allocation it sweeps a single-asset T, C, M or F output.
func (c *IndexClient) SignNativeMToETH(ctx context.Context, w *HostWallet, source wire.OutPoint, to ETHMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	lock, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, to.Address)
	if err != nil {
		return nil, err
	}
	x := nativeExit{pay: pay, dest: accounteth.Chain, condition: lock, view: to.View, auth: to.Signature}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

// SignNativeBasketToBTC exports one asset to a real BTC M output.
// The optional allocation follows the same rules as SignNativeMToETH.
// Its script and invoice signature are wallet checks, not D3 fields.
func (c *IndexClient) SignNativeBasketToBTC(ctx context.Context, w *HostWallet, source wire.OutPoint, to BTCBasketDestination, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	if !c.semi.UsesBaskets() {
		return nil, indexapi.ErrUnsupported
	}
	recipient, err := btcAccountRecipient(to.Invoice.Address, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	x := nativeExit{pay: pay, dest: uint32(envelope.Regtest), condition: recipient.PkScript, view: to.Invoice.View, auth: to.Invoice.Signature, btc: &to}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

// SignNativeToBTCC and SignNativeToETHC consume a single native T, C, M or F
// input. A T, C, M or F can pay a positive allocation
// in smallest units. Change stays with the original owner in output 1.
// Without an allocation a single-asset input is consumed in full.
func (c *IndexClient) SignNativeToBTCC(ctx context.Context, w *HostWallet, p *txcore.CProver, source wire.OutPoint, to BTCMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	if p == nil {
		return nil, indexapi.ErrRequest
	}
	recipient, err := btcAccountRecipient(to.Address, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	x := nativeExit{credit: p, pay: pay, dest: uint32(envelope.Regtest), condition: recipient.PkScript, view: to.View, auth: to.Signature}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

func (c *IndexClient) SignNativeToETHC(ctx context.Context, w *HostWallet, p *txcore.CProver, source wire.OutPoint, to ETHMInvoice, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	if p == nil {
		return nil, indexapi.ErrRequest
	}
	lock, err := txcore.EncodeEthereumEOACondition(accounteth.Chain, to.Address)
	if err != nil {
		return nil, err
	}
	x := nativeExit{credit: p, pay: pay, dest: accounteth.Chain, condition: lock, view: to.View, auth: to.Signature}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

// SignNativeCreditExit funds one authenticated C increment with native inputs.
func (c *IndexClient) SignNativeCreditExit(ctx context.Context, w *HostWallet, p *txcore.CProver, sources []wire.OutPoint, pay txcore.SemiEntry, btc *BTCMInvoice, eth *ETHMInvoice) (*wire.NativeXAPSemiSpendFull, error) {
	if p == nil && len(sources) < 2 || len(sources) == 0 || (btc == nil) == (eth == nil) {
		return nil, indexapi.ErrRequest
	}
	x := nativeExit{credit: p, jointC: p == nil, pay: []txcore.SemiEntry{pay}}
	if btc != nil {
		recipient, e := btcAccountRecipient(btc.Address, &chaincfg.RegressionNetParams)
		if e != nil {
			return nil, e
		}
		x.dest, x.condition, x.view, x.auth = uint32(envelope.Regtest), recipient.PkScript, btc.View, btc.Signature
	} else {
		lock, e := txcore.EncodeEthereumEOACondition(accounteth.Chain, eth.Address)
		if e != nil {
			return nil, e
		}
		x.dest, x.condition, x.view, x.auth = accounteth.Chain, lock, eth.View, eth.Signature
	}
	return c.signNativeM(ctx, w, NativeMRequest{Source: sources[0], MoreInputs: sources[1:]}, &x)
}

// SignNativePrivateToT pays a BTC or ETH T account from one C, M or F
// predecessor. The route is the same D3 destination as PrepareNativeTExit.
// Only the selected amount becomes public. Omit pay for a single-asset sweep.
func (c *IndexClient) SignNativePrivateToT(ctx context.Context, w *HostWallet, source wire.OutPoint, route []byte, pay ...txcore.SemiEntry) (*wire.NativeXAPSemiSpendFull, error) {
	dest, condition, err := xwire.ParseXAPDescendD3(route)
	if err != nil {
		return nil, indexapi.ErrRequest
	}
	x := nativeExit{toT: true, pay: pay, dest: dest, condition: condition}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

// SignNativeExit uses all selected inputs for one foreign T or M receipt.
// Keep the same destination and invoice checks as the single-input helpers.
func (c *IndexClient) SignNativeExit(ctx context.Context, w *HostWallet, sources []wire.OutPoint, pay txcore.SemiEntry, route []byte, btc *BTCBasketDestination, eth *ETHMInvoice) (*wire.NativeXAPSemiSpendFull, error) {
	if len(sources) == 0 || c.semi == nil || !c.semi.UsesBaskets() {
		return nil, indexapi.ErrRequest
	}
	x := nativeExit{pay: []txcore.SemiEntry{pay}}
	var err error
	switch {
	case len(route) > 0 && btc == nil && eth == nil:
		x.toT = true
		x.dest, x.condition, err = xwire.ParseXAPDescendD3(route)
	case len(route) == 0 && btc != nil && eth == nil:
		recipient, e := btcAccountRecipient(btc.Invoice.Address, &chaincfg.RegressionNetParams)
		if e != nil {
			return nil, e
		}
		x.dest, x.condition, x.view, x.auth, x.btc = uint32(envelope.Regtest), recipient.PkScript, btc.Invoice.View, btc.Invoice.Signature, btc
	case len(route) == 0 && btc == nil && eth != nil:
		x.dest, x.view, x.auth = accounteth.Chain, eth.View, eth.Signature
		x.condition, err = txcore.EncodeEthereumEOACondition(x.dest, eth.Address)
	default:
		return nil, indexapi.ErrRequest
	}
	if err != nil {
		return nil, err
	}
	return c.signNativeM(ctx, w, NativeMRequest{Source: sources[0], MoreInputs: sources[1:]}, &x)
}

// SignJointFullExit uses the ordinary native basket proof for a single
// foreign F output funded by multiple physical prevouts of one wallet.
func (c *IndexClient) SignJointFullExit(ctx context.Context, w *HostWallet, ops []wire.OutPoint, pay txcore.SemiEntry, dest uint32, to PersonalRecipient) (*wire.NativeXAPSemiSpendFull, error) {
	if len(ops) < 2 {
		return nil, indexapi.ErrRequest
	}
	x := nativeExit{full: &to, dest: dest, pay: []txcore.SemiEntry{pay}}
	return c.signNativeM(ctx, w, NativeMRequest{Source: ops[0], MoreInputs: ops[1:]}, &x)
}

// An independent D3 consumes whole inputs without a fee input.
type nativeExit struct {
	full            *PersonalRecipient
	jointC          bool
	toT             bool
	pay             []txcore.SemiEntry
	dest            uint32
	condition, auth []byte
	view, payment   [32]byte
	btc             *BTCBasketDestination
	credit          *txcore.CProver
}

func (x *nativeExit) check(p *txscript.PlanM, v nativeTView) error {
	if len(x.pay) > 1 || len(x.pay) == 1 && (!xwire.NativeExitChangeEnabled || !p.UsesBaskets()) {
		return indexapi.ErrRequest
	}
	if !v.status.Rules.NativeM {
		return indexapi.ErrUnsupported
	}
	ctx := v.status.Rules.Bitcoin
	if x.toT {
		if !xwire.NativeExitChangeEnabled || !p.UsesBaskets() || x.dest != ctx.Chain && x.dest != accounteth.Chain {
			return indexapi.ErrUnsupported
		}
		script, err := xwire.EncodeXAPDescendD3Script(x.dest, x.condition)
		if err != nil {
			return err
		}
		if _, _, err := xwire.ParsePaymentD3Script(script); err != nil {
			return indexapi.ErrRequest
		}
		return nil
	}
	if x.full != nil {
		if x.full.Universe != ctx.Universe || x.dest != ctx.Chain && x.dest != accounteth.Chain || p.Full() == nil {
			return indexapi.ErrRequest
		}
		return (txcore.Recipient{OwnerRoot: x.full.Owner, View: x.full.ViewPublicKey}).Validate()
	}
	if x.credit != nil || x.jointC {
		rules := v.status.Rules
		if !p.UsesBaskets() || rules.CKey == "" || rules.UseC(p.CVerifier()) != nil || x.credit != nil && rules.UseC(x.credit.CVerifier) != nil {
			return indexapi.ErrUnsupported
		}
		lock, err := xwire.EncodeXAPDescendD3Script(x.dest, x.condition)
		if err != nil {
			return err
		}
		ctx.Chain = account.PlanNativeChain
		_, _, err = txcore.CExitTarget(ctx, p.AccountDomain(), lock, x.view, x.auth)
		return err
	}
	if x.dest == ctx.Chain {
		if p.UsesBaskets() {
			if x.btc == nil || x.btc.Point.Hash == (envelope.TxID{}) {
				return indexapi.ErrRequest
			}
			if err := txcore.CheckBTCInvoice(ctx, x.condition, x.view, x.auth); err != nil {
				return err
			}
			x.condition = envelope.AppendOutPoint(nil, x.btc.Point)
			x.payment = txcore.BTCSemiTargetPayment(x.btc.Point)
			return nil
		}
		h, err := txcore.BTCSemiPayment(x.condition)
		if err != nil {
			return err
		}
		x.payment = h
		return txcore.CheckBTCInvoice(ctx, x.condition, x.view, x.auth)
	}
	to, ok := xwire.EthereumSemiAddress(x.condition)
	domain, err := accounteth.HistoryDomain(v.status.Instance, v.status.Rules.ETHGenesis)
	if !ok || err != nil || domain != p.AccountDomain() || x.dest != accounteth.Chain {
		return indexapi.ErrInstance
	}
	ctx.Chain = x.dest
	x.payment = txcore.EthereumSemiLocalPayment(to)
	return accounteth.CheckInvoice(ctx, domain, to, x.view, x.auth)
}

func (x nativeExit) prepare(v txcore.View, p *txscript.PlanM, sources []nativeSemiInput, entry txcore.SemiEntry, sender [32]byte, prev *wire.TxOut, change []txcore.SemiEntry) (*wire.NativeXAPFrame, []byte, error) {
	slots := p.Slots()
	slot, err := xwire.ResolveChainSlot(slots, x.dest)
	if err != nil {
		return nil, nil, err
	}
	lock, err := xwire.EncodeXAPDescendD3Script(x.dest, x.condition)
	if err != nil {
		return nil, nil, err
	}
	source := sources[0].prev
	public := source.Output.Tier == txcore.TierTransparent
	if public && x.toT {
		return nil, nil, indexapi.ErrRequest
	}
	var back *wire.TxOut
	if public && len(change) > 0 {
		basket := make(wire.TxAssets, len(change))
		for i, a := range change {
			d, ok := v.NativeAssets[a.Name.Ticker]
			if !ok {
				return nil, nil, txcore.ErrUnavailable
			}
			basket[i].Name = a.Name
			basket[i].Amount.Value, basket[i].Amount.Precision = a.Amount, int(d.Precision)
		}
		back = wire.NewTxOut(0, basket, prev.PkScript)
		change = nil
	}
	ins := make([]*wire.TxIn, len(sources))
	for i, s := range sources {
		id := s.prev.ID
		op := wire.OutPoint{Hash: chainhash.Hash(id.Hash), Index: id.Index}
		ins[i] = wire.NewTxIn(&op, nil, nil)
	}
	if x.credit != nil {
		priors := make([]txcore.SemiPrevious, len(sources))
		for i, s := range sources {
			priors[i] = s.prev
		}
		var spend txcore.SemiOpening
		if sources[0].opening != nil {
			spend = *sources[0].opening
			defer clear(spend.Seed[:])
		}
		st, err := txcore.CExitInputs(v, priors, p.AccountDomain(), lock, x.view, entry.Name.Ticker, back)
		if err != nil {
			return nil, nil, err
		}
		if len(change) > 0 {
			if len(spend.Assets) == 1 && change[0].Name != entry.Name {
				return nil, nil, indexapi.ErrRequest
			}
			st, err = st.WithCExitReturn(source, entry.Name.Ticker)
			if err != nil {
				return nil, nil, err
			}
		}
		r, err := x.credit.ProveCExit(v, st, spend, sender, entry.Amount)
		if err != nil {
			return nil, nil, err
		}
		if r.Semi != nil {
			back, err = xwire.NewSemiReturn(prev.PkScript, p.Slot(), source.Output.NativeTicker, st.Semi.View, r.Semi.Commitment, r.Semi.ChangeCipher())
			if err != nil {
				return nil, nil, err
			}
		}
		frame, err := x.creditFrame(v, p, ins, lock, slot, entry.Name.Ticker, r, back)
		return frame, r.Proof, err
	}
	owner := prev.PkScript
	spends := make(map[envelope.OutPoint]txcore.SemiOpening)
	defer clear(spends)
	var layout txcore.SemiLayout
	body := txcore.TieredTransfer{Context: v.Context, Fee: new(big.Int), ExtraFee: new(big.Int)}
	shape := txcore.Shape{Operation: envelope.Transfer, Outputs: []int{1}}
	priors := make([]*txcore.SemiPrevious, len(sources))
	for i, s := range sources {
		o := s.prev.Output
		if o.Tier != source.Output.Tier || o.NativeTicker != source.Output.NativeTicker || public != (s.opening == nil) {
			return nil, nil, indexapi.ErrRequest
		}
		width := len(o.PublicAssets)
		if !public {
			width = len(s.opening.Assets)
			spends[s.prev.ID] = *s.opening
		}
		priors[i] = &sources[i].prev
		layout.Inputs = append(layout.Inputs, txcore.SemiInputLayout{Tier: s.prev.ProofTier(), Entries: width})
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: s.prev.ID, Sequence: ins[i].Sequence})
		shape.Inputs = append(shape.Inputs, width)
	}
	var openings []txcore.SemiOpening
	var pay *wire.TxOut
	if x.toT {
		def, ok := v.NativeAssets[entry.Name.Ticker]
		if !ok {
			return nil, nil, txcore.ErrUnavailable
		}
		basket := wire.TxAssets{{Name: entry.Name}}
		basket[0].Amount.Value, basket[0].Amount.Precision = new(big.Int).Set(entry.Amount), int(def.Precision)
		pay = wire.NewTxOut(0, basket, lock)
		layout.Transparent = []int{1}
		body.Outputs = []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: x.dest, PublicCondition: x.condition,
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: entry.Name.Ticker, Precision: def.Precision, Amount: basket[0].Amount.Value}}}}
	} else {
		next, err := nativeOpening(0, entry)
		if err != nil {
			return nil, nil, err
		}
		defer clear(next.Seed[:])
		openings = append(openings, next)
		layout.Groups = [][]int{{1}}
		body.Outputs = []txcore.TieredTransferOutput{{Tier: txcore.TierAssetHidden, SpendChain: x.dest,
			PaymentCommitment: x.payment, EncryptionKey: x.view}}
	}
	if back != nil {
		layout.Transparent = []int{len(back.Assets)}
		rows := make([]txcore.TieredPublicAsset, len(back.Assets))
		for i, a := range back.Assets {
			rows[i] = txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Precision: uint8(a.Amount.Precision), Amount: a.Amount.Value}
		}
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: v.Context.Chain, PublicCondition: owner, PublicAssets: rows})
		shape.Outputs = append(shape.Outputs, len(rows))
	} else if len(change) > 0 {
		group := len(layout.Groups)
		layout.Groups = append(layout.Groups, []int{len(change)})
		if source.Output.NativeTicker != "" {
			layout.CGroups = []int{group}
		}
		back, err := nativeOpening(1, change...)
		if err != nil {
			return nil, nil, err
		}
		defer clear(back.Seed[:])
		payment, err := txcore.BTCSemiPayment(owner)
		if err != nil || payment != source.Output.PaymentCommitment {
			return nil, nil, indexapi.ErrRequest
		}
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: v.Context.Chain,
			PaymentCommitment: payment, EncryptionKey: source.Output.EncryptionKey, NativeTicker: source.Output.NativeTicker, Group: uint32(group)})
		shape.Outputs = append(shape.Outputs, len(change))
		openings = append(openings, back)
	}
	defer clear(openings)
	prover := p.Verifiers().Lookup(layout.Relation())
	if prover == nil {
		return nil, nil, indexapi.ErrUnsupported
	}
	budget := prover.Budget()
	// No recovery material is created for an entirely public payout.
	sealed := body
	if len(openings) != 0 {
		draft, err := txcore.EncodeSemiTransfer(v, body, shape, budget, sender, openings)
		if err != nil {
			return nil, nil, err
		}
		sealed, err = txcore.DecodeTieredTransfer(draft, budget.Bytes)
		if err != nil {
			return nil, nil, err
		}
	}
	outputs := make([]*wire.TxOut, len(sealed.Outputs))
	for i, o := range sealed.Outputs {
		if i == 0 && pay != nil {
			outputs[i] = pay
			continue
		}
		if i == 1 {
			if back != nil {
				outputs[i] = back
				continue
			}
			lock, slot = owner, p.Slot()
		}
		r := sealed.Recovery[o.Group]
		data := xwire.NativeXAPSemiOutputData{
			EntryCount: uint64(o.EntryCount), EncryptionKey: o.EncryptionKey, Commitment: o.Commitment,
			Ephemeral: sealed.Ephemeral, Ciphertext: r.Ciphertext, Tag: r.Tag}
		if o.NativeTicker != "" {
			outputs[i], err = xwire.NewNativeCOutput(lock, slot, o.NativeTicker, data, budget.Bytes)
		} else {
			outputs[i], err = xwire.NewNativeXAPSemiOutput(lock, uint32(slot), data, budget.Bytes)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	frame, err := x.frame(v, p, ins, outputs...)
	if err != nil {
		return nil, nil, err
	}
	proof, err := prover.ProveNativeSemi(v, priors, frame.BaseBytes(), slots, spends, sender)
	if err != nil {
		return nil, nil, err
	}
	return frame, proof, nil
}

func (x nativeExit) creditFrame(v txcore.View, p *txscript.PlanM, ins []*wire.TxIn, lock []byte, slot byte, ticker string, r txcore.CReceipt, back *wire.TxOut) (*wire.NativeXAPFrame, error) {
	out, err := xwire.NewNativeCD3(lock, slot, ticker, x.view, r.Delta, r.Ephemeral, r.Cipher)
	if err != nil {
		return nil, err
	}
	if back != nil {
		return x.frame(v, p, ins, out, back)
	}
	return x.frame(v, p, ins, out)
}

// Use the existing native F witness. The tag binds the public D3 and
// any private return, or the C invoice and encrypted increment.
func (c *IndexClient) signFExit(ctx context.Context, v nativeTView, statuses []*NativeTStatus, ops []wire.OutPoint, keys *PersonalKeys, x nativeExit) (*wire.NativeXAPSemiSpendFull, error) {
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return nil, err
	}
	recipient, err := CompactRecipient(keys)
	if err != nil {
		return nil, err
	}
	sources := make([]txcore.NativeFSource, len(ops))
	spends := make([]txcore.BasketSpend, len(ops))
	defer clear(spends)
	for i, op := range ops {
		row := statuses[i].Outputs[op.Index]
		if row.Full == nil || row.Full.ID != (envelope.OutPoint{Hash: envelope.TxID(op.Hash), Index: op.Index}) {
			return nil, indexapi.ErrChanged
		}
		opening, e := c.openNativeF(v, book.View, statuses[i], op.Index, keys.ViewSecret, recipient.OwnerRoot)
		if e != nil {
			return nil, e
		}
		if opening.Recipient != recipient || opening.Rho != row.Full.Rho || len(opening.Assets) != row.Full.Entries || len(opening.Assets) == 0 {
			clear(opening.Seed[:])
			return nil, indexapi.ErrChanged
		}
		sources[i] = *row.Full
		spends[i] = txcore.BasketSpend{Seed: opening.Seed, Secret: keys.SpendSecret, Assets: fullEntries(opening).Assets}
		clear(opening.Seed[:])
	}
	if x.credit == nil {
		return c.signFBasketExit(ctx, v, book.View, sources, spends, recipient, keys.SenderRecovery, x)
	}
	if len(ops) != 1 {
		return nil, indexapi.ErrRequest
	}
	op, spend := ops[0], spends[0]
	defer clear(spend.Seed[:])
	defer clear(spend.Secret[:])
	row := statuses[0].Outputs[op.Index]
	if len(x.pay) == 0 && len(spend.Assets) != 1 {
		return nil, indexapi.ErrRequest
	}
	prior, err := c.semi.CExitPrior(book.View, op, row)
	if err != nil {
		return nil, err
	}
	a := spend.Assets[0]
	var change *txcore.Recipient
	if len(x.pay) > 0 {
		a = x.pay[0]
		left, e := txcore.FExitRemainder(spend.Assets, a)
		if e != nil {
			return nil, indexapi.ErrRequest
		}
		if len(left) > 0 {
			change = &recipient
		}
	}
	slot, err := xwire.ResolveChainSlot(c.semi.Slots(), x.dest)
	if err != nil {
		return nil, err
	}
	lock, err := xwire.EncodeXAPDescendD3Script(x.dest, x.condition)
	if err != nil {
		return nil, err
	}
	st, err := txcore.CExitStatement(book.View, prior, c.semi.AccountDomain(), lock, x.view, a.Name.Ticker, nil)
	if err != nil {
		return nil, err
	}
	if change != nil {
		st, err = st.WithFCExitReturn()
		if err != nil {
			return nil, err
		}
	}
	var base *wire.NativeXAPFrame
	digest := func(r txcore.CReceipt) ([32]byte, error) {
		var e error
		var back *wire.TxOut
		if r.Semi != nil {
			back, e = xwire.NewFCExitReturn(c.semi.Slot(), r.Semi.Commitment, r.Semi.ChangeCipher())
			if e != nil {
				return [32]byte{}, e
			}
		}
		base, e = x.creditFrame(book.View, c.semi, []*wire.TxIn{wire.NewTxIn(&op, nil, nil)}, lock, slot, a.Name.Ticker, r, back)
		if e != nil {
			return [32]byte{}, e
		}
		return c.semi.CExitDigest(base.BaseBytes(), row)
	}
	r, tag, err := x.credit.ProveFCExit(book.View, st, spend, a.Amount, change, keys.SenderRecovery, digest)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := min(c.semi.Verifiers().Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	return wire.EncodeNativeXAPSemiSpendFull(base.BaseBytes(), []wire.TxWitness{{tag[:]}}, r.Proof, v.native, wire.TxVersion, limit)
}

func (c *IndexClient) signFBasketExit(ctx context.Context, v nativeTView, book txcore.View, sources []txcore.NativeFSource,
	spends []txcore.BasketSpend, owner txcore.Recipient, sender [32]byte, x nativeExit) (*wire.NativeXAPSemiSpendFull, error) {
	left := make(basketAmounts)
	for _, spend := range spends {
		if err := left.collect(spend.Assets); err != nil {
			return nil, err
		}
	}
	pay := x.pay
	if len(pay) == 0 {
		var err error
		pay, err = left.remaining()
		if err != nil {
			return nil, err
		}
	}
	if len(pay) != 1 {
		return nil, indexapi.ErrRequest
	}
	if err := left.allocate(pay); err != nil {
		return nil, err
	}
	back, err := left.remaining()
	if err != nil {
		return nil, err
	}
	var receipt *txcore.BasketReceipt
	if len(back) != 0 {
		seed, e := nativeOpening(1)
		if e != nil {
			return nil, e
		}
		receipt = &txcore.BasketReceipt{Recipient: owner, Seed: seed.Seed, Assets: back}
		clear(seed.Seed[:])
		defer clear(receipt.Seed[:])
	}
	full := c.semi.Full()
	if full == nil {
		return nil, indexapi.ErrUnsupported
	}
	route, err := xwire.EncodeXAPDescendD3(x.dest, x.condition)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tier := txcore.TierTransparent
	target := txcore.BasketReceipt{Assets: pay}
	if !x.toT {
		seed, e := nativeOpening(0)
		if e != nil {
			return nil, e
		}
		tier = txcore.TierAssetHidden
		target.Recipient.View, target.Seed = x.view, seed.Seed
		clear(seed.Seed[:])
		defer clear(target.Seed[:])
	}
	base, w, err := full.Baskets.BuildNativeFExit(book, sources, spends, route, tier, target, receipt, sender, c.semi.Slots())
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := min(c.semi.Verifiers().Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	stacks := make([]wire.TxWitness, len(sources))
	stacks[0] = wire.TxWitness{w.AuthTag[:]}
	return wire.EncodeNativeXAPSemiSpendFull(base, stacks, w.Proof[:], v.native, wire.TxVersion, limit)
}

func (x nativeExit) frame(v txcore.View, p *txscript.PlanM, ins []*wire.TxIn, out ...*wire.TxOut) (*wire.NativeXAPFrame, error) {
	code, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, err
	}
	data := []byte{0, 0, 0}
	if x.credit != nil || !p.UsesBaskets() {
		data = append(data, x.auth...)
	}
	return wire.NewNativeXAPSpendBase(wire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: code}, wire.TxVersion,
		ins, out, data, 0, min(p.Verifiers().Budget().Bytes, indexapi.MaxSignedTransactionBytes))
}

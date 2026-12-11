package xap

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// SignBitcoinFullExport signs the native sats funding for a proved BTC F
// export. The private XAP input is the actual accepted virtual predecessor.
// The caller selects native sats funding from its own non-XAP coins.
func (c *IndexClient) SignBitcoinFullExport(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, v txcore.View, prior txcore.FullNativePrevious, proof *txcore.FullNativeMoveProof,
	carrier []byte, funding []BitcoinFeeInput, feeSat int64) (*wire.MsgTx, error) {
	if c == nil || ctx == nil || q.Validate() != nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		n.Policy == nil || v.Context != n.Policy.Instance() || w == nil || nilWallet(w.backend) ||
		base == nil || len(funding) >= indexapi.MaxItems || len(base.TxIn) != len(funding) ||
		feeSat <= 0 || feeSat > btcutil.MaxSatoshi {
		return nil, indexapi.ErrRequest
	}
	if _, err := proof.Verify(v, prior, carrier); err != nil {
		return nil, err
	}
	raw, err := txcore.PackBTCFullMove(carrier, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	tx, index, layout, err := appendBitcoinTransferCarrier(base, raw, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	parsed, err := txcore.ParseBTCMixedTransfer(layout, n.Budget.Bytes)
	if err != nil || !parsed.IsMixedFullMove() {
		return nil, indexapi.ErrRequest
	}
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: prior.ID.String()})
	if err != nil {
		return nil, err
	}
	if !pub.Current || pub.HostTxID != prior.HostTxID || pub.Chain != prior.Birth.Chain ||
		!q.ExpectedView.MatureBlock(pub.Chain, pub.Block) || !bytes.Equal(pub.Envelope, prior.Carrier) ||
		!bytes.Equal(pub.Base, prior.Base) {
		return nil, indexapi.ErrChanged
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(funding, script)
	if err != nil {
		return nil, err
	}
	ids := []string{prior.ID.String()}
	for i, id := range fund.points {
		if base.TxIn[i] == nil || base.TxIn[i].PreviousOutPoint != id || id == prior.ID {
			return nil, indexapi.ErrRequest
		}
		_, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: id.String()})
		if !errors.Is(err, indexapi.ErrNotFound) {
			if err == nil {
				err = indexapi.ErrRequest
			}
			return nil, err
		}
		ids = append(ids, id.String())
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{
		Query: q, Chain: v.Context.Chain, IDs: ids,
	}); err != nil {
		return nil, err
	}
	var totalOut int64
	for _, out := range tx.TxOut[:index] {
		totalOut += out.Value
	}
	if fund.total-totalOut != feeSat {
		return nil, indexapi.ErrRequest
	}
	signed, err := signBTCExact(ctx, w, tx, fund)
	if err != nil {
		return nil, err
	}
	mixed, err := txcore.ReadBTCFullMove(signed, index, v.Context, signed.TxHash(), signed.WitnessHash(), n.Slots, n.Budget.Bytes)
	if err != nil || !mixed.IsMixedFullMove() || !slices.Equal(mixed.Inputs(), []envelope.OutPoint{prior.ID}) {
		return nil, indexapi.ErrRequest
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	return signed, nil
}

// SignBitcoinSemiETHExport adds the M proof to the original BTC carrier
// and signs it with the wallet owning both selected physical inputs.
// The inputs must be mature, accepted Bitcoin outputs, including D3 receipts.
func (c *IndexClient) SignBitcoinSemiETHExport(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, view txcore.View, prover *txcore.SemiVerifier, body []byte,
	funding [2]BitcoinFeeInput, previous [2]txcore.SemiPrevious, opening txcore.SemiOpening,
	sender [32]byte, feeSat int64) (*wire.MsgTx, error) {
	return c.signBitcoinSemiExport(ctx, q, n, w, base, view, prover, body, nil, funding, previous, opening, sender, feeSat)
}

// SignBitcoinMixedSemiExport signs one physical M input and one physical T
// GAS input. Routes bind BTC change to its actual vout and leave every
// foreign M output virtual until registration.
func (c *IndexClient) SignBitcoinMixedSemiExport(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, view txcore.View, prover *txcore.SemiVerifier, body []byte, routes []uint64,
	funding [2]BitcoinFeeInput, previous [2]txcore.SemiPrevious, opening txcore.SemiOpening,
	sender [32]byte, feeSat int64) (*wire.MsgTx, error) {
	if len(routes) == 0 {
		return nil, indexapi.ErrRequest
	}
	return c.signBitcoinSemiExport(ctx, q, n, w, base, view, prover, body, routes, funding, previous, opening, sender, feeSat)
}

func (c *IndexClient) signBitcoinSemiExport(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, view txcore.View, prover *txcore.SemiVerifier, body []byte, routes []uint64,
	funding [2]BitcoinFeeInput, previous [2]txcore.SemiPrevious, opening txcore.SemiOpening,
	sender [32]byte, feeSat int64) (*wire.MsgTx, error) {
	if c == nil || ctx == nil || q.Validate() != nil || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || n.Policy == nil || view.Context != n.Policy.Instance() ||
		w == nil || nilWallet(w.backend) || base == nil || len(base.TxIn) != len(funding) ||
		prover == nil || prover.Budget() != n.Budget || feeSat <= 0 || feeSat > btcutil.MaxSatoshi {
		return nil, indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(funding[:], script)
	if err != nil {
		return nil, err
	}
	var ids [2]string
	for i, id := range fund.points {
		if previous[i].ID != id || base.TxIn[i] == nil || base.TxIn[i].PreviousOutPoint != id {
			return nil, indexapi.ErrRequest
		}
		ids[i] = id.String()
	}
	spent, err := c.Spent(ctx, indexapi.SpentRequest{Query: q, Chain: view.Context.Chain,
		IDs: ids[:], ResolveBTCD3: true})
	if err != nil {
		return nil, err
	}
	for i, id := range fund.points {
		p := previous[i]
		item := spent.Items[i]
		if item.Spent {
			return nil, ErrPersonalSpent
		}
		if item.RegistrationPending {
			return nil, indexapi.ErrNotReady
		}
		if len(item.BTCD3) != 0 {
			if len(item.BTCD3) != 1 {
				return nil, indexapi.ErrUnsupported // this proof spends one basket per physical input
			}
			binding := item.BTCD3[0]
			source, err := indexapi.ParseOutPoint(binding.Source)
			if err != nil || binding.Chain == view.Context.Chain || !view.Enabled[binding.Chain] ||
				!q.ExpectedView.MatureBlock(binding.Chain, binding.Block) || source.Index != p.Num ||
				!bytes.Equal(binding.PayScript, fund.txs[i].TxOut[id.Index].PkScript) {
				return nil, indexapi.ErrChanged
			}
			birth := view.Context
			if binding.Output.Tier == txcore.TierAssetHidden {
				birth.Chain = binding.Chain
				if binding.Output.PaymentCommitment != txcore.BTCSemiTargetPayment(id) {
					return nil, indexapi.ErrChanged
				}
			}
			if p.Context != birth || !reflect.DeepEqual(binding.Output, p.Output) {
				return nil, indexapi.ErrChanged
			}
			continue
		}
		if p.Context != view.Context {
			return nil, indexapi.ErrChanged
		}
		pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ids[i]})
		if err != nil {
			return nil, err
		}
		if !pub.Current || pub.System || pub.Chain != view.Context.Chain || pub.HostTxID != id.Hash.String() ||
			pub.Output != p.Num || !q.ExpectedView.MatureBlock(pub.Chain, pub.Block) {
			return nil, indexapi.ErrChanged
		}
		found := false
		for carrier := range fund.txs[i].TxOut {
			parent, err := txcore.ReadBTCTransfer(fund.txs[i], uint32(carrier), view.Context, n.Budget.Bytes)
			if err != nil || !bytes.Equal(parent.Payload, pub.Envelope) {
				continue
			}
			if found || uint64(p.Num) >= uint64(len(parent.Vouts)) || parent.Vouts[p.Num] != id.Index ||
				!reflect.DeepEqual(pub.BTCSettlement.EffectiveOutput(parent.Body.Outputs[p.Num]), p.Output) {
				return nil, indexapi.ErrChanged
			}
			found = true
		}
		if !found {
			return nil, indexapi.ErrChanged
		}
	}
	spends := map[envelope.OutPoint]txcore.SemiOpening{previous[0].ID: opening}
	var raw []byte
	if routes == nil {
		raw, err = prover.AttachBTCMixedSemiETHProof(view, body, previous[:], spends, sender)
	} else {
		raw, err = prover.AttachBTCMixedSemiExportProof(view, body, routes, previous[:], spends, sender)
	}
	if err != nil {
		return nil, err
	}
	tx, carrier, _, err := appendBitcoinTransferCarrier(base, raw, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	var totalOut int64
	for _, out := range tx.TxOut[:carrier] {
		totalOut += out.Value
	}
	if fund.total-totalOut != feeSat {
		return nil, indexapi.ErrRequest
	}
	signed, err := signBTCExact(ctx, w, tx, fund)
	if err != nil {
		return nil, err
	}
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, view.Context, signed.TxHash(), n.Budget.Bytes)
	if err != nil || !slices.Equal(mixed.Inputs(), fund.points) {
		return nil, indexapi.ErrRequest
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	return signed, nil
}

// SignBitcoinAssetExport spends a recipient's confirmed local transparent
// transfer outputs. The signed parent, its accepted canonical Base and exact
// physical payout are checked before constructing the cross-chain transfer.
func (c *IndexClient) SignBitcoinAssetExport(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, base *wire.MsgTx, body txcore.TieredTransfer, routes []uint64, funding []BitcoinFeeInput,
	gasRef asset.Ref, feeSat int64) (*wire.MsgTx, txcore.BTCMixedTransparentSource, error) {
	var zero txcore.BTCMixedTransparentSource
	if c == nil || ctx == nil || q.ExpectedView == nil || w == nil || n.Policy == nil || base == nil ||
		len(funding) == 0 || len(funding) > indexapi.MaxItems || len(funding) != len(body.Inputs) || len(funding) != len(base.TxIn) {
		return nil, zero, indexapi.ErrRequest
	}
	btc := n.Policy.Instance().Chain
	view, snapshot, err := c.CompactPublicDeploymentView(ctx, q, btc, []asset.Ref{gasRef}, n)
	if err != nil {
		return nil, zero, err
	}
	if !view.GasReady || view.Policy.GasRef != gasRef || view.Context != body.Context {
		return nil, zero, indexapi.ErrInstance
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, zero, err
	}
	fund, err := readBTCFees(funding, script)
	if err != nil {
		return nil, zero, err
	}
	prev := make([]txcore.SemiPrevious, len(funding))
	ids := make([]string, len(prev))
	for i, id := range fund.points {
		if base.TxIn[i] == nil || base.TxIn[i].PreviousOutPoint != id || body.Inputs[i].PreviousOutPoint != id {
			return nil, zero, indexapi.ErrRequest
		}
		ids[i] = id.String()
		pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ids[i]})
		if err != nil {
			return nil, zero, err
		}
		if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != id.Hash.String() {
			return nil, zero, indexapi.ErrChanged
		}
		if !q.ExpectedView.MatureBlock(btc, pub.Block) {
			return nil, zero, ErrPersonalImmature
		}
		host := fund.txs[i]
		found := false
		for carrier := range host.TxOut {
			p, err := txcore.ReadBTCTransfer(host, uint32(carrier), view.Context, n.Budget.Bytes)
			if err != nil || !bytes.Equal(pub.Envelope, p.Payload) {
				continue
			}
			if found || uint64(pub.Output) >= uint64(len(p.Vouts)) || p.Vouts[pub.Output] != id.Index {
				return nil, zero, indexapi.ErrRequest
			}
			tx, err := txcore.ReconstructBTCTransparentTransaction(host, uint32(carrier), view.Context, nil, n.Budget.Bytes)
			if err != nil {
				return nil, zero, err
			}
			frame, err := tx.BuildFrame(nil, n.Budget.Bytes, false)
			if err != nil || !bytes.Equal(pub.Base, frame.BaseBytes()) {
				return nil, zero, indexapi.ErrChanged
			}
			xid, _, err := p.CanonicalTransparentIDs(view.Context, id.Hash, pub.Base, n.Budget.Bytes)
			if err != nil || pub.TxID != xid.String() {
				return nil, zero, indexapi.ErrChanged
			}
			desc := pub.BTCSettlement.EffectiveOutput(p.Body.Outputs[pub.Output])
			if desc.Tier != txcore.TierTransparent || desc.SpendChain != btc || !bytes.Equal(desc.PublicCondition, script) {
				return nil, zero, indexapi.ErrRequest
			}
			for _, a := range desc.PublicAssets {
				if _, ok := view.NativeDeployments[a.Ticker]; !ok {
					d, err := c.ResolvePublicDeployment(ctx, indexapi.NameRequest{Query: q, Name: a.Ticker, TickerOnly: true, Chain: &btc}, n)
					if err != nil {
						return nil, zero, err
					}
					view.NativeDeployments[a.Ticker] = txcore.NativeDeployment{HostChain: d.Origin.Chain, HostTxID: d.Origin.HostTxID}
					view.NativeAssets[a.Ticker] = txcore.Asset{Precision: d.Terms.Precision}
				}
				if view.NativeAssets[a.Ticker].Precision != a.Precision {
					return nil, zero, indexapi.ErrChanged
				}
			}
			prev[i] = txcore.SemiPrevious{ID: id, Context: view.Context, Num: pub.Output, Output: desc}
			found = true
		}
		if !found {
			return nil, zero, indexapi.ErrUnsupported
		}
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: btc, IDs: ids}); err != nil {
		return nil, zero, err
	}
	return c.signBitcoinExport(ctx, n, w, base, body, routes, funding, feeSat, view, prev, snapshot.View)
}

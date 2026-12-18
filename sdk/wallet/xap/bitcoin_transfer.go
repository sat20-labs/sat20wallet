package xap

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BitcoinETHRegistration constructs the SatoshiNet registration from the
// output of VerifyTransparentSource. The current combined D3 carrier names
// one Ethereum recipient and creates no intermediate SatoshiNet balance.
func BitcoinETHRegistration(source txcore.BTCMixedTransparentSource) (*snwire.MsgTx, error) {
	if source.Context.Chain != uint32(sncommon.DevXAPBTCChain) || source.HostTxID == (envelope.TxID{}) {
		return nil, indexapi.ErrUnsupported
	}
	var target []byte
	for _, route := range source.Outputs {
		out := route.Descriptor
		if route.Physical && out.SpendChain == source.Context.Chain {
			continue
		}
		if target != nil || route.Physical || out.SpendChain != uint32(sncommon.DevXAPETHChain) {
			return nil, indexapi.ErrUnsupported
		}
		if _, err := txcore.DecodeEthereumEOACondition(out.SpendChain, out); err != nil {
			return nil, err
		}
		target = out.PublicCondition
	}
	if target == nil {
		return nil, indexapi.ErrRequest
	}
	return btcETHRegistrationTx(source.Context.Chain, source.HostTxID, target)
}

// BitcoinSemiETHRegistration prepares the same single combined registration
// for the M and GAS outputs of the already signed original BTC transaction.
func BitcoinSemiETHRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32, maxBytes int) (*snwire.MsgTx, error) {
	if ctx.Chain != uint32(sncommon.DevXAPBTCChain) || signed == nil {
		return nil, indexapi.ErrRequest
	}
	h := signed.TxHash()
	b, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, h, maxBytes)
	if err != nil {
		return nil, err
	}
	recipient, ok := b.SemiETHRecipient()
	if !ok {
		return nil, indexapi.ErrUnsupported
	}
	lock, err := txcore.EncodeEthereumEOACondition(uint32(sncommon.DevXAPETHChain), recipient)
	if err != nil {
		return nil, err
	}
	return btcETHRegistrationTx(ctx.Chain, h, lock)
}

// BitcoinFullETHRegistration names the original signed BTC F move. R is
// stock metadata and carries no second copy of its private output.
func BitcoinFullETHRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	slots map[byte]uint32, maxBytes int) (*snwire.MsgTx, error) {
	if ctx.Chain != uint32(sncommon.DevXAPBTCChain) || signed == nil {
		return nil, indexapi.ErrRequest
	}
	h := signed.TxHash()
	b, err := txcore.ReadBTCFullMove(signed, carrier, ctx, h, signed.WitnessHash(), slots, maxBytes)
	if err != nil {
		return nil, err
	}
	out, ok := b.FullMoveOutput()
	if !ok || out.Descriptor.SpendChain != uint32(sncommon.DevXAPETHChain) {
		return nil, indexapi.ErrUnsupported
	}
	return btcETHRegistrationTx(ctx.Chain, h, nil)
}

func btcETHRegistrationTx(source uint32, h envelope.TxID, target []byte) (*snwire.MsgTx, error) {
	slices.Reverse(h[:]) // ASCEND uses the Bitcoin hash in display order.
	return combinedAnchor(source, uint32(sncommon.DevXAPETHChain), h, target)
}

func combinedAnchor(source, destination uint32, host [32]byte, target []byte) (*snwire.MsgTx, error) {
	tag, err := envelope.EncodeChainTag(source)
	if err != nil {
		return nil, err
	}
	ascend, err := sncommon.EncodePureXAPAscendScript(append(tag[:], host[:]...))
	if err != nil {
		return nil, err
	}
	d3, err := sncommon.DescendD3Script(sncommon.DescendD3Payload{Destination: uint16(destination), Kind: sncommon.DescendD3XAP, PayScript: target})
	if err != nil {
		return nil, err
	}
	tx := snwire.NewMsgTx(snwire.TxVersion)
	in := snwire.NewTxIn(&snwire.OutPoint{Index: snwire.AnchorTxOutIndex}, ascend, nil)
	in.Sequence = snwire.AnchorTxOutIndex
	tx.AddTxIn(in)
	tx.AddTxOut(snwire.NewTxOut(0, nil, d3))
	return tx, nil
}

// BuildRegtestBitcoinTransfer adds one carrier to a reviewed, unsigned native
// funding plan. Body is the canonical XAP non-witness transaction. Vouts are
// real BTC output indices in XAP logical output order; actual vout 0 is valid.
// Proof, if supplied, is the exact witness for this already-routed body.
//
// This is only the current Bitcoin regtest physical T/M adapter. It checks
// the intended scripts and declared physical outpoints without modifying the
// native inputs, sats or change. Routed outputs must carry positive native
// sats for the wallet's supported prevout path; relay policy is separate.
// It does not authenticate predecessor assets or maturity, validate proof
// arithmetic and fees, sign, submit, or return a final H, P or asset outpoint.
// The caller owns the returned transaction; do not change a reviewed plan
// without rechecking it. No input arguments may be mutated during the call.
func BuildRegtestBitcoinTransfer(base *wire.MsgTx, ctx envelope.Context, body []byte,
	vouts []uint32, proof []byte, maxBytes int) (*wire.MsgTx, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || ctx.Chain != regtest || ctx.Universe == ([32]byte{}) ||
		maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCTransfer(body, vouts, proof, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, e, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	routed, err := txcore.ParseBTCTransfer(e, maxBytes)
	if err != nil {
		return nil, err
	}
	if routed.Body.Context != ctx || !bytes.Equal(routed.BodyBytes, body) ||
		!slices.Equal(routed.Vouts, vouts) || !bytes.Equal(e.Proofs, proof) {
		return nil, indexapi.ErrRequest
	}
	// Reuse the same actual-host binding as ReadBTCTransfer without deriving
	// its hosted TxID from a transaction that has not gone through signing.
	scripts, err := txcore.MatchBTCTransferVouts(tx, carrier, routed.Body, routed.Vouts)
	if err != nil {
		return nil, err
	}
	for i, script := range scripts {
		if !txscript.IsPayToTaproot(script) {
			return nil, errors.New("current Bitcoin regtest transfer requires P2TR asset outputs")
		}
		if tx.TxOut[routed.Vouts[i]].Value <= 0 {
			return nil, errors.New("Bitcoin regtest asset outputs must carry positive native sats")
		}
		if routed.Body.Outputs[i].Tier == txcore.TierAssetHidden && len(e.Proofs) == 0 {
			return nil, errors.New("Bitcoin semi-private output requires its transfer proof")
		}
	}
	// T-only outputs may still spend M inputs. The authenticated originals,
	// not the output tiers or an optional witness, select the proof relation.
	return tx, nil
}

// BuildRegtestBitcoinMixedTransparentTransfer adds exactly one carrier to a
// reviewed, unsigned single-wallet Bitcoin plan. nativeInputs are the raw
// prevouts in vin order, including the declared physical XAP inputs. They
// are not assumed to be asset-free. hostFeeSat is the separate, exact BTC fee.
// The explicit routes use vout+1 for local T and zero for foreign, virtual T.
// A zero route never creates or matches a Bitcoin output. Enabled comes
// from the selected instance, not the destination or the body.
//
// The wallet's P2TR script and raw parents are consistency checks, not proof
// of authority, source maturity or current spendability. The caller must
// select eligible T predecessors and check actual XAP fees and conservation
// separately. This does not sign, register, submit, or compute final H/P.
// No input arguments may be mutated during this call.
func BuildRegtestBitcoinMixedTransparentTransfer(base *wire.MsgTx, ctx envelope.Context, t txcore.TieredTransfer,
	routes []uint64, enabled map[uint32]bool, w *HostWallet, nativeInputs []BitcoinFeeInput, hostFeeSat int64, maxBytes int) (*wire.MsgTx, error) {
	return buildMixedT(base, ctx, t, routes, enabled, w, nativeInputs, hostFeeSat, maxBytes, nil)
}

func buildMixedT(base *wire.MsgTx, ctx envelope.Context, t txcore.TieredTransfer, routes []uint64, enabled map[uint32]bool,
	w *HostWallet, nativeInputs []BitcoinFeeInput, hostFeeSat int64, maxBytes int, pack func(*wire.MsgTx, *txcore.BTCMixedLayout, int) ([]byte, error)) (*wire.MsgTx, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || w == nil || ctx.Chain != regtest || maxBytes <= 0 || maxBytes > indexapi.MaxBytes ||
		len(nativeInputs) == 0 || len(nativeInputs) != len(base.TxIn) ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi || t.Fee == nil || t.Fee.Sign() <= 0 {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCMixedTransparentTransfer(ctx, t, routes, enabled, maxBytes)
	if err != nil {
		return nil, err
	}
	e, err := envelope.Decode(raw, maxBytes)
	if err != nil {
		return nil, err
	}
	layout, err := txcore.ParseBTCMixedTransfer(e, maxBytes)
	if err != nil {
		return nil, err
	}
	if pack != nil {
		raw, err = pack(base, layout, maxBytes)
		if err != nil {
			return nil, err
		}
	}
	tx, carrier, _, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	if btcSignedTBytes(tx) > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	allocations := layout.Routes()
	if layout.Body.Context != ctx || len(e.Authorization) != 0 || len(e.Proofs) != 0 ||
		!slices.Equal(allocations, routes) || layout.Body.Fee.Cmp(t.Fee) != 0 || layout.Body.ExtraFee.Cmp(t.ExtraFee) != 0 {
		return nil, indexapi.ErrRequest
	}
	for i, route := range allocations {
		if route == 0 {
			continue // virtual only; actual Bitcoin vout 0 has route 1
		}
		vout := route - 1
		if vout >= uint64(carrier) {
			return nil, indexapi.ErrRequest
		}
		out := tx.TxOut[vout]
		if out.Value <= 0 || !txscript.IsPayToTaproot(out.PkScript) ||
			!bytes.Equal(out.PkScript, layout.Body.Outputs[i].PublicCondition) {
			return nil, indexapi.ErrRequest
		}
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(nativeInputs, script)
	if err != nil {
		return nil, err
	}
	native := make(map[envelope.OutPoint]bool, len(fund.points))
	for i, id := range fund.points {
		if tx.TxIn[i].PreviousOutPoint != id {
			return nil, indexapi.ErrRequest
		}
		native[id] = true
	}
	for _, in := range layout.Body.Inputs {
		id := in.PreviousOutPoint
		if id.Hash == (envelope.TxID{}) || !native[id] {
			return nil, indexapi.ErrRequest
		}
		delete(native, id)
	}
	var totalOut int64
	for _, out := range tx.TxOut[:carrier] {
		totalOut += out.Value // appendBitcoinTransferCarrier already bounded the sum
	}
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return nil, errors.New("Bitcoin mixed transfer does not match the reviewed native fee")
	}
	return tx, nil
}

// SignBitcoinGasExport signs a reviewed transparent payment from mature BTC
// GAS mint outputs. The wallet checks the actual Bitcoin funding, XAP fee,
// change and recipients against one pinned index view before releasing H.
func (c *IndexClient) SignBitcoinGasExport(ctx context.Context, q indexapi.Query, network CompactNetwork,
	w *HostWallet, base *wire.MsgTx, body txcore.TieredTransfer, routes []uint64, inputs []BitcoinFeeInput,
	feeSat int64) (*wire.MsgTx, txcore.BTCMixedTransparentSource, error) {
	var zero txcore.BTCMixedTransparentSource
	if ctx == nil || len(body.Inputs) == 0 || len(body.Inputs) != len(inputs) || len(inputs) > indexapi.MaxItems {
		return nil, zero, indexapi.ErrRequest
	}
	ids := make([]envelope.OutPoint, len(inputs))
	for i, in := range body.Inputs {
		ids[i] = in.PreviousOutPoint
	}
	facts, err := c.ReadRegtestBitcoinPublicDeployInputs(ctx, q, network, base, inputs, ids, w)
	if err != nil {
		return nil, zero, err
	}
	return c.signBitcoinExport(ctx, network, w, base, body, routes, inputs, feeSat, facts.TermsView, facts.Previous, facts.Snapshot)
}

func (c *IndexClient) signBitcoinExport(ctx context.Context, network CompactNetwork, w *HostWallet,
	base *wire.MsgTx, body txcore.TieredTransfer, routes []uint64, inputs []BitcoinFeeInput, feeSat int64,
	view txcore.View, previous []txcore.SemiPrevious, snapshot indexapi.View) (*wire.MsgTx, txcore.BTCMixedTransparentSource, error) {
	var zero txcore.BTCMixedTransparentSource
	draft, err := BuildRegtestBitcoinMixedTransparentTransfer(base, view.Context, body, routes,
		view.Enabled, w, inputs, feeSat, network.Budget.Bytes)
	if err != nil {
		return nil, zero, err
	}
	prev := make([]txcore.BTCMixedTransparentPrevious, len(previous))
	bonded := make(map[envelope.OutPoint]bool, len(previous))
	for i, record := range previous {
		prev[i] = txcore.BTCMixedTransparentPrevious{Record: record, Physical: true, PkScript: record.Output.PublicCondition}
		bonded[record.ID] = true
	}
	fund, err := readBTCFees(inputs, prev[0].PkScript)
	if err != nil {
		return nil, zero, err
	}
	signed, err := signBTCExact(ctx, w, draft, fund)
	if err != nil {
		return nil, zero, err
	}
	mixed, err := txcore.ReadBTCMixedTransfer(signed, uint32(len(base.TxOut)), view.Context, signed.TxHash(), network.Budget.Bytes)
	if err != nil {
		return nil, zero, err
	}
	terms, err := mixed.VerifyTransparentSource(view, prev, bonded, network.Budget)
	if err != nil {
		return nil, zero, err
	}
	if err = c.current(ctx, snapshot); err != nil {
		return nil, zero, err
	}
	return signed, terms, nil
}

func appendBitcoinTransferCarrier(base *wire.MsgTx, raw []byte, maxBytes int) (*wire.MsgTx, uint32, envelope.Envelope, error) {
	var zero envelope.Envelope
	tx, err := appendBTCGasCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, 0, zero, err
	}
	carrier := len(base.TxOut) // append-only convention, not a consensus rule
	if len(tx.TxOut) != carrier+1 || tx.TxOut[carrier].Value != 0 {
		return nil, 0, zero, indexapi.ErrRequest
	}
	// Compare exact native bytes without the single appended output. This
	// covers input order and sequence, payout values and scripts, and change.
	prefix := *tx
	prefix.TxOut = prefix.TxOut[:carrier]
	var expected, actual bytes.Buffer
	if base.SerializeNoWitness(&expected) != nil || prefix.SerializeNoWitness(&actual) != nil ||
		!bytes.Equal(expected.Bytes(), actual.Bytes()) {
		return nil, 0, zero, indexapi.ErrRequest
	}
	payload, found, err := chainindex.OPReturn(tx.TxOut[carrier].PkScript, maxBytes)
	if err != nil || !found || !bytes.Equal(payload, raw) {
		return nil, 0, zero, indexapi.ErrRequest
	}
	e, err := envelope.Decode(payload, maxBytes)
	if err != nil {
		return nil, 0, zero, err
	}
	return tx, uint32(carrier), e, nil
}

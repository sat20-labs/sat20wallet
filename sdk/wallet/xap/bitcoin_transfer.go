package xap

import (
	"bytes"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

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
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || w == nil || ctx.Chain != regtest || maxBytes <= 0 || maxBytes > indexapi.MaxBytes ||
		len(nativeInputs) == 0 || len(nativeInputs) > indexapi.MaxItems || len(nativeInputs) != len(base.TxIn) ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi || t.Fee == nil || t.Fee.Sign() <= 0 {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCMixedTransparentTransfer(ctx, t, routes, enabled, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, e, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	layout, err := txcore.ParseBTCMixedTransfer(e, maxBytes)
	if err != nil {
		return nil, err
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
		id, long := in.PreviousOutPoint.Long()
		if !long || !native[id] {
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

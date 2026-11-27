package xap

import (
	"bytes"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BuildRegtestBitcoinPrivateMint appends one carrier to an already reviewed
// unsigned BTC template. completedBase is the exact MINT Base used for proof;
// both bytes are supplied, never generated here. Routes stay in logical order:
// real vout+1 for M and T Gas change, and zero for the virtual F payout.
// Funding is the exact original Bitcoin parents in native vin order. This
// wallet path supports only explicit single-wallet P2TR Gas inputs and uses
// the existing BTC template requirement of at least one native output before
// the carrier. An F payout is never that output.
//
// This is a native layout/fee check, not proof verification, XAP eligibility,
// an issuance quote or a current spend check. It calls no wallet backend or
// node, does not sign or submit, and returns no final H/P. Do not mutate inputs
// during the call.
func BuildRegtestBitcoinPrivateMint(base *wire.MsgTx, ctx envelope.Context, completedBase []byte,
	routes []uint64, proof []byte, w *HostWallet, funding []BitcoinFeeInput, hostFeeSat int64, maxBytes int) (*wire.MsgTx, error) {
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || w == nil || ctx.Chain != btc || ctx.Universe == ([32]byte{}) ||
		maxBytes <= 0 || maxBytes > indexapi.MaxBytes || len(completedBase) == 0 || len(completedBase) > maxBytes ||
		len(funding) == 0 || len(funding) > indexapi.MaxItems || len(funding) != len(base.TxIn) ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi {
		return nil, indexapi.ErrRequest
	}
	left := indexapi.MaxFeeTransactionBytes
	for _, in := range funding {
		if len(in.PreviousTransaction) == 0 || len(in.PreviousTransaction) > left {
			return nil, indexapi.ErrTooLarge
		}
		left -= len(in.PreviousTransaction)
	}
	body, err := txcore.DecodePrivateMintBody(completedBase, ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	raw, err := txcore.PackBTCPrivateMint(body, routes, proof, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, _, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	mint, err := txcore.ParseBTCPrivateMint(raw, ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	allocations, inputs := mint.Routes(), mint.GasInputs()
	if !bytes.Equal(mint.BodyBytes(), completedBase) || !bytes.Equal(mint.Proof(), proof) ||
		!slices.Equal(allocations, routes) || len(inputs) != len(funding) {
		return nil, indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(funding, script)
	if err != nil {
		return nil, err
	}
	native := make(map[envelope.OutPoint]bool, len(fund.points))
	for i, id := range fund.points {
		if id.Hash == (envelope.TxID{}) || tx.TxIn[i].PreviousOutPoint != id {
			return nil, indexapi.ErrRequest
		}
		native[id] = true // readBTCFees rejects duplicate parents
	}
	for _, id := range inputs {
		if !native[id] {
			return nil, indexapi.ErrRequest
		}
		delete(native, id) // no undeclared native vin; the two orders may differ
	}

	// Match only the physical routes without changing the Base in the carrier.
	// The parser has already required route zero exclusively for the F payout.
	physical := body.TieredTransfer
	physical.Outputs = nil
	vouts := make([]uint32, 0, len(allocations))
	for i, route := range allocations {
		if route == 0 {
			continue
		}
		if route-1 >= uint64(carrier) {
			return nil, indexapi.ErrRequest
		}
		vouts = append(vouts, uint32(route-1))
		physical.Outputs = append(physical.Outputs, body.Outputs[i])
	}
	if len(vouts) != 0 {
		scripts, err := txcore.MatchBTCTransferVouts(tx, carrier, physical, vouts)
		if err != nil {
			return nil, err
		}
		for i, script := range scripts {
			if !txscript.IsPayToTaproot(script) || tx.TxOut[vouts[i]].Value <= 0 {
				return nil, errors.New("Bitcoin private mint physical routes need positive sats and P2TR scripts")
			}
		}
	}
	var totalOut int64
	for _, out := range tx.TxOut[:carrier] {
		if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
			return nil, indexapi.ErrRequest
		}
		totalOut += out.Value // sum bounded by appendBitcoinTransferCarrier
	}
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return nil, errors.New("Bitcoin private mint does not match the reviewed native fee")
	}
	return tx, nil
}

package xap

import (
	"slices"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/indexer/common"
)

// BuildRegtestBitcoinPaidMint appends one XAP carrier to a reviewed, unsigned
// Bitcoin regtest funding plan. The mint and optional Gas change must pay to
// explicit real P2TR vouts with positive native sats, including vout 0. Change
// must use a separate vout even if its script equals the mint's; nil means no
// change, not shared or automatically calculated change. The native inputs,
// payouts and sats are unchanged. Only this wallet draft puts the carrier last.
//
// This verifies the wire and native layout, not the accepted deployment,
// input balances, eligibility, exact XAP Gas, or the Bitcoin fee and relay
// policy. It neither signs nor submits and does not derive a final H or P.
// No input arguments may be mutated during the call.
func BuildRegtestBitcoinPaidMint(base *wire.MsgTx, ctx envelope.Context, ticker string,
	gasInputs []envelope.OutPoint, routing txcore.BTCPaidMintRouting, amounts []common.Decimal, maxBytes int) (*wire.MsgTx, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || ctx.Chain != regtest || ctx.Universe == ([32]byte{}) ||
		maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	raw, err := txcore.PackBTCPaidMint(ctx, ticker, gasInputs, routing, amounts, maxBytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, e, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	mint, err := txcore.ParseBTCPaidMint(e, maxBytes)
	if err != nil {
		return nil, err
	}
	actual := mint.Routing()
	if mint.Context() != ctx || mint.Ticker() != ticker || !slices.Equal(mint.GasInputs(), gasInputs) ||
		actual.MintVout != routing.MintVout || (actual.ChangeVout == nil) != (routing.ChangeVout == nil) ||
		(actual.ChangeVout != nil && *actual.ChangeVout != *routing.ChangeVout) {
		return nil, indexapi.ErrRequest
	}
	for _, out := range tx.TxOut[:carrier] {
		if len(out.PkScript) != 0 && out.PkScript[0] == txscript.OP_RETURN {
			return nil, indexapi.ErrRequest // this wallet prepares exactly one OP_RETURN
		}
	}
	native := make(map[envelope.OutPoint]struct{}, len(tx.TxIn))
	for _, in := range tx.TxIn {
		id := in.PreviousOutPoint
		if _, duplicate := native[id]; id.Hash == (envelope.TxID{}) || duplicate {
			return nil, indexapi.ErrRequest
		}
		native[id] = struct{}{}
	}
	// The order of the encoded Gas refs is preserved independently of native
	// vin order. Other native funding inputs are not presumed asset-free.
	for _, id := range gasInputs {
		if _, present := native[id]; !present {
			return nil, indexapi.ErrRequest
		}
	}

	validPayout := func(vout uint32) bool {
		if vout >= carrier {
			return false
		}
		out := tx.TxOut[vout]
		return out.Value > 0 && txscript.IsPayToTaproot(out.PkScript)
	}
	if !validPayout(actual.MintVout) || actual.ChangeVout != nil && !validPayout(*actual.ChangeVout) {
		return nil, indexapi.ErrRequest
	}
	return tx, nil
}

package xap

import (
	"errors"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BuildRegtestBitcoinFullMintSpend appends the exact F MINT re-spend carrier
// to a reviewed, witnessless Bitcoin regtest plan. The XAP inputs stay in
// their original order: virtual F P:0 and physical T Gas H:vout. Only the
// latter is a native input in this wallet profile. The existing vouts are
// the real T payment and optional T Gas change, in logical output order.
//
// gasFact must already be authenticated in the selected native view, e.g.
// QueryFeeFacts checked against the pinned BTC tip. The exact previous
// transaction binds its script and value to H:vout for later signBTCExact;
// this function neither signs nor checks live spendability, XAP Gas
// eligibility, F origin, or proof/owner authorization. hostFeeSat is the
// separately reviewed native fee, not the XAP Gas charge. No input argument
// may be mutated during the call.
func BuildRegtestBitcoinFullMintSpend(base *wire.MsgTx, ctx envelope.Context, proven envelope.Envelope,
	vouts []uint32, gas BitcoinFeeInput, gasFact indexapi.FeeOutput, hostFeeSat int64, maxBytes int) (*wire.MsgTx, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || len(base.TxIn) != 1 || ctx.Chain != regtest || maxBytes <= 0 || maxBytes > indexapi.MaxBytes ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi || gas.OutputIndex != gasFact.OutputIndex ||
		!gasFact.Unspent || !txscript.IsPayToTaproot(gasFact.PkScript) {
		return nil, indexapi.ErrRequest
	}
	// The profile-specific packer round-trips the complete Base, allocation
	// tail, single F authorization tag and proof. Do not try a T/M parser.
	raw, err := txcore.PackBTCFullMintSpend(ctx, proven, vouts, maxBytes)
	if err != nil {
		return nil, err
	}
	body, err := txcore.DecodeTieredTransfer(proven.Data, maxBytes)
	if err != nil {
		return nil, err
	}
	if len(body.Inputs) != 2 {
		return nil, indexapi.ErrRequest
	}
	virtual := body.Inputs[0].PreviousOutPoint
	gasID := body.Inputs[1].PreviousOutPoint
	if virtual.Hash == (envelope.TxID{}) || gasID.Hash == (envelope.TxID{}) || virtual == gasID {
		return nil, indexapi.ErrRequest
	}
	fund, err := readBTCFees([]BitcoinFeeInput{gas}, gasFact.PkScript)
	if err != nil {
		return nil, err
	}
	value, err := indexapi.DecimalUint(gasFact.ValueSat)
	if err != nil || value != uint64(fund.total) || fund.points[0] != gasID || fund.points[0].Hash.String() != gasFact.HostTxID {
		return nil, errors.New("Bitcoin F MINT re-spend Gas prevout does not match the reviewed native output")
	}

	tx, carrier, _, err := appendBitcoinTransferCarrier(base, raw, maxBytes)
	if err != nil {
		return nil, err
	}
	// The existing matcher checks that the given inputs are physical and
	// that each route pays its exact script. Give it only the physical Gas
	// reference; the body in the carrier still contains both inputs.
	physical := body
	physical.Inputs = body.Inputs[1:]
	if _, err = txcore.MatchBTCTransferVouts(tx, carrier, physical, vouts); err != nil {
		return nil, err
	}
	for _, vout := range vouts {
		if tx.TxOut[vout].Value <= 0 {
			return nil, errors.New("Bitcoin F MINT re-spend asset outputs must carry positive native sats")
		}
	}
	var totalOut int64
	for _, out := range tx.TxOut[:carrier] {
		if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
			return nil, indexapi.ErrRequest // one OP_RETURN in this wallet plan
		}
		totalOut += out.Value // bounded by appendBitcoinTransferCarrier
	}
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return nil, errors.New("Bitcoin F MINT re-spend does not match the reviewed native fee")
	}
	return tx, nil
}

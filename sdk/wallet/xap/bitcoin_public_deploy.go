package xap

import (
	"bytes"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BuildRegtestBitcoinPublicDeploy appends the existing ordinary paid DEPLOY
// carrier to a reviewed unsigned, single-wallet BTC regtest funding plan.
// The caller supplies the authenticated next-block terms view and already
// mature, unspent physical T Gas predecessors from the same pinned Live view.
// Previous is in XAP input order; funding and its native facts are in actual
// vin order. Other vins must have been independently checked for bound
// assets; native fee facts do not establish that. hostFeeSat is the exact
// separately reviewed BTC fee, not the XAP Gas charge.
//
// The actual last vin's prevout script, not an output or an encoded issuer,
// is the intended issuer. The pinned wallet's public BIP86 identity must
// match all funding scripts, including that vin. Before submission a separate
// authorized signer must cover the exact template with key-path DEFAULT
// signatures and recheck the view. This function invokes no wallet backend
// or node, claims no ticker, and returns no final H, P, or accepted output.
// Do not mutate input arguments during the call.
func BuildRegtestBitcoinPublicDeploy(base *wire.MsgTx, terms asset.PublicDeployTerms, view txcore.View, budget txcore.Budget,
	previous []txcore.SemiPrevious, change *txcore.TieredTransferOutput, changeVout *uint32, wallet *HostWallet,
	funding []BitcoinFeeInput, snapshot indexapi.View, hostFacts indexapi.FeeResponse, hostFeeSat int64) (*wire.MsgTx, error) {
	const regtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if base == nil || wallet == nil || nilWallet(wallet.backend) || view.Context.Chain != regtest ||
		view.Context.Universe == ([32]byte{}) || budget.Bytes <= 0 || budget.Bytes > indexapi.MaxBytes ||
		len(previous) == 0 || len(previous) > len(funding) || len(funding) > indexapi.MaxItems || len(funding) != len(base.TxIn) ||
		(change == nil) != (changeVout == nil) || hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi ||
		snapshot.Scope.Normalized() != indexapi.Live || snapshot.Validate() != nil {
		return nil, indexapi.ErrRequest
	}
	head, ok := snapshot.Tip(regtest)
	if !ok || head.Height < 0 || head != hostFacts.Head || view.Height != uint64(head.Height)+1 {
		return nil, indexapi.ErrChanged
	}
	// Recheck the existing response grammar against the exact funding list,
	// expected instance and BTC regtest genesis, with no request sent here.
	network := &chaincfg.RegressionNetParams
	q := indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: snapshot.Instance, Chain: regtest, Genesis: network.GenesisHash.String()},
		Inputs: make([]indexapi.FeeInput, len(funding))}
	for i, in := range funding {
		q.Inputs[i] = indexapi.FeeInput{PreviousTransaction: in.PreviousTransaction, OutputIndex: in.OutputIndex}
	}
	if err := hostFacts.Validate(q); err != nil {
		return nil, err
	}
	script, err := btcWalletScript(wallet, network)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(funding, script)
	if err != nil {
		return nil, err
	}
	gasIDs := make([]envelope.OutPoint, len(previous))
	for i, p := range previous {
		gasIDs[i] = p.ID
	}
	raw, err := txcore.PackBTCPublicDeploy(view.Context, terms, gasIDs, change, changeVout, budget.Bytes)
	if err != nil {
		return nil, err
	}
	tx, carrier, _, err := appendBitcoinTransferCarrier(base, raw, budget.Bytes)
	if err != nil {
		return nil, err
	}
	d, readRaw, err := txcore.ReadBTCPublicDeploy(tx, carrier, view.Context, tx.TxHash(), budget.Bytes)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(readRaw, raw) || d.Context() != view.Context || !slices.Equal(d.GasInputs(), gasIDs) {
		return nil, indexapi.ErrRequest
	}
	native := make(map[envelope.OutPoint]int, len(fund.points))
	for i, id := range fund.points {
		f := hostFacts.Inputs[i]
		value, err := indexapi.DecimalUint(f.ValueSat)
		if tx.TxIn[i].PreviousOutPoint != id || id.Hash == (envelope.TxID{}) || !f.Unspent ||
			err != nil || value != uint64(fund.outs[i].Value) || f.HostTxID != id.Hash.String() ||
			!bytes.Equal(f.PkScript, fund.outs[i].PkScript) ||
			f.Coinbase && f.Confirmations < uint64(network.CoinbaseMaturity) {
			return nil, errors.New("Bitcoin deploy funding does not match a reviewed unspent native prevout")
		}
		native[id] = i
	}
	for _, p := range previous {
		i, present := native[p.ID]
		if !present || hostFacts.Inputs[i].Coinbase || hostFacts.Inputs[i].Confirmations == 0 ||
			!bytes.Equal(p.Output.PublicCondition, fund.outs[i].PkScript) {
			return nil, errors.New("Bitcoin deploy Gas does not match its original physical input")
		}
	}
	var totalOut int64
	for _, out := range tx.TxOut[:carrier] {
		if len(out.PkScript) != 0 && out.PkScript[0] == txscript.OP_RETURN {
			return nil, indexapi.ErrRequest // keep one carrier in this wallet template
		}
		totalOut += out.Value // already bounded by appendBitcoinTransferCarrier
	}
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return nil, errors.New("Bitcoin deploy does not match the reviewed native fee")
	}
	if o := d.Change(); o != nil {
		if changeVout == nil || *changeVout >= carrier {
			return nil, indexapi.ErrRequest
		}
		out := tx.TxOut[*changeVout] // real vout 0 is valid
		if out.Value <= 0 || !txscript.IsPayToTaproot(out.PkScript) || !bytes.Equal(out.PkScript, o.PublicCondition) {
			return nil, errors.New("Bitcoin deploy Gas change does not match its physical payout")
		}
	} else if changeVout != nil {
		return nil, indexapi.ErrRequest
	}
	if _, _, err := txcore.CheckBTCPublicDeployTransaction(view, d, previous, budget); err != nil {
		return nil, err
	}
	return tx, nil
}

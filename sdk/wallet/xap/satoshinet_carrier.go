package xap

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/btcutil/psbt"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// SatoshiNetFeeInput is an explicitly selected native fee output. The full
// previous transaction is decoded with SatoshiNet's asset-aware wire format.
// It binds value/script/assets to the outpoint, not current unspentness or
// source-chain validity. Only asset-free outputs are supported for fee funding.
type SatoshiNetFeeInput struct {
	PreviousTransaction []byte
	OutputIndex         uint32
}

type SatoshiNetFeeBudget struct {
	FeeSat       int64
	MaxFeeSat    int64
	MinChangeSat int64
}

// SignedSatoshiNetCarrier contains native SatoshiNet bytes, never Bitcoin
// bytes. It is a locally checked signature result, not a broadcast receipt.
type SignedSatoshiNetCarrier struct {
	raw    []byte
	txid   string
	fee    int64
	change int64
	vbytes int64
	txID   envelope.TxID
}

func (t *SignedSatoshiNetCarrier) Bytes() []byte {
	if t == nil {
		return nil
	}
	return bytes.Clone(t.raw)
}
func (t *SignedSatoshiNetCarrier) HostTxID() string {
	if t == nil {
		return ""
	}
	return t.txid
}
func (t *SignedSatoshiNetCarrier) FeeSat() int64 {
	if t == nil {
		return 0
	}
	return t.fee
}
func (t *SignedSatoshiNetCarrier) ChangeSat() int64 {
	if t == nil {
		return 0
	}
	return t.change
}
func (t *SignedSatoshiNetCarrier) VBytes() int64 {
	if t == nil {
		return 0
	}
	return t.vbytes
}
func (t *SignedSatoshiNetCarrier) TxID() envelope.TxID {
	if t == nil {
		return [32]byte{}
	}
	return t.txID
}

// SignSatoshiNetCarrier follows the existing personal construction/signing
// boundary. One exact XAP action is carried by OP_RETURN; native change is
// separate from XAP change. It uses the SAT20 wallet's native SatoshiNet signer
// and verifies every final input in the native script engine. There is no host
// RPC, automatic coin selection, third-party gas payment, or broadcast here.
func (c *IndexClient) SignSatoshiNetCarrier(ctx context.Context, p *PreparedAction, w *HostWallet, network *chaincfg.Params, inputs []SatoshiNetFeeInput, budget SatoshiNetFeeBudget) (*SignedSatoshiNetCarrier, error) {
	if c == nil || p == nil || w == nil || network == nil || network.GenesisHash == nil || len(inputs) == 0 || len(inputs) > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	if p.context.Chain>>8 != uint32(envelope.SatoshiNet) || budget.FeeSat <= 0 || budget.MaxFeeSat < budget.FeeSat || budget.MaxFeeSat > btcutil.MaxSatoshi || budget.MinChangeSat <= 0 {
		return nil, indexapi.ErrRequest
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	status, err := c.Status(ctx)
	if err != nil {
		return nil, err
	}
	enabled := false
	for _, h := range status.Identity.Hosts {
		if h.Chain == p.context.Chain {
			enabled = h.Genesis == network.GenesisHash.String()
		}
	}
	if !enabled {
		return nil, indexapi.ErrInstance
	}
	address, err := btcutil.DecodeAddress(w.Address(), network)
	if err != nil || !address.IsForNet(network) {
		return nil, errors.New("personal fee wallet belongs to another network")
	}
	if _, ok := address.(*btcutil.AddressTaproot); !ok {
		return nil, errors.New("personal fee wallet must use a supported P2TR key path")
	}
	changeScript, err := txscript.PayToAddrScript(address)
	if err != nil {
		return nil, err
	}
	public, err := btcec.ParsePubKey(w.PublicKey())
	if err != nil {
		return nil, err
	}
	expected, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(public))
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(changeScript, expected) {
		return nil, errors.New("wallet address differs from its personal signing key")
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(p.raw).Script()
	if err != nil {
		return nil, err
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	previous := make([]*wire.MsgTx, len(inputs))
	utxos := make([]*wire.TxOut, len(inputs))
	seen := make(map[wire.OutPoint]bool, len(inputs))
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	var total int64
	for i, in := range inputs {
		if len(in.PreviousTransaction) == 0 || len(in.PreviousTransaction) > indexapi.MaxBytes {
			return nil, indexapi.ErrRequest
		}
		prev := wire.NewMsgTx(wire.TxVersion)
		r := bytes.NewReader(in.PreviousTransaction)
		if err := prev.Deserialize(r); err != nil || r.Len() != 0 {
			return nil, fmt.Errorf("fee input %d: invalid native previous transaction", i)
		}
		var canonical bytes.Buffer
		if err := prev.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), in.PreviousTransaction) {
			return nil, fmt.Errorf("fee input %d: noncanonical native previous transaction", i)
		}
		if uint64(in.OutputIndex) >= uint64(len(prev.TxOut)) {
			return nil, fmt.Errorf("fee input %d: missing output", i)
		}
		out := prev.TxOut[in.OutputIndex]
		if len(out.Assets) != 0 {
			return nil, fmt.Errorf("fee input %d: carries host assets; not eligible as native-only fee funding", i)
		}
		if out.Value <= 0 || out.Value > btcutil.MaxSatoshi || total > btcutil.MaxSatoshi-out.Value || !bytes.Equal(out.PkScript, expected) {
			return nil, fmt.Errorf("fee input %d: wrong amount or owner", i)
		}
		point := wire.OutPoint{Hash: prev.TxHash(), Index: in.OutputIndex}
		if seen[point] {
			return nil, errors.New("duplicate host fee input")
		}
		seen[point] = true
		total += out.Value
		previous[i] = prev
		utxos[i] = wire.NewTxOut(out.Value, nil, bytes.Clone(out.PkScript))
		fetcher.AddPrevOut(point, utxos[i])
		tx.AddTxIn(wire.NewTxIn(&point, nil, nil))
	}
	if total <= budget.FeeSat || total-budget.FeeSat < budget.MinChangeSat {
		return nil, errors.New("insufficient native fee funding or native change below approved minimum")
	}
	change := total - budget.FeeSat
	tx.AddTxOut(wire.NewTxOut(0, nil, carrier))
	tx.AddTxOut(wire.NewTxOut(change, nil, bytes.Clone(changeScript)))
	var approved bytes.Buffer
	if err := tx.SerializeNoWitness(&approved); err != nil {
		return nil, err
	}
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		return nil, err
	}
	for i := range packet.Inputs {
		packet.Inputs[i].WitnessUtxo = utxos[i]
		packet.Inputs[i].NonWitnessUtxo = previous[i]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signed, err := w.SignSatoshiNetPSBT(packet)
	if err != nil {
		return nil, err
	}
	if signed == nil || signed.UnsignedTx == nil || len(signed.Inputs) != len(inputs) {
		return nil, errors.New("wallet returned incomplete native PSBT")
	}
	var after bytes.Buffer
	if err := signed.UnsignedTx.SerializeNoWitness(&after); err != nil || !bytes.Equal(approved.Bytes(), after.Bytes()) {
		return nil, errors.New("wallet changed approved native transaction")
	}
	for _, in := range signed.Inputs {
		if len(in.TaprootKeySpendSig) != 64 || in.SighashType != txscript.SigHashDefault {
			return nil, errors.New("expected full-transaction P2TR default signature")
		}
	}
	if err := psbt.MaybeFinalizeAll(signed); err != nil {
		return nil, err
	}
	final, err := psbt.Extract(signed)
	if err != nil {
		return nil, err
	}
	after.Reset()
	if err := final.SerializeNoWitness(&after); err != nil || !bytes.Equal(approved.Bytes(), after.Bytes()) {
		return nil, errors.New("finalizer changed approved native transaction")
	}
	hashes := txscript.NewTxSigHashes(final, fetcher)
	for i, out := range utxos {
		vm, err := txscript.NewEngine(out.PkScript, final, i, txscript.StandardVerifyFlags, nil, hashes, out.Value, out.Assets, fetcher)
		if err != nil {
			return nil, err
		}
		if err := vm.Execute(); err != nil {
			return nil, fmt.Errorf("native signature verification failed at input %d", i)
		}
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := final.Serialize(&raw); err != nil {
		return nil, err
	}
	weight := int64(final.SerializeSizeStripped()*3 + final.SerializeSize())
	return &SignedSatoshiNetCarrier{raw: raw.Bytes(), txid: final.TxHash().String(), fee: budget.FeeSat, change: change, vbytes: (weight + 3) / 4, txID: p.txID}, nil
}

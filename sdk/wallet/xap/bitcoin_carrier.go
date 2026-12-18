package xap

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// BitcoinFeeInput must be explicitly selected as safe fee funding by the
// caller, using its authenticated host-asset view. Raw previous transaction
// bytes bind value/script to the actual outpoint; they do NOT prove unspentness
// or absence of inscriptions/other meta-assets. No automatic selection occurs.
type BitcoinFeeInput struct {
	PreviousTransaction []byte
	OutputIndex         uint32
}

type BitcoinFeeBudget struct {
	FeeSat       int64
	MaxFeeSat    int64
	MinChangeSat int64
}

// SignedBitcoinCarrier is a locally signed transaction, not broadcast or
// accepted. Immutable getters permit UI review and an explicit submission step.
// XAP asset change lives inside the payload; native change returns to the
// pinned personal wallet's P2TR address and is separately accounted below.
type SignedBitcoinCarrier struct {
	raw    []byte
	txid   string
	fee    int64
	change int64
	vbytes int64
	txID   envelope.TxID
}

func (t *SignedBitcoinCarrier) Bytes() []byte {
	if t == nil {
		return nil
	}
	return bytes.Clone(t.raw)
}
func (t *SignedBitcoinCarrier) HostTxID() string {
	if t == nil {
		return ""
	}
	return t.txid
}
func (t *SignedBitcoinCarrier) FeeSat() int64 {
	if t == nil {
		return 0
	}
	return t.fee
}
func (t *SignedBitcoinCarrier) ChangeSat() int64 {
	if t == nil {
		return 0
	}
	return t.change
}
func (t *SignedBitcoinCarrier) VBytes() int64 {
	if t == nil {
		return 0
	}
	return t.vbytes
}
func (t *SignedBitcoinCarrier) TxID() envelope.TxID {
	if t == nil {
		return [32]byte{}
	}
	return t.txID
}

// SignBitcoinCarrier reuses the existing personal SAT20 signer. It accepts only
// its P2TR key-path fee inputs, one previously self-verified XAP action, and an
// explicit fee budget. It does not derive XAP keys, use Core wallet signing,
// accept a remote signer, connect to any host RPC, or broadcast. Host relay and
// current fee-UTXO availability must be checked by the later submit operation.
func (c *IndexClient) SignBitcoinCarrier(ctx context.Context, p *PreparedAction, w *HostWallet, network *chaincfg.Params, inputs []BitcoinFeeInput, budget BitcoinFeeBudget) (*SignedBitcoinCarrier, error) {
	if c == nil || p == nil || w == nil || network == nil || network.GenesisHash == nil || len(inputs) == 0 || len(inputs) > indexapi.MaxItems {
		return nil, indexapi.ErrRequest
	}
	if p.context.Chain>>8 != 0 || budget.FeeSat <= 0 || budget.MaxFeeSat < budget.FeeSat || budget.MaxFeeSat > btcutil.MaxSatoshi || budget.MinChangeSat <= 0 {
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
	changeScript, err := btcWalletScript(w, network)
	if err != nil {
		return nil, err
	}
	// AddFullData deliberately supports the already approved XAP OP_RETURN
	// carrier sizes; a public-network relay policy is a separate acceptance gate.
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(p.raw).Script()
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(inputs, changeScript)
	if err != nil {
		return nil, err
	}
	tx := wire.NewMsgTx(2)
	for _, point := range fund.points {
		tx.AddTxIn(wire.NewTxIn(&point, nil, nil))
	}
	if fund.total <= budget.FeeSat || fund.total-budget.FeeSat < budget.MinChangeSat {
		return nil, errors.New("insufficient native fee funding or native change below approved minimum")
	}
	change := fund.total - budget.FeeSat
	tx.AddTxOut(wire.NewTxOut(0, carrier))
	tx.AddTxOut(wire.NewTxOut(change, bytes.Clone(changeScript)))
	final, err := signBTCExact(ctx, w, tx, fund)
	if err != nil {
		return nil, err
	}
	// The source may have changed while a user/hardware signer was working.
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := final.Serialize(&raw); err != nil {
		return nil, err
	}
	weight := int64(final.SerializeSizeStripped()*3 + final.SerializeSize())
	return &SignedBitcoinCarrier{raw: raw.Bytes(), txid: final.TxHash().String(), fee: budget.FeeSat, change: change, vbytes: (weight + 3) / 4, txID: p.txID}, nil
}

func btcWalletScript(w *HostWallet, network *chaincfg.Params) ([]byte, error) {
	address, err := btcutil.DecodeAddress(w.Address(), network)
	if err != nil || !address.IsForNet(network) {
		return nil, errors.New("personal fee wallet belongs to another network")
	}
	if _, ok := address.(*btcutil.AddressTaproot); !ok {
		return nil, errors.New("Bitcoin personal fee wallet must use P2TR")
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
		return nil, errors.New("wallet P2TR address does not match its signing key")
	}
	return changeScript, nil
}

type btcFeeSet struct {
	points []wire.OutPoint
	txs    []*wire.MsgTx
	outs   []*wire.TxOut
	total  int64
}

// readBTCFees checks the exact previous tx bytes, value and signer script.
// This does not show that a funding output is unspent or free of assets.
func readBTCFees(inputs []BitcoinFeeInput, expected []byte) (btcFeeSet, error) {
	return readBTCFeeSet(inputs, func(script []byte) bool { return bytes.Equal(script, expected) })
}

func readBTCFeeSet(inputs []BitcoinFeeInput, accepts func([]byte) bool) (btcFeeSet, error) {
	set := btcFeeSet{points: make([]wire.OutPoint, len(inputs)),
		txs: make([]*wire.MsgTx, len(inputs)), outs: make([]*wire.TxOut, len(inputs))}
	seen := make(map[wire.OutPoint]bool, len(inputs))
	for i, in := range inputs {
		if len(in.PreviousTransaction) == 0 || len(in.PreviousTransaction) > indexapi.MaxBytes {
			return btcFeeSet{}, indexapi.ErrRequest
		}
		prev := wire.NewMsgTx(2)
		r := bytes.NewReader(in.PreviousTransaction)
		if err := prev.Deserialize(r); err != nil || r.Len() != 0 {
			return btcFeeSet{}, fmt.Errorf("fee input %d: invalid previous transaction", i)
		}
		var canonical bytes.Buffer
		if err := prev.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), in.PreviousTransaction) {
			return btcFeeSet{}, fmt.Errorf("fee input %d: noncanonical previous transaction", i)
		}
		if uint64(in.OutputIndex) >= uint64(len(prev.TxOut)) {
			return btcFeeSet{}, fmt.Errorf("fee input %d: missing output", i)
		}
		out := prev.TxOut[in.OutputIndex]
		if out == nil || out.Value <= 0 || out.Value > btcutil.MaxSatoshi || set.total > btcutil.MaxSatoshi-out.Value || !accepts(out.PkScript) {
			return btcFeeSet{}, fmt.Errorf("fee input %d: wrong amount or owner", i)
		}
		point := wire.OutPoint{Hash: prev.TxHash(), Index: in.OutputIndex}
		if seen[point] {
			return btcFeeSet{}, errors.New("duplicate host fee input")
		}
		seen[point] = true
		set.total += out.Value
		set.points[i], set.txs[i] = point, prev
		set.outs[i] = wire.NewTxOut(out.Value, bytes.Clone(out.PkScript))
	}
	return set, nil
}

// signBTCExact is shared with the legacy carrier. Check all ordered prevouts,
// sign using the existing SAT20 PSBT backend, and verify the exact template
// and full-transaction Schnorr signatures again before returning anything.
func signBTCExact(ctx context.Context, w *HostWallet, tx *wire.MsgTx, fund btcFeeSet) (*wire.MsgTx, error) {
	if len(tx.TxIn) != len(fund.points) {
		return nil, indexapi.ErrRequest
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	for i, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint != fund.points[i] {
			return nil, indexapi.ErrRequest
		}
		fetcher.AddPrevOut(fund.points[i], fund.outs[i])
	}
	var approved bytes.Buffer
	if err := tx.SerializeNoWitness(&approved); err != nil {
		return nil, err
	}
	packet, err := psbt.NewFromUnsignedTx(tx)
	if err != nil {
		return nil, err
	}
	for i := range packet.Inputs {
		packet.Inputs[i].WitnessUtxo = fund.outs[i]
		packet.Inputs[i].NonWitnessUtxo = fund.txs[i]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signed, err := w.SignBitcoinPSBT(packet)
	if err != nil {
		return nil, err
	}
	if signed == nil || signed.UnsignedTx == nil || len(signed.Inputs) != len(fund.outs) {
		return nil, errors.New("wallet returned incomplete PSBT")
	}
	var after bytes.Buffer
	if err := signed.UnsignedTx.SerializeNoWitness(&after); err != nil || !bytes.Equal(approved.Bytes(), after.Bytes()) {
		return nil, errors.New("wallet changed approved transaction")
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
		return nil, errors.New("finalizer changed approved transaction")
	}
	hashes := txscript.NewTxSigHashes(final, fetcher)
	for i, out := range fund.outs {
		in := final.TxIn[i]
		if len(in.SignatureScript) != 0 || len(in.Witness) != 1 || len(in.Witness[0]) != 64 {
			return nil, errors.New("final transaction lacks full P2TR default signature")
		}
		vm, err := txscript.NewEngine(out.PkScript, final, i, txscript.StandardVerifyFlags, nil, hashes, out.Value, fetcher)
		if err != nil {
			return nil, err
		}
		if err := vm.Execute(); err != nil {
			return nil, fmt.Errorf("local host signature verification failed at input %d", i)
		}
	}
	return final, nil
}

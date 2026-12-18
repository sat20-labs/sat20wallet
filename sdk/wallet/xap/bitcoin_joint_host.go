//go:build xap_account_regtest && (xap_plan_chain || (xap_m_account_research && xap_m_compact && xap_m_plan_a))

package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
)

type BTCJointFunding struct {
	Address string
	Inputs  []BitcoinFeeInput
	Count   uint32
}

// Return each funding group's Bitcoin change to its own script.
// The final group supplies the host fee and recipient dust.
func fundJointBTC(s indexapi.AccountStatus, tx *wire.MsgTx, ins accountbtc.Instruction, funding []BTCJointFunding, b BitcoinFeeBudget, due int64) (btcAccountDraft, error) {
	var z btcAccountDraft
	net := &chaincfg.RegressionNetParams
	var fund btcFeeSet
	seen := make(map[wire.OutPoint]bool)
	for n, f := range funding {
		dest, err := btcAccountRecipient(f.Address, net)
		if err != nil || len(f.Inputs) == 0 {
			return z, indexapi.ErrRequest
		}
		sub, err := readBTCFees(f.Inputs, dest.PkScript)
		if err != nil {
			return z, err
		}
		if fund.total > btcutil.MaxSatoshi-sub.total {
			return z, indexapi.ErrRequest
		}
		for _, pt := range sub.points {
			if seen[pt] {
				return z, indexapi.ErrRequest
			}
			seen[pt] = true
			tx.AddTxIn(wire.NewTxIn(&pt, nil, nil))
		}
		fund.total += sub.total
		fund.points = append(fund.points, sub.points...)
		fund.outs = append(fund.outs, sub.outs...)
		fund.txs = append(fund.txs, sub.txs...)
		change := sub.total
		if n == len(funding)-1 {
			change -= due
		}
		if change < 0 || change > 0 && change < max(b.MinChangeSat, btcAccountDust) {
			return z, indexapi.ErrRequest
		}
		if change > 0 {
			tx.AddTxOut(wire.NewTxOut(change, dest.PkScript))
		}
	}
	raw, err := accountbtc.Encode(s.Rules.Bitcoin, tx, ins, min(s.MaxActionBytes, indexapi.MaxSignedTransactionBytes))
	if err != nil {
		return z, err
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	if err != nil {
		return z, err
	}
	tx.AddTxOut(wire.NewTxOut(0, carrier))
	// Segwit marker and flag, then one DEFAULT key-path signature per input.
	if btcSignedTBytes(tx) > indexapi.MaxSignedTransactionBytes {
		return z, indexapi.ErrTooLarge
	}
	return btcAccountDraft{tx: tx, fund: fund, fee: b.FeeSat, change: fund.total - due}, nil
}

// A signer only attaches signatures for its own inputs. Compare the
// complete unsigned transaction again after the wallet returns.
func signJointInputs(ctx context.Context, w *HostWallet, expected btcAccountDraft, script []byte, signatures map[int][]byte) error {
	expectedID := expected.tx.TxHash()
	var mine []int
	for i, out := range expected.fund.outs {
		if bytes.Equal(script, out.PkScript) {
			if signatures[i] != nil {
				return indexapi.ErrRequest
			}
			mine = append(mine, i)
		}
	}
	if len(mine) == 0 {
		return indexapi.ErrRequest
	}
	packet, err := psbt.NewFromUnsignedTx(expected.tx)
	if err != nil {
		return err
	}
	for n := range packet.Inputs {
		packet.Inputs[n].NonWitnessUtxo = expected.fund.txs[n]
		packet.Inputs[n].WitnessUtxo = expected.fund.outs[n]
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	signed, err := w.SignBitcoinPSBT(packet)
	if err != nil {
		return err
	}
	if signed == nil || signed.UnsignedTx == nil || signed.UnsignedTx.TxHash() != expectedID ||
		len(signed.Inputs) != len(expected.fund.outs) {
		return indexapi.ErrRequest
	}
	for _, n := range mine {
		in := signed.Inputs[n]
		if len(in.TaprootKeySpendSig) != 64 || in.SighashType != txscript.SigHashDefault {
			return indexapi.ErrRequest
		}
	}
	for _, n := range mine {
		signatures[n] = bytes.Clone(signed.Inputs[n].TaprootKeySpendSig)
	}
	return nil
}

func joinBTCSignatures(draft btcAccountDraft, signatures map[int][]byte) (*wire.MsgTx, error) {
	tx := draft.tx.Copy()
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	for n, in := range tx.TxIn {
		in.Witness = wire.TxWitness{bytes.Clone(signatures[n])}
		fetcher.AddPrevOut(in.PreviousOutPoint, draft.fund.outs[n])
	}
	hashes := txscript.NewTxSigHashes(tx, fetcher)
	for n, out := range draft.fund.outs {
		vm, err := txscript.NewEngine(out.PkScript, tx, n, txscript.StandardVerifyFlags, nil, hashes, out.Value, fetcher)
		if err != nil {
			return nil, err
		}
		if err := vm.Execute(); err != nil {
			return nil, err
		}
	}
	return tx, nil
}

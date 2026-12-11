package xap

import (
	"bytes"
	"context"
	"errors"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// SignedBitcoinGas owns locally signed regtest bytes, not an accepted action.
// It intentionally does not implement the legacy SignedCarrier interface.
type SignedBitcoinGas struct {
	raw  []byte
	host string
	fee  int64
}

func (s *SignedBitcoinGas) Bytes() []byte {
	if s == nil {
		return nil
	}
	return bytes.Clone(s.raw)
}

func (s *SignedBitcoinGas) HostTxID() string {
	if s == nil {
		return ""
	}
	return s.host
}

func (s *SignedBitcoinGas) FeeSat() int64 {
	if s == nil {
		return 0
	}
	return s.fee
}

// SignRegtestBitcoinGas is for an owned regtest runner using fresh, explicit
// native funding. The runner must have verified these outputs are unspent and
// carry no asset of any protocol. Exact parent bytes do not establish that.
// Do not recycle a prior XAP carrier's BTC change as supposedly clean funding.
// This signs only an exact Gas template and neither authorizes XAP issuance
// nor broadcasts. The indexer still checks the actual deploy/mint payer.
func (c *IndexClient) SignRegtestBitcoinGas(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, tx *wire.MsgTx, inputs []BitcoinFeeInput, budget BitcoinFeeBudget) (*SignedBitcoinGas, error) {
	if w == nil || tx == nil || tx.Version != 2 || len(inputs) == 0 || len(inputs) > indexapi.MaxItems ||
		len(tx.TxIn) != len(inputs) || len(tx.TxOut) < 2 || uint64(len(tx.TxOut)) > uint64(^uint32(0)) ||
		budget.FeeSat <= 0 || budget.MaxFeeSat < budget.FeeSat || budget.MaxFeeSat > btcutil.MaxSatoshi || budget.MinChangeSat <= 0 {
		return nil, indexapi.ErrRequest
	}
	for _, in := range tx.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return nil, indexapi.ErrRequest
		}
	}
	for _, out := range tx.TxOut {
		if out == nil {
			return nil, indexapi.ErrRequest
		}
	}
	if tx.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	tx = tx.Copy()
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees(inputs, script)
	if err != nil {
		return nil, err
	}
	for i, prev := range fund.txs {
		if fund.points[i] != tx.TxIn[i].PreviousOutPoint {
			return nil, indexapi.ErrRequest
		}
		for _, out := range prev.TxOut {
			if _, found, _ := chainindex.OPReturn(out.PkScript, indexapi.MaxBytes); found {
				return nil, errors.New("regtest Gas requires fresh native fee funding")
			}
		}
	}
	var total, change int64
	for _, out := range tx.TxOut {
		if out.Value < 0 || out.Value > btcutil.MaxSatoshi-total {
			return nil, indexapi.ErrRequest
		}
		total += out.Value
		if bytes.Equal(out.PkScript, script) {
			change += out.Value // count each actual output once, including a shared Gas payout
		}
	}
	if total > fund.total || fund.total-total != budget.FeeSat || change < budget.MinChangeSat {
		return nil, errors.New("Bitcoin Gas fee or native change differs from approved budget")
	}
	q, err = c.beginBTCGas(ctx, q, n)
	if err != nil {
		return nil, err
	}
	if err := c.checkGasTemplate(ctx, q, n, tx); err != nil {
		return nil, err
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	final, err := signBTCExact(ctx, w, tx, fund)
	if err != nil {
		return nil, err
	}
	if err := c.current(ctx, *q.ExpectedView); err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	if err := final.Serialize(&raw); err != nil {
		return nil, err
	}
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	return &SignedBitcoinGas{raw: raw.Bytes(), host: final.TxHash().String(), fee: budget.FeeSat}, nil
}

// Rebuild this wallet's own carrier on the same pinned view. The last slot
// and zero carrier amount are wallet conventions, not Bitcoin/XAP validity.
func (c *IndexClient) checkGasTemplate(ctx context.Context, q indexapi.Query, n CompactNetwork, tx *wire.MsgTx) error {
	i := uint32(len(tx.TxOut) - 1)
	raw, found, err := chainindex.OPReturn(tx.TxOut[i].PkScript, n.Budget.Bytes)
	if err != nil || !found || tx.TxOut[i].Value != 0 {
		return indexapi.ErrRequest
	}
	e, err := envelope.Decode(raw, n.Budget.Bytes)
	if err != nil {
		return indexapi.ErrRequest
	}
	base := *tx
	base.TxOut = base.TxOut[:i]
	var want *wire.MsgTx
	switch e.Operation {
	case envelope.Deploy:
		want, err = c.PrepareBitcoinGasDeploy(ctx, q, n, &base)
	case envelope.Mint:
		mint, parseErr := txcore.ReadBTCMint(tx.TxOut, i, n.Budget.Bytes)
		if parseErr != nil || mint.Ticker != "gas" {
			return indexapi.ErrRequest
		}
		want, err = c.prepareBitcoinGasMint(ctx, q, n, &base, mint.Vout, mint.Nonce)
	default:
		return indexapi.ErrRequest
	}
	if err != nil {
		return err
	}
	var expected, approved bytes.Buffer
	if want.SerializeNoWitness(&expected) != nil || tx.SerializeNoWitness(&approved) != nil ||
		!bytes.Equal(expected.Bytes(), approved.Bytes()) {
		return indexapi.ErrRequest
	}
	return nil
}

//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"sort"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// ExportDebit lists gross requirements. Local includes self-payments.
// The separate GAS fee must also be covered by the starting T balance.
type ExportDebit struct {
	Ticker, DeployID           string
	Precision                  uint8
	Spendable, Local, Outbound *big.Int
}

type BTCExportPreview struct {
	accountbtc.ExportTerms
	Heads                      accounteth.Heads
	HostTxID, Payer            string
	FeeSat                     int64
	SignedBytes                int
	Signed                     bool
	Debits                     []ExportDebit
	Contributions              []account.Payment // shared debits by account, no implied matching to individual receipts
	FeeFailure, PaymentFailure string
}

// PreviewBTCExport reviews a single P2TR account's unsigned or signed T
// intent against one local replay. No draft is transmitted, no candidate
// is registered, and this preview cannot be used to broadcast a payment.
func (c *IndexClient) PreviewBTCExport(ctx context.Context, address string, tx *wire.MsgTx, inputs []BitcoinFeeInput) (BTCExportPreview, error) {
	var z BTCExportPreview
	if tx == nil || len(inputs) == 0 || len(tx.TxIn) != len(inputs) {
		return z, indexapi.ErrRequest
	}
	net := &chaincfg.RegressionNetParams
	sender, err := btcAccountRecipient(address, net)
	if err != nil {
		return z, err
	}
	return c.reviewExport(ctx, tx, sender.PkScript, inputs)
}

// ReviewBTCExport checks a signed, unsubmitted original without a wallet or
// payer-supplied funding data. Payer is the hex-encoded BTC P2TR script.
// Only the referenced parents are requested. A successful review is not
// evidence of inclusion, a source debit or a spendable destination.
func (c *IndexClient) ReviewBTCExport(ctx context.Context, id string, signed []byte) (BTCExportPreview, error) {
	if len(signed) > indexapi.MaxSignedTransactionBytes {
		return BTCExportPreview{}, indexapi.ErrTooLarge
	}
	tx, err := indexapi.ReadBTCOriginal(id, signed)
	if err != nil || !tx.HasWitness() || len(tx.TxIn) == 0 {
		return BTCExportPreview{}, indexapi.ErrRequest
	}
	return c.reviewExport(ctx, tx, nil, nil)
}

// BroadcastBTCExport reopens the signed original at the selected
// account instance and submits once. An unknown result must be queried
// by the caller using the locally computed host ID.
func (c *IndexClient) BroadcastBTCExport(ctx context.Context, id string, signed []byte) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if len(signed) > indexapi.MaxSignedTransactionBytes {
		return z, indexapi.ErrTooLarge
	}
	raw := bytes.Clone(signed)
	review, err := c.ReviewBTCExport(ctx, id, raw)
	if err != nil {
		return z, err
	}
	if !review.Signed || review.HostTxID != id || review.PaymentFailure != "" || review.FeeFailure != "" {
		return z, ErrBTCAccountPreflight
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	_, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if heads != review.Heads || s.Rules.Bitcoin != review.Body.Context {
		return z, indexapi.ErrChanged
	}
	return c.BroadcastBTCAccount(ctx, &SignedBTCAccount{raw: raw, txid: id, xctx: s.Rules.Bitcoin, genesis: s.Genesis, view: &s})
}

func (c *IndexClient) exportFunding(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads,
	tx *wire.MsgTx) ([]byte, []BitcoinFeeInput, error) {
	var payer []byte
	parents := make(map[chainhash.Hash][]byte)
	inputs := make([]BitcoinFeeInput, len(tx.TxIn))
	for j, in := range tx.TxIn {
		point := in.PreviousOutPoint
		raw, ok := parents[point.Hash]
		if !ok {
			id := point.Hash.String()
			h, _, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, id, &heads)
			if err != nil {
				return nil, nil, err
			}
			raw = h.Host.Original
			if h.Host.State != "mined" || len(raw) == 0 {
				return nil, nil, indexapi.ErrNotReady
			}
			if len(raw) > indexapi.MaxFeeTransactionBytes {
				return nil, nil, indexapi.ErrTooLarge
			}
			parents[point.Hash] = raw
			if j == 0 {
				parent, err := indexapi.ReadBTCOriginal(id, raw)
				if err != nil || uint64(point.Index) >= uint64(len(parent.TxOut)) {
					return nil, nil, indexapi.ErrRequest
				}
				payer = parent.TxOut[point.Index].PkScript
				if !txscript.IsPayToTaproot(payer) {
					return nil, nil, indexapi.ErrUnsupported
				}
			}
		}
		inputs[j] = BitcoinFeeInput{PreviousTransaction: raw, OutputIndex: point.Index}
	}
	return payer, inputs, nil
}

func (c *IndexClient) reviewExport(ctx context.Context, tx *wire.MsgTx, payer []byte, inputs []BitcoinFeeInput) (BTCExportPreview, error) {
	var z BTCExportPreview
	net := &chaincfg.RegressionNetParams
	s, q, err := c.planRead(ctx)
	if err != nil {
		return z, err
	}
	if s.Genesis != net.GenesisHash.String() {
		return z, indexapi.ErrInstance
	}
	terms, err := accountbtc.ReadExport(tx, s.Rules.Bitcoin, uint64(s.Head.Height)+1, s.Rules.GasPrecision, s.MaxActionBytes)
	if err != nil {
		return z, err
	}
	_, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return z, err
	}
	if inputs != nil && len(terms.Body.Inputs) > 1 {
		return z, indexapi.ErrRequest
	}
	if inputs == nil {
		payer, inputs, err = c.exportFunding(ctx, s, heads, tx)
		if err != nil {
			return z, err
		}
	}
	shared := len(terms.Body.Inputs) > 1
	var fund btcFeeSet
	if shared {
		if !tx.HasWitness() {
			return z, indexapi.ErrRequest
		}
		fund, err = readBTCFeeSet(inputs, txscript.IsPayToTaproot)
	} else {
		fund, err = readBTCFees(inputs, payer)
	}
	if err != nil {
		return z, err
	}
	out, err := exportHost(tx, fund)
	if err != nil {
		return z, err
	}
	out.ExportTerms, out.Heads, out.Payer = terms, heads, hex.EncodeToString(payer)
	batches, err := btcAccountFeeBatches(s.HostQuery, BTCAccountRequest{Funding: inputs})
	if err != nil {
		return z, err
	}
	if err := c.checkBTCFunding(ctx, s.Head, batches, fund.points, uint64(net.CoinbaseMaturity)); err != nil {
		return z, err
	}
	if shared {
		fact, e := accountbtc.Resolve(tx, fund.outs, s.Rules.Bitcoin, uint64(s.Head.Height)+1, s.MaxActionBytes)
		if e != nil {
			return z, e
		}
		if len(fact.SplitCredits) == 0 || !fact.HasExport() || fact.GasFee.Cmp(out.Body.Fee) != 0 {
			return z, indexapi.ErrRequest
		}
		if e := c.preflightBTCAccount(ctx, s, fact, nil, nil); e != nil {
			return z, e
		}
		out.Payer, out.Contributions = fact.FeePayer, fact.Payments
		current, query, e := c.planRead(ctx)
		if e != nil {
			return z, e
		}
		_, fresh, e := c.nativeFrames(ctx, current, query.ReplayEpoch)
		if e != nil {
			return z, e
		}
		if fresh != heads || current.Instance != s.Instance || current.Head != s.Head {
			return z, indexapi.ErrChanged
		}
		return out, ctx.Err()
	}
	if err := out.checkDebits(ctx, c, s, out.Payer); err != nil {
		return z, err
	}
	return out, ctx.Err()
}

func exportHost(tx *wire.MsgTx, fund btcFeeSet) (BTCExportPreview, error) {
	var z BTCExportPreview
	paid := fund.total
	for _, out := range tx.TxOut {
		if out == nil || out.Value < 0 || out.Value > paid {
			return z, indexapi.ErrRequest
		}
		paid -= out.Value
	}
	if paid <= 0 {
		return z, indexapi.ErrRequest
	}
	prev := txscript.NewMultiPrevOutFetcher(nil)
	for j, in := range tx.TxIn {
		if in == nil || in.PreviousOutPoint != fund.points[j] || len(in.SignatureScript) != 0 {
			return z, indexapi.ErrRequest
		}
		prev.AddPrevOut(in.PreviousOutPoint, fund.outs[j])
	}
	// The SDK signs each P2TR input with a single 64-byte DEFAULT signature.
	size := btcSignedTBytes(tx)
	if size > indexapi.MaxSignedTransactionBytes {
		return z, indexapi.ErrTooLarge
	}
	signed := tx.HasWitness()
	if signed {
		if tx.SerializeSize() != size {
			return z, indexapi.ErrRequest
		}
		hashes := txscript.NewTxSigHashes(tx, prev)
		for j, in := range tx.TxIn {
			if len(in.Witness) != 1 || len(in.Witness[0]) != 64 ||
				txscript.VerifyTaprootKeySpend(fund.outs[j].PkScript[2:], in.Witness[0], tx, j, prev, hashes, nil) != nil {
				return z, indexapi.ErrRequest
			}
		}
	}
	return BTCExportPreview{HostTxID: tx.TxHash().String(), FeeSat: paid, Signed: signed, SignedBytes: size}, nil
}

func (p *BTCExportPreview) checkDebits(ctx context.Context, c *IndexClient, s indexapi.AccountStatus, owner string) error {
	byName := make(map[string]*ExportDebit)
	add := func(ticker string, precision uint8) *ExportDebit {
		if byName[ticker] == nil {
			byName[ticker] = &ExportDebit{Ticker: ticker, Precision: precision, Spendable: new(big.Int),
				Local: new(big.Int), Outbound: new(big.Int)}
		}
		return byName[ticker]
	}
	gas := add("gas", s.Rules.GasPrecision)
	for _, out := range p.Body.Outputs {
		for _, a := range out.PublicAssets {
			d := add(a.Ticker, a.Precision)
			if d.Precision != a.Precision {
				return ErrBTCAccountPreflight
			}
			if out.SpendChain == s.Chain {
				d.Local.Add(d.Local, a.Amount)
			} else {
				d.Outbound.Add(d.Outbound, a.Amount)
			}
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	precisions := make(map[string]uint8, len(names))
	for _, name := range names {
		d := byName[name]
		q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: name}
		a, err := c.AccountRead(ctx, indexapi.AccountAssetPath, q)
		if err != nil {
			return err
		}
		d.DeployID = a.Asset.TxID
		if a.Asset.Terms.Ticker != name || (name == "gas") != (d.DeployID == s.Rules.GasTxID) {
			return indexapi.ErrChanged
		}
		if a.Asset.Terms.Precision != d.Precision {
			return ErrBTCAccountPreflight
		}
		q.Owner, q.Limit = owner, 2
		rows, err := c.AccountRead(ctx, indexapi.AccountBalancePath, q)
		if err != nil {
			return err
		}
		if len(rows.Balances) > 1 || rows.Next != "" {
			return indexapi.ErrChanged
		}
		if len(rows.Balances) == 1 {
			b := rows.Balances[0]
			if b.Ticker != name || b.DeployID != d.DeployID || !validAccountAmount(b.Spendable) {
				return indexapi.ErrChanged
			}
			d.Spendable.Set(b.Spendable)
		}
		// Read the original after the BTC-only balance query. This also
		// pins the closing read to all three heads and the replay epoch.
		if err := c.checkBTCDeployment(ctx, s, p.Heads, a.Asset); err != nil {
			return err
		}
		precisions[name] = a.Asset.Terms.Precision
		p.Debits = append(p.Debits, *d)
	}
	for _, n := range p.Native {
		if err := xwire.CheckNativeXAPTransparentOutput(n.Output, precisions); err != nil {
			return err
		}
	}
	if p.Body.Fee.Cmp(p.Minimum) < 0 {
		p.FeeFailure = "below minimum fee"
	} else if p.Body.Fee.Cmp(gas.Spendable) > 0 {
		p.FeeFailure = "insufficient spendable T GAS"
	} else {
		for _, d := range p.Debits {
			total := new(big.Int).Add(d.Local, d.Outbound)
			if d.DeployID == s.Rules.GasTxID {
				total.Add(total, p.Body.Fee)
			}
			if total.Cmp(d.Spendable) > 0 {
				p.PaymentFailure = "insufficient spendable balance"
				break
			}
		}
	}
	return nil
}

// BuildBTCAccountExport keeps the original mixed T verification and host
// funding path, but appends only fields absent from this signed BTC host.
func BuildBTCAccountExport(base *wire.MsgTx, ctx envelope.Context, t txcore.TieredTransfer, routes []uint64, enabled map[uint32]bool,
	w *HostWallet, inputs []BitcoinFeeInput, fee int64, limit int) (*wire.MsgTx, error) {
	return buildMixedT(base, ctx, t, routes, enabled, w, inputs, fee, limit, accountbtc.PackTExport)
}

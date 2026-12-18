//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type BTCSharedFunding struct {
	Address string
	Inputs  []BitcoinFeeInput
	Parts   []accountbtc.Portion
}

// An empty Parts list supplies host funding only. The final input
// authorizes GAS. Every participant reviews the entire agreement.
type BTCSharedRequest struct {
	Funding    []BTCSharedFunding
	Recipients []string
	Targets    map[uint32]accountbtc.TExportTarget // leave the corresponding BTC address empty
	Outputs    []accountbtc.Output
	GasFee     *big.Int
	Budget     BitcoinFeeBudget
}

type BTCSharedDraft struct {
	draft      btcAccountDraft
	status     indexapi.AccountStatus
	release    btcHistoryRelease
	signatures map[int][]byte
}

func (r BTCSharedRequest) build(s indexapi.AccountStatus) (btcAccountDraft, error) {
	var z btcAccountDraft
	net := &chaincfg.RegressionNetParams
	b := r.Budget
	if len(r.Funding) < 2 || len(r.Outputs) == 0 || len(r.Recipients) != len(r.Outputs) ||
		len(r.Outputs) > envelope.MaxTxOutputs || b.FeeSat <= 0 || b.FeeSat > b.MaxFeeSat ||
		b.MaxFeeSat > btcutil.MaxSatoshi || b.MinChangeSat < 0 || r.GasFee == nil || r.GasFee.Sign() <= 0 {
		return z, indexapi.ErrRequest
	}
	tx := wire.NewMsgTx(2)
	due := b.FeeSat
	for n, address := range r.Recipients {
		if _, remote := r.Targets[uint32(n)]; remote {
			if address != "" || r.Outputs[n].Vout != 0 || len(r.Outputs[n].Assets) != 1 {
				return z, indexapi.ErrRequest
			}
			continue
		}
		out, err := btcAccountRecipient(address, net)
		if err != nil || r.Outputs[n].Vout != uint32(len(tx.TxOut)) || due > btcutil.MaxSatoshi-out.Value {
			return z, indexapi.ErrRequest
		}
		due += out.Value
		tx.AddTxOut(out)
	}
	ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: r.GasFee, Outputs: r.Outputs}
	ins.Targets = r.Targets
	var groups []BTCJointFunding
	vin := 0
	for _, f := range r.Funding {
		if len(f.Parts) > 0 {
			ins.Shares = append(ins.Shares, accountbtc.Share{Vin: uint32(vin), Parts: f.Parts})
		}
		groups = append(groups, BTCJointFunding{Address: f.Address, Inputs: f.Inputs})
		vin += len(f.Inputs)
	}
	if len(ins.Shares) < 2 {
		return z, indexapi.ErrRequest
	}
	return fundJointBTC(s, tx, ins, groups, b, due)
}

func (c *IndexClient) AssembleBTCShared(ctx context.Context, r BTCSharedRequest) (*BTCSharedDraft, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	net := &chaincfg.RegressionNetParams
	if s.Genesis != net.GenesisHash.String() || checkBTCAccountNetwork(net, s.Rules.Bitcoin) != nil {
		return nil, indexapi.ErrInstance
	}
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return nil, err
	}
	if pin.ExpectedView == nil || pin.ExpectedView.ReplayEpoch != q.ReplayEpoch {
		return nil, indexapi.ErrChanged
	}
	d, err := r.build(s)
	if err != nil {
		return nil, err
	}
	tx, err := accountbtc.PreviewShares(d.tx, d.fund.outs, s.Rules.Bitcoin, uint64(s.Head.Height)+1, s.MaxActionBytes)
	if err != nil {
		return nil, err
	}
	var inputs []BitcoinFeeInput
	for _, group := range r.Funding {
		for _, in := range group.Inputs {
			in.PreviousTransaction = bytes.Clone(in.PreviousTransaction)
			inputs = append(inputs, in)
		}
	}
	batches, err := btcAccountFeeBatches(s.HostQuery, BTCAccountRequest{Funding: inputs})
	if err != nil {
		return nil, err
	}
	draft := &BTCSharedDraft{draft: d, status: s, signatures: make(map[int][]byte),
		release: btcHistoryRelease{pin: pin, tx: tx, batches: batches, points: d.fund.points, maturity: uint64(net.CoinbaseMaturity)}}
	if err := draft.check(ctx, c); err != nil {
		return nil, err
	}
	return draft, nil
}

func (d *BTCSharedDraft) check(ctx context.Context, c *IndexClient) error {
	s, r := d.status, d.release
	if _, err := c.FeeRange(ctx, r.pin); err != nil {
		return err
	}
	if err := c.checkBTCFunding(ctx, s.Head, r.batches, r.points, r.maturity); err != nil {
		return err
	}
	if err := c.preflightBTCAccount(ctx, s, r.tx, nil, nil); err != nil {
		return err
	}
	fresh, err := c.btcAccountView(ctx, s.Rules.Bitcoin, s.Genesis)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(fresh, s) {
		return indexapi.ErrChanged
	}
	_, err = c.FeeRange(ctx, r.pin)
	return err
}

// Each funding wallet independently rebuilds the same unsigned bytes.
// Sign only its inputs, after rechecking the original previous outputs.
func (c *IndexClient) SignBTCShared(ctx context.Context, w *HostWallet, d *BTCSharedDraft, r BTCSharedRequest) error {
	if w == nil || d == nil || d.draft.tx == nil {
		return indexapi.ErrRequest
	}
	expected, err := r.build(d.status)
	if err != nil {
		return err
	}
	if expected.tx.TxHash() != d.draft.tx.TxHash() || !reflect.DeepEqual(expected.fund.outs, d.draft.fund.outs) {
		return indexapi.ErrRequest
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return err
	}
	if err := d.check(ctx, c); err != nil {
		return err
	}
	return signJointInputs(ctx, w, expected, script, d.signatures)
}

func (c *IndexClient) FinishBTCShared(ctx context.Context, d *BTCSharedDraft) (*SignedBTCAccount, error) {
	if d == nil || d.draft.tx == nil || len(d.signatures) != len(d.draft.tx.TxIn) {
		return nil, indexapi.ErrRequest
	}
	tx, err := joinBTCSignatures(d.draft, d.signatures)
	if err != nil {
		return nil, err
	}
	s := d.status
	fact, err := accountbtc.Resolve(tx, d.draft.fund.outs, s.Rules.Bitcoin, uint64(s.Head.Height)+1, s.MaxActionBytes)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(fact, d.release.tx) {
		return nil, indexapi.ErrChanged
	}
	if err := d.check(ctx, c); err != nil {
		return nil, err
	}
	signed, err := packBTCAccount(tx, d.draft, s.Rules.Bitcoin, s.Genesis)
	if err != nil {
		return nil, err
	}
	release := d.release
	signed.view, signed.history = &s, &release
	return signed, nil
}

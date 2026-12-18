//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// BTCJointDraft holds the frozen public agreement and collected host
// signatures. No input opening or wallet is needed for finalization.
type BTCJointDraft struct {
	draft      btcAccountDraft
	status     indexapi.AccountStatus
	release    btcHistoryRelease
	signatures map[int][]byte
}

func (inv BTCJointRecipient) destination() (string, *wire.TxOut, error) {
	if inv.route != "" {
		if inv.Address != "" {
			return "", nil, indexapi.ErrRequest
		}
		return inv.route, nil, nil
	}
	out, err := btcAccountRecipient(inv.Address, &chaincfg.RegressionNetParams)
	if err != nil {
		return "", nil, err
	}
	return hex.EncodeToString(out.PkScript), out, nil
}

// Every participant rebuilds the same transaction from its own copy of
// the agreement. Refund each funding group directly to its input script.
func (r BTCJointRequest) build(s indexapi.AccountStatus, i account.MIntent) (btcAccountDraft, error) {
	var z btcAccountDraft
	net := &chaincfg.RegressionNetParams
	b := r.Budget
	if i.Joint == nil || !i.ValidShape() || len(r.Funding) == 0 || len(r.Recipients) != len(i.Joint.Recipients) ||
		b.FeeSat <= 0 || b.FeeSat > b.MaxFeeSat || b.MaxFeeSat > btcutil.MaxSatoshi || b.MinChangeSat < 0 ||
		r.GasFee == nil || r.GasFee.Sign() <= 0 {
		return z, indexapi.ErrRequest
	}
	tx := wire.NewMsgTx(2)
	due := b.FeeSat
	var auth []byte
	for n, inv := range r.Recipients {
		owner, out, err := inv.destination()
		if err != nil {
			return z, err
		}
		row := i.Joint.Recipients[n]
		if row.Index != uint32(n) || row.Owner != owner ||
			row.View != inv.View || row.Count != inv.Count {
			return z, indexapi.ErrRequest
		}
		auth = binary.AppendUvarint(auth, uint64(len(inv.Signature)))
		auth = append(auth, inv.Signature...)
		if out != nil {
			due += out.Value
			tx.AddTxOut(out)
		}
	}
	payers := i.Joint.Payers
	vin := 0
	for _, f := range r.Funding {
		if f.Count > 0 {
			dest, err := btcAccountRecipient(f.Address, net)
			if err != nil || len(payers) == 0 || payers[0].Index != uint32(vin) || payers[0].Count != f.Count || payers[0].Owner != hex.EncodeToString(dest.PkScript) {
				return z, indexapi.ErrRequest
			}
			payers = payers[1:]
		}
		vin += len(f.Inputs)
	}
	if len(payers) != 0 {
		return z, indexapi.ErrRequest
	}
	ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: r.GasFee, Private: &i, Invoice: auth}
	return fundJointBTC(s, tx, ins, r.Funding, b, due)
}

// AssembleBTCJoint runs in the selected local assembler. All participants
// have to use one certified registry and one history reference.
func (c *IndexClient) AssembleBTCJoint(ctx context.Context, r BTCJointRequest, offers []*BTCJointOffer,
	outputs [][]BTCJointAmount) (*BTCJointDraft, error) {
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return nil, err
	}
	net := &chaincfg.RegressionNetParams
	if !s.Ready || s.Genesis != net.GenesisHash.String() || checkBTCAccountNetwork(net, s.Rules.Bitcoin) != nil ||
		len(offers) == 0 || offers[0] == nil || offers[0].instance != s.Instance {
		return nil, indexapi.ErrInstance
	}
	intent, err := r.assemble(offers, outputs)
	if err != nil {
		return nil, err
	}
	known := make(map[string]account.MState)
	for n, row := range intent.LocalRows()[1] {
		st, ok := known[row.Owner]
		if !ok {
			st, err = c.accountMState(ctx, s, row.Owner)
			if err != nil {
				return nil, err
			}
			known[row.Owner] = st
		}
		intent.Joint.Recipients[n].Prior = st.Ref != "" && st.View == row.View
	}
	draft, err := r.build(s, intent)
	if err != nil {
		return nil, err
	}
	ids, err := m.JointMarkers(intent)
	if err != nil {
		return nil, err
	}
	guard := &btcPlanGuard{PlanVerifier: offers[0].verifier.PinJoint(ids), height: offers[0].height, ref: intent.Ref}
	var funding []BitcoinFeeInput
	for _, group := range r.Funding {
		for _, in := range group.Inputs {
			in.PreviousTransaction = bytes.Clone(in.PreviousTransaction)
			funding = append(funding, in)
		}
	}
	batches, err := btcAccountFeeBatches(s.HostQuery, BTCAccountRequest{Funding: funding})
	if err != nil {
		return nil, err
	}
	last := draft.fund.outs[len(draft.fund.outs)-1]
	preview := account.Transaction{Context: s.Rules.Bitcoin, Height: uint64(s.Head.Height) + 1, TxID: draft.tx.TxHash().String(),
		FeePayer: hex.EncodeToString(last.PkScript), Operation: envelope.Transfer, GasFee: new(big.Int).Set(r.GasFee), Private: &intent}
	release := btcHistoryRelease{guard: guard, tx: preview, batches: batches, points: draft.fund.points, maturity: uint64(net.CoinbaseMaturity)}
	d := &BTCJointDraft{draft: draft, status: s, release: release, signatures: make(map[int][]byte)}
	if err := d.check(ctx, c, preview); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *BTCJointDraft) check(ctx context.Context, c *IndexClient, tx account.Transaction) error {
	s := d.status
	r := &d.release
	v, err := c.btcAccountView(ctx, s.Rules.Bitcoin, s.Genesis)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(v, s) {
		return indexapi.ErrChanged
	}
	if r.pin.ExpectedView != nil {
		if _, err := c.FeeRange(ctx, r.pin); err != nil {
			return err
		}
	}
	if err := c.checkBTCFunding(ctx, s.Head, r.batches, r.points, r.maturity); err != nil {
		return err
	}
	history, pin, err := r.guard.checkBTCPlan(ctx, c, s, *tx.Private, nil)
	if err != nil {
		return err
	}
	if err := c.preflightBTCAccount(ctx, s, tx, r.guard, history); err != nil {
		return err
	}
	if r.pin.ExpectedView == nil {
		r.pin = pin
	}
	_, err = c.FeeRange(ctx, r.pin)
	return err
}

//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

func (d *BTCJointDraft) review(w *HostWallet, owner string, a *BTCMAccount, spend, receive []BTCJointAmount) error {
	intent := *d.release.tx.Private
	payer, recipient := false, false
	for _, p := range intent.Joint.Payers {
		payer = payer || p.Owner == owner
	}
	for _, p := range intent.Joint.Recipients {
		recipient = recipient || p.Owner == owner
	}
	if payer != (len(spend) != 0) || recipient != (len(receive) != 0) {
		return indexapi.ErrRequest
	}
	if !payer && !recipient {
		return nil
	}
	if a == nil || a.instance != d.status.Instance || a.owner != owner || a.ProofRef() != intent.Ref {
		return indexapi.ErrInstance
	}
	who, err := planIdentity(owner)
	if err != nil {
		return err
	}
	positions, err := a.jointAssets(spend)
	if err != nil {
		return err
	}
	debts, err := jointAmounts(spend, positions)
	if err != nil {
		return err
	}
	prior := make(map[int]m.RunDebit)
	for id, pos := range positions {
		prior[pos] = a.scan.holding(id).debit
	}
	// A signer may receive a new asset. Resolve it against the public
	// registry verified at import, independently of the payer's receipts.
	// Keep separate outputs separate, including repeat visits to this owner.
	var incoming []m.JointItem
	for _, row := range intent.Joint.Recipients {
		if row.Owner != owner {
			continue
		}
		if uint64(row.Count) > uint64(len(receive)) {
			return indexapi.ErrRequest
		}
		items := receive[:row.Count]
		receive = receive[row.Count:]
		positions := make(map[string]int)
		for _, item := range items {
			key := mSelection(item.Ticker, item.DeployID)
			pos := mAssetPosition(a.registry, key)
			if pos < 0 {
				return indexapi.ErrNotFound
			}
			positions[key] = pos
		}
		group, err := jointAmounts(items, positions)
		if err != nil || len(group) != len(items) {
			return indexapi.ErrRequest
		}
		incoming = append(incoming, group...)
	}
	if len(receive) != 0 {
		return indexapi.ErrRequest
	}
	k, err := btcMKeys(w, d.status.Rules.Bitcoin)
	if err != nil {
		return err
	}
	defer k.Clear()
	return a.scan.view.ReviewJoint(intent, who, k.ViewSecret, prior, debts, incoming)
}

// SignBTCJoint is called serially by each funding wallet with its own
// agreement. Supply one aggregate per asset per owned output in output
// order. Review private items locally and sign only owned P2TR inputs.
func (c *IndexClient) SignBTCJoint(ctx context.Context, w *HostWallet, d *BTCJointDraft, r BTCJointRequest,
	a *BTCMAccount, spend, receive []BTCJointAmount) error {
	if w == nil || d == nil || d.release.tx.Private == nil {
		return indexapi.ErrRequest
	}
	expected, err := r.build(d.status, *d.release.tx.Private)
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
	if err := d.review(w, hex.EncodeToString(script), a, spend, receive); err != nil {
		return err
	}
	if err := d.check(ctx, c, d.release.tx); err != nil {
		return err
	}
	return signJointInputs(ctx, w, expected, script, d.signatures)
}

func (c *IndexClient) FinishBTCJoint(ctx context.Context, d *BTCJointDraft) (*SignedBTCAccount, error) {
	if d == nil || d.draft.tx == nil || len(d.signatures) != len(d.draft.tx.TxIn) {
		return nil, indexapi.ErrRequest
	}
	tx, err := joinBTCSignatures(d.draft, d.signatures)
	if err != nil {
		return nil, err
	}
	s := d.status
	decoded, err := accountbtc.Resolve(tx, d.draft.fund.outs, s.Rules.Bitcoin, uint64(s.Head.Height)+1, s.MaxActionBytes)
	if err != nil {
		return nil, err
	}
	preview := d.release.tx
	if decoded.TxID != preview.TxID || decoded.Operation != preview.Operation || decoded.FeePayer != preview.FeePayer ||
		decoded.GasFee == nil || decoded.GasFee.Cmp(preview.GasFee) != 0 || !decoded.MatchIntent(preview.Private) {
		return nil, indexapi.ErrRequest
	}
	if err := d.check(ctx, c, decoded); err != nil {
		return nil, err
	}
	signed, err := packBTCAccount(tx, d.draft, s.Rules.Bitcoin, s.Genesis)
	if err != nil {
		return nil, err
	}
	release := d.release
	release.tx = decoded
	signed.view, signed.history = &s, &release
	return signed, nil
}

//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// BTCMDisclosure is intended only for the chosen verifier. It opens one
// signed commitment. It proves neither key ownership nor a balance.
type BTCMDisclosure struct {
	Instance string
	Owner    string
	Item     BTCMMovement
	Blind    [32]byte
}

type btcMSelection struct {
	item   BTCMMovement
	result *BTCMDisclosure
}

func (t BTCMMovement) selector(owner string) m.PlanItem {
	return m.PlanItem{Owner: owner, Incoming: t.Incoming, Ordinal: t.Ordinal}
}

func (t BTCMMovement) validItem() bool {
	_, txErr := indexapi.ParseID(t.TxID)
	_, deployErr := indexapi.ParseID(t.DeployID)
	return (!t.FromNative || t.Incoming && (t.ETHAt != 0 || t.BTCAt != 0)) && txErr == nil && deployErr == nil && t.Block.Validate() == nil && t.Block.Height >= 0 &&
		validAccountAmount(t.Amount) && t.Amount.Sign() > 0
}

// DiscloseBTCM accepts a single explicit selection from ViewBTCM. Only
// release it after the complete replay and the final live-view check.
func (c *IndexClient) DiscloseBTCM(ctx context.Context, keys *PersonalKeys, sys *m.SnapshotSystem, item BTCMMovement) (*BTCMDisclosure, error) {
	if !item.validItem() {
		return nil, indexapi.ErrRequest
	}
	item.Amount = new(big.Int).Set(item.Amount)
	pick := btcMSelection{item: item}
	if _, err := c.viewBTCM(ctx, keys, sys, &pick); err != nil {
		return nil, err
	}
	if pick.result == nil {
		return nil, indexapi.ErrNotFound
	}
	return pick.result, nil
}

func (r *btcPlanReplay) capture(e indexapi.AccountEvent, keys *PersonalKeys, book *m.SnapshotBook, pos int) error {
	item := r.pick.item
	if r.pick.result != nil || r.report == nil || item.Block != e.Block || item.Position != e.Position ||
		!slices.ContainsFunc(r.report.Movements, func(v BTCMMovement) bool { return reflect.DeepEqual(v, item) }) {
		return indexapi.ErrChanged
	}
	a := item.selector(r.owner)
	st := e.Result.Private.Statement
	i := st.Intent
	var note m.Recovered
	var err error
	if i.Mode.CreditOnly() {
		note, err = r.conversion.RecoverM(st, book, keys.ViewSecret, true)
	} else {
		ref, parseErr := indexapi.ParseID(i.Ref)
		if parseErr != nil {
			return parseErr
		}
		v, ok := r.ledger.PlanView(ref)
		if !ok {
			return errPlanRefMissing
		}
		note, err = v.OpenPlanItem(i, a, keys.ViewSecret)
	}
	if err != nil {
		return err
	}
	if err := book.CheckPlanItem(i, a, note); err != nil {
		return err
	}
	if i.Mode.IsMint() {
		note.AssetIndex = pos
	}
	if note.AssetIndex >= r.next || r.assets[note.AssetIndex].TxID != item.DeployID || item.Amount.Cmp(note.Amount) != 0 {
		return errPlanRows
	}
	out := &BTCMDisclosure{Instance: r.status.Instance, Owner: r.owner, Item: item}
	note.Blind.FillBytes(out.Blind[:])
	r.pick.result = out
	return nil
}

// VerifyBTCMDisclosure asks the pinned Indexer only for public registry
// and history data. Membership and proof acceptance come from the live
// branch. Host authorization, item identity and opening are checked here.
func (c *IndexClient) VerifyBTCMDisclosure(ctx context.Context, d *BTCMDisclosure) error {
	if d == nil || d.Owner == "" || !d.Item.validItem() || d.Item.ETHAt != 0 {
		return indexapi.ErrRequest
	}
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return err
	}
	if !s.Ready {
		return indexapi.ErrNotReady
	}
	net := &chaincfg.RegressionNetParams
	if d.Instance != s.Instance || s.Rules.MProfile == "" || s.Genesis != net.GenesisHash.String() ||
		s.Chain != s.Rules.Bitcoin.Chain || checkBTCAccountNetwork(net, s.Rules.Bitcoin) != nil {
		return indexapi.ErrInstance
	}
	item := d.Item
	if item.BTCAt != 0 {
		return c.verifyBTCMDeposit(ctx, s, d)
	}
	h := uint64(item.Block.Height)
	if h < s.StartHeight || item.Block.Height > s.Head.Height {
		return indexapi.ErrChanged
	}
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return err
	}
	assets, err := c.accountRegistry(ctx, s)
	if err != nil {
		return err
	}
	pos := slices.IndexFunc(assets, func(a account.Asset) bool { return a.TxID == item.DeployID })
	if pos < 0 || assets[pos].Height > h || assets[pos].Terms.Ticker != item.Ticker || assets[pos].Terms.Precision != item.Precision {
		return indexapi.ErrRequest
	}
	var mature uint64
	if item.Mode.IsMint() {
		depth, err := asset.MintDepth(s.Chain)
		if err != nil {
			return err
		}
		mature = h + depth
	}
	if item.MatureAt != mature {
		return indexapi.ErrRequest
	}
	rows := assets
	if item.Mode.IsMint() {
		rows = assets[pos : pos+1]
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, rows)
	if err != nil {
		return err
	}
	note := m.Recovered{AssetIndex: pos, Amount: item.Amount, Blind: new(big.Int).SetBytes(d.Blind[:])}
	q := indexapi.PlanRead{ReplayEpoch: pin.ExpectedView.ReplayEpoch, Height: h, Limit: indexapi.MaxItems, WithOriginals: true}
	found := false
	err = c.walkBTCPlan(ctx, s, q, func(b indexapi.PlanBlock) error {
		if b.Point.Height == item.Block.Height && b.Point != item.Block {
			return indexapi.ErrChanged
		}
		for _, e := range b.Events {
			if e.TxID != item.TxID {
				continue
			}
			if found || e.Block != item.Block || e.Position != item.Position {
				return indexapi.ErrChanged
			}
			i := e.Result.Private.Statement.Intent
			if i.Mode != item.Mode {
				return indexapi.ErrRequest
			}
			if i.Mode.IsMint() {
				if e.Result.MintPosition(assets) != pos {
					return indexapi.ErrRequest
				}
				note.AssetIndex = 0
			}
			if err := book.CheckPlanItem(i, item.selector(d.Owner), note); err != nil {
				return err
			}
			found = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return indexapi.ErrNotFound
	}
	_, err = c.FeeRange(ctx, pin)
	return err
}

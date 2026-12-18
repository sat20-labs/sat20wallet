//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type BTCDeposit struct {
	indexapi.PlanReceipt
	Amount *big.Int
}

// An inbound account credit has no Bitcoin transaction. Verify every
// registration against the signed original and the committed native block.
func (c *IndexClient) btcTransfers(ctx context.Context, s indexapi.AccountStatus, h *chainview.History,
	heads accounteth.Heads, a account.Asset, owner string) ([]BTCDeposit, error) {
	v := nativeTView{s, h, heads, wire.NativeXAPContext{Universe: s.Rules.Bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}}
	d := indexapi.BTCDepositQuery{Owner: owner, Chain: s.Chain, DeployID: a.TxID, Limit: indexapi.MaxItems}
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: heads.ReplayEpoch, Deposits: &d}
	var entries []BTCDeposit
	total := -1
	for {
		page, err := c.readPlanView(ctx, q, &heads)
		if err != nil {
			return nil, err
		}
		b := page.Deposits
		if b == nil || len(b.Items) != 0 || b.Total < d.Offset || total >= 0 && b.Total != total ||
			len(b.Receipts) != min(d.Limit, b.Total-d.Offset) {
			return nil, indexapi.ErrChanged
		}
		total = b.Total
		for _, r := range b.Receipts {
			w, err := h.At(s.Chain, r.Native)
			if err != nil || r.BTCAt == 0 || r.BTCAt != w.Boundary() || r.ETHAt != 0 || r.Slot == 0 ||
				len(entries) > 0 && !earlierReceipt(entries[len(entries)-1].PlanReceipt, r) {
				return nil, indexapi.ErrChanged
			}
			n, err := c.btcArrivalAmount(ctx, v, r, a, owner)
			if err != nil {
				return nil, err
			}
			entries = append(entries, BTCDeposit{r, n})
		}
		d.Offset += len(b.Receipts)
		if d.Offset == total {
			return entries, nil
		}
	}
}

// Read only delivered increments in native order. The receiver still
// verifies the signed source, native inclusion and resulting balance.
func (c *IndexClient) cReceipts(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, chain uint32, owner, id string, limit int) ([]indexapi.PlanReceipt, error) {
	d := indexapi.BTCDepositQuery{Confidential: true, Owner: owner, Chain: chain, DeployID: id, Limit: limit}
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: heads.ReplayEpoch, Deposits: &d}
	var rows []indexapi.PlanReceipt
	total := -1
	for {
		p, err := c.readPlanView(ctx, q, &heads)
		if err != nil {
			return nil, err
		}
		b := p.Deposits
		if b == nil || len(b.Items) != 0 || b.Total < d.Offset || total >= 0 && b.Total != total ||
			len(b.Receipts) != min(d.Limit, b.Total-d.Offset) {
			return nil, indexapi.ErrChanged
		}
		total = b.Total
		for _, r := range b.Receipts {
			native := r.SourceChain == 0
			if r.Index >= envelope.MaxTxOutputs || native && r.Index != 0 || r.Slot == 0 || len(rows) != 0 && !earlierReceipt(rows[len(rows)-1], r) ||
				native && (r.Source != "" || r.XAP != "" || !chainindex.ValidHash(r.TxID) || r.Native.Height == 0 || r.Native.Height > heads.Native.Height) ||
				r.BTCAt > heads.Bitcoin.Height || r.ETHAt > heads.Ethereum.Height ||
				chain == s.Chain && (!native && r.SourceChain != accounteth.Chain || r.BTCAt == 0 || r.ETHAt != 0) ||
				chain == accounteth.Chain && (!native && r.SourceChain != s.Chain || r.ETHAt == 0 || r.BTCAt != 0) {
				return nil, indexapi.ErrChanged
			}
			rows = append(rows, r)
		}
		d.Offset = len(rows)
		if d.Offset == total {
			return rows, nil
		}
	}
}

func (c *IndexClient) checkCCredit(ctx context.Context, v nativeTView, e *account.CEffect, expected indexapi.PlanReceipt, due bool) error {
	rows, err := c.cReceipts(ctx, v.status, v.heads, e.Transfer.Destination, e.Transfer.To, e.DeployID, indexapi.MaxItems)
	if err != nil {
		return err
	}
	found := false
	for _, r := range rows {
		// Standalone D3 receipts have no external host. Several can
		// share a destination and a boundary in the same view.
		if r.Index == expected.Index && r.Source == expected.Source && (expected.Source != "" || r.TxID == expected.TxID) {
			if found || r != expected {
				return indexapi.ErrChanged
			}
			found = true
		}
	}
	if found != due {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}

// Match the combined registration, the native block member and the
// target ledger entry. Checking the reconstructed TxID alone is insufficient.
func (c *IndexClient) checkRegistration(ctx context.Context, v nativeTView, tx *wire.MsgTx, r indexapi.PlanReceipt) error {
	p, err := c.nativeTPage(ctx, v, r.TxID, true)
	if err != nil {
		return err
	}
	var raw bytes.Buffer
	if p.Native == nil || tx.Serialize(&raw) != nil || !bytes.Equal(p.Native.Original, raw.Bytes()) ||
		p.Native.Block != r.Native || p.Native.Slot != r.Slot ||
		p.Native.Registration == nil || *p.Native.Registration != r || nativeMember(v, r.TxID, p.Native, tx) != nil {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}

func (c *IndexClient) btcArrivalAmount(ctx context.Context, v nativeTView, r indexapi.PlanReceipt, a account.Asset, owner string) (*big.Int, error) {
	if r.SourceChain == accounteth.Chain {
		src, err := c.ethExport(ctx, v, r.Source)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(src.Receipts, r) {
			return nil, indexapi.ErrChanged
		}
		tx, err := buildPlanAnchor(r.Source, r.Index, src.ExportTerms)
		if err != nil {
			return nil, err
		}
		if err := c.checkRegistration(ctx, v, tx, r); err != nil {
			return nil, err
		}
		o := src.Body.Outputs[r.Index]
		if o.SpendChain != v.status.Chain || hex.EncodeToString(o.PublicCondition) != owner {
			return nil, indexapi.ErrChanged
		}
		for _, x := range o.PublicAssets {
			if x.Ticker == a.Terms.Ticker && x.Precision == a.Terms.Precision {
				return new(big.Int).Set(x.Amount), nil
			}
		}
		return nil, indexapi.ErrChanged
	}
	st, err := c.nativeExit(ctx, v, r, v.status.Chain, owner)
	if err != nil {
		return nil, err
	}
	out := st.Outputs[0]
	for _, x := range out.Output.Assets {
		if x.Name.Ticker == a.Terms.Ticker && out.Assets[x.Name].Deployment.HostTxID == a.TxID && x.Amount.Precision == int(a.Terms.Precision) {
			return new(big.Int).Set(x.Amount.Value), nil
		}
	}
	return nil, indexapi.ErrChanged
}

func (c *IndexClient) BTCMFromNative(ctx context.Context, address string, after *BTCExitCursor, limit int) (BTCExitPage, error) {
	return c.btcPrivateExits(ctx, address, after, limit, txcore.TierAssetHidden)
}

func (c *IndexClient) BTCCFromNative(ctx context.Context, address string, after *BTCExitCursor, limit int) (BTCExitPage, error) {
	return c.btcPrivateExits(ctx, address, after, limit, txcore.TierAmountHidden)
}

func (c *IndexClient) btcPrivateExits(ctx context.Context, address string, after *BTCExitCursor, limit int, tier txcore.DisclosureTier) (BTCExitPage, error) {
	out, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
	if err != nil {
		return BTCExitPage{}, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return BTCExitPage{}, err
	}
	return c.nativeExits(ctx, v, v.status.Chain, hex.EncodeToString(out.PkScript), after, limit, tier)
}

func (c *IndexClient) ETHMFromNative(ctx context.Context, owner [20]byte, after *ETHExitCursor, limit int) (ETHExitPage, error) {
	return c.ethPrivateExits(ctx, owner, after, limit, txcore.TierAssetHidden)
}

func (c *IndexClient) ETHCFromNative(ctx context.Context, owner [20]byte, after *ETHExitCursor, limit int) (ETHExitPage, error) {
	return c.ethPrivateExits(ctx, owner, after, limit, txcore.TierAmountHidden)
}

func (c *IndexClient) ethPrivateExits(ctx context.Context, owner [20]byte, after *ETHExitCursor, limit int, tier txcore.DisclosureTier) (ETHExitPage, error) {
	if owner == ([20]byte{}) {
		return ETHExitPage{}, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return ETHExitPage{}, err
	}
	p, err := c.nativeExits(ctx, v, accounteth.Chain, hex.EncodeToString(owner[:]), (*BTCExitCursor)(after), limit, tier)
	if err != nil {
		return ETHExitPage{}, err
	}
	return ETHExitPage{Heads: p.Heads, Total: p.Total, Rows: p.Rows, Next: (*ETHExitCursor)(p.Next)}, nil
}

func (c *IndexClient) btcTargetInput(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, point envelope.OutPoint, at uint64) (BitcoinFeeInput, []byte, error) {
	input, script, err := c.btcTargetScript(ctx, s, heads, point, at)
	if err == nil && script == nil {
		err = indexapi.ErrChanged
	}
	return input, script, err
}

// A target can be absent on this branch. Address discovery then has
// nothing to match for this sibling. Missing evidence for a mined
// transaction and failed view checks must still stop the page.
func (c *IndexClient) btcTargetScript(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, point envelope.OutPoint, at uint64) (BitcoinFeeInput, []byte, error) {
	var z BitcoinFeeInput
	if at > heads.Bitcoin.Height {
		return z, nil, indexapi.ErrNotReady
	}
	id := point.Hash.String()
	st, _, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, id, &heads)
	if err != nil {
		return z, nil, err
	}
	if st.Host.Block == nil || st.Host.Block.Height > at {
		return z, nil, nil
	}
	tx, err := indexapi.ReadBTCOriginal(id, st.Host.Original)
	if err != nil {
		return z, nil, err
	}
	if uint64(point.Index) >= uint64(len(tx.TxOut)) || !txscript.IsPayToTaproot(tx.TxOut[point.Index].PkScript) {
		return z, nil, nil
	}
	return BitcoinFeeInput{PreviousTransaction: st.Host.Original, OutputIndex: point.Index}, tx.TxOut[point.Index].PkScript, nil
}

// A point lookup retains spent rows. Only absence at a verified E or
// another source owning the same physical point invalidates an arrival.
// Missing history, inconsistent contents and changed views remain errors.
func (c *IndexClient) btcArrivalCoin(ctx context.Context, v nativeTView, want account.BasketCoin) (*account.BasketCoin, BitcoinFeeInput, error) {
	var input BitcoinFeeInput
	if want.Height == 0 || want.Height > v.heads.Bitcoin.Height || want.Origin == "" {
		return nil, input, indexapi.ErrChanged
	}
	point := want.Previous.ID
	coin, err := c.basketCoin(ctx, v.status, point)
	missing := errors.Is(err, indexapi.ErrNotFound)
	if err != nil && !missing {
		return nil, input, err
	}
	if !want.ValidTier(true) {
		if missing || coin.Origin != want.Origin || coin.Previous.Context != want.Previous.Context || coin.Previous.Num != want.Previous.Num {
			q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, Limit: 1}
			_, err = c.readPlanView(ctx, q, &v.heads)
			return nil, input, err
		}
		var script []byte
		input, script, err = c.btcTargetInput(ctx, v.status, v.heads, point, want.Height)
		if err != nil {
			return nil, BitcoinFeeInput{}, err
		}
		want.Owner = hex.EncodeToString(script)
	} else if missing {
		return nil, input, indexapi.ErrChanged
	}
	want.SpentBy = coin.SpentBy
	if want.SpentBy != "" && !chainindex.ValidHash(want.SpentBy) || !reflect.DeepEqual(want, coin) {
		return nil, BitcoinFeeInput{}, indexapi.ErrChanged
	}
	return &coin, input, nil
}

// Match the authenticated D3 to the exact target and its ledger row.
// The proof opens under the native context. Only a BTC recipient has a
// physical host input to return to the caller.
func (c *IndexClient) openDeparture(ctx context.Context, heads accounteth.Heads, id string, coin account.BasketCoin, keys *PersonalKeys) (txcore.SemiOpening, BitcoinFeeInput, error) {
	var z txcore.SemiOpening
	var in BitcoinFeeInput
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, in, err
	}
	if v.heads != heads || !c.semi.UsesBaskets() {
		return z, in, indexapi.ErrChanged
	}
	src, err := c.nativeTTransaction(ctx, v, id)
	if err != nil {
		return z, in, err
	}
	if src.departure == nil || !src.semi.IsExit() || src.TxID != id || src.Registration != nil {
		return z, in, indexapi.ErrChanged
	}
	want := *src.departure
	if src.BTCAt != 0 {
		var lock []byte
		in, lock, err = c.btcTargetInput(ctx, v.status, v.heads, want.Previous.ID, src.BTCAt)
		if err != nil {
			return z, in, err
		}
		want.Owner = hex.EncodeToString(lock)
	}
	if !reflect.DeepEqual(want, coin) {
		return z, BitcoinFeeInput{}, indexapi.ErrChanged
	}
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return z, BitcoinFeeInput{}, err
	}
	row, err := openNativeM(book, src, 0, keys)
	if err != nil {
		return z, BitcoinFeeInput{}, err
	}
	return row, in, nil
}

// An independent D3 has no external source. Recompute the target position
// from the original native block, including when E has not arrived yet.
func (c *IndexClient) nativeExit(ctx context.Context, v nativeTView, r indexapi.PlanReceipt, target uint32, owner string) (*NativeTStatus, error) {
	if r.SourceChain != 0 || r.Source != "" || r.XAP != "" || r.Index != 0 || r.Slot == 0 ||
		(r.BTCAt != 0) != (target == v.status.Chain) || (r.ETHAt != 0) != (target == accounteth.Chain) {
		return nil, indexapi.ErrChanged
	}
	d := indexapi.BTCDepositQuery{SourceChain: uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest), Chain: target, Owner: owner}
	var lock []byte
	if owner != "" {
		var err error
		lock, err = d.Condition()
		if err != nil {
			return nil, indexapi.ErrChanged
		}
	}
	st, err := c.nativeTTransaction(ctx, v, r.TxID)
	if err != nil {
		return nil, err
	}
	if st.Block != r.Native || st.Slot != r.Slot || st.BTCAt != r.BTCAt || st.ETHAt != r.ETHAt ||
		st.Registration != nil || st.GasFee.Sign() != 0 || st.SatFee != 0 || !st.exported(0) || len(st.Outputs) == 0 {
		return nil, indexapi.ErrChanged
	}
	out := st.Outputs[0]
	parse := xwire.ParsePaymentD3Script
	if st.departure != nil {
		parse = xwire.ParseSemiD3Script
	}
	chain, pk, err := parse(out.Output.PkScript)
	if err == nil && st.departure != nil && chain == v.status.Chain {
		_, pk, err = c.btcTargetInput(ctx, v.status, v.heads, st.departure.Previous.ID, v.heads.Bitcoin.Height)
	}
	if err != nil || chain != target || owner != "" && !bytes.Equal(pk, lock) {
		return nil, indexapi.ErrChanged
	}

	return st, nil
}

type BTCExitPage struct {
	Heads accounteth.Heads
	Total int
	Rows  []*NativeTStatus
	Next  *BTCExitCursor
}
type BTCExitCursor struct {
	tier            txcore.DisclosureTier
	heads           accounteth.Heads
	target          uint32
	owner, instance string
	offset, total   int
	last            indexapi.PlanReceipt
}

// BTCFromNative finds standalone D3 exits by the destination lock, even
// before the owner has any assets or host funding. A combined registration
// is a different source, discoverable with BTCFromETH.
func (c *IndexClient) BTCFromNative(ctx context.Context, address string, after *BTCExitCursor, limit int) (BTCExitPage, error) {
	var z BTCExitPage
	if limit < 1 || limit > indexapi.MaxItems {
		return z, indexapi.ErrRequest
	}
	owner, s, q, err := c.planBTCAddress(ctx, address)
	if err != nil {
		return z, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if v.status.HostQuery != s.HostQuery || v.status.Head != s.Head || v.heads.ReplayEpoch != q.ReplayEpoch {
		return z, indexapi.ErrChanged
	}
	return c.nativeExits(ctx, v, s.Chain, owner, after, limit, txcore.TierTransparent)
}

type ETHExitPage struct {
	Heads accounteth.Heads
	Total int
	Rows  []*NativeTStatus
	Next  *ETHExitCursor
}

type ETHExitCursor BTCExitCursor

// ETHFromNative also finds receipts after the whole balance was spent.
// It excludes combined BTC registrations, which belong to ETHTDeposits.
func (c *IndexClient) ETHFromNative(ctx context.Context, owner [20]byte, after *ETHExitCursor, limit int) (ETHExitPage, error) {
	if owner == ([20]byte{}) || limit < 1 || limit > indexapi.MaxItems {
		return ETHExitPage{}, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return ETHExitPage{}, err
	}
	page, err := c.nativeExits(ctx, v, accounteth.Chain, hex.EncodeToString(owner[:]), (*BTCExitCursor)(after), limit, txcore.TierTransparent)
	if err != nil {
		return ETHExitPage{}, err
	}
	return ETHExitPage{Heads: page.Heads, Total: page.Total, Rows: page.Rows, Next: (*ETHExitCursor)(page.Next)}, nil
}

func (c *IndexClient) nativeExits(ctx context.Context, v nativeTView, target uint32, owner string, after *BTCExitCursor, limit int, tier txcore.DisclosureTier) (BTCExitPage, error) {
	var z BTCExitPage
	if limit < 1 || limit > indexapi.MaxItems || tier != txcore.TierTransparent && !v.status.Rules.NativeM || tier == txcore.TierAmountHidden && v.status.Rules.CKey == "" {
		return z, indexapi.ErrRequest
	}
	cur := BTCExitCursor{tier: tier, owner: owner, instance: v.status.Instance, heads: v.heads, target: target}
	if after != nil {
		if after.tier != tier || after.target != target || after.owner != owner || after.instance != cur.instance || after.heads != v.heads {
			return z, indexapi.ErrChanged
		}
		cur = *after
	}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch}
	q.Deposits = &indexapi.BTCDepositQuery{Private: tier == txcore.TierAssetHidden, Confidential: tier == txcore.TierAmountHidden, SourceChain: uint32(envelope.SatoshiNet)<<8 | uint32(envelope.Regtest), Chain: target, Owner: owner, Offset: cur.offset, Limit: limit}
	p, err := c.readPlanView(ctx, q, &v.heads)
	if err != nil {
		return z, err
	}
	b := p.Deposits
	if len(b.Items) != 0 || b.Total < cur.offset || after != nil && (cur.total != b.Total || cur.offset == b.Total) || len(b.Receipts) != min(limit, b.Total-cur.offset) {
		return z, indexapi.ErrChanged
	}
	cur.total = b.Total
	out := BTCExitPage{Heads: v.heads, Total: b.Total}
	for _, r := range b.Receipts {
		if cur.offset > 0 && !earlierReceipt(cur.last, r) {
			return z, indexapi.ErrChanged
		}
		st, err := c.nativeExit(ctx, v, r, target, owner)
		if err != nil {
			return z, err
		}
		// The proof authenticates the source. The destination determines
		// the account page, including a public payment from a C/M input.
		private := st.Outputs[0].Output.SAssets != nil
		if private != (tier != txcore.TierTransparent) || (st.outC != nil) != (tier == txcore.TierAmountHidden) ||
			tier == txcore.TierAssetHidden && !st.semi.IsExit() {
			return z, indexapi.ErrChanged
		}
		out.Rows = append(out.Rows, st)
		cur.last = r
		cur.offset++
	}
	if cur.offset < cur.total {
		out.Next = &cur
	}
	return out, ctx.Err()
}

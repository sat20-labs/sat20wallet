//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

// Reuse the authenticated native output. Only its intended recipient
// opens it. Every replay includes it at the same global position.
type nativeIncome struct {
	dest uint32
	row  *NativeTStatus
	book nativeBook
}

func (n *nativeIncome) credit(b *m.RunLedger, target [32]byte, i account.MIntent) (uint64, error) {
	return b.CreditNative(n.dest, target, i.Recipient, i.Delta)
}
func (n *nativeIncome) open(k *PersonalKeys, prefix int) (m.Recovered, error) {
	var z m.Recovered
	o, err := openNativeM(n.book, n.row, 0, k)
	if err != nil {
		return z, err
	}
	defer clear(o.Seed[:])
	if len(o.Assets) != 1 || n.row.checkItem(n.book.View, o) != nil {
		return z, errPlanRows
	}
	e := o.Assets[0]
	id, ok := n.book.NativeDeployments[e.Name.Ticker]
	pos := btcMDeployment(n.book.registry, id.HostTxID)
	if !ok || pos < 0 || pos >= prefix {
		return z, errPlanRows
	}
	return m.Recovered{AssetIndex: pos, Amount: e.Amount, Blind: new(big.Int).SetBytes(o.Seed[:])}, nil
}
func nativeIncomeView(s indexapi.AccountStatus, h *chainview.History, heads accounteth.Heads) nativeTView {
	return nativeTView{s, h, heads, wire.NativeXAPContext{Universe: s.Rules.Bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}}
}

func (c *IndexClient) incomeFromNative(ctx context.Context, v nativeTView, r *btcPlanReplay, a indexapi.PlanReceipt) (planIncome, error) {
	var z planIncome
	dest := r.execution.Chain
	st, err := c.nativeExit(ctx, v, a, dest, "")
	if err != nil {
		return z, err
	}
	if !st.semi.IsExit() {
		return z, errPlanRows
	}
	i := st.exit
	if dest == accounteth.Chain {
		domain, to, ok := i.ETHRoute()
		if !ok || domain != r.ledger.Domain {
			return z, errPlanRows
		}
		z.owner = hex.EncodeToString(to[:])
	} else {
		script, ok := i.BTCRoute()
		if !ok {
			return z, errPlanRows
		}
		z.owner = hex.EncodeToString(script)
	}
	// The movement refers to the actual D3, never to a fabricated host transaction.
	z.event = indexapi.AccountEvent{TxID: a.TxID, Position: a.Slot, Block: indexapi.Frontier{Height: int64(st.Block.Height), Hash: indexapi.Hex(st.Block.Hash)},
		Result: account.Result{Private: &account.MEffect{Statement: account.MStatement{Intent: i}}}}
	z.btcAt, z.ethAt = a.BTCAt, a.ETHAt
	delivery, ok := i.Delivery(a.Index)
	if !ok {
		return z, errPlanRows
	}
	z.delivery = delivery
	z.fromNative = &nativeIncome{dest: dest}
	if z.owner == r.owner {
		book, err := c.nativeAssetBook(v, r.assets)
		if err != nil {
			return z, err
		}
		book.Height = st.Block.Height
		z.fromNative.book, z.fromNative.row = book, st
	}
	return z, nil
}

func (c *IndexClient) checkNativeIncome(ctx context.Context, v nativeTView, r *btcPlanReplay, expected []indexapi.PlanReceipt) error {
	if !v.status.Rules.NativeM {
		if len(expected) != 0 {
			return errPlanRows
		}
		return nil
	}
	var after *BTCExitCursor
	for {
		p, err := c.nativeExits(ctx, v, r.execution.Chain, r.owner, after, indexapi.MaxItems, txcore.TierAssetHidden)
		if err != nil {
			return err
		}
		for _, st := range p.Rows {
			if st.ETHAt > v.heads.Ethereum.Height || st.BTCAt > v.heads.Bitcoin.Height {
				continue
			}
			if len(expected) == 0 || expected[0] != nativeMReceipt(st) {
				return errPlanRows
			}
			expected = expected[1:]
		}
		if p.Next == nil {
			break
		}
		after = p.Next
	}
	if len(expected) != 0 {
		return errPlanRows
	}
	return ctx.Err()
}

func nativeMReceipt(st *NativeTStatus) indexapi.PlanReceipt {
	return indexapi.PlanReceipt{TxID: st.TxID, Native: st.Block, Slot: st.Slot, BTCAt: st.BTCAt, ETHAt: st.ETHAt}
}
func (c *IndexClient) verifyNativeIncome(ctx context.Context, v nativeTView, owner string, item BTCMMovement, blind [32]byte) error {
	if !v.status.Rules.NativeM || !item.Incoming || item.MatureAt != 0 || item.Ordinal != 0 || item.Mode != account.SendM ||
		item.BTCAt > v.heads.Bitcoin.Height || item.ETHAt > v.heads.Ethereum.Height {
		return indexapi.ErrChanged
	}
	target := v.status.Chain
	if item.ETHAt != 0 {
		target = accounteth.Chain
	}
	st, err := c.nativeTTransaction(ctx, v, item.TxID)
	if err != nil {
		return err
	}
	if !st.semi.IsExit() || item.Position != st.Slot || item.Block.Hash != indexapi.Hex(st.Block.Hash) || item.Block.Height != int64(st.Block.Height) ||
		st.ETHAt != item.ETHAt || st.BTCAt != item.BTCAt {
		return indexapi.ErrChanged
	}
	receipt := nativeMReceipt(st)
	if target == accounteth.Chain {
		_, to, ok := st.exit.ETHRoute()
		if !ok || hex.EncodeToString(to[:]) != owner {
			return indexapi.ErrRequest
		}
		q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch}
		if err := c.checkMReceipt(ctx, q, v.heads, receipt, true); err != nil {
			return err
		}
	} else {
		lock, ok := st.exit.BTCRoute()
		if !ok || hex.EncodeToString(lock) != owner {
			return indexapi.ErrRequest
		}
		rows, err := c.btcMArrivals(ctx, v)
		if err != nil {
			return err
		}
		if !slices.Contains(rows, receipt) {
			return indexapi.ErrChanged
		}
	}
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return err
	}
	book.Height = st.Block.Height
	if id, ok := book.NativeDeployments[item.Ticker]; !ok || id.HostTxID != item.DeployID || book.NativeAssets[item.Ticker].Precision != item.Precision {
		return indexapi.ErrRequest
	}
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: item.Ticker}
	return st.checkItem(book.View, txcore.SemiOpening{Seed: blind, Assets: []txcore.SemiEntry{{Name: name, Amount: item.Amount}}})
}

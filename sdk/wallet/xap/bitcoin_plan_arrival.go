//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	common "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BTCExportStatus is recoverable from a mined, paid and accepted source.
// Receipts are in native order. An absent receipt leaves the item in transit.
type BTCExportStatus struct {
	accountbtc.ExportTerms
	Heads    accounteth.Heads
	Event    indexapi.AccountEvent
	Receipts []indexapi.PlanReceipt
	cPriors  map[int]*account.BasketCoin
}

func earlierReceipt(a, b indexapi.PlanReceipt) bool {
	return a.Native.Height < b.Native.Height || a.Native.Height == b.Native.Height && a.Slot < b.Slot
}

func (c *IndexClient) BTCExport(ctx context.Context, host string) (BTCExportStatus, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return BTCExportStatus{}, err
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return BTCExportStatus{}, err
	}
	return c.confirmedExport(ctx, s, h, heads, host)
}

func (c *IndexClient) confirmedExport(ctx context.Context, s indexapi.AccountStatus, h *chainview.History, heads accounteth.Heads, host string) (BTCExportStatus, error) {
	var z BTCExportStatus
	st, _, err := c.btcTransaction(ctx, s, heads.ReplayEpoch, host, &heads)
	if err != nil {
		return z, err
	}
	return c.exportFromStatus(ctx, s, h, st)
}

// Both direct lookup and address recovery check the same signed original
// and every native receipt, with no second lookup of the BTC transaction.
func (c *IndexClient) exportFromStatus(ctx context.Context, s indexapi.AccountStatus, h *chainview.History, st BTCAccountStatus) (BTCExportStatus, error) {
	var z BTCExportStatus
	b, heads := st.Host, st.Heads
	if b.State != "mined" || b.Event == nil || !b.Event.Result.Accepted() {
		return z, indexapi.ErrNotReady
	}
	host := b.Event.TxID
	source := indexapi.ExportSource{Status: s, Event: *b.Event,
		Original: indexapi.PlanOriginal{Signed: b.Original, Prevouts: b.Prevouts}, Assets: make(map[string]account.Asset)}
	for _, row := range b.Event.Result.Outcomes {
		if b.Event.Result.Private != nil || row.Ticker == "" && len(b.Event.Result.ExportedM) > 0 {
			break
		}
		a, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery,
			Head: s.Head, Ticker: row.Ticker})
		if err != nil {
			return z, err
		}
		if err := c.checkBTCDeployment(ctx, s, heads, a.Asset); err != nil {
			return z, err
		}
		source.Assets[row.Ticker] = *a.Asset
	}
	priors, err := c.btcCPriors(ctx, s, b.Event.Result, "")
	if err != nil {
		return z, err
	}
	source.CPriors = priors
	terms, err := source.Resolve(host)
	if err != nil {
		return z, err
	}
	result := BTCExportStatus{ExportTerms: terms, Heads: heads, Event: *b.Event, Receipts: b.Receipts, cPriors: source.CPriors}
	seen := make(map[uint32]bool)
	for j, r := range result.Receipts {
		if j > 0 && !earlierReceipt(result.Receipts[j-1], r) {
			return z, indexapi.ErrChanged
		}
		w, err := h.At(s.Chain, r.Native)
		if err != nil || !w.Mature(uint64(b.Event.Block.Height)) || r.Slot == 0 || r.Source != host ||
			r.SourceChain != s.Chain || r.BTCAt != 0 || r.XAP != terms.XAPTxID.String() || seen[r.Index] {
			return z, indexapi.ErrChanged
		}
		seen[r.Index] = true
		tx, err := result.anchor(r.Index)
		if err != nil || tx.TxHash().String() != r.TxID {
			return z, indexapi.ErrChanged
		}
		if tx.IsNativeXAP() {
			if r.ETHAt != 0 {
				return z, indexapi.ErrChanged
			}
		} else if eth, err := h.At(accounteth.Chain, r.Native); err != nil || eth.Boundary() != r.ETHAt {
			return z, indexapi.ErrChanged
		} else if b.Event.Result.Private != nil || b.Event.Result.ArrivalC(r.Index) != nil || slices.Contains(b.Event.Result.ExportedM, r.Index) {
			if err := c.checkRegistration(ctx, nativeTView{status: s, heads: heads, history: h}, tx, r); err != nil {
				return z, err
			}
		}
	}
	return result, ctx.Err()
}

func (s BTCExportStatus) anchor(n uint32) (*wire.MsgTx, error) {
	return buildPlanAnchor(s.Event.TxID, n, s.ExportTerms)
}

func buildPlanAnchor(host string, n uint32, terms accountbtc.ExportTerms) (*wire.MsgTx, error) {
	hash, err := indexapi.ParseID(host)
	if err != nil {
		return nil, err
	}
	ref := xwire.OutPoint{Index: n}
	for i := range hash {
		ref.Hash[i] = hash[len(hash)-1-i]
	}
	return common.PlanAnchor(ref, terms)
}

// Anchor can be reconstructed before maturity or after eviction. The node
// checks the real inclusion block and the unconsumed P:n again.
func (s BTCExportStatus) Anchor(n uint32) (*wire.MsgTx, error) {
	for _, r := range s.Receipts {
		if r.Index == n {
			return nil, indexapi.ErrChanged
		}
	}
	return s.anchor(n)
}

// Replay credits after every ordinary instruction in E and before E+1.
// A receipt cannot be counted twice even if two rows have identical locks.
func (c *IndexClient) ethTransfers(ctx context.Context, s indexapi.AccountStatus, h *chainview.History, heads accounteth.Heads,
	b indexapi.ETHRow, owner [20]byte) ([]ETHDeposit, error) {
	seen := make(map[xwire.OutPoint]bool)
	var entries []ETHDeposit
	for _, r := range b.Receipts {
		if r.BTCAt != 0 || r.ETHAt == 0 || r.ETHAt > heads.Ethereum.Height {
			return nil, indexapi.ErrChanged
		}
		if len(entries) != 0 {
			prev := entries[len(entries)-1]
			if prev.ETHAt > r.ETHAt || !earlierReceipt(prev.PlanReceipt, r) {
				return nil, indexapi.ErrChanged
			}
		}
		if r.Source == "" {
			native := wire.NativeXAPContext{Universe: s.Rules.Bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
			v := nativeTView{s, h, heads, native}
			n, err := c.nativeETHAmount(ctx, v, r, b, owner)
			if err != nil {
				return nil, err
			}
			entries = append(entries, ETHDeposit{r, n})
			continue
		}
		e, err := c.confirmedExport(ctx, s, h, heads, r.Source)
		if err != nil {
			return nil, err
		}
		id := xwire.OutPoint{Hash: e.XAPTxID, Index: r.Index}
		if seen[id] || !slices.Contains(e.Receipts, r) {
			return nil, indexapi.ErrChanged
		}
		seen[id] = true
		o := e.Body.Outputs[r.Index]
		to, err := txcore.DecodeEthereumEOACondition(accounteth.Chain, o)
		if err != nil || to != owner {
			return nil, indexapi.ErrChanged
		}
		var n *big.Int
		for _, a := range o.PublicAssets {
			if a.Ticker == b.Ticker && a.Precision == b.Asset.Terms.Precision {
				n = a.Amount
			}
		}
		if n == nil {
			return nil, indexapi.ErrChanged
		}
		entries = append(entries, ETHDeposit{r, new(big.Int).Set(n)})
	}
	return entries, nil
}

type ETHDeposit struct {
	indexapi.PlanReceipt
	Amount *big.Int
}

// A standalone departure has its own signed native original. Verify the
// input, block position and destination instead of looking up a BTC debit.
func (c *IndexClient) nativeETHAmount(ctx context.Context, v nativeTView, r indexapi.PlanReceipt, b indexapi.ETHRow, owner [20]byte) (*big.Int, error) {
	if b.Asset == nil {
		return nil, indexapi.ErrChanged
	}
	st, err := c.nativeExit(ctx, v, r, accounteth.Chain, hex.EncodeToString(owner[:]))
	if err != nil {
		return nil, err
	}
	out := st.Outputs[0]
	for _, a := range out.Output.Assets {
		if a.Name.Ticker == b.Ticker && out.Assets[a.Name].Deployment.HostTxID == b.Asset.TxID && a.Amount.Precision == int(b.Asset.Terms.Precision) {
			return new(big.Int).Set(a.Amount.Value), nil
		}
	}
	return nil, indexapi.ErrChanged
}

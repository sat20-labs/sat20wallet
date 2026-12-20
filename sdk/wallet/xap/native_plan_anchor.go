//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// AnchorProgress follows the native registration ID R. For an external
// target, use TrackBTCExport or TrackETHExport to check arrival at E.
type AnchorProgress struct {
	Heads         accounteth.Heads
	State, TxID   string
	Original      []byte
	Source        string
	SourceChain   uint32
	Index         uint32
	Registration  *indexapi.PlanReceipt
	Confirmations uint64
}

// Resolve the full signed debit, not merely the matching public output.
// A pending registration must not already appear in the confirmed history.
func (c *IndexClient) checkAnchor(ctx context.Context, v nativeTView, tx *wire.MsgTx, r *indexapi.NativeTRecord, result *NativeTStatus) error {
	ref, ok := sncommon.PlanLocator(tx)
	if !ok {
		return indexapi.ErrRequest
	}
	if r == nil && v.heads.Native.Height+1 < v.status.Rules.NativeStart {
		return indexapi.ErrNotReady
	}
	if r != nil && r.Block.Height < v.status.Rules.NativeStart {
		return indexapi.ErrChanged
	}
	var terms accountbtc.ExportTerms
	var receipts []indexapi.PlanReceipt
	if ref.Chain == accounteth.Chain {
		source, err := c.ethExport(ctx, v, ref.Hash.String())
		if err != nil {
			return err
		}
		terms, receipts = source.ExportTerms, source.Receipts
	} else {
		source, err := c.confirmedExport(ctx, v.status, v.history, v.heads, ref.Hash.String())
		if err != nil {
			return err
		}
		terms, receipts = source.ExportTerms, source.Receipts
	}
	if _, err := sncommon.CheckPlanAnchor(tx, terms); err != nil {
		return indexapi.ErrChanged
	}
	if r == nil {
		for _, receipt := range receipts {
			if receipt.Index == ref.Index {
				return indexapi.ErrChanged
			}
		}
		if point, ok := terms.Body.Outputs[ref.Index].BTCBasketPoint(); ok {
			_, script, err := c.btcTargetInput(ctx, v.status, v.heads, point, v.heads.Bitcoin.Height)
			if err != nil {
				return err
			}
			_, addresses, _, err := txscript.ExtractPkScriptAddrs(script, &chaincfg.RegressionNetParams)
			if err != nil || len(addresses) != 1 {
				return indexapi.ErrChanged
			}
			return c.checkBTCTarget(ctx, v.status, v.heads, point, addresses[0].EncodeAddress())
		}
		return nil
	}
	a := r.Registration
	if a == nil || a.Native != r.Block || a.Slot != r.Slot || a.Index != ref.Index ||
		a.Source != ref.Hash.String() || a.TxID != tx.TxHash().String() || a.SourceChain != ref.Chain || !slices.Contains(receipts, *a) {
		return indexapi.ErrChanged
	}
	src := terms.NativeCAt(ref.Index)
	if tx.TxOut[0].SAssets.IsMAnchor() {
		src = terms.MOutputs[ref.Index]
		if src == nil {
			return indexapi.ErrChanged
		}
	}
	if tx.TxOut[0].IsFAnchor() {
		src = terms.FOutputs[ref.Index]
	}
	if src != nil && result != nil {
		rules := v.status.Rules
		if c.semi == nil || rules.CKey == "" {
			return indexapi.ErrUnsupported
		}
		cv := c.semi.CVerifier()
		if rules.UseC(cv) != nil {
			return indexapi.ErrChanged
		}
		if len(terms.Body.Recovery) != 0 {
			// ResolvePlanSource matched the accepted original, including
			// its whole-basket proof type. There is no standalone C proof.
			if !tx.TxOut[0].SAssets.IsCAnchor() || !c.semi.UsesBaskets() || !c.semi.Matches(rules) || !terms.ValidSlots() {
				return indexapi.ErrChanged
			}
			result.basket, result.budget = &terms, v.status.MaxActionBytes
		} else if cv.Verify(src.Statement, src.Receipt) != nil {
			return indexapi.ErrChanged
		}
		if src.Statement.ToC || tx.TxOut[0].SAssets.IsMAnchor() {
			result.credit, result.cv = src, cv
		}
	}
	if result != nil && v.status.Rules.BasketKey != "" && (terms.Body.Outputs[ref.Index].NativeBasketM() && !tx.TxOut[0].SAssets.IsMAnchor() || tx.TxOut[0].IsFAnchor()) {
		result.basket, result.budget = &terms, v.status.MaxActionBytes
	}
	return nil
}

// TrackBTCAnchor uses R only. A lost submission reply never triggers
// another submission. Check the pool bytes or the actual inclusion path.
func (c *IndexClient) TrackBTCAnchor(ctx context.Context, id string) (AnchorProgress, error) {
	return c.trackAnchor(ctx, id, uint32(envelope.Regtest))
}

func (c *IndexClient) TrackETHAnchor(ctx context.Context, id string) (AnchorProgress, error) {
	return c.trackAnchor(ctx, id, accounteth.Chain)
}

func (c *IndexClient) trackAnchor(ctx context.Context, id string, chain uint32) (AnchorProgress, error) {
	var z AnchorProgress
	if !chainindex.ValidHash(id) {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	p, err := c.nativeTPage(ctx, v, id, true)
	if err != nil {
		return z, err
	}
	out := AnchorProgress{Heads: v.heads, TxID: id}
	if r := p.Native; r != nil {
		if r.Registration == nil {
			return z, indexapi.ErrRequest
		}
		out.Original = r.Original
	} else {
		out.Original = p.NativePool.Original
		if len(out.Original) == 0 {
			out.State = "unknown"
			return out, nil
		}
	}
	var tx wire.MsgTx
	reader := bytes.NewReader(out.Original)
	if tx.Deserialize(reader) != nil || reader.Len() != 0 {
		return z, indexapi.ErrChanged
	}
	ref, ok := sncommon.PlanLocator(&tx)
	if !ok || ref.Chain != chain {
		return z, indexapi.ErrRequest
	}
	var canonical bytes.Buffer
	if tx.Serialize(&canonical) != nil || !bytes.Equal(out.Original, canonical.Bytes()) || tx.TxHash().String() != id {
		return z, indexapi.ErrChanged
	}
	if err := c.checkAnchor(ctx, v, &tx, p.Native, nil); err != nil {
		return z, err
	}
	out.SourceChain, out.Source, out.Index = ref.Chain, ref.Hash.String(), ref.Index
	out.State = "pending"
	if r := p.Native; r != nil {
		if nativeMember(v, id, r, &tx) != nil || r.Block.Height > v.heads.Native.Height {
			return z, indexapi.ErrChanged
		}
		out.State, out.Registration = "mined", r.Registration
		out.Confirmations = v.heads.Native.Height - r.Block.Height + 1
	}
	return out, nil
}

// BroadcastBTCAnchor sends the caller's exact registration once. Admission
// can precede maturity. Only a native block confirms the registration.
func (c *IndexClient) BroadcastBTCAnchor(ctx context.Context, tx *wire.MsgTx) (indexapi.BroadcastResponse, error) {
	return c.broadcastAnchor(ctx, tx, uint32(envelope.Regtest))
}

func (c *IndexClient) BroadcastETHAnchor(ctx context.Context, tx *wire.MsgTx) (indexapi.BroadcastResponse, error) {
	return c.broadcastAnchor(ctx, tx, accounteth.Chain)
}

func (c *IndexClient) broadcastAnchor(ctx context.Context, tx *wire.MsgTx, chain uint32) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if ref, ok := sncommon.PlanLocator(tx); !ok || ref.Chain != chain {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if err := c.checkAnchor(ctx, v, tx, nil, nil); err != nil {
		return z, err
	}
	var raw bytes.Buffer
	if tx.Serialize(&raw) != nil {
		return z, indexapi.ErrRequest
	}
	id := tx.TxHash().String()
	p, err := c.nativeTPage(ctx, v, id, true)
	if err != nil {
		return z, err
	}
	if p.Native != nil || len(p.NativePool.Original) != 0 {
		return z, indexapi.ErrChanged
	}
	return c.submitNative(ctx, v, raw.Bytes(), id)
}

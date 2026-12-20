//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"

	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// NativeFRecipient contains only the public receiving capability.
// The owner root is encrypted inside the chosen recipient's output.
func (c *IndexClient) NativeFRecipient(ctx context.Context, w *HostWallet) (PersonalRecipient, error) {
	var z PersonalRecipient
	if c.semi.Full() == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if v.heads.Native.Height+1 < v.status.Rules.NativeStart {
		return z, indexapi.ErrNotReady
	}
	k, err := nativeMKeys(w, v)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	return k.Recipient()
}

func (c *IndexClient) RestoreNativeF(ctx context.Context, w *HostWallet, limit int) (BasketWallet, error) {
	var z BasketWallet
	if c.semi.Full() == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	k, err := nativeMKeys(w, v)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	recv, err := k.Recipient()
	if err != nil {
		return z, err
	}
	return c.scanNativeF(ctx, v, k, recv.Owner, limit)
}

// Reconstruct the original input vector and every sibling output for decryption.
func (c *IndexClient) openNativeF(v nativeTView, book txcore.View, s *NativeTStatus, i uint32, view, owner [32]byte) (txcore.FullNativeOpening, error) {
	var z txcore.FullNativeOpening
	if r := s.Registration; r != nil {
		if i != 0 || len(s.Outputs) != 1 || !s.Outputs[0].Output.IsFAnchor() || s.Outputs[0].Full == nil || s.basket == nil || s.basket.Body.Context.Chain != r.SourceChain || s.basket.Body.Context.Universe != book.Context.Universe {
			return z, indexapi.ErrChanged
		}
		if src := s.basket.FOutputs[r.Index]; src != nil {
			st := src.Statement
			if src.Ordinal != r.Index || st.FullChain != book.Context.Chain ||
				book.NativeDeployments[src.Ticker].HostTxID != hex.EncodeToString(st.Deployment[:]) {
				return z, indexapi.ErrChanged
			}
			return st.OpenF(src.Receipt, view, owner)
		}
		book.Context = s.basket.Body.Context
		return s.basket.Body.OpenAccountF(book, r.Index, s.budget, view, owner)
	}
	if uint64(i) >= uint64(len(s.full)) || uint64(i) >= uint64(len(s.Outputs)) || s.Outputs[i].Full == nil || len(s.fields) != len(s.Outputs) {
		return z, indexapi.ErrChanged
	}
	budget := c.semi.Verifiers().Budget()
	if s.joint != nil {
		return s.joint.OpenAccountF(book, i, budget.Bytes, view, owner)
	}
	if s.outC != nil {
		if i != 1 || len(s.outC.FReturn) != 2 || !s.Outputs[i].Output.IsFCExitReturn() || !s.exported(0) {
			return z, indexapi.ErrChanged
		}
		opened, err := s.outC.Statement.OpenBasketF(book, s.outC.Receipt, view, owner)
		if err != nil {
			return z, err
		}
		if opened.Index != i || opened.Rho != s.Outputs[i].Full.Rho || len(opened.Assets) != s.Outputs[i].Full.Entries {
			return z, indexapi.ErrChanged
		}
		return opened, nil
	}
	// For an F to T/M exit the local F return is always vout 1.
	if i == 1 && s.exported(0) && s.Outputs[0].Full == nil {
		_, frame, err := parseNativePayment(s.Original, v.native)
		if err != nil {
			return z, err
		}
		t, err := txcore.NativeFExitBody(book.Context, frame.BaseBytes(), c.semi.Slots(), budget.Bytes)
		if err != nil {
			return z, err
		}
		return t.OpenAccountF(book, i, budget.Bytes, view, owner)
	}
	// The F change of a T, M or C payment uses the conversion frame.
	if s.fields[i].Output.Commitment == ([32]byte{}) || len(s.Inputs) >= 2 || len(s.Outputs) > 2 || len(s.Outputs) == 2 && (s.Outputs[1].Full == nil || s.Outputs[0].Full == nil) {
		tx, frame, err := parseNativePayment(s.Original, v.native)
		if err != nil {
			return z, indexapi.ErrChanged
		}
		if tx.IsNativeFullMerge() || tx.IsNativeFAllocation() {
			t, e := txcore.NativeMergeBody(book.Context, frame.BaseBytes(), c.semi.Slots(), budget.Bytes)
			if e != nil {
				return z, e
			}
			return t.OpenAccountF(book, i, budget.Bytes, view, owner)
		}
		if tx.IsNativeXAPFullMove() || tx.IsNativeFundedCreation() && s.fields[i].Output.Commitment != ([32]byte{}) {
			return txcore.OpenDevNativeFToFReceived(book, s.fields[i], budget.Bytes, view, owner)
		}
		return txcore.OpenNativeFundedAt(book, frame.BaseBytes(), c.semi.Slots(), budget, view, owner, i)
	}
	return txcore.OpenDevNativeFToFReceived(book, s.fields[i], budget.Bytes, view, owner)
}

// Only the viewing secret and the expected owner root are needed to
// recognize receipts. Both stay local. Scan the same pages for every user.
func (c *IndexClient) ViewNativeF(ctx context.Context, k *PersonalKeys, owner [32]byte, limit int) (BasketWallet, error) {
	if c.semi.Full() == nil {
		return BasketWallet{}, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return BasketWallet{}, err
	}
	return c.scanNativeF(ctx, v, k, owner, limit)
}

func (c *IndexClient) scanNativeF(ctx context.Context, v nativeTView, k *PersonalKeys, owner [32]byte, limit int) (BasketWallet, error) {
	if k == nil || k.Universe != v.native.Universe || k.ViewSecret == ([32]byte{}) || owner == ([32]byte{}) || limit < 1 || limit > indexapi.MaxItems {
		return BasketWallet{}, indexapi.ErrRequest
	}
	view := &PersonalKeys{Universe: k.Universe, ViewSecret: k.ViewSecret}
	defer view.Clear()
	return c.liveNativeBaskets(ctx, v, view, indexapi.NativeFunds{Full: true, Limit: limit}, nil, owner)
}

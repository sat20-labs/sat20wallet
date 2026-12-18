//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *IndexClient) nativeDestination(s indexapi.AccountStatus, to NativeMInvoice) (string, error) {
	if c.semi == nil || !s.Rules.NativeM || c.semi.Slot() != s.Rules.NativeSlot || !c.semi.Matches(s.Rules) {
		return "", indexapi.ErrInstance
	}
	lock, err := nativeLock(to.Address, 1)
	if err != nil {
		return "", err
	}
	x := s.Rules.Bitcoin
	x.Chain = account.PlanNativeChain
	if err := accountbtc.CheckInvoice(x, lock, to.View, to.Signature); err != nil {
		return "", err
	}
	return account.NativeRoute(lock), nil
}

func (c *IndexClient) PrepareBTCMToNative(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r BTCMRequest, to NativeMInvoice) (BTCAccountRequest, error) {
	if r.Mode != account.SendM || r.Recipient.Address != "" || len(r.Recipient.Signature) != 0 || r.Recipient.View != ([32]byte{}) {
		return BTCAccountRequest{}, indexapi.ErrRequest
	}
	to.Signature = bytes.Clone(to.Signature)
	r.Recipient = BTCMInvoice{View: to.View, Signature: to.Signature}
	return c.prepareBTCM(ctx, w, sys, r, func(s indexapi.AccountStatus) (string, error) { return c.nativeDestination(s, to) })
}

func (c *IndexClient) PrepareETHMToNative(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r ETHMRequest, to NativeMInvoice) (*ETHMDraft, error) {
	if r.Mode != account.SendM || r.Recipient.Address != ([20]byte{}) || len(r.Recipient.Signature) != 0 || r.Recipient.View != ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	to.Signature = bytes.Clone(to.Signature)
	return c.prepareETHM(ctx, w, sys, r, nil, &to)
}

// Only after checkAnchor and nativeMember have authenticated the projection.
// Reopen the source cipher using the entire public registry. No request
// identifies the hidden asset or the recovered position.
func openAccountArrival(book nativeBook, r *NativeTStatus, keys *PersonalKeys, incoming bool) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	if r.Registration == nil || len(r.Outputs) != 1 {
		return z, indexapi.ErrChanged
	}
	out := r.Outputs[0].Output
	assets, err := m.NewSnapshotBook(envelope.Context{Universe: book.Context.Universe, Chain: uint32(envelope.Regtest)}, book.registry)
	if err != nil {
		return z, err
	}
	d, err := assets.OpenNative(out.SAssets, keys.ViewSecret, incoming)
	if err != nil {
		return z, err
	}
	if d.AssetIndex < 0 || d.AssetIndex >= len(book.registry) {
		return z, indexapi.ErrChanged
	}
	a := book.registry[d.AssetIndex]
	name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: a.Terms.Ticker}
	row := txcore.SemiOpening{Assets: []txcore.SemiEntry{{Name: name, Amount: d.Amount}}}
	d.Blind.FillBytes(row.Seed[:])
	if err := r.checkItem(book.View, row); err != nil {
		return z, err
	}
	return row, nil
}

func (c *IndexClient) SignNativeMToBTC(ctx context.Context, w *HostWallet, source wire.OutPoint, to BTCMInvoice) (*wire.NativeXAPSemiSpendFull, error) {
	out, err := btcAccountRecipient(to.Address, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	x := nativeExit{dest: uint32(envelope.Regtest), condition: out.PkScript, view: to.View, auth: to.Signature}
	return c.signNativeM(ctx, w, NativeMRequest{Source: source}, &x)
}

//go:build js && wasm && xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io/fs"
	"strings"
	"syscall/js"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Read-only regtest verifiers plus the user-selected payment bundle.
type verifierFiles map[string][]byte
type verifierFile struct {
	*bytes.Reader
	name string
}

func (f *verifierFile) Close() error               { return nil }
func (f *verifierFile) Stat() (fs.FileInfo, error) { return f, nil }
func (f *verifierFile) Name() string               { return f.name }
func (f *verifierFile) Mode() fs.FileMode          { return 0444 }
func (f *verifierFile) ModTime() time.Time         { return time.Time{} }
func (f *verifierFile) IsDir() bool                { return false }
func (f *verifierFile) Sys() any                   { return nil }
func (m verifierFiles) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || name != txcore.PlanCatalogName && !strings.HasSuffix(name, ".vk") && !strings.HasSuffix(name, ".params") {
		return nil, fs.ErrInvalid
	}
	data, ok := m[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return &verifierFile{bytes.NewReader(data), name}, nil
}

func (q devWalletRequest) privateView(ctx context.Context, m *wallet.Manager, receive bool) (any, error) {
	pin, err := indexapi.ParseID(q.Proofs)
	if err != nil {
		return nil, err
	}
	mode, ok := map[string]txcore.DisclosureTier{"C": txcore.TierAmountHidden, "M": txcore.TierAssetHidden, "F": txcore.TierFullyHidden}[q.Mode]
	if !ok {
		return nil, indexapi.ErrRequest
	}
	out := map[string]any{"chain": q.Chain, "mode": q.Mode}
	if receive {
		if q.Ticker != "" {
			return nil, indexapi.ErrRequest
		}
		code, err := m.DevRecipient(ctx, q.Instance, q.Files, pin, q.Chain, mode, q.CrossBTC)
		if err != nil {
			return nil, err
		}
		out["recipient"] = code
		return out, nil
	}
	totals, err := m.RestoreXAPPrivate(ctx, q.Instance, q.Files, pin, q.Chain, mode, q.Ticker)
	if err != nil {
		return nil, err
	}
	rows := make([]wallet.DevPrivateRow, 0, len(totals))
	for _, item := range totals {
		a, err := wallet.DevHolding(item)
		if err != nil {
			return nil, err
		}
		rows = append(rows, a)
	}
	out["assets"] = rows
	return out, nil
}

func (q devWalletRequest) privatePayment(ctx context.Context, m *wallet.Manager, data js.Value) (wallet.DevPaymentView, *wallet.DevApproval, string, error) {
	var z wallet.DevPaymentView
	pin, err := indexapi.ParseID(q.Proofs)
	if err != nil || q.Files == nil {
		return z, nil, "", indexapi.ErrRequest
	}
	if q.Relation != "" {
		if data.Type() != js.TypeObject || !data.InstanceOf(js.Global().Get("Uint8Array")) {
			return z, nil, "", indexapi.ErrRequest
		}
		size := data.Length()
		if size < 1 || size > 64<<20 {
			return z, nil, "", indexapi.ErrTooLarge
		}
		b := make([]byte, size)
		if js.CopyBytesToGo(b, data) != size {
			return z, nil, "", indexapi.ErrRequest
		}
		q.Files[indexapi.Hex(sha256.Sum256(b))+".params"] = b
	}
	r := wallet.DevPrivatePay{Merge: q.Merge, Chain: q.Chain, Destination: q.Destination, Target: q.Target, DeployID: q.DeployID, SatFee: q.SatFee, Instance: q.Instance, Genesis: q.Genesis, Mode: q.Mode, Ticker: q.Ticker, To: q.To, Amount: q.Amount}
	return m.PreviewDevPrivate(ctx, r, q.Files, pin, q.Relation)
}

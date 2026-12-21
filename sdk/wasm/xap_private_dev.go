//go:build js && wasm && xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package main

import (
	"context"
	"io/fs"
	"syscall/js"

	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (q devWalletRequest) privateView(ctx context.Context, m *wallet.Manager, receive bool, save func(*wallet.DevBTCBalance) (string, error)) (any, error) {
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
	totals, balance, err := m.ReadDevHoldings(ctx, q.Instance, q.Files, pin, q.Chain, mode, q.Ticker)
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
	if balance != nil {
		out["snapshot"], err = save(balance)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q devWalletRequest) privateRequest() wallet.DevPrivatePay {
	return wallet.DevPrivatePay{Merge: q.Merge, Chain: q.Chain, Destination: q.Destination, Target: q.Target, DeployID: q.DeployID, SatFee: q.SatFee, Instance: q.Instance, Genesis: q.Genesis, Mode: q.Mode, Ticker: q.Ticker, To: q.To, Amount: q.Amount}
}

func (q devWalletRequest) privatePayment(ctx context.Context, m *wallet.Manager, data js.Value) (wallet.DevPaymentView, *wallet.DevApproval, string, error) {
	var z wallet.DevPaymentView
	pin, err := indexapi.ParseID(q.Proofs)
	if err != nil || q.Files == nil {
		return z, nil, "", indexapi.ErrRequest
	}
	var files fs.FS = q.Files
	if q.Relation != "" {
		files, err = q.Files.withProof(data)
		if err != nil {
			return z, nil, "", err
		}
	}
	return m.PreviewDevPrivate(ctx, q.privateRequest(), files, pin, q.Relation)
}

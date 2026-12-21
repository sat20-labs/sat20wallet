//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io/fs"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// RestoreXAPPrivate uses the current HD account and the same local Indexer
// as the T wallet. A concurrent wallet or network change discards the result.
func (p *Manager) RestoreXAPPrivate(ctx context.Context, instance string, files fs.FS, pin [32]byte, chain uint32, mode txcore.DisclosureTier, ticker string) ([]xap.PlanHolding, error) {
	rows, _, err := p.ReadDevHoldings(ctx, instance, files, pin, chain, mode, ticker)
	return rows, err
}

// DevBTCBalance belongs to one visible asset panel. Keep only the confirmed
// view and public verifiers, never the host wallet or its signing keys.
type DevBTCBalance struct {
	session *xapSession
	client  *xap.IndexClient
	keys    *txcore.PlanKeys
	pin     [32]byte
	mode    txcore.DisclosureTier
	address string
	view    *xap.PlanBalance
}

func (p *Manager) ReadDevHoldings(ctx context.Context, instance string, files fs.FS, pin [32]byte, chain uint32, mode txcore.DisclosureTier, ticker string) ([]xap.PlanHolding, *DevBTCBalance, error) {
	s, c, k, host, err := p.privateSession(ctx, instance, files, pin, snapshotNone)
	if err != nil {
		return nil, nil, err
	}
	c = c.CaptureBalance()
	view, err := c.RecoverPlanView(ctx, host, k, chain, mode, ticker)
	if err != nil {
		return nil, nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return nil, nil, err
	}
	if err = c.KeepBalance(ctx); err != nil {
		return nil, nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return nil, nil, err
	}
	var balance *DevBTCBalance
	if chain == btcDev && (mode == txcore.TierAssetHidden || mode == txcore.TierFullyHidden) && len(view.Totals) > 0 {
		balance = &DevBTCBalance{session: s, client: c, keys: k, pin: pin, mode: mode, address: host.Address(), view: view}
	}
	return view.Totals, balance, nil
}

type paymentScan uint8

const (
	snapshotNone paymentScan = iota
	snapshotLocal
	snapshotLive
)

func (p *Manager) privateSession(ctx context.Context, instance string, files fs.FS, pin [32]byte, payment paymentScan) (*xapSession, *xap.IndexClient, *txcore.PlanKeys, *xap.HostWallet, error) {
	s, err := p.planSession(instance)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	base := s.client
	switch payment {
	case snapshotLocal:
		base = base.ForTPayment()
	case snapshotLive:
		base, err = base.ForPayment(ctx)
		if err != nil {
			return nil, nil, nil, nil, err
		}
	}
	c, k, err := base.WithPlanKeys(ctx, files, pin, false)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	w, err := p.xapWallet(s)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	return s, c, k, host, nil
}

// Enabled lists external account hosts. Native receipts use the node's
// verified UTXO view and the native activation height instead.
func devPrivateChain(s indexapi.AccountStatus, chain uint32) bool {
	if chain == account.PlanNativeChain {
		return s.Rules.NativeM && s.Rules.NativeStart != 0
	}
	return s.Rules.Enabled[chain]
}

// DevRecipient returns only the public fields of a local SDK invoice.
// The code is exchanged by the two wallets, never sent to the indexer.
func (p *Manager) DevRecipient(ctx context.Context, instance string, files fs.FS, pin [32]byte, chain uint32, mode txcore.DisclosureTier, crossBTC bool) (string, error) {
	if chain != accounteth.Chain && chain != account.PlanNativeChain && chain != uint32(envelope.Regtest) {
		return "", indexapi.ErrRequest
	}
	s, c, k, w, err := p.privateSession(ctx, instance, files, pin, snapshotNone)
	if err != nil {
		return "", err
	}
	status, err := c.AccountStatus(ctx)
	if err != nil {
		return "", err
	}
	if !status.Ready || status.Instance != instance || !devPrivateChain(status, chain) {
		return "", indexapi.ErrNotReady
	}
	if mode == txcore.TierAmountHidden && chain != account.PlanNativeChain {
		if k.C == nil {
			return "", indexapi.ErrUnsupported
		}
	} else if k.Set == nil {
		return "", indexapi.ErrUnsupported
	}
	if err = p.checkXAPScope(s); err != nil {
		return "", err
	}
	code := devRecipient{Instance: instance, Chain: chain}
	if crossBTC {
		if chain != btcDev || mode != txcore.TierAssetHidden {
			return "", indexapi.ErrRequest
		}
		plain, e := p.devPlain(w.Address())
		if e != nil {
			return "", e
		}
		op, e := c.BTCReceivePoint(ctx, w, plain)
		if e != nil {
			return "", e
		}
		code.Point = op.String()
	}
	btc := status.Rules.Bitcoin
	switch mode {
	case txcore.TierFullyHidden:
		code.Mode = "F"
		var r xap.PersonalRecipient
		if chain == account.PlanNativeChain {
			r, err = c.NativeFRecipient(ctx, w)
		} else {
			r, err = w.AccountFRecipient(btc)
		}
		if err != nil {
			return "", err
		}
		code.Owner = indexapi.Hex(r.Owner)
		code.View = indexapi.Hex(r.ViewPublicKey)
	case txcore.TierAssetHidden, txcore.TierAmountHidden:
		code.Mode = "M"
		if mode == txcore.TierAmountHidden {
			code.Mode = "C"
		}
		switch chain {
		case accounteth.Chain:
			r, e := w.ETHMInvoice(envelope.Context{Universe: btc.Universe, Chain: chain}, instance, status.Rules.ETHGenesis)
			if e != nil {
				return "", e
			}
			code.Address = "0x" + hex.EncodeToString(r.Address[:])
			code.View = indexapi.Hex(r.View)
			code.Signature = hex.EncodeToString(r.Signature)
		case account.PlanNativeChain:
			r, e := c.NativeMInvoice(ctx, w)
			if e != nil {
				return "", e
			}
			code.Address = r.Address
			code.View = indexapi.Hex(r.View)
			code.Signature = hex.EncodeToString(r.Signature)
		default:
			r, e := w.BTCMInvoice(btc)
			if e != nil {
				return "", e
			}
			code.Address = r.Address
			code.View = indexapi.Hex(r.View)
			code.Signature = hex.EncodeToString(r.Signature)
		}
	default:
		return "", indexapi.ErrRequest
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = p.checkXAPScope(s); err != nil {
		return "", err
	}
	raw, err := json.Marshal(code)
	return string(raw), err
}

type devRecipient struct {
	Point     string `json:"point,omitempty"`
	Instance  string `json:"instance"`
	Chain     uint32 `json:"chain"`
	Mode      string `json:"mode"`
	Address   string `json:"address,omitempty"`
	Owner     string `json:"owner,omitempty"`
	View      string `json:"view"`
	Signature string `json:"signature,omitempty"`
}

type DevPrivateRow struct {
	Ticker    string `json:"ticker"`
	Spendable string `json:"spendable"`
	Immature  string `json:"immature"`
}

func DevHolding(h xap.PlanHolding) (DevPrivateRow, error) {
	var row DevPrivateRow
	if h.Spendable == nil || h.Immature == nil {
		return row, indexapi.ErrChanged
	}
	ready, err := xapDecimal(h.Spendable.String(), h.Precision)
	if err != nil {
		return row, err
	}
	pending, err := xapDecimal(h.Immature.String(), h.Precision)
	if err != nil {
		return row, err
	}
	return DevPrivateRow{h.Ticker, ready, pending}, nil
}

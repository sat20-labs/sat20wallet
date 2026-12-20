//go:build js && wasm && xap_plan_chain && xap_account_regtest && xapnative && xap_rules_20261216

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"syscall/js"
	"time"
	"weak"

	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
)

type devWalletRequest struct {
	Merge       bool                `json:"merge"`
	Destination uint32              `json:"destination"`
	Target      string              `json:"target"`
	DeployID    string              `json:"deployID"`
	CrossBTC    bool                `json:"crossBTC"`
	SatFee      int64               `json:"satFee"`
	Relation    string              `json:"relation"`
	Mode        string              `json:"mode"`
	Ticker      string              `json:"ticker"`
	Proofs      string              `json:"proofs"`
	Files       verifierFiles       `json:"files"`
	Payment     *wallet.XAPTRequest `json:"payment"`
	Instance    string              `json:"instance"`
	Genesis     string              `json:"genesis"`
	Chain       uint32              `json:"chain"`
	TxID        string              `json:"txid"`
	To          string              `json:"to"`
	Amount      string              `json:"amount"`
	ID          string              `json:"id"`
}

func registerXAPDev(obj js.Value) {
	var mu sync.Mutex
	var pending *wallet.DevApproval
	var owner weak.Pointer[wallet.Manager]
	var id string
	for _, method := range []string{"previewDevPrivate", "discardDevPayment", "getDevPrivate", "createDevRecipient", "getDevETHAddress", "getDevETH", "getDevXAPT", "previewDevETH", "confirmDevPayment", "previewDevXAPT", "trackDevXAPT", "registerDevXAPT"} {
		obj.Set(method, js.FuncOf(func(_ js.Value, args []js.Value) any {
			var q devWalletRequest
			var data js.Value
			if method == "previewDevPrivate" && len(args) == 2 {
				data = args[1]
				args = args[:1]
			}
			if err := accountParseJSON(args, &q); err != nil {
				return createJsRet(nil, -1, err.Error())
			}
			return xapReadPromise(func(m *wallet.Manager) (any, error) {
				timeout := 45 * time.Second
				if method == "previewDevPrivate" || method == "confirmDevPayment" {
					timeout = 5 * time.Minute
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				switch method {
				case "getDevPrivate", "createDevRecipient":
					return q.privateView(ctx, m, method == "createDevRecipient")
				case "getDevXAPT":
					return m.DevPublicHoldings(ctx, q.Chain, q.Instance, q.Files, q.Proofs)
				case "getDevETHAddress":
					addr, err := m.ETHAddress()
					return wallet.DevPaymentView{Address: addr}, err
				case "getDevETH":
					return m.ETHBalanceOrReceipt(ctx, q.Genesis, q.TxID)
				case "trackDevXAPT", "registerDevXAPT":
					if q.Chain == uint32(envelope.Regtest) {
						return m.TrackDevBTC(ctx, q.Instance, q.TxID, method == "registerDevXAPT", q.Files, q.Proofs)
					}
					if q.Chain != accounteth.Chain {
						if method == "registerDevXAPT" {
							return nil, errors.New("registration requires a BTC or ETH source")
						}
						return m.TrackDevNative(ctx, q.Instance, q.Chain, q.TxID, q.Files, q.Proofs)
					}
					return m.TrackDevETH(ctx, q.Instance, q.Genesis, q.TxID, method == "registerDevXAPT", q.Files, q.Proofs)
				case "previewDevETH", "previewDevXAPT", "previewDevPrivate":
					var v wallet.DevPaymentView
					var a *wallet.DevApproval
					var err error
					if method == "previewDevPrivate" {
						var relation string
						v, a, relation, err = q.privatePayment(ctx, m, data)
						if errors.Is(err, wallet.ErrDevMerge) {
							return map[string]string{"issue": "mergeNeeded"}, nil
						}
						if errors.Is(err, wallet.ErrDevLayout) {
							return map[string]string{"issue": "missingLayout"}, nil
						}
						if err == nil && relation != "" {
							return map[string]string{"relation": relation}, nil
						}
					} else if method == "previewDevXAPT" {
						if q.Payment == nil {
							return nil, errors.New("missing XAP payment")
						}
						if q.Merge && (q.Payment.Source != uint32(envelope.SatoshiNet)<<8|uint32(envelope.Regtest) || q.Payment.Destination != q.Payment.Source) {
							return nil, errors.New("invalid consolidation source")
						}
						if q.Payment.Source == uint32(envelope.Regtest) {
							v, a, err = m.PreviewDevBTC(ctx, *q.Payment)
						} else if q.Payment.Source == accounteth.Chain {
							v, a, err = m.PreviewXAPETH(ctx, *q.Payment)
						} else if q.Payment.Destination == q.Payment.Source {
							v, a, err = m.PreviewDevNative(ctx, *q.Payment, q.Files, q.Proofs, q.Merge)
						} else {
							v, a, err = m.PreviewDevExit(ctx, *q.Payment, q.Files, q.Proofs)
						}
					} else {
						v, a, err = m.PreviewETH(ctx, q.Genesis, q.To, q.Amount)
					}
					if err != nil {
						return nil, err
					}
					var b [16]byte
					if _, err := rand.Read(b[:]); err != nil {
						a.DiscardDevPayment()
						return nil, err
					}
					mu.Lock()
					defer mu.Unlock()
					pending.DiscardDevPayment()
					id, owner, pending = hex.EncodeToString(b[:]), weak.Make(m), a
					if method == "previewDevPrivate" {
						token := id
						time.AfterFunc(2*time.Minute, func() {
							mu.Lock()
							defer mu.Unlock()
							if id == token {
								pending.DiscardDevPayment()
								id, pending = "", nil
							}
						})
					}
					return map[string]any{"id": id, "payment": v}, nil
				case "confirmDevPayment", "discardDevPayment":
					mu.Lock()
					if owner.Value() != m || pending == nil || q.ID != id {
						mu.Unlock()
						return nil, errors.New("payment review expired")
					}
					a := pending
					id, pending = "", nil
					mu.Unlock()
					if method == "discardDevPayment" {
						a.DiscardDevPayment()
						return true, nil
					}
					return m.ConfirmDevPayment(ctx, a)
				}
				return nil, errors.New("unsupported development wallet action")
			})
		}))
	}
}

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
)

type devWalletRequest struct {
	Payment  *wallet.XAPTRequest `json:"payment"`
	Instance string              `json:"instance"`
	Genesis  string              `json:"genesis"`
	Chain    uint32              `json:"chain"`
	TxID     string              `json:"txid"`
	To       string              `json:"to"`
	Amount   string              `json:"amount"`
	ID       string              `json:"id"`
}

func registerXAPDev(obj js.Value) {
	var mu sync.Mutex
	var pending *wallet.DevApproval
	var owner weak.Pointer[wallet.Manager]
	var id string
	for _, method := range []string{"getDevETHAddress", "getDevETH", "getDevXAPT", "previewDevETH", "confirmDevPayment", "previewDevXAPT", "trackDevXAPT", "registerDevXAPT"} {
		obj.Set(method, js.FuncOf(func(_ js.Value, args []js.Value) any {
			var q devWalletRequest
			if err := accountParseJSON(args, &q); err != nil {
				return createJsRet(nil, -1, err.Error())
			}
			return xapReadPromise(func(m *wallet.Manager) (any, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				switch method {
				case "getDevXAPT":
					return m.XAPTHoldings(ctx, q.Chain, q.Instance)
				case "getDevETHAddress":
					addr, err := m.ETHAddress()
					return wallet.DevPaymentView{Address: addr}, err
				case "getDevETH":
					return m.ETHBalanceOrReceipt(ctx, q.Genesis, q.TxID)
				case "trackDevXAPT", "registerDevXAPT":
					if q.Chain != accounteth.Chain {
						if method == "registerDevXAPT" {
							return nil, errors.New("registration requires an Ethereum source")
						}
						return m.TrackDevExit(ctx, q.Instance, q.Chain, q.TxID)
					}
					return m.TrackXAPETH(ctx, q.Instance, q.Genesis, q.TxID, method == "registerDevXAPT")
				case "previewDevETH", "previewDevXAPT":
					var v wallet.DevPaymentView
					var a *wallet.DevApproval
					var err error
					if method == "previewDevXAPT" {
						if q.Payment == nil {
							return nil, errors.New("missing XAP payment")
						}
						if q.Payment.Source == accounteth.Chain {
							v, a, err = m.PreviewXAPETH(ctx, *q.Payment)
						} else {
							v, a, err = m.PreviewDevExit(ctx, *q.Payment)
						}
					} else {
						v, a, err = m.PreviewETH(ctx, q.Genesis, q.To, q.Amount)
					}
					if err != nil {
						return nil, err
					}
					var b [16]byte
					if _, err := rand.Read(b[:]); err != nil {
						return nil, err
					}
					mu.Lock()
					defer mu.Unlock()
					id, owner, pending = hex.EncodeToString(b[:]), weak.Make(m), a
					return map[string]any{"id": id, "payment": v}, nil
				case "confirmDevPayment":
					mu.Lock()
					if owner.Value() != m || pending == nil || q.ID != id {
						mu.Unlock()
						return nil, errors.New("payment review expired")
					}
					a := pending
					id, pending = "", nil
					mu.Unlock()
					return m.ConfirmDevPayment(ctx, a)
				}
				return nil, errors.New("unsupported development wallet action")
			})
		}))
	}
}

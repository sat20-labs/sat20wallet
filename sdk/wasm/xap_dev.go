//go:build js && wasm && xap_plan_chain && xap_account_regtest && xapnative && xap_rules_20261216

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"sync"
	"syscall/js"
	"time"
	"weak"

	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
)

type devWalletRequest struct {
	Market      *xap.MarketOrder       `json:"market"`
	Index       *uint32                `json:"index"`
	Merge       bool                   `json:"merge"`
	Destination uint32                 `json:"destination"`
	Target      string                 `json:"target"`
	DeployID    string                 `json:"deployID"`
	CrossBTC    bool                   `json:"crossBTC"`
	SatFee      int64                  `json:"satFee"`
	Relation    string                 `json:"relation"`
	Mode        string                 `json:"mode"`
	Ticker      string                 `json:"ticker"`
	Proofs      string                 `json:"proofs"`
	Files       verifierFiles          `json:"files"`
	Asset       *wallet.DevAssetAction `json:"asset"`
	Point       string                 `json:"point"`
	Disclosure  string                 `json:"disclosure"`
	Incoming    bool                   `json:"incoming"`
	Payment     *wallet.XAPTRequest    `json:"payment"`
	Instance    string                 `json:"instance"`
	Genesis     string                 `json:"genesis"`
	Chain       uint32                 `json:"chain"`
	TxID        string                 `json:"txid"`
	To          string                 `json:"to"`
	Amount      string                 `json:"amount"`
	ID          string                 `json:"id"`
	Snapshot    string                 `json:"snapshot"`
}

func devToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func registerXAPDev(obj js.Value) {
	var mu sync.Mutex
	var pending *wallet.DevApproval
	var prepare *wallet.DevBTCReview
	var balance *wallet.DevBTCBalance
	var snapshot string
	var owner weak.Pointer[wallet.Manager]
	var id string
	expired := errors.New("payment review expired")
	save := func(b *wallet.DevBTCBalance) (string, error) {
		token, err := devToken()
		if err != nil {
			return "", err
		}
		mu.Lock()
		snapshot, balance = token, b
		mu.Unlock()
		return token, nil
	}
	for _, method := range []string{"getXAPMarkets", "previewXAPMarket", "previewDevAsset", "devDisclosure", "previewDevPrivate", "discardDevPayment", "getDevPrivate", "createDevRecipient", "getDevETHAddress", "getDevETH", "getDevXAPT", "getXAPActivity", "previewDevETH", "confirmDevPayment", "previewDevXAPT", "trackDevXAPT", "registerDevXAPT"} {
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
				if method == "previewDevPrivate" || method == "previewXAPMarket" || method == "confirmDevPayment" {
					timeout = 5 * time.Minute
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				switch method {
				case "getDevPrivate", "createDevRecipient":
					return q.privateView(ctx, m, method == "createDevRecipient", save)
				case "getXAPMarkets":
					return m.XAPMarkets(ctx, q.Instance, q.Ticker)
				case "getXAPActivity":
					return m.XAPActivity(ctx, q.Instance, q.Chain, q.Files, q.Proofs)
				case "getDevXAPT":
					return m.DevPublicHoldings(ctx, q.Chain, q.Instance, q.Files, q.Proofs)
				case "getDevETHAddress":
					addr, err := m.ETHAddress()
					return wallet.DevPaymentView{Address: addr}, err
				case "getDevETH":
					return m.ETHBalanceOrReceipt(ctx, q.Genesis, q.TxID)
				case "trackDevXAPT", "registerDevXAPT":
					if q.Index != nil {
						return m.TrackXAPItem(ctx, q.Chain, q.Instance, q.Genesis, q.TxID, *q.Index, method == "registerDevXAPT", q.Files, q.Proofs)
					}
					if q.Chain == envelope.PlanBTC {
						return m.TrackDevBTC(ctx, q.Instance, q.TxID, method == "registerDevXAPT", q.Files, q.Proofs)
					}
					if q.Chain != accounteth.Chain {
						if method == "registerDevXAPT" {
							return nil, errors.New("registration requires a BTC or ETH source")
						}
						return m.TrackDevNative(ctx, q.Instance, q.Chain, q.TxID, q.Files, q.Proofs)
					}
					return m.TrackDevETH(ctx, q.Instance, q.Genesis, q.TxID, method == "registerDevXAPT", q.Files, q.Proofs)
				case "devDisclosure":
					return m.DevDisclosure(ctx, q.Instance, q.Files, q.Proofs, q.Chain, q.Point, q.Disclosure, q.Incoming)
				case "previewXAPMarket", "previewDevAsset", "previewDevETH", "previewDevXAPT", "previewDevPrivate":
					var v wallet.DevPaymentView
					var market xap.MarketReview
					var a *wallet.DevApproval
					var err error
					var plan *wallet.DevBTCReview
					var relation string
					if method == "previewDevPrivate" {
						if q.ID != "" {
							// Finish only this review. Cancellation or a newer preview
							// while reading the key must not revive an old approval.
							mu.Lock()
							if owner.Value() != m || id != q.ID || prepare == nil {
								mu.Unlock()
								return nil, expired
							}
							bind := prepare
							prepare = nil
							mu.Unlock()
							var files fs.FS
							if bind.Reuse {
								if !data.IsUndefined() || q.Files != nil || q.Proofs != "" {
									return nil, errors.New("unexpected proof data")
								}
							} else {
								files, err = q.Files.withProof(data)
								if err != nil {
									return nil, err
								}
							}
							approval, err := bind.Prepare(ctx, m, files)
							if err != nil {
								return nil, err
							}
							mu.Lock()
							defer mu.Unlock()
							if id != q.ID || owner.Value() != m {
								approval.DiscardDevPayment()
								return nil, expired
							}
							pending = approval
							return map[string]string{"id": id}, nil
						}
						if q.Snapshot != "" {
							mu.Lock()
							b := balance
							ok := snapshot == q.Snapshot && b != nil
							mu.Unlock()
							if !ok {
								return nil, expired
							}
							v, relation, plan, err = m.QuoteDevBTC(ctx, b, q.privateRequest())
						} else {
							v, a, relation, err = q.privatePayment(ctx, m, data)
						}
						if errors.Is(err, wallet.ErrDevMerge) {
							return map[string]string{"issue": "mergeNeeded"}, nil
						}
						if errors.Is(err, wallet.ErrDevLayout) {
							return map[string]string{"issue": "missingLayout"}, nil
						}
						if err == nil && relation != "" && plan == nil {
							return map[string]string{"relation": relation}, nil
						}
					} else if method == "previewXAPMarket" {
						if q.Market == nil || q.Chain != envelope.PlanNative || q.Snapshot != "" {
							return nil, errors.New("invalid native market request")
						}
						market, a, plan, err = m.QuoteMarket(ctx, q.Instance, *q.Market, q.Files, q.Proofs)
						if errors.Is(err, xap.ErrMarketFunds) {
							return map[string]string{"issue": "funds"}, nil
						}
					} else if method == "previewDevAsset" {
						if q.Asset == nil || q.Chain != envelope.PlanBTC {
							return nil, errors.New("missing Bitcoin asset action")
						}
						v, a, err = m.PreviewDevAsset(ctx, q.Instance, *q.Asset)
					} else if method == "previewDevXAPT" {
						if q.Payment == nil {
							return nil, errors.New("missing XAP payment")
						}
						if q.Merge && (q.Payment.Source != envelope.PlanNative || q.Payment.Destination != q.Payment.Source) {
							return nil, errors.New("invalid consolidation source")
						}
						if q.Payment.Source == envelope.PlanBTC {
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
					token, err := devToken()
					if err != nil {
						a.DiscardDevPayment()
						return nil, err
					}
					mu.Lock()
					defer mu.Unlock()
					if plan != nil && method == "previewDevPrivate" && snapshot != q.Snapshot {
						return nil, expired
					}
					pending.DiscardDevPayment()
					id, owner, pending, prepare = token, weak.Make(m), a, plan
					if method == "previewDevPrivate" || method == "previewXAPMarket" {
						time.AfterFunc(2*time.Minute, func() {
							mu.Lock()
							defer mu.Unlock()
							if id == token {
								pending.DiscardDevPayment()
								id, pending, prepare = "", nil, nil
							}
						})
					}
					if method == "previewXAPMarket" {
						return map[string]any{"id": id, "review": market, "relation": market.Relation, "reuse": plan != nil && plan.Reuse}, nil
					}
					if plan != nil {
						return map[string]any{"id": id, "payment": v, "relation": relation, "reuse": plan.Reuse}, nil
					}
					return map[string]any{"id": id, "payment": v}, nil
				case "confirmDevPayment", "discardDevPayment":
					mu.Lock()
					if method == "discardDevPayment" && q.ID != "" && q.ID == snapshot {
						snapshot, balance = "", nil
						mu.Unlock()
						return map[string]string{"id": q.ID}, nil
					}
					if owner.Value() != m || q.ID == "" || q.ID != id || method == "confirmDevPayment" && pending == nil {
						mu.Unlock()
						return nil, expired
					}
					a := pending
					id, pending, prepare = "", nil, nil
					mu.Unlock()
					if method == "discardDevPayment" {
						a.DiscardDevPayment()
						return map[string]string{"id": q.ID}, nil
					}
					return m.ConfirmDevPayment(ctx, a)
				}
				return nil, errors.New("unsupported development wallet action")
			})
		}))
	}
}

//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"strconv"

	common "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	fw "github.com/sat20-labs/satoshinet/contract/framework"
	"github.com/sat20-labs/satoshinet/contract/template"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// MarketOrder uses ordinary display units. Sats and order IDs are exact
// integers. The invoker never supplies a third party's payout descriptor.
type MarketOrder struct {
	Template, Contract, Ticker, Action, Mode string
	Amount, Sats, Price, Minimum, Order      string
}

type MarketReview struct {
	MarketOrder
	Side, Remaining, UnitPrice                                           string
	Owner, ExecutionGas, ResultGas, NetworkGas, FundingSats, ServiceSats string
	ContractID, Relation                                                 string
	Height                                                               uint64
}

// Markets reads all the rows through one parent and replay epoch.
func (c *IndexClient) Markets(ctx context.Context, w *HostWallet, ticker string) ([]indexapi.MarketRow, accounteth.Heads, error) {
	var z accounteth.Heads
	if c == nil || w == nil || ticker != "*" && !wire.MarketAsset("xap:f:"+ticker) {
		return nil, z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, z, err
	}
	lock, err := nativeLock(w.Address(), 1)
	if err != nil {
		return nil, z, err
	}
	q := indexapi.NativeFunds{Markets: ticker, Script: hex.EncodeToString(lock), Limit: min(64, indexapi.MaxItems)}
	rows := make([]indexapi.MarketRow, 0)
	total := -1
	for {
		p, err := c.nativeFundPage(ctx, v, q)
		if err != nil {
			return nil, z, err
		}
		if total >= 0 && total != p.Total {
			return nil, z, indexapi.ErrChanged
		}
		total = p.Total
		for _, r := range p.Markets {
			a, e := contract.DecodeContractAddress(r.Contract)
			if e != nil || a.ContractType() != contract.ContractTypeTemplate || !wire.MarketAsset("xap:f:"+r.Ticker) || ticker != "*" && r.Ticker != ticker || r.Template != template.TemplateAMM && r.Template != template.TemplateLimitOrder {
				return nil, z, indexapi.ErrChanged
			}
			rows = append(rows, r)
		}
		q.Offset = len(rows)
		if q.Offset == total {
			break
		}
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, z, err
	}
	return rows, v.heads, nil
}

func (q MarketOrder) marketHeader(rows []indexapi.MarketRow) (indexapi.MarketRow, error) {
	var m indexapi.MarketRow
	if q.Template != template.TemplateAMM && q.Template != template.TemplateLimitOrder || !wire.MarketAsset("xap:f:"+q.Ticker) {
		return m, indexapi.ErrRequest
	}
	var mine indexapi.MarketRow
	for _, r := range rows {
		if r.Ticker != q.Ticker || r.Template != q.Template {
			continue
		}
		if q.Action == "deploy" && r.Order == "" && !r.Closed {
			return m, indexapi.ErrChanged
		}
		if r.Contract != q.Contract {
			continue
		}
		if r.Order == "" {
			m = r
		} else if r.Order == q.Order && r.Mine && r.Mode == q.Mode {
			mine = r
		}
	}
	if q.Action == "deploy" {
		if q.Contract != "" || q.Mode != "T" {
			return m, indexapi.ErrRequest
		}
	} else if m.Contract == "" || m.Closed || q.Action == "close" && (!m.Creator || q.Mode != "T") || q.Action == "cancel" && (mine.Order == "" || mine.Amount == "" || mine.Price == "") {
		return m, indexapi.ErrChanged
	}
	if q.Action == "cancel" {
		return mine, nil
	}
	return m, nil
}

func marketQty(text string, precision int) (*common.Decimal, error) {
	n, err := common.NewDecimalFromString(text, precision)
	if err != nil || n.Sign() <= 0 || n.Value.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	return n, nil
}

func marketSats(text string) (int64, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 || n > btcutil.MaxSatoshi || strconv.FormatInt(n, 10) != text {
		return 0, indexapi.ErrRequest
	}
	return n, nil
}

type marketAuth struct {
	marketFunding
	principal []txcore.SemiEntry
	heads     accounteth.Heads
}

func (m *marketAuth) check(base *wire.NativeXAPFrame, v nativeTView, prev map[wire.OutPoint]txscript.NativeXAPPrevout) error {
	tx, _, err := wire.ParseNativeXAPSpendBase(base.BaseBytes(), v.native, wire.TxVersion, indexapi.MaxSignedTransactionBytes)
	if err != nil {
		return err
	}
	return checkMarketBase(tx, prev, 0, m.fee, v.heads.Native.Height+1, v.fixedGas().Precision)
}

func (q MarketOrder) terms(h indexapi.MarketRow, precision int) (string, []byte, *common.Decimal, int64, int64, error) {
	amm := q.Template == template.TemplateAMM
	name := "xap:f:" + q.Ticker
	var action string
	var body []byte
	var token *common.Decimal
	var sats, service int64
	var err error
	reject := func() (string, []byte, *common.Decimal, int64, int64, error) {
		return "", nil, nil, 0, 0, indexapi.ErrRequest
	}
	if q.Action != "cancel" && q.Order != "" || (q.Action != "buy" && q.Action != "sell" || amm) && q.Price != "" || (!amm || q.Action != "buy" && q.Action != "sell") && q.Minimum != "" {
		return reject()
	}
	amountField := q.Action == "add" || q.Action == "sell" || !amm && q.Action == "buy" || amm && q.Action == "deploy"
	satsField := amm && (q.Action == "add" || q.Action == "deploy" || q.Action == "buy")
	if amountField {
		token, err = marketQty(q.Amount, precision)
		if err != nil {
			return reject()
		}
	} else if q.Action != "remove" && q.Amount != "" {
		return reject()
	}
	if satsField {
		sats, err = marketSats(q.Sats)
		if err != nil {
			return reject()
		}
	} else if q.Sats != "" {
		return reject()
	}
	switch q.Action {
	case "deploy":
		var t template.Contract = template.NewLimitOrderContract(name)
		if amm {
			k := new(big.Int).Mul(token.Value, big.NewInt(sats))
			product := common.Decimal{Value: k, Precision: precision}
			t = template.NewAMMContract(name, token.String(), sats, product.String())
			// These are the initial price terms. Liquidity uses its own call.
			token, sats = nil, 0
		}
		if e := t.CheckContent(); e != nil {
			return "", nil, nil, 0, 0, e
		}
		body, err = t.Encode()
	case "buy", "sell":
		action = template.InvokeAPISwap
		p := template.LimitOrderInvokeParam{OrderType: template.OrderTypeSell, Amt: q.Amount, UnitPrice: q.Price}
		if q.Action == "buy" {
			p.OrderType = template.OrderTypeBuy
		}
		if amm {
			if !h.Ready {
				return reject()
			}
			p.Amt = q.Minimum
			if q.Action == "buy" {
				if _, err = marketQty(p.Amt, precision); err != nil {
					return reject()
				}
				p.UnitPrice = q.Sats
			} else {
				if _, err = marketSats(p.Amt); err != nil {
					return reject()
				}
				p.UnitPrice = q.Amount
				sats = template.SwapInvokeFee
			}
			if p.CheckAMMSwap() != nil {
				return reject()
			}
		} else {
			if p.Check(action) != nil {
				return reject()
			}
			if q.Action == "buy" {
				token = nil
				sats, service, err = template.LimitBidFunding(p.Amt, p.UnitPrice)
				if err != nil || sats > btcutil.MaxSatoshi {
					return reject()
				}
			} else {
				sats = template.SwapInvokeFee
			}
		}
		body, err = p.Encode()
	case "add":
		if !amm {
			return reject()
		}
		action = template.InvokeAPIAddLiquidity
		p := template.AddLiquidityInvokeParam{OrderType: template.OrderTypeAddLiquidity, Amt: q.Amount, Value: sats}
		if p.Check() != nil {
			return reject()
		}
		body, err = p.Encode()
	case "remove":
		if !amm {
			return reject()
		}
		held, e := marketQty(h.Owned, template.MaxPriceDivisibility)
		n, f := marketQty(q.Amount, template.MaxPriceDivisibility)
		if e != nil || f != nil || n.Cmp(held) > 0 {
			return reject()
		}
		action = template.InvokeAPIRemoveLiquidity
		p := template.RemoveLiquidityInvokeParam{OrderType: template.OrderTypeRemoveLiquidity, LptAmt: q.Amount}
		if p.Check() != nil {
			return reject()
		}
		body, err = p.Encode()
	case "cancel":
		if amm {
			return reject()
		}
		id, e := strconv.ParseInt(q.Order, 10, 64)
		if e != nil || id < 0 {
			return reject()
		}
		action = template.InvokeAPIRefund
		body, err = (&template.RefundInvokeParam{ItemIDs: []int64{id}}).Encode()
	case "close":
		action = template.InvokeAPIClose
	default:
		return reject()
	}
	return action, body, token, sats, service, err
}

func (c *IndexClient) marketCall(ctx context.Context, w *HostWallet, v nativeTView, q MarketOrder, nonce uint64) (*marketAuth, MarketReview, error) {
	var z MarketReview
	if w == nil || q.Mode != "T" && q.Mode != "C" && q.Mode != "M" {
		return nil, z, indexapi.ErrRequest
	}
	rows, heads, err := c.Markets(ctx, w, q.Ticker)
	if err != nil {
		return nil, z, err
	}
	if heads != v.heads {
		return nil, z, indexapi.ErrChanged
	}
	header, err := q.marketHeader(rows)
	if err != nil {
		return nil, z, err
	}
	fact, err := c.nativeDeployment(ctx, v.status, v.heads, q.Ticker)
	if err != nil {
		return nil, z, err
	}
	action, param, token, sats, service, err := q.terms(header, int(fact.Precision))
	if err != nil {
		return nil, z, err
	}
	owner, err := nativeLock(w.Address(), 1)
	if err != nil {
		return nil, z, err
	}
	who, err := fw.PreviousOutputAddress(owner, chaincfg.XAPParams())
	if err != nil {
		return nil, z, err
	}
	height := v.heads.Native.Height + 1
	precision := v.fixedGas().Precision
	base, result, err := template.MarketFees(q.Action == "deploy", height, precision)
	if err != nil {
		return nil, z, err
	}
	plan := &marketAuth{heads: heads, marketFunding: marketFunding{base: base, result: result}}
	gas := wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}
	assets := wire.TxAssets{{Name: gas, Amount: common.Decimal{Value: new(big.Int).Set(result), Precision: int(precision)}}}
	if token != nil {
		name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: q.Ticker}
		plan.principal = []txcore.SemiEntry{{Name: name, Amount: new(big.Int).Set(token.Value)}}
		if err := assets.Merge(wire.TxAssets{{Name: name, Amount: *token}}); err != nil {
			return nil, z, err
		}
	}
	funding := wire.TxOut{Value: sats, Assets: assets}
	var tx *wire.MsgTx
	var addr contract.ContractAddress
	if q.Action == "deploy" {
		tx, addr, err = contract.BuildDeployTx(contract.DeployTxBuildRequest{Type: contract.ContractTypeTemplate, SubType: q.Template, Deployer: who, DeployNonce: nonce, GasLimit: contract.DeployBaseGas, ContractContent: param, Funding: funding})
	} else {
		addr, err = contract.DecodeContractAddress(q.Contract)
		if err != nil {
			return nil, z, err
		}
		if q.Mode != "T" && q.Action != "cancel" {
			keys, e := nativeMKeys(w, v)
			if e != nil {
				return nil, z, e
			}
			defer keys.Clear()
			invoice, e := keys.Recipient()
			if e != nil {
				return nil, z, e
			}
			param, err = wire.PackMarketParam(param, append([]byte{q.Mode[0]}, invoice.ViewPublicKey[:]...))
			if err != nil {
				return nil, z, err
			}
		}
		tx, err = contract.BuildInvokeTx(contract.InvokeTxBuildRequest{Contract: addr, GasLimit: contract.InvokeBaseGas, CallNonce: nonce, Action: action, Param: param, Funding: funding})
	}
	if err != nil {
		return nil, z, err
	}
	n := len(tx.TxOut) - 1
	plan.funding, plan.payload = tx.TxOut[n], tx.TxOut[:n:n]
	if xwire.MarketCall(append([]*wire.TxOut{plan.funding}, plan.payload...)) != 1 {
		return nil, z, wire.ErrMarketRoute
	}
	gasText := func(n *big.Int) string { return (&common.Decimal{Value: n, Precision: int(precision)}).String() }
	review := MarketReview{MarketOrder: q, Owner: who, ContractID: addr.EncodeAddress(), Height: height, FundingSats: strconv.FormatInt(sats, 10), ServiceSats: strconv.FormatInt(service, 10), ExecutionGas: gasText(base), ResultGas: gasText(result)}
	if q.Action == "cancel" {
		review.Side, review.Remaining, review.UnitPrice = header.Side, header.Amount, header.Price
	}
	return plan, review, nil
}

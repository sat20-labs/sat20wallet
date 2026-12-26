//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"math/big"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// DevAssetAction is a BTC T operation. Mint always takes one eligible
// batch to the current wallet. No caller-supplied issuer, fee or nonce.
type DevAssetAction struct {
	Action    string `json:"action"`
	Ticker    string `json:"ticker"`
	Amount    string `json:"amount"`
	Precision uint8  `json:"precision"`
	Supply    string `json:"supply"`
	SelfMint  bool   `json:"selfMint"`
}

func (p *Manager) PreviewDevAsset(ctx context.Context, instance string, q DevAssetAction) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if asset.ValidateTicker(q.Ticker) != nil || q.Precision > asset.MaxNativePrecision {
		return z, nil, indexapi.ErrRequest
	}
	s, err := p.planSession(instance)
	if err != nil {
		return z, nil, err
	}
	c := s.client.ForTPayment()
	const btc = uint32(envelope.Regtest)
	h, err := p.readTHoldings(ctx, btc, s, c)
	if err != nil {
		return z, nil, err
	}
	if !h.Ready {
		return z, nil, indexapi.ErrNotReady
	}
	w, err := p.devHost(s, h.Address)
	if err != nil {
		return z, nil, err
	}
	var gas, item *XAPTHolding
	for i := range h.Assets {
		a := &h.Assets[i]
		if a.Ticker == "gas" {
			gas = a
		}
		if a.Ticker == q.Ticker {
			item = a
		}
	}
	if gas == nil {
		return z, nil, indexapi.ErrNotReady
	}
	var instr accountbtc.Instruction
	var burn *big.Int
	switch q.Action {
	case "deploy":
		batch, e := parseUnits(q.Amount, int(q.Precision))
		if e != nil || batch.Sign() <= 0 {
			return z, nil, indexapi.ErrRequest
		}
		cap, e := parseUnits(q.Supply, int(q.Precision))
		if e != nil || cap.Sign() <= 0 {
			return z, nil, indexapi.ErrRequest
		}
		terms := asset.PublicDeployTerms{Ticker: q.Ticker, Precision: q.Precision, SelfMint: q.SelfMint, MintChain: btc, Supply: cap, MintAmount: batch}
		if e = terms.Validate(btc); e != nil {
			return z, nil, e
		}
		instr = accountbtc.Instruction{Operation: envelope.Deploy, Terms: &terms}
	case "mint":
		instr = accountbtc.Instruction{Operation: envelope.Mint, Ticker: q.Ticker}
	case "burn":
		if item == nil {
			return z, nil, indexapi.ErrNotReady
		}
		value, e := devPublicItem(h, XAPTRequest{Source: btc, Destination: btc, Ticker: q.Ticker, DeployID: item.DeployID, Amount: q.Amount})
		if e != nil {
			return z, nil, e
		}
		burn = value.Amount
		instr = accountbtc.Instruction{Operation: envelope.Burn, Outputs: []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{value}}}}
	default:
		return z, nil, indexapi.ErrRequest
	}
	plain, err := p.devPlain(h.Address)
	if err != nil {
		return z, nil, err
	}
	d, err := c.PlanBTCAction(ctx, w, h.Heads, plain, instr)
	if err != nil {
		return z, nil, err
	}
	available, err := parseUnits(gas.Spendable, int(gas.Precision))
	needed := d.GasFee()
	if burn != nil && item == gas {
		needed.Add(needed, burn)
	}
	if err != nil || available.Cmp(needed) < 0 {
		return z, nil, indexapi.ErrNotReady
	}
	fee, err := xapDecimal(d.GasFee().String(), gas.Precision)
	if err != nil {
		return z, nil, err
	}
	v := DevPaymentView{Address: h.Address, Amount: q.Amount, GasFee: fee, SatFee: d.FeeSat(), RecipientSat: d.RecipientSat()}
	if batch, prec := d.Batch(); batch != nil {
		v.Amount, err = xapDecimal(batch.String(), prec)
		if err != nil {
			return z, nil, err
		}
		v.To = h.Address
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, err
	}
	return v, p.approveBTC(s, c, h.Address, plain, d, true), nil
}

// A disclosure is an explicit, local export. Use opaque text so u128
// amounts never pass through a Javascript number. Verification needs no key.
func (p *Manager) DevDisclosure(ctx context.Context, instance string, files fs.FS, pin string, chain uint32, point, proof string, incoming bool) (map[string]string, error) {
	if (point == "") == (proof == "") || len(proof) > 8192 {
		return nil, indexapi.ErrRequest
	}
	s, err := p.planSession(instance)
	if err != nil {
		return nil, err
	}
	c, err := devPlanClient(ctx, s, files, pin)
	if err != nil {
		return nil, err
	}
	var native xap.NativeMDisclosure
	var ext xap.BasketMDisclosure
	local := chain == account.PlanNativeChain
	if !local && chain != uint32(envelope.Regtest) && chain != accounteth.Chain {
		return nil, indexapi.ErrRequest
	}
	if point != "" {
		op, e := envelope.ParseOutPoint(point)
		if e != nil {
			return nil, indexapi.ErrRequest
		}
		keys, e := p.xapKeys(s)
		if e != nil {
			return nil, e
		}
		defer keys.Clear()
		if local {
			d, e := c.DiscloseNativeM(ctx, keys, wire.OutPoint{Hash: chainhash.Hash(op.Hash), Index: op.Index}, incoming)
			if e != nil {
				return nil, e
			}
			native = *d
		} else {
			d, e := c.DiscloseBasketM(ctx, keys, chain, op, incoming)
			if e != nil {
				return nil, e
			}
			ext = *d
		}
	}
	var payload any = &ext
	if local {
		payload = &native
	}
	if proof != "" {
		raw, e := base64.RawURLEncoding.Strict().DecodeString(proof)
		if e != nil || json.Unmarshal(raw, payload) != nil {
			return nil, indexapi.ErrRequest
		}
	}
	var ticker string
	var n *big.Int
	var precision uint8
	if local {
		if err = c.VerifyNativeMDisclosure(ctx, &native); err != nil {
			return nil, err
		}
		ticker, n, precision, point = native.Ticker, native.Amount, native.Precision, native.OutPoint.String()
	} else {
		if ext.Chain != chain {
			return nil, indexapi.ErrInstance
		}
		if err = c.VerifyBasketMDisclosure(ctx, &ext); err != nil {
			return nil, err
		}
		ticker, n, precision, point = ext.Ticker, ext.Amount, ext.Precision, ext.Point.String()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	canonical := base64.RawURLEncoding.EncodeToString(raw)
	if proof != "" && proof != canonical {
		return nil, indexapi.ErrRequest
	}
	value, err := xapDecimal(n.String(), precision)
	if err != nil {
		return nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return nil, err
	}
	return map[string]string{"ticker": ticker, "amount": value, "point": point, "proof": canonical}, nil
}

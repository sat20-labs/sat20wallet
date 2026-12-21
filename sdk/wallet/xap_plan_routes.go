//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"math/big"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

const btcDev = uint32(envelope.Regtest)

func devChain(id uint32) bool {
	return id == btcDev || id == accounteth.Chain || id == account.PlanNativeChain
}
func devTier(mode string) (txcore.DisclosureTier, bool) {
	t, ok := map[string]txcore.DisclosureTier{"T": txcore.TierTransparent, "C": txcore.TierAmountHidden, "M": txcore.TierAssetHidden, "F": txcore.TierFullyHidden}[mode]
	return t, ok
}

func (q DevPrivatePay) cross() bool { return q.Chain != q.Destination }
func (q DevPrivatePay) jointExit(n int) bool {
	return q.Chain == account.PlanNativeChain && q.cross() && n > 1 && (q.Target == "F" || q.Target == "C" && q.Mode != "T")
}
func (q DevPrivatePay) accountC() bool {
	if q.Chain == account.PlanNativeChain {
		return q.cross() && q.Target == "C"
	}
	return q.Mode == "C" || q.Target == "C"
}

func (q DevPrivatePay) paymentFee(heads accounteth.Heads, precision uint8, f devFunds) (*big.Int, error) {
	if q.Chain == account.PlanNativeChain {
		if q.cross() {
			return new(big.Int), nil
		}
		precision = 0
	}
	rates, err := amount.FeeRatesAt(q.Chain, q.height(heads)+1)
	if err != nil {
		return nil, err
	}
	tiers := map[string]amount.FeeTier{"T": amount.FeeTransparent, "C": amount.FeeAmountHidden, "M": amount.FeeAssetHidden, "F": amount.FeeFullyHidden}
	fee := rates.NewFee()
	for range f.rows {
		if err = fee.Add(tiers[q.Mode], true); err != nil {
			return nil, err
		}
	}
	if err = fee.Add(tiers[q.Target], false); err != nil {
		return nil, err
	}
	if len(f.back) > 0 {
		if err = fee.Add(tiers[q.Mode], false); err != nil {
			return nil, err
		}
	}
	if q.cross() {
		fee.AddSurcharge(rates.Cross)
	}
	return fee.Quote(precision, 0, new(big.Int))
}

// Use exactly the relation selected by the signing entry. A local C
// commitment opens like M, while a first C receipt opens its credit.
func (q DevPrivatePay) relation(k *txcore.PlanKeys, f devFunds) string {
	native := q.Chain == account.PlanNativeChain
	if q.jointExit(len(f.rows)) {
		out, _ := devTier(q.Target)
		l := txcore.BasketLayout{Inputs: f.rows, Outputs: []txcore.BasketRow{{Tier: out, Entries: 1}}}
		if len(f.back) > 0 {
			tier, _ := devTier(q.Mode)
			l.Outputs = append(l.Outputs, txcore.BasketRow{Tier: tier, Entries: len(f.back)})
		}
		return k.TransferRelation(l.NativeRelation(true))
	}
	if q.accountC() {
		if k.C == nil {
			return ""
		}
		if native && q.Mode != "T" {
			return k.C.SourceRelation(f.rows[0].Entries)
		}
		from, _ := devTier(q.Mode)
		to, _ := devTier(q.Target)
		return k.C.PlanRelation(from, to, native)
	}
	in := f.rows[0]
	out, _ := devTier(q.Target)
	tier, _ := devTier(q.Mode)
	back := txcore.BasketRow{Tier: tier, Entries: len(f.back)}
	if native && q.cross() && q.Target == "F" {
		if q.Mode == "F" {
			return k.TransferRelation(txcore.NativeFLayout(in.Entries, 1, back.Entries, true))
		}
		if q.Mode != "T" {
			return ""
		}
		if len(k.Conversions) == 0 {
			keys, err := k.Baskets.ConversionsFor(1)
			if err != nil || keys.SelectT == nil {
				return ""
			}
			return k.TransferRelation(keys.SelectT.Relation())
		}
		if k.Conversions[0].SelectT == nil {
			return ""
		}
		return k.Conversions[0].SelectT.Relation()
	}
	if q.Mode == "F" || q.Target == "F" {
		l := txcore.BasketLayout{Inputs: f.rows, Outputs: []txcore.BasketRow{{Tier: out, Entries: 1}}}
		if back.Entries > 0 {
			if native && q.Target == "F" && q.Mode != "F" {
				l.Outputs = append([]txcore.BasketRow{back}, l.Outputs...)
			} else {
				l.Outputs = append(l.Outputs, back)
			}
		}
		if native {
			return k.TransferRelation(l.NativeRelation(q.cross()))
		}
		return k.TransferRelation(l.AccountRelation())
	}
	outputs := []txcore.BasketRow{{Tier: out, Entries: 1}}
	if back.Entries > 0 {
		outputs = append(outputs, back)
	}
	l := txcore.PaymentSemiLayout(f.rows, outputs...)
	return k.TransferRelation(l.Relation())
}

func (q DevPrivatePay) prepareETH(ctx context.Context, c *xap.IndexClient, k *txcore.PlanKeys, w *xap.HostWallet, item txcore.TieredPublicAsset, f devFunds, t privateTarget, gas *big.Int) (*xap.ETHBasketDraft, error) {
	if q.accountC() {
		r := xap.ETHCRequest{Ticker: item.Ticker, Amount: item.Amount, GasFee: gas, FromC: q.Mode == "C"}
		switch q.Target {
		case "C":
			r.ToC, r.ToBTCC, r.ToNativeC = t.eth, t.tap, t.native
		case "T":
			if q.cross() {
				r.Target, r.PkScript = q.Destination, t.script
			} else {
				r.ToT = t.address
			}
		default:
			return nil, indexapi.ErrUnsupported
		}
		return c.PrepareETHC(ctx, w, k.Prover, r)
	}
	items := []txcore.TieredPublicAsset{item}
	r := xap.ETHBasketRequest{GasFee: gas}
	switch q.Mode {
	case "T":
		r.Debit = items
	case "M":
		r.Points = f.points
	case "F":
		r.FPoints = f.points
	}
	if q.cross() {
		out := xap.ETHBasketExport{Asset: item, Target: q.Destination, PkScript: t.script, ToBTCM: t.btcM, ToNativeM: t.native}
		if q.Destination == btcDev {
			out.ToBTCF = t.full
		} else {
			out.ToNativeF = t.full
		}
		r.Exports = []xap.ETHBasketExport{out}
	} else {
		r.Assets, r.ToT, r.ToM, r.ToF = items, t.address, t.eth, t.full
	}
	return c.PrepareETHBasket(ctx, w, k.Set, r)
}

func (q DevPrivatePay) signPrivateBTC(ctx context.Context, c *xap.IndexClient, k *txcore.PlanKeys, w *xap.HostWallet, item txcore.TieredPublicAsset, f devFunds, t privateTarget, gas *big.Int, funding []xap.BitcoinFeeInput, budget xap.BitcoinFeeBudget) (*xap.SignedBTCAccount, error) {
	if q.accountC() {
		r := xap.BTCCRequest{Ticker: item.Ticker, Amount: item.Amount, GasFee: gas, FromC: q.Mode == "C", Funding: funding, Budget: budget}
		switch q.Target {
		case "C":
			r.ToC, r.ToETHC, r.ToNativeC = t.tap, t.eth, t.native
		case "T":
			if q.cross() {
				r.ToETH, r.ToNative = t.address, t.script
			} else {
				r.ToT = t.to
			}
		default:
			return nil, indexapi.ErrUnsupported
		}
		return c.SignBTCC(ctx, w, k.Prover, r)
	}
	r := q.btcBasket(item, f, t, gas)
	r.Funding, r.Budget = funding, budget
	return c.SignBTCBasket(ctx, w, k.Set, r)
}

func (q DevPrivatePay) btcBasket(item txcore.TieredPublicAsset, f devFunds, t privateTarget, gas *big.Int) xap.BTCBasketRequest {
	items := []txcore.TieredPublicAsset{item}
	out := xap.BTCBasketRecipient{ToM: t.tap, ToETHM: t.eth, ToNativeM: t.native, Assets: items}
	switch q.Destination {
	case accounteth.Chain:
		out.ToETHF, out.ToETH = t.full, t.address
	case account.PlanNativeChain:
		out.ToNativeF, out.ToNative = t.full, t.script
	default:
		out.ToF = t.full
		if q.Target == "T" {
			out.ToT = t.to
		}
	}
	r := xap.BTCBasketRequest{GasFee: gas, Outputs: []xap.BTCBasketRecipient{out}}
	switch q.Mode {
	case "T":
		r.Debit = items
	case "M":
		r.Points = f.points
	case "F":
		r.FPoints = f.points
	}
	return r
}

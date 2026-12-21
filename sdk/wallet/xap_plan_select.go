//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"strings"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Keep the exact inputs, fee counts, change and proof selection together.
type devFunds struct {
	points   []envelope.OutPoint
	rows     []txcore.BasketRow
	back     []txcore.SemiEntry
	sum      *big.Int
	relation string
}

func (f devFunds) preview(h XAPTAccount, q DevPrivatePay, t privateTarget) DevPaymentView {
	return DevPaymentView{Address: h.Address, To: t.to, Amount: q.Amount, InputCount: len(f.rows), ChangeAssets: len(f.back)}
}

type devCoin struct {
	holding xap.BasketHolding
	row     txcore.BasketRow
	value   *big.Int
}

var ErrDevLayout = errors.New("no enrolled payment layout for available inputs and change")
var ErrDevMerge = errors.New("consolidate mature outputs before this payment")

func (p *Manager) selectDevInputs(ctx context.Context, c *xap.IndexClient, k *txcore.PlanKeys, w *xap.HostWallet, h XAPTAccount, q DevPrivatePay, item txcore.TieredPublicAsset) (devFunds, error) {
	var z devFunds
	tier, _ := devTier(q.Mode)
	native := q.Chain == account.PlanNativeChain
	if !native && (q.Mode == "T" || q.Mode == "C") {
		f := devFunds{rows: []txcore.BasketRow{{Tier: tier, Entries: 1}}}
		f.relation = q.relation(k, f)
		if !k.HasRelation(f.relation) {
			return z, ErrDevLayout
		}
		return f, nil
	}
	var wallet xap.BasketWallet
	var err error
	if q.Mode == "T" {
		wallet, err = nativePublicCoins(ctx, c, h, q)
	} else {
		wallet, err = q.basket(ctx, c, w)
	}
	if err != nil {
		return z, err
	}
	return p.selectBasket(ctx, c, k, h, q, item, wallet)
}

func (p *Manager) selectBasket(ctx context.Context, c *xap.IndexClient, k *txcore.PlanKeys, h XAPTAccount, q DevPrivatePay, item txcore.TieredPublicAsset, wallet xap.BasketWallet) (devFunds, error) {
	var z devFunds
	tier, _ := devTier(q.Mode)
	native := q.Chain == account.PlanNativeChain
	if wallet.Heads != h.Heads {
		return z, indexapi.ErrChanged
	}
	height := q.height(h.Heads)
	if native {
		height++
	}
	p.mutex.RLock()
	locker := p.utxoLockerL1
	if native {
		locker = p.utxoLockerL2
	}
	p.mutex.RUnlock()
	checkLock := native || q.Chain == btcDev && q.Mode == "M"
	if checkLock && (locker == nil || locker.Reload(h.Address) != nil) {
		return z, indexapi.ErrNotReady
	}
	var coins []devCoin
	available := new(big.Int)
	seen := make(map[envelope.OutPoint]bool)
	for _, o := range wallet.Outputs {
		if o.Frozen || o.MatureAt > height || checkLock && locker.IsLocked(o.Point.String()) {
			continue
		}
		if seen[o.Point] {
			return z, indexapi.ErrChanged
		}
		seen[o.Point] = true
		for _, asset := range o.Assets {
			if asset.Name.Ticker != item.Ticker {
				continue
			}
			if asset.Amount == nil || asset.Amount.Sign() <= 0 {
				return z, indexapi.ErrChanged
			}
			row := txcore.BasketRow{Tier: tier, Entries: len(o.Assets)}
			if native && q.Mode == "C" {
				birth, e := c.NativeTTransaction(ctx, o.Point.Hash.String())
				if e != nil {
					return z, e
				}
				if birth.Heads != h.Heads || uint64(o.Point.Index) >= uint64(len(birth.Outputs)) || !birth.Spendable(o.Point.Index) {
					return z, indexapi.ErrChanged
				}
				prev := birth.Outputs[o.Point.Index].Output
				if prev == nil || prev.SAssets == nil {
					return z, indexapi.ErrChanged
				}
				if !prev.SAssets.IsCAnchor() {
					row.Tier = txcore.TierAssetHidden
				}
			}
			coins = append(coins, devCoin{o, row, asset.Amount})
			available.Add(available, asset.Amount)
			break
		}
	}
	if available.Cmp(item.Amount) < 0 || q.Merge && len(coins) < 2 {
		return z, indexapi.ErrNotReady
	}
	return q.chooseFunds(ctx, k, coins, item)
}

// Keep the input order required by the signer.
// Prefer a sufficient single output, then fewer inputs and less change.
// A merge is a separate explicit self-payment, never a side effect of send.
func (q DevPrivatePay) chooseFunds(ctx context.Context, k *txcore.PlanKeys, coins []devCoin, item txcore.TieredPublicAsset) (devFunds, error) {
	var best devFunds
	localGas := q.Chain == account.PlanNativeChain && !q.cross() && q.Mode != "F"
	slices.SortFunc(coins, func(a, b devCoin) int {
		if d := b.value.Cmp(a.value); d != 0 {
			return d
		}
		return strings.Compare(a.holding.Point.String(), b.holding.Point.String())
	})
	groups := map[txcore.BasketRow][]devCoin{}
	consider := func(chosen []devCoin) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		f := devFunds{sum: new(big.Int)}
		inputs := make([]xap.BasketHolding, 0, len(chosen))
		for _, coin := range chosen {
			f.rows = append(f.rows, coin.row)
			f.points = append(f.points, coin.holding.Point)
			f.sum.Add(f.sum, coin.value)
			inputs = append(inputs, coin.holding)
		}
		pay := item
		if q.Merge {
			pay.Amount = f.sum
		}
		if f.sum.Cmp(pay.Amount) < 0 || pay.Amount.BitLen() > 128 {
			return nil
		}
		back, e := xap.BasketRemainder(inputs, pay)
		if e != nil {
			return e
		}
		f.back = back
		f.relation = q.relation(k, f)
		// A catalog can contain a funded layout without its sats-only
		// counterpart. The actual fee inputs are selected after principal.
		if !k.HasRelation(f.relation) && !(localGas && (k.HasRelation(q.gasRelation(k, f, false, false)) ||
			k.HasRelation(q.gasRelation(k, f, true, false)) || k.HasRelation(q.gasRelation(k, f, false, true)))) {
			return nil
		}
		better := len(f.rows) < len(best.rows)
		if q.Merge {
			better = len(f.rows) > len(best.rows)
		}
		if best.relation == "" || better || len(f.rows) == len(best.rows) && (len(f.back) < len(best.back) || len(f.back) == len(best.back) && !q.Merge && f.sum.Cmp(best.sum) < 0) {
			best = f
		}
		return nil
	}
	for i, coin := range coins {
		groups[coin.row] = append(groups[coin.row], coin)
		if !q.Merge && coin.value.Cmp(item.Amount) >= 0 {
			if e := consider(coins[i : i+1]); e != nil {
				return devFunds{}, e
			}
		}
	}
	if best.relation != "" {
		return best, nil
	}
	native := q.Chain == account.PlanNativeChain
	budget, universal := k.UniversalBudget()
	if native && q.cross() && q.Mode == "T" && q.Target == "C" {
		// Native T signatures bind the predecessors. The C proof sees only
		// the net amount and does not depend on their count.
		sum := new(big.Int)
		for i, coin := range coins {
			sum.Add(sum, coin.value)
			if sum.Cmp(item.Amount) >= 0 {
				if err := consider(coins[:i+1]); err != nil {
					return devFunds{}, err
				}
				break
			}
		}
	} else if universal {
		// Spend the largest confirmed holdings first. Input widths come from
		// real predecessors. The small-key list never limits a valid payment.
		shape := txcore.Shape{Operation: envelope.Transfer, Outputs: []int{1}}
		sum := new(big.Int)
		for i, coin := range coins {
			shape.Inputs = append(shape.Inputs, coin.row.Entries)
			if shape.Validate(budget) != nil {
				break
			}
			sum.Add(sum, coin.value)
			if i == 0 || !q.Merge && sum.Cmp(item.Amount) < 0 {
				continue
			}
			if err := consider(coins[:i+1]); err != nil {
				return devFunds{}, err
			}
			if !q.Merge && best.relation != "" {
				break
			}
		}
	} else {
		shapes := k.PaymentInputs(native)
		if localGas {
			for _, shape := range shapes {
				// WithNativeGas appends the independent fee input last.
				// Leave it out of principal selection and count it only at funding.
				if n := len(shape); n > 2 && shape[n-1] == (txcore.BasketRow{Tier: txcore.TierTransparent, Entries: 1}) {
					shapes = append(shapes, shape[:n-1])
				}
			}
		}
		for _, shape := range shapes {
			if len(shape) < 2 || len(shape) > len(coins) {
				continue
			}
			used := map[txcore.BasketRow]int{}
			chosen := make([]devCoin, 0, len(shape))
			for _, row := range shape {
				i := used[row]
				if i >= len(groups[row]) {
					break
				}
				chosen = append(chosen, groups[row][i])
				used[row]++
			}
			if len(chosen) != len(shape) {
				continue
			}
			if e := consider(chosen); e != nil {
				return devFunds{}, e
			}
		}
	}
	if best.relation == "" {
		if !q.Merge && len(coins) > 1 {
			if q.Mode == "T" {
				return best, ErrDevMerge
			}
			local := q
			local.Merge, local.Destination, local.Target = true, q.Chain, q.Mode
			if _, e := local.chooseFunds(ctx, k, coins, item); e == nil {
				return best, ErrDevMerge
			} else if !errors.Is(e, ErrDevLayout) {
				return best, e
			}
		}
		return best, ErrDevLayout
	}
	return best, nil
}

func nativePublicCoins(ctx context.Context, c *xap.IndexClient, h XAPTAccount, q DevPrivatePay) (xap.BasketWallet, error) {
	out := xap.BasketWallet{Heads: h.Heads}
	var cursor *xap.NativeTCursor
	for {
		page, e := c.NativeTOutputs(ctx, h.Address, cursor, indexapi.MaxItems)
		if e != nil {
			return out, e
		}
		if page.Heads != h.Heads {
			return out, indexapi.ErrChanged
		}
		for _, coin := range page.Coins {
			if !coin.Spendable {
				continue
			}
			b := xap.BasketHolding{Point: envelope.OutPoint{Hash: envelope.TxID(coin.OutPoint.Hash), Index: coin.OutPoint.Index}}
			for _, a := range coin.Previous.Output.Assets {
				if a.Name.Ticker == q.Ticker && coin.Previous.Assets[a.Name].Deployment.HostTxID != q.DeployID {
					return out, indexapi.ErrChanged
				}
				b.Assets = append(b.Assets, txcore.SemiEntry{Name: a.Name, Amount: a.Amount.Value})
			}
			out.Outputs = append(out.Outputs, b)
		}
		cursor = page.Next
		if cursor == nil {
			return out, nil
		}
	}
}

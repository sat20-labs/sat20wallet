//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BTCBasketJoint is an agreement between local wallets. The final
// wallet supplies the plain Bitcoin inputs, optional T/C debits and GAS.
// Recipients receive the sum of all contributions and account debits.
type BTCBasketJoint struct {
	Heads   accounteth.Heads
	Parts   []AccountBasketPart
	Funding []BitcoinFeeInput
	Budget  BitcoinFeeBudget
	GasFee  *big.Int
	Debit   []txcore.TieredPublicAsset
	DebitC  *BasketCFunds `json:"-"`
	Outputs []BTCBasketRecipient
}

// SignBTCBasketJoint reuses the account basket proof, PSBT signers and
// final account resolver. All owners must be in one trusted process.
func (c *IndexClient) SignBTCBasketJoint(ctx context.Context, wallets []*HostWallet, set *txcore.SemiVerifiers, approvals []BTCBasketJoint) (*SignedBTCAccount, error) {
	if !sameApproval(wallets, approvals) {
		return nil, indexapi.ErrRequest
	}
	a := approvals[0]
	q := BTCBasketRequest{Funding: a.Funding, Budget: a.Budget, GasFee: a.GasFee, Debit: a.Debit, DebitC: a.DebitC, Outputs: a.Outputs}
	team := basketTeam{heads: a.Heads, wallets: wallets, parts: a.Parts}
	var err error
	q.Points, q.FPoints, err = team.sources(false)
	if err != nil {
		return nil, err
	}
	return c.signBTCBasket(ctx, wallets[len(wallets)-1], set, q, &team)
}

func (t *basketTeam) prepare(s btcBasketSession, payer *HostWallet, keys *PersonalKeys) error {
	if err := t.prepareKeys(s.heads, s.view.Context, payer, keys); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for i, w := range t.wallets {
		script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
		if err != nil {
			return err
		}
		if seen[string(script)] {
			return indexapi.ErrRequest
		}
		if i == len(t.wallets)-1 && !bytes.Equal(script, s.script) {
			return indexapi.ErrChanged
		}
		seen[string(script)] = true
		t.scripts = append(t.scripts, script)
	}
	return nil
}

func (t *basketTeam) session(s btcBasketSession, n int) (btcBasketSession, *PersonalKeys) {
	s.script = t.scripts[n]
	s.owner = hex.EncodeToString(s.script)
	return s, t.keys[n]
}

// Read the actual host inputs in the exact order used for signing.
// A T debit consumes the authorization of vin zero. When the payer
// has no M input, reserve its final plain input for GAS authorization.
func (t *basketTeam) funding(inputs []BitcoinFeeInput, q BTCBasketRequest, payer []byte) (btcFeeSet, []wire.OutPoint, error) {
	var z btcFeeSet
	n := len(q.Funding)
	if len(inputs) != n+len(q.Points) || n == 0 && len(t.parts[len(t.parts)-1].Points) == 0 {
		return z, nil, indexapi.ErrRequest
	}
	move := len(q.Points) > 0 && len(t.parts[len(t.parts)-1].Points) == 0
	if move {
		if n == 1 && (len(q.Debit) > 0 || q.DebitC != nil) {
			return z, nil, indexapi.ErrRequest
		}
		end := inputs[n-1]
		copy(inputs[n-1:], inputs[n:])
		inputs[len(inputs)-1] = end
	}
	first := n
	if move {
		first--
	}
	return t.orderedFunding(inputs, q.Points, first, payer, nil)
}

// Basket payments and C conversions use different vin orders. Validate
// the selected physical span, including its per-input owner, in both.
func (t *basketTeam) orderedFunding(inputs []BitcoinFeeInput, points []wire.OutPoint, first int, payer []byte, accounts []int) (btcFeeSet, []wire.OutPoint, error) {
	var z btcFeeSet
	n := len(inputs) - len(points)
	if first < 0 || first > n {
		return z, nil, indexapi.ErrRequest
	}
	scripts := make(map[string]bool)
	for _, lock := range t.scripts {
		scripts[string(lock)] = true
	}
	fund, err := readBTCFeeSet(inputs, func(script []byte) bool { return scripts[string(script)] })
	if err != nil {
		return z, nil, err
	}
	extra := make(map[string]int)
	for _, wallet := range accounts {
		if wallet < 0 || wallet >= len(t.scripts) {
			return z, nil, indexapi.ErrRequest
		}
		extra[string(t.scripts[wallet])] = wallet
	}
	plain := make([]wire.OutPoint, 0, n)
	for i, id := range fund.points {
		lock := payer
		if i >= first && i-first < len(points) {
			j, ok := t.byPoint[id]
			if !ok || points[i-first] != id {
				return z, nil, indexapi.ErrChanged
			}
			lock = t.scripts[j]
		} else {
			// A T/C authorizer may contribute a plain host input instead
			// of spending a physical M output. Return its sats in full.
			if j, ok := extra[string(fund.outs[i].PkScript)]; ok {
				if _, dup := t.byPoint[id]; dup {
					return z, nil, indexapi.ErrRequest
				}
				lock = t.scripts[j]
				t.byPoint[id] = j
			}
			plain = append(plain, id)
		}
		if !bytes.Equal(lock, fund.outs[i].PkScript) {
			return z, nil, indexapi.ErrChanged
		}
	}
	return fund, plain, nil
}

// Allocate each wallet's principal independently before the aggregate
// proof is built. A participant cannot spend another owner's remainder.
func (t *basketTeam) receipts(s btcBasketSession, q BTCBasketRequest, spent map[wire.OutPoint]txcore.SemiOpening) ([]BTCBasketRecipient, error) {
	out := slices.Clone(q.Outputs)
	for i, part := range t.parts {
		rest, err := part.remainder(s.state, spent)
		if err != nil {
			return nil, err
		}
		if len(rest) == 0 {
			continue
		}
		if len(out) >= envelope.MaxTxOutputs {
			return nil, indexapi.ErrTooLarge
		}
		row, err := s.basketChange(t.wallets[i], rest, len(part.FPoints) > 0)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// The fee payer supplies the Bitcoin fee and recipient outputs. Return
// the full host value of other physical inputs to their original owners.
// A virtual F reference contributes no Bitcoin value and adds no vin.
func (t *basketTeam) refund(host *wire.MsgTx, fund btcFeeSet, change int64) (int64, error) {
	refunds := make([]int64, len(t.wallets)-1)
	for i, id := range fund.points {
		if n, ok := t.byPoint[id]; ok && n < len(refunds) && bytes.Equal(fund.outs[i].PkScript, t.scripts[n]) {
			refunds[n] += fund.outs[i].Value
		}
	}
	for i, value := range refunds {
		if value == 0 {
			continue
		}
		if value < btcAccountDust || value > change {
			return 0, indexapi.ErrRequest
		}
		host.AddTxOut(wire.NewTxOut(value, t.scripts[i]))
		change -= value
	}
	return change, nil
}

func (t *basketTeam) sign(ctx context.Context, host *wire.MsgTx, fund btcFeeSet) (*wire.MsgTx, error) {
	d := btcAccountDraft{tx: host, fund: fund}
	signatures := make(map[int][]byte)
	used := make(map[string]bool)
	for _, out := range fund.outs {
		used[string(out.PkScript)] = true
	}
	for i, w := range t.wallets {
		if !used[string(t.scripts[i])] {
			continue
		}
		if err := signJointInputs(ctx, w, d, t.scripts[i], signatures); err != nil {
			return nil, err
		}
	}
	if len(signatures) != len(fund.points) {
		return nil, indexapi.ErrChanged
	}
	return joinBTCSignatures(d, signatures)
}

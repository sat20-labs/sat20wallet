//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Select one T/C/M/F receipt on BTC, ETH or SatoshiNet.
// Amounts are in smallest units. C publishes only the denomination.
type BTCBasketRecipient struct {
	ToT string
	ToC *BTCMInvoice
	ToM *BTCMInvoice
	ToF *PersonalRecipient
	// ToETH is an EOA. ToNative is a P2TR payment script.
	ToETH     [20]byte
	ToETHC    *ETHMInvoice
	ToETHM    *ETHMInvoice
	ToETHF    *PersonalRecipient
	ToNativeC *NativeMInvoice
	ToNativeM *NativeMInvoice
	ToNativeF *PersonalRecipient
	ToNative  []byte
	Assets    []txcore.TieredPublicAsset
}
type BTCBasketRequest struct {
	payment *btcPayment
	// Destroy consumes a single M or F basket. The remainder returns
	// to this wallet in the original tier. No payee is allowed.
	Destroy []txcore.TieredPublicAsset `json:"-"`
	// Mint selects one full deployment batch in place of a payment.
	Mint    bool
	FPoints []wire.OutPoint // F inputs follow all physical M Points.
	Funding []BitcoinFeeInput
	Budget  BitcoinFeeBudget
	GasFee  *big.Int
	Debit   []txcore.TieredPublicAsset
	DebitC  *BasketCFunds `json:"-"`
	Points  []wire.OutPoint
	Outputs []BTCBasketRecipient
}

func (q BTCBasketRequest) usesBasketProof() bool {
	if len(q.FPoints) > 0 || q.DebitC != nil {
		return true
	}
	for _, r := range q.Outputs {
		if r.ToC != nil || r.ToETHC != nil || r.ToNativeC != nil || r.ToF != nil || r.ToETHF != nil || r.ToNativeF != nil {
			return true
		}
	}
	return false
}

// Allocate an entire selected basket. A residual belongs in an explicit
// private change output for the sender, never in a synthetic account balance.
func (s btcBasketSession) allocate(w *HostWallet, q BTCBasketRequest, spends map[wire.OutPoint]txcore.SemiOpening) ([]BTCBasketRecipient, error) {
	net := make(basketAmounts)
	for _, o := range spends {
		if err := net.collect(o.Assets); err != nil {
			return nil, err
		}
	}
	if q.DebitC != nil {
		if err := net.collect(basketEntries(q.DebitC.Assets)); err != nil {
			return nil, err
		}
	}
	if err := net.collect(basketEntries(q.Debit)); err != nil {
		return nil, err
	}
	for _, a := range q.Debit {
		d, ok := s.state.Assets[a.Ticker]
		if !ok || d.Terms.Precision != a.Precision {
			return nil, indexapi.ErrRequest
		}
	}
	out := append([]BTCBasketRecipient(nil), q.Outputs...)
	full := q.usesBasketProof()
	for _, r := range out {
		foreign := r.ToETH != ([20]byte{}) || len(r.ToNative) != 0 || r.ToETHM != nil || r.ToNativeM != nil
		if r.ToC != nil || r.ToETHC != nil || r.ToNativeC != nil {
			if r.ToC != nil && r.ToETHC != nil || r.ToNativeC != nil && (r.ToC != nil || r.ToETHC != nil || !s.status.Rules.NativeM) || q.Mint || len(q.Points)+len(q.FPoints) == 0 && q.DebitC == nil || s.status.Rules.CKey == "" || foreign || r.ToETHF != nil || r.ToNativeF != nil || r.ToF != nil || r.ToM != nil || r.ToT != "" || len(r.Assets) != 1 {
				return nil, indexapi.ErrRequest
			}
		} else if r.ToETHF != nil || r.ToNativeF != nil {
			if q.Mint || foreign || r.ToNativeF != nil && (r.ToETHF != nil || !s.status.Rules.NativeM) || r.ToF != nil || r.ToM != nil || r.ToT != "" || len(r.Assets) != 1 {
				return nil, indexapi.ErrRequest
			}
		} else if full && !foreign {
			if len(r.Assets) == 0 || r.ToF == nil && (r.ToM == nil) == (r.ToT == "") || r.ToF != nil && (r.ToM != nil || r.ToT != "") {
				return nil, indexapi.ErrRequest
			}
		} else if foreign {
			if q.Mint || r.ToT != "" || r.ToM != nil || r.ToF != nil || len(r.Assets) != 1 ||
				r.ToNativeM != nil && (r.ToETHM != nil || r.ToETH != ([20]byte{}) || len(r.ToNative) != 0) ||
				r.ToETHM != nil && (r.ToETH != ([20]byte{}) || len(r.ToNative) != 0) ||
				r.ToETH != ([20]byte{}) && len(r.ToNative) != 0 || len(r.ToNative) != 0 && !txscript.IsPayToTaproot(r.ToNative) {
				return nil, indexapi.ErrRequest
			}
		} else if (r.ToT == "") != (r.ToM != nil) || len(r.Assets) == 0 {
			return nil, indexapi.ErrRequest
		}
		for _, a := range r.Assets {
			d, ok := s.state.Assets[a.Ticker]
			if !ok || d.Terms.Precision != a.Precision {
				return nil, indexapi.ErrRequest
			}
		}
		if err := net.allocate(basketEntries(r.Assets)); err != nil {
			return nil, ErrBTCAccountPreflight
		}
	}
	left, err := net.remaining()
	if err != nil {
		return nil, err
	}
	if len(left) > 0 {
		if q.DebitC != nil && !basketChangeCovered(left, spends) {
			return nil, indexapi.ErrRequest
		}
		back, err := s.basketChange(w, left, full && (len(q.FPoints) > 0 || len(q.Points) == 0))
		if err != nil {
			return nil, err
		}
		out = append(out, back)
	}
	if len(out) > envelope.MaxTxOutputs {
		return nil, indexapi.ErrTooLarge
	}
	return out, nil
}

func (s btcBasketSession) basketChange(w *HostWallet, left []txcore.SemiEntry, full bool) (BTCBasketRecipient, error) {
	var z BTCBasketRecipient
	change := make([]txcore.TieredPublicAsset, 0, len(left))
	for _, a := range left {
		d, ok := s.state.Assets[a.Name.Ticker]
		if !ok {
			return z, ErrBTCAccountPreflight
		}
		change = append(change, txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Precision: d.Terms.Precision, Amount: a.Amount})
	}
	if full {
		invoice, err := w.AccountFRecipient(s.view.Context)
		if err != nil {
			return z, err
		}
		return BTCBasketRecipient{ToF: &invoice, Assets: change}, nil
	}
	invoice, err := w.BTCMInvoice(s.view.Context)
	if err != nil {
		return z, err
	}
	return BTCBasketRecipient{ToM: &invoice, Assets: change}, nil
}

// Use the signed native invoice only to construct the payment. External
// carriers need just the destination key and the standard M fields.
func (m NativeMInvoice) basketLock(s indexapi.AccountStatus) ([]byte, error) {
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: account.PlanNativeChain}
	lock, err := nativeLock(m.Address, 1)
	if err != nil || !s.Rules.NativeM || s.Rules.BasketKey == "" || accountbtc.CheckInvoice(x, lock, m.View, m.Signature) != nil {
		return nil, indexapi.ErrRequest
	}
	return lock, nil
}

func (m NativeMInvoice) basketOutput(s indexapi.AccountStatus, n, group uint32, assets []txcore.TieredPublicAsset) (txcore.TieredTransferOutput, *txcore.SemiOpening, error) {
	var z txcore.TieredTransferOutput
	lock, err := m.basketLock(s)
	if err != nil || len(assets) != 1 {
		return z, nil, indexapi.ErrRequest
	}
	payment, err := txcore.BTCSemiPayment(lock)
	if err != nil {
		return z, nil, err
	}
	open, err := nativeOpening(n, basketEntries(assets)...)
	if err != nil {
		return z, nil, err
	}
	return txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: account.PlanNativeChain, Group: group,
		PublicCondition: lock, PaymentCommitment: payment, EncryptionKey: m.View, EntryCount: 1}, &open, nil
}

func (s btcBasketSession) destination(i int, r BTCBasketRecipient) (*wire.TxOut, txcore.TieredTransferOutput, *txcore.SemiOpening, error) {
	var z txcore.TieredTransferOutput
	if m := r.ToNativeM; m != nil {
		out, open, err := m.basketOutput(s.status, uint32(i), 0, r.Assets)
		return nil, out, open, err
	}
	if m := r.ToETHM; m != nil {
		x := envelope.Context{Chain: accounteth.Chain, Universe: s.view.Context.Universe}
		domain, err := accounteth.HistoryDomain(s.status.Instance, s.heads.Genesis)
		if err != nil || accounteth.CheckInvoice(x, domain, m.Address, m.View, m.Signature) != nil {
			return nil, z, nil, ErrBTCAccountPreflight
		}
		lock, err := txcore.EncodeEthereumEOACondition(x.Chain, m.Address)
		if err != nil {
			return nil, z, nil, err
		}
		open, err := nativeOpening(uint32(i), basketEntries(r.Assets)...)
		if err != nil {
			return nil, z, nil, err
		}
		return nil, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: x.Chain,
			PublicCondition: lock, PaymentCommitment: txcore.EthereumSemiLocalPayment(m.Address),
			EncryptionKey: m.View, EntryCount: 1}, &open, nil
	}
	if r.ToETH != ([20]byte{}) || len(r.ToNative) != 0 {
		dest, lock := account.PlanNativeChain, r.ToNative
		if r.ToETH != ([20]byte{}) {
			dest = accounteth.Chain
			var err error
			lock, err = txcore.EncodeEthereumEOACondition(dest, r.ToETH)
			if err != nil {
				return nil, z, nil, err
			}
		}
		return nil, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: dest, PublicCondition: lock, PublicAssets: r.Assets}, nil, nil
	}
	addr := r.ToT
	if r.ToM != nil {
		addr = r.ToM.Address
	}
	host, err := btcAccountRecipient(addr, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, z, nil, err
	}
	if r.ToM == nil {
		return host, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: s.view.Context.Chain, PublicCondition: host.PkScript, PublicAssets: r.Assets}, nil, nil
	}
	m := r.ToM
	if err := accountbtc.CheckInvoice(s.view.Context, host.PkScript, m.View, m.Signature); err != nil {
		return nil, z, nil, ErrBTCAccountPreflight
	}
	bind, err := txcore.BTCSemiPayment(host.PkScript)
	if err != nil {
		return nil, z, nil, err
	}
	entries := basketEntries(r.Assets)
	open, err := nativeOpening(uint32(i), entries...)
	if err != nil {
		return nil, z, nil, err
	}
	return host, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: s.view.Context.Chain,
		PaymentCommitment: bind, EncryptionKey: m.View, EntryCount: len(entries)}, &open, nil
}

func (c *IndexClient) basketFunds(ctx context.Context, s btcBasketSession, q BTCBasketRequest) error {
	needed := map[string]bool{"gas": true}
	for _, u := range q.Debit {
		needed[u.Ticker] = true
	}
	for ticker := range needed {
		a, ok := s.state.Assets[ticker]
		if !ok {
			return ErrBTCAccountPreflight
		}
		var p indexapi.AccountPage
		if ticker == "gas" && q.payment != nil {
			p = *q.payment.gas
		} else {
			var err error
			p, err = c.AccountRead(ctx, indexapi.AccountBalancePath, indexapi.AccountQuery{HostQuery: s.status.HostQuery, Head: s.status.Head, Owner: s.owner, Ticker: ticker, Limit: 2})
			if err != nil {
				return err
			}
		}
		if len(p.Balances) != 1 || p.Next != "" || p.Balances[0].DeployID != a.TxID {
			return ErrBTCAccountPreflight
		}
		if ticker == "gas" && q.payment != nil {
			if err := matchPlanSupply(s.status, ticker, &a, q.payment.supply); err != nil {
				return err
			}
			b := p.Balances[0]
			totals := q.payment.supply.Bitcoin
			if b.Spendable.Cmp(totals.Spendable) > 0 || b.Immature.Cmp(totals.Immature) > 0 {
				return indexapi.ErrChanged
			}
		}
		s.state.Balances[account.Holding{Owner: s.owner, DeployID: a.TxID}] = p.Balances[0].Spendable
	}
	return nil
}

func (c *IndexClient) SignBTCBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q BTCBasketRequest) (*SignedBTCAccount, error) {
	return c.signBTCBasket(ctx, w, set, q, nil)
}

func (c *IndexClient) signBTCBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q BTCBasketRequest, team *basketTeam) (*SignedBTCAccount, error) {
	if !q.supportedModes() {
		return nil, indexapi.ErrUnsupported
	}
	return c.buildBTCBasket(ctx, w, set, q, team)
}

// Keep the wallet's mode policy at the entry point. The protocol builder
// also serves the regtest fixtures for other issuers of signed originals.
func (c *IndexClient) buildBTCBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q BTCBasketRequest, team *basketTeam) (*SignedBTCAccount, error) {
	points := slices.Concat(q.Points, q.FPoints)
	if q.DebitC != nil && q.Mint || q.DebitC == nil && !q.Mint && len(points)+len(q.Debit) == 0 || (len(q.Outputs) == 0) != (len(q.Destroy) > 0) || len(q.Outputs) > envelope.MaxTxOutputs ||
		len(q.Funding) == 0 && (len(q.Points) == 0 || len(q.Debit) > 0 || q.Mint) ||
		q.Budget.FeeSat <= 0 || q.Budget.MaxFeeSat < q.Budget.FeeSat || q.Budget.MaxFeeSat > btcutil.MaxSatoshi || q.Budget.MinChangeSat < 0 || q.GasFee == nil || q.GasFee.Sign() <= 0 || q.GasFee.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	burn := len(q.Destroy) > 0
	if burn && (team != nil || q.Mint || len(points) != 1 || len(q.Debit) != 0 || q.DebitC != nil) {
		return nil, indexapi.ErrRequest
	}
	var s btcBasketSession
	var err error
	if q.payment != nil {
		s, err = q.payment.session()
	} else {
		s, err = c.basketSession(ctx, w)
	}
	if err != nil {
		return nil, err
	}
	if burn {
		to, err := w.AccountFRecipient(s.view.Context)
		if err != nil {
			return nil, err
		}
		q.Outputs = []BTCBasketRecipient{{ToF: &to, Assets: q.Destroy}}
	}
	full := q.usesBasketProof()
	rules := s.status.Rules
	if err = rules.UseBaskets(set); err != nil {
		return nil, indexapi.ErrInstance
	}
	keys, err := btcMKeys(w, s.view.Context)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	if team != nil {
		if s.heads != team.heads {
			return nil, indexapi.ErrChanged
		}
		defer team.clear()
		if err := team.prepare(s, w, keys); err != nil {
			return nil, err
		}
	}
	if err = c.basketFunds(ctx, s, q); err != nil {
		return nil, err
	}
	if q.Mint {
		if len(points)+len(q.Debit) != 0 || len(q.Outputs) != 1 || (q.Outputs[0].ToM == nil) == (q.Outputs[0].ToF == nil) || len(q.Outputs[0].Assets) != 1 {
			return nil, indexapi.ErrRequest
		}
		u := q.Outputs[0].Assets[0]
		quote, err := c.BTCMintBatch(ctx, w.Address(), u.Ticker)
		if err != nil {
			return nil, err
		}
		if quote.Heads != s.heads || quote.Height != s.view.Height {
			return nil, indexapi.ErrChanged
		}
		if !validMintRow(quote.Asset, u, quote.Amount, full) || q.GasFee.Cmp(quote.Minimum) < 0 {
			return nil, ErrBTCAccountPreflight
		}
		s.state.Assets[u.Ticker] = quote.Asset
		q.Debit = q.Outputs[0].Assets
	}
	inputs := append([]BitcoinFeeInput(nil), q.Funding...)
	var f fullWitness
	defer f.clear()
	spends := make(map[wire.OutPoint]txcore.SemiOpening)
	defer clear(spends)
	for i, id := range points {
		if _, ok := spends[id]; ok {
			return nil, ErrBTCAccountPreflight
		}
		var coin account.BasketCoin
		if q.payment != nil {
			coin = q.payment.coins[i]
			if coin.Previous.ID != id {
				return nil, indexapi.ErrChanged
			}
		} else {
			coin, err = c.basketCoin(ctx, s.status, id)
			if err != nil {
				return nil, err
			}
		}
		session, holder := s, keys
		if team != nil {
			n, ok := team.byPoint[id]
			if !ok {
				return nil, indexapi.ErrRequest
			}
			session, holder = team.session(s, n)
		}
		if i >= len(q.Points) {
			row, err := f.spend(ctx, c, s.status, s.heads, s.view, holder, coin)
			if err != nil {
				return nil, err
			}
			spends[id] = row
			s.state.Coins[id] = coin
			continue
		}
		if coin.SpentBy != "" || coin.Owner != session.owner || coin.MatureAt > s.view.Height {
			return nil, ErrBTCAccountPreflight
		}
		opening, source, err := c.openBasket(ctx, session, holder, coin)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, source)
		spends[id] = opening
		s.state.Coins[id] = coin
	}
	if err = c.reconcileBaskets(ctx, s.status, s.heads, s.view.Context.Chain, points); err != nil {
		return nil, err
	}
	hold, err := c.holds.claim(s.view.Context.Chain, points)
	if err != nil {
		return nil, err
	}
	defer hold.discard()
	var fund btcFeeSet
	var plain []wire.OutPoint
	if team == nil {
		fund, err = readBTCFees(inputs, s.script)
		if err == nil {
			plain = fund.points[:len(q.Funding)]
		}
	} else {
		fund, plain, err = team.funding(inputs, q, s.script)
	}
	if err != nil {
		return nil, err
	}
	if d := q.DebitC; d != nil {
		if len(fund.outs) == 0 || !bytes.Equal(fund.outs[0].PkScript, s.script) {
			return nil, indexapi.ErrRequest
		}
		s.state.CDomain, err = indexapi.ParseID(s.status.Instance)
		if err != nil {
			return nil, err
		}
		s.state.Commitments = make(map[account.Holding][32]byte)
		err = c.fundBTCC(ctx, &f, rules, s, d, keys)
		if err != nil {
			return nil, err
		}
	}
	batches, err := btcAccountFeeBatches(s.status.HostQuery, BTCAccountRequest{Funding: inputs})
	if err != nil {
		return nil, err
	}
	maturity := uint64(chaincfg.RegressionNetParams.CoinbaseMaturity)
	if q.payment == nil {
		if err = c.checkPlainCoins(ctx, s.status, plain); err != nil {
			return nil, err
		}
		if err = c.checkBTCFunding(ctx, s.status.Head, batches, fund.points, maturity); err != nil {
			return nil, err
		}
	} else if !slices.Equal(plain, q.payment.plain) {
		return nil, indexapi.ErrChanged
	}
	if team != nil {
		q.Outputs, err = team.receipts(s, q, spends)
		if err != nil {
			return nil, err
		}
	}
	outputs, err := s.allocate(w, q, spends)
	if err != nil {
		return nil, err
	}
	if team != nil && len(outputs) != len(q.Outputs) {
		return nil, ErrBTCAccountPreflight
	}
	host := wire.NewMsgTx(2)
	for _, id := range fund.points {
		host.AddTxIn(wire.NewTxIn(&id, nil, nil))
	}
	t := txcore.TieredTransfer{Context: s.view.Context, Fee: new(big.Int).Set(q.GasFee), ExtraFee: new(big.Int)}
	shape := txcore.Shape{Operation: envelope.Transfer}
	var prev []txcore.SemiPrevious
	if len(q.Debit) > 0 {
		prev = append(prev, txcore.SemiPrevious{ID: fund.points[0], Context: t.Context, Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: t.Context.Chain, PublicAssets: q.Debit}})
		shape.Inputs = append(shape.Inputs, len(q.Debit))
	}
	for _, id := range points {
		prev = append(prev, s.state.Coins[id].Previous)
		shape.Inputs = append(shape.Inputs, len(spends[id].Assets))
	}
	for _, p := range prev {
		t.Inputs = append(t.Inputs, envelope.TxIn{PreviousOutPoint: p.ID, Sequence: ^uint32(0)})
	}
	change := fund.total - q.Budget.FeeSat
	var openings []txcore.SemiOpening
	var vouts []uint32
	var scripts [][]byte
	for i, r := range outputs {
		if inv := r.ToNativeC; inv != nil {
			lock, err := inv.basketLock(s.status)
			if err != nil {
				return nil, err
			}
			if err = f.credit(&t, account.PlanNativeChain, lock, inv.View, inv.Signature, r.Assets); err != nil {
				return nil, err
			}
			scripts = append(scripts, lock)
			vouts = append(vouts, uint32(i))
			continue
		}
		if inv := r.ToETHC; inv != nil {
			x := envelope.Context{Chain: accounteth.Chain, Universe: s.view.Context.Universe}
			domain, err := accounteth.HistoryDomain(s.status.Instance, s.heads.Genesis)
			if err != nil || accounteth.CheckInvoice(x, domain, inv.Address, inv.View, inv.Signature) != nil {
				return nil, ErrBTCAccountPreflight
			}
			lock, err := txcore.EncodeEthereumEOACondition(x.Chain, inv.Address)
			if err != nil {
				return nil, err
			}
			s.state.CDomain, err = indexapi.ParseID(s.status.Instance)
			if err != nil {
				return nil, err
			}
			if err = f.credit(&t, x.Chain, lock, inv.View, inv.Signature, r.Assets); err != nil {
				return nil, err
			}
			scripts = append(scripts, lock)
			vouts = append(vouts, uint32(i))
			continue
		}
		if inv := r.ToC; inv != nil {
			dest, err := btcAccountRecipient(inv.Address, &chaincfg.RegressionNetParams)
			if err != nil {
				return nil, err
			}
			script := dest.PkScript
			if err = accountbtc.CheckInvoice(t.Context, script, inv.View, inv.Signature); err != nil {
				return nil, ErrBTCAccountPreflight
			}
			if s.state.Commitments == nil {
				s.state.Commitments = make(map[account.Holding][32]byte)
			}
			name := r.Assets[0].Ticker
			h := account.Holding{Owner: hex.EncodeToString(script), DeployID: s.state.Assets[name].TxID}
			if _, known := s.state.Commitments[h]; !known {
				if _, err = c.btcCPoint(ctx, s, h.Owner, name); err != nil {
					return nil, err
				}
			}
			if err = f.credit(&t, t.Context.Chain, script, inv.View, inv.Signature, r.Assets); err != nil {
				return nil, err
			}
			vouts = append(vouts, uint32(i))
			scripts = append(scripts, script)
			continue
		}
		if r.ToF != nil || r.ToETHF != nil || r.ToNativeF != nil {
			to, target := r.ToF, t.Context.Chain
			if r.ToETHF != nil {
				to, target = r.ToETHF, accounteth.Chain
			} else if r.ToNativeF != nil {
				to, target = r.ToNativeF, account.PlanNativeChain
			}
			if err = f.receipt(&t, target, *to, basketEntries(r.Assets)); err != nil {
				return nil, err
			}
			vouts = append(vouts, uint32(i))
			scripts = append(scripts, nil)
			continue
		}
		actual, o, open, err := s.destination(i, r)
		if err != nil {
			return nil, err
		}
		if open != nil {
			// Mixed destinations also require one recovery per M output.
			o.Group = uint32(len(openings))
			openings = append(openings, *open)
		}
		if o.SpendChain != t.Context.Chain {
			vouts = append(vouts, 0)
			scripts = append(scripts, o.PublicCondition)
		} else {
			vouts = append(vouts, uint32(len(host.TxOut)))
			scripts = append(scripts, actual.PkScript)
			host.AddTxOut(actual)
			change -= actual.Value
		}
		t.Outputs = append(t.Outputs, o)
		shape.Outputs = append(shape.Outputs, len(r.Assets))
	}
	if team != nil {
		change, err = team.refund(host, fund, change)
		if err != nil {
			return nil, err
		}
	}
	if change < 0 || change > 0 && change < max(q.Budget.MinChangeSat, btcAccountDust) {
		return nil, indexapi.ErrRequest
	}
	if change > 0 {
		host.AddTxOut(wire.NewTxOut(change, s.script))
	}
	limit := min(s.status.MaxActionBytes, set.Budget().Bytes, indexapi.MaxSignedTransactionBytes)
	var body, raw []byte
	if full {
		body, raw, err = f.prove(set, s.view, t, prev, spends, openings, vouts, [32]byte{}, keys.SenderRecovery, q.Mint, burn)
		if err != nil {
			return nil, fmt.Errorf("BTC basket proof: %w", err)
		}
	} else {
		if len(openings) > 0 {
			body, err = txcore.EncodeSemiTransfer(s.view, t, shape, set.Budget(), keys.SenderRecovery, openings)
		} else {
			body, err = txcore.EncodeTieredTransfer(t, limit)
		}
		if err != nil {
			return nil, fmt.Errorf("basket encoding: %w", err)
		}
		raw, err = txcore.PackAccountBasket(body, vouts, q.Debit, limit)
		if err != nil {
			return nil, err
		}
		draft, err := txcore.ReadAccountBasket(raw, limit)
		if err != nil {
			return nil, err
		}
		if q.Mint {
			draft, err = draft.ForMint(outputs[0].ToM.Signature, limit)
			if err != nil {
				return nil, err
			}
		}
		raw, err = set.ProveAccountBasket(s.view, prev, draft, spends, keys.SenderRecovery)
		if err != nil {
			return nil, fmt.Errorf("basket proof: %w", err)
		}

	}
	move, err := txcore.ReadAccountBasket(raw, limit)
	if err != nil || move.Burn != burn || !bytes.Equal(move.BodyBytes, body) || !reflect.DeepEqual(move.Vouts, vouts) {
		return nil, indexapi.ErrChanged
	}
	if q.Mint {
		msg, err := accountbtc.BasketMintMessage(move, s.script, scripts[0], limit)
		if err != nil {
			return nil, err
		}
		sig, err := w.SignHostMessage(msg)
		if err != nil {
			return nil, err
		}
		raw, err = move.MintAuthorization(append(w.PublicKey(), sig...), limit)
		if err != nil {
			return nil, err
		}
		move, err = txcore.ReadAccountBasket(raw, limit)
		if err != nil {
			return nil, err
		}
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	if err != nil {
		return nil, err
	}
	host.AddTxOut(wire.NewTxOut(0, carrier))
	if btcSignedTBytes(host) > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	owners := make([]string, len(prev))
	for i := range owners {
		if prev[i].Output.Tier == txcore.TierTransparent {
			owners[i] = s.owner
		} else if !move.IsFInput(i) {
			owners[i] = s.state.Coins[prev[i].ID].Owner
		}
	}
	intent := account.Transaction{Context: t.Context, Height: s.view.Height, TxID: host.TxHash().String(), FeePayer: s.owner, Operation: envelope.Transfer, GasFee: t.Fee}
	if burn {
		intent.Operation = envelope.Burn
	}
	intent.Basket = &account.BasketTransfer{Move: move, Owners: owners, Scripts: scripts}
	for range move.CDebits {
		intent.Basket.COwners = append(intent.Basket.COwners, s.owner)
	}
	if move.UsesFull() {
		id, err := move.BTCBaseID(host, uint32(len(host.TxOut)-1), limit)
		if err != nil {
			return nil, err
		}
		intent.Basket.FullID = id.String()
	}
	if q.Mint {
		if err = intent.BindBasketMint(false); err != nil {
			return nil, err
		}
	}
	result, err := account.Evaluate(intent, s.state, rules)
	if err != nil {
		return nil, err
	}
	if !result.Accepted() {
		return nil, fmt.Errorf("%w: %s %v", ErrBTCAccountPreflight, result.FeeFailure, result.Outcomes)
	}
	if intent.HasExport() {
		if _, err = accountbtc.BasketExport(host, intent, rules.GasPrecision, limit); err != nil {
			return nil, err
		}
	}
	if q.payment != nil {
		// Current host availability and all three heads in one read, as
		// close as possible to the signature, after the proof was generated.
		err = checkFeeBatches(ctx, s.status.Head, batches, fund.points, maturity, q.payment.checkFees)
		if err == nil {
			err = q.payment.check(q.payment.plain, false)
		}
	} else {
		_, err = c.readPlanView(ctx, s.read, &s.heads)
	}
	if err != nil {
		return nil, err
	}
	var final *wire.MsgTx
	if team == nil {
		final, err = signBTCExact(ctx, w, host, fund)
	} else {
		final, err = team.sign(ctx, host, fund)
	}
	if err != nil {
		return nil, err
	}
	decoded, err := accountbtc.Resolve(final, fund.outs, t.Context, s.view.Height, limit)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(decoded, intent) || decoded.FeePayer != hex.EncodeToString(s.script) {
		return nil, indexapi.ErrChanged
	}
	if q.payment != nil {
		if err = q.payment.finalCheck(ctx); err != nil {
			return nil, err
		}
	} else if _, err = c.readPlanView(ctx, s.read, &s.heads); err != nil {
		return nil, err
	}
	signed, err := packBTCAccount(final, btcAccountDraft{tx: host, fund: fund, fee: q.Budget.FeeSat, change: change}, t.Context, s.status.Genesis)
	if err != nil {
		return nil, err
	}
	hold.finish(signed.HostTxID())
	signed.view = &s.status
	return signed, nil
}

func validMintRow(a account.Asset, u txcore.TieredPublicAsset, batch *big.Int, full bool) bool {
	tier := txcore.TierAssetHidden
	if full {
		tier = txcore.TierFullyHidden
	}
	return a.Terms.MintOutputTier() == tier && u.Ticker == a.Terms.Ticker && u.Ticker != "gas" &&
		u.Precision == a.Terms.Precision && u.Amount != nil && batch != nil && u.Amount.Cmp(batch) == 0
}

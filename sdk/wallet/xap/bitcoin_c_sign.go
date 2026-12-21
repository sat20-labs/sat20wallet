//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"reflect"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// Choose one recipient. A public endpoint discloses the amount on
// the source. An ETH invoice is checked against the target chain.
type BTCCRequest struct {
	// Burn requires FromC and a single amount, without any recipient.
	Burn    bool
	More    []BTCCPayment // additional payments in the same TRANSFER
	Funding []BitcoinFeeInput
	Budget  BitcoinFeeBudget
	GasFee  *big.Int
	Ticker  string
	Amount  *big.Int `json:"-"`
	Mint    bool
	FromC   bool
	// Input consumes a whole M or F basket. Its remainder stays on BTC.
	Input     *account.CInput
	ToT       string
	ToC       *BTCMInvoice
	ToM       *BTCMInvoice
	ToF       *PersonalRecipient
	ToETH     [20]byte
	ToETHC    *ETHMInvoice
	ToETHM    *ETHMInvoice
	ToETHF    *PersonalRecipient
	ToNative  []byte
	ToNativeC *NativeMInvoice
	ToNativeM *NativeMInvoice
	ToNativeF *PersonalRecipient
}

func (BTCCRequest) String() string   { return "<XAP C payment>" }
func (BTCCRequest) GoString() string { return "<XAP C payment>" }

func (q BTCCPayment) fullTarget() (*PersonalRecipient, uint32, error) {
	return cFullTarget(q.ToF, q.ToETHF, q.ToNativeF, accounteth.Chain, !q.FromC || q.remote() || q.ToM != nil || q.ToC != nil || q.ToT != "")
}

func (q BTCCPayment) remote() bool {
	return q.ToETH != ([20]byte{}) || len(q.ToNative) > 0 || q.ToETHC != nil || q.ToETHM != nil || q.ToNativeC != nil || q.ToNativeM != nil
}

// Only a local BTC payee consumes a host vout. A foreign lock belongs
// to the XAP item, even if its script matches a local address.
func (q BTCCPayment) setTarget(row *account.CTransfer) (*wire.TxOut, error) {
	if q.ToM != nil {
		if !q.FromC || q.ToC != nil {
			return nil, indexapi.ErrRequest
		}
		q.ToC, row.MOutput = q.ToM, true
	}
	if q.ToNativeM != nil {
		if !q.FromC || q.ToNativeC != nil {
			return nil, indexapi.ErrRequest
		}
		q.ToNativeC, row.MOutput = q.ToNativeM, true
	}
	if q.ToETHM != nil {
		if !q.FromC || q.ToETHC != nil {
			return nil, indexapi.ErrRequest
		}
		q.ToETHC, row.MOutput = q.ToETHM, true
	}
	if q.remote() && (q.ToC != nil || q.ToT != "" ||
		q.ToNativeC != nil && (q.ToETH != ([20]byte{}) || q.ToETHC != nil || len(q.ToNative) != 0) ||
		q.ToETHC != nil && (q.ToETH != ([20]byte{}) || len(q.ToNative) != 0) ||
		len(q.ToNative) > 0 && (q.ToETH != ([20]byte{}) || !txscript.IsPayToTaproot(q.ToNative))) {
		return nil, indexapi.ErrRequest
	}

	switch {
	case q.ToNativeC != nil:
		if err := q.ToNativeC.setCRecipient(row); err != nil {
			return nil, err
		}
	case q.ToETHC != nil:
		row.Destination, row.To = accounteth.Chain, hex.EncodeToString(q.ToETHC.Address[:])
		row.ToC, row.Recipient, row.Invoice = !row.MOutput, q.ToETHC.View, bytes.Clone(q.ToETHC.Signature)
	case q.ToETH != ([20]byte{}):
		row.Destination, row.To = accounteth.Chain, hex.EncodeToString(q.ToETH[:])
	case len(q.ToNative) > 0:
		row.Destination, row.To = account.PlanNativeChain, hex.EncodeToString(q.ToNative)
	default:
		if (q.ToC == nil) == (q.ToT == "") {
			return nil, indexapi.ErrRequest
		}
		address := q.ToT
		if q.ToC != nil {
			address = q.ToC.Address
			row.ToC, row.Recipient, row.Invoice = !row.MOutput, q.ToC.View, bytes.Clone(q.ToC.Signature)
		}
		dest, err := btcAccountRecipient(address, &chaincfg.RegressionNetParams)
		if err != nil {
			return nil, err
		}
		row.To = hex.EncodeToString(dest.PkScript)
		return dest, nil
	}
	return nil, nil
}

func (c *IndexClient) SignBTCC(ctx context.Context, w *HostWallet, p *txcore.CProver, q BTCCRequest) (*SignedBTCAccount, error) {
	return c.signBTCC(ctx, w, p, q, nil, nil)
}

// Owners selects wallets for M/F sources. Accounts, when present,
// selects wallets for all T/C rows. Each slice is in payment order.
// Only the selected nonzero Bitcoin vin is needed in an account row.
type BTCCJoint struct {
	Heads    accounteth.Heads
	Request  BTCCRequest
	Owners   []int
	Accounts []int
}

func (BTCCJoint) String() string   { return "<XAP C joint payment>" }
func (BTCCJoint) GoString() string { return "<XAP C joint payment>" }

// SignBTCCJoint uses the existing BTC carrier. The final wallet pays
// both fees. Other wallets must authorize a T/C row or a basket in
// this trusted SDK process. Plain inputs follow all physical M inputs.
func (c *IndexClient) SignBTCCJoint(ctx context.Context, wallets []*HostWallet, p *txcore.CProver, approvals []BTCCJoint) (*SignedBTCAccount, error) {
	if !sameApproval(wallets, approvals) {
		return nil, indexapi.ErrRequest
	}
	a := approvals[0]
	q := a.Request
	if q.Mint || len(q.More) >= envelope.MaxTxOutputs {
		return nil, indexapi.ErrRequest
	}
	inputs := []*account.CInput{q.Input}
	for _, item := range q.More {
		inputs = append(inputs, item.Input)
	}
	team, err := cPaymentTeam(wallets, a.Heads, inputs, a.Owners, a.Accounts, false)
	if err != nil {
		return nil, err
	}
	return c.signBTCC(ctx, wallets[len(wallets)-1], p, q, team, a.Accounts)
}

// Without explicit Accounts all T/C rows use vin zero.
func (q BTCCRequest) firstM() *account.CInput {
	if q.Input != nil && !q.Input.Full {
		return q.Input
	}
	for _, item := range q.More {
		if item.Input != nil && !item.Input.Full {
			return item.Input
		}
	}
	return nil
}

func (c *IndexClient) signBTCC(ctx context.Context, w *HostWallet, p *txcore.CProver, q BTCCRequest, team *basketTeam, accounts []int) (*SignedBTCAccount, error) {
	if !q.supportedModes() {
		return nil, indexapi.ErrUnsupported
	}
	return c.buildBTCC(ctx, w, p, q, team, accounts)
}

func (c *IndexClient) buildBTCC(ctx context.Context, w *HostWallet, p *txcore.CProver, q BTCCRequest, team *basketTeam, accounts []int) (*SignedBTCAccount, error) {
	first := BTCCPayment{FromC: q.FromC, ToF: q.ToF, ToETHF: q.ToETHF, ToNativeF: q.ToNativeF, ToT: q.ToT, ToC: q.ToC, ToETH: q.ToETH, ToETHC: q.ToETHC, ToETHM: q.ToETHM, ToNative: q.ToNative, ToNativeM: q.ToNativeM, ToNativeC: q.ToNativeC}
	foreign := first.remote()
	if foreign && q.Mint || len(q.More) >= envelope.MaxTxOutputs || len(q.More) > 0 && q.Mint {
		return nil, indexapi.ErrRequest
	}
	full, destination, err := first.fullTarget()
	if err != nil || full != nil && (q.Input != nil || q.Mint || q.ToM != nil) {
		return nil, indexapi.ErrRequest
	}
	q.ToF = full
	if q.Burn && (team != nil || q.Mint || !q.FromC || q.Input != nil || len(q.More) != 0 || foreign || q.ToF != nil || q.ToM != nil || q.ToC != nil || q.ToT != "") {
		return nil, indexapi.ErrRequest
	}
	if q.ToM != nil {
		if foreign || q.Mint || !q.FromC || q.ToC != nil || q.Input != nil {
			return nil, indexapi.ErrRequest
		}
		q.ToC, first.ToC = q.ToM, q.ToM // both local destinations authenticate the same invoice
	}
	if q.Input != nil && (q.Mint || q.FromC) {
		return nil, indexapi.ErrRequest
	}
	if p == nil || q.Mint && (q.FromC || q.ToC == nil || q.Ticker == "gas") || !q.Burn && !foreign && q.ToF == nil && (q.ToC != nil) == (q.ToT != "") || !q.FromC && q.ToC == nil && q.ToETHC == nil && q.ToNativeC == nil && (len(q.More) == 0 || q.Input != nil) ||
		q.Amount == nil || q.Amount.Sign() <= 0 || q.Amount.BitLen() > 128 || q.GasFee == nil || q.GasFee.Sign() <= 0 || q.GasFee.BitLen() > 128 ||
		len(q.Funding) == 0 && q.firstM() == nil || q.Budget.FeeSat <= 0 || q.Budget.MaxFeeSat < q.Budget.FeeSat || q.Budget.MaxFeeSat > btcutil.MaxSatoshi || q.Budget.MinChangeSat < 0 {
		return nil, indexapi.ErrRequest
	}
	s, err := c.btcCSession(ctx, w, p.CVerifier, q.Ticker, q.More...)
	if err != nil {
		return nil, err
	}
	rules := s.status.Rules
	if (q.ToNativeF != nil || q.ToNativeM != nil) && !rules.NativeM {
		return nil, indexapi.ErrUnsupported
	}
	if err = rules.UseC(p.CVerifier); err != nil {
		return nil, err
	}
	keys, err := btcMKeys(w, rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	payer, feeScript := s.owner, s.script
	if team != nil {
		if s.heads != team.heads {
			return nil, indexapi.ErrChanged
		}
		defer team.clear()
		if err := team.prepare(s, w, keys); err != nil {
			return nil, err
		}
		if firstM := q.firstM(); firstM != nil {
			n, ok := team.byPoint[firstM.Point]
			if !ok {
				return nil, indexapi.ErrRequest
			}
			s, keys = team.session(s, n)
		}
	}
	row := &account.CTransfer{From: s.owner, FromC: q.FromC, MOutput: q.ToM != nil, ToF: q.ToF != nil}
	var dest *wire.TxOut
	if q.ToF != nil {
		row.To, row.Destination = s.owner, destination
	} else if !q.Burn {
		dest, err = first.setTarget(row)
		if err != nil {
			return nil, err
		}
	}
	row.Input = q.Input
	t := account.Transaction{Context: rules.Bitcoin, Height: s.view.Height, Operation: envelope.Transfer, FeePayer: payer, GasFee: new(big.Int).Set(q.GasFee), Ticker: q.Ticker}
	t.Confidential = row
	if q.Burn {
		t.Operation = envelope.Burn
	}
	payees := []*wire.TxOut{dest}
	items := []cProofItem{{q.Amount, q.ToF}}
	for _, item := range q.More {
		full, chain, err := item.fullTarget()
		if err != nil {
			return nil, err
		}
		if (chain == account.PlanNativeChain || item.ToNativeM != nil) && !rules.NativeM {
			return nil, indexapi.ErrUnsupported
		}
		payment := account.CTransfer{FromC: item.FromC, Input: item.Input}
		var out *wire.TxOut
		if full != nil {
			payment.ToF, payment.Destination, payment.To = true, chain, s.owner
		} else {
			if out, err = item.setTarget(&payment); err != nil {
				return nil, err
			}
		}
		payees = append(payees, out)
		if err = addCItem(&t, payment, item.Ticker, item.Amount); err != nil {
			return nil, err
		}
		items = append(items, cProofItem{item.Amount, full})
	}
	// Reserve every selected reference together. All physical M inputs
	// lead the host transaction in the signed payment order.
	spends := make([]cSpend, len(items))
	var funding []BitcoinFeeInput
	var points, physical []envelope.OutPoint
	for i := range items {
		target := t.CPart(i).Confidential
		if target.Input == nil {
			continue
		}
		in := *target.Input
		coin, err := c.basketCoin(ctx, s.status, in.Point)
		if err != nil {
			return nil, err
		}
		spend := &spends[i]
		defer spend.clear()
		session, holder := s, keys
		if team != nil {
			n, ok := team.byPoint[in.Point]
			if !ok {
				return nil, indexapi.ErrRequest
			}
			session, holder = team.session(s, n)
			spend.holder = holder
			if !in.Full {
				target.From = session.owner
			}
		}
		if err = spend.selectCoin(ctx, c, s.status, s.heads, &s.state, &s.view, target, coin); err != nil {
			return nil, err
		}
		if in.Full {
			if err = spend.openFull(ctx, c, s.status, s.heads, s.view, holder); err != nil {
				return nil, err
			}
		} else {
			physical = append(physical, in.Point)
			session.view, session.state = s.view, s.state
			o, input, err := c.openBasket(ctx, session, holder, coin)
			if err != nil {
				return nil, err
			}
			spend.input = txcore.BasketSpend{Seed: o.Seed, Assets: o.Assets}
			funding = append(funding, input)
		}
		if err = spend.allocate(target, t.CPart(i).Ticker, items[i].amount); err != nil {
			return nil, err
		}
		points = append(points, in.Point)
	}
	if err = c.reconcileBaskets(ctx, s.status, s.heads, t.Context.Chain, points); err != nil {
		return nil, err
	}
	funding = append(funding, q.Funding...)
	var fund btcFeeSet
	if team == nil {
		fund, err = readBTCFees(funding, feeScript)
	} else {
		fund, _, err = team.orderedFunding(funding, physical, 0, feeScript, accounts)
	}
	if err != nil {
		return nil, err
	}
	// An already selected M vin can authorize GAS and host fees.
	// Do not add a plain Bitcoin input solely for that purpose.
	if len(fund.points) == 0 || !bytes.Equal(fund.outs[len(fund.outs)-1].PkScript, feeScript) {
		return nil, indexapi.ErrRequest
	}
	row.Funding = envelope.OutPointBytes(fund.points[0])
	if len(accounts) > 0 {
		if err := team.bindCAccounts(t, fund, spends, accounts); err != nil {
			return nil, err
		}
	}
	var targets []*wire.TxOut
	indices := make(map[string]uint32)
	if dest != nil {
		if !row.MOutput || row.Input != nil {
			indices[row.To] = 0
		}
		targets = append(targets, dest)
	}
	// Keep M returns separate from payees, including repeat invoices.
	for i := range items {
		part := t.CPart(i)
		target := part.Confidential
		target.Funding = row.Funding
		if target.Input != nil && target.MOutput {
			if part.CBTCIndex() != uint32(len(targets)) {
				return nil, indexapi.ErrChanged
			}
			lock, e := hex.DecodeString(target.From)
			if e != nil || !txscript.IsPayToTaproot(lock) {
				return nil, indexapi.ErrChanged
			}
			targets = append(targets, wire.NewTxOut(btcAccountDust, lock))
		}
	}
	for i, out := range payees {
		if i == 0 || out == nil {
			continue
		}
		target := &t.CMore[i-1].Transfer
		separate := target.MOutput && target.Input == nil
		index, seen := indices[target.To]
		if !seen || separate {
			index = uint32(len(targets))
			if !separate {
				indices[target.To] = index
			}
			targets = append(targets, out)
		}
		target.Output = index
	}
	host := wire.NewMsgTx(2)
	for _, id := range fund.points {
		host.AddTxIn(wire.NewTxIn(&id, nil, nil))
	}
	change := fund.total - q.Budget.FeeSat
	for _, out := range targets {
		host.AddTxOut(out)
		change -= out.Value
	}
	if team != nil {
		change, err = team.refund(host, fund, change)
		if err != nil {
			return nil, err
		}
	}
	if change < 0 || change > 0 && change < max(btcAccountDust, q.Budget.MinChangeSat) {
		return nil, ErrBTCAccountPreflight
	}
	if err = c.checkPlainCoins(ctx, s.status, fund.points[len(funding)-len(q.Funding):]); err != nil {
		return nil, err
	}
	batches, err := btcAccountFeeBatches(s.status.HostQuery, BTCAccountRequest{Funding: funding})
	if err != nil {
		return nil, err
	}
	if err = c.checkBTCFunding(ctx, s.status.Head, batches, fund.points, uint64(chaincfg.RegressionNetParams.CoinbaseMaturity)); err != nil {
		return nil, err
	}

	if !q.Burn && !q.Mint && q.Input == nil && !row.MOutput && !row.ToF && (!row.FromC || !row.ToC) {
		row.Public = new(big.Int).Set(q.Amount)
	}
	if q.Mint {
		quote, err := c.BTCMintBatch(ctx, w.Address(), q.Ticker)
		if err != nil {
			return nil, err
		}
		if quote.Heads != s.heads || quote.Height != t.Height || quote.Asset.TxID != s.state.Assets[q.Ticker].TxID {
			return nil, indexapi.ErrChanged
		}
		if quote.Asset.Terms.MintOutputTier() != xwire.TierAmountHidden || quote.Amount.Cmp(q.Amount) != 0 || q.GasFee.Cmp(quote.Minimum) < 0 {
			return nil, ErrBTCAccountPreflight
		}
		t.Operation, t.MintTo = envelope.Mint, row.To
	}
	minimum, err := t.CMinimum(rules.GasPrecision)
	if err != nil || t.GasFee.Cmp(minimum) < 0 {
		return nil, ErrBTCAccountPreflight
	}
	a := s.state.Assets[q.Ticker]
	if err := c.checkCAccounts(ctx, s, t); err != nil {
		return nil, err
	}
	hold, err := c.holds.claim(t.Context.Chain, points)
	if err != nil {
		return nil, err
	}
	defer hold.discard()
	if len(t.CMore) > 0 {
		for i := 0; i <= len(t.CMore); i++ {
			part := t.CPart(i)
			if target := part.Confidential; target.Destination == 0 && target.ToC {
				if _, err = c.btcCPoint(ctx, s, target.To, part.Ticker); err != nil {
					return nil, err
				}
			}
		}
		err = proveCList(ctx, t, s.state, rules.ETHGenesis, p, keys, items, spends, func(owner, name string) (cReplay, error) {
			if owner == s.owner {
				return c.btcCOpening(ctx, s, p.CVerifier, keys, name, indexapi.MaxItems)
			}
			if team != nil {
				for n, script := range team.scripts {
					if hex.EncodeToString(script) == owner {
						session, holder := team.session(s, n)
						return c.btcCOpening(ctx, session, p.CVerifier, holder, name, indexapi.MaxItems)
					}
				}
			}
			return cReplay{}, indexapi.ErrRequest
		})
		if err != nil {
			return nil, err
		}
	} else {
		opening, before := txcore.EmptyC(), encryption.EmptyCommitment()
		if row.FromC {
			replay, err := c.btcCOpening(ctx, s, p.CVerifier, keys, q.Ticker, indexapi.MaxItems)
			if err != nil {
				return nil, err
			}
			if err := replay.mature(t.Height); err != nil {
				return nil, err
			}
			opening, before = replay.opening, replay.point
			s.state.Commitments[account.Holding{Owner: s.owner, DeployID: a.TxID}] = before
			if opening.Amount.Cmp(q.Amount) < 0 {
				return nil, ErrBTCAccountPreflight
			}
		}
		if !foreign && !q.Mint && row.ToC && (!row.FromC || row.To != row.From) {
			if _, err = c.btcCPoint(ctx, s, row.To, q.Ticker); err != nil {
				return nil, err
			}
		}
		spend := &spends[0]
		st, err := t.CStatement(s.state.CDomain, rules.ETHGenesis, a, before, spend.coin)
		if err != nil {
			return nil, err
		}
		row.Receipt, err = spend.prove(p, st, opening, q.Amount, keys, q.ToF)
		if err != nil {
			return nil, err
		}
	}
	if change > 0 {
		host.AddTxOut(wire.NewTxOut(change, feeScript))
	}
	limit := min(s.status.MaxActionBytes, indexapi.MaxSignedTransactionBytes)
	if q.Mint {
		msg, err := t.CMintMessage()
		if err != nil {
			return nil, err
		}
		sig, err := w.SignHostMessage(msg)
		if err != nil {
			return nil, err
		}
		row.Grant = append(w.PublicKey(), sig...)
	}
	raw, err := accountbtc.PackC(host, t, limit)
	if err != nil {
		return nil, err
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	if err != nil {
		return nil, err
	}
	host.AddTxOut(wire.NewTxOut(0, carrier))
	if btcSignedTBytes(host) > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	t.TxID = host.TxHash().String()
	effect, err := account.Evaluate(t, s.state, rules)
	if err != nil {
		return nil, err
	}
	if !effect.Accepted() {
		return nil, fmt.Errorf("%w: %s %v", ErrBTCAccountPreflight, effect.FeeFailure, effect.Outcomes)
	}
	// Proof generation can take longer than a block. Recheck the live
	// snapshot before signing, even when the inputs came from a balance.
	if c.usingBalance() {
		err = c.RefreshPayment(ctx)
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
	fact, err := accountbtc.Resolve(final, fund.outs, rules.Bitcoin, t.Height, limit)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(fact, t) {
		return nil, indexapi.ErrChanged
	}
	if _, err = c.readPlanView(ctx, s.read, &s.heads); err != nil {
		return nil, err
	}
	signed, err := packBTCAccount(final, btcAccountDraft{tx: host, fund: fund, fee: q.Budget.FeeSat, change: change}, t.Context, s.status.Genesis)
	if err != nil {
		return nil, err
	}
	signed.view = &s.status
	hold.finish(signed.HostTxID())
	return signed, nil
}

// Select each account's first real vin, even when it already carries M.
// The corresponding keys are borrowed only until this signing call ends.
func (team *basketTeam) bindCAccounts(t account.Transaction, fund btcFeeSet, spends []cSpend, accounts []int) error {
	first := make(map[string]uint32)
	for i, out := range fund.outs {
		owner := hex.EncodeToString(out.PkScript)
		if _, ok := first[owner]; !ok {
			first[owner] = uint32(i)
		}
	}
	next := 0
	for i := range spends {
		row := t.CPart(i).Confidential
		if row.Input != nil {
			if row.Input.Full {
				row.From = hex.EncodeToString(fund.outs[0].PkScript)
			}
			continue
		}
		if next >= len(accounts) {
			return indexapi.ErrRequest
		}
		wallet := accounts[next]
		next++
		owner := hex.EncodeToString(team.scripts[wallet])
		vin, ok := first[owner]
		if !ok {
			return indexapi.ErrRequest
		}
		row.AccountVin, row.From = vin, owner
		if row.ToF {
			row.To = owner
		}
		spends[i].holder = team.keys[wallet]
	}
	if next != len(accounts) {
		return indexapi.ErrRequest
	}
	return nil
}

// Read every T payer in the same view. Reserve the aggregate public
// debits before proving. The final ledger evaluation repeats the check
// together with all private movements, fees and exports.
func (c *IndexClient) checkCAccounts(ctx context.Context, s btcBasketSession, t account.Transaction) error {
	due := map[account.Holding]*big.Int{{Owner: t.FeePayer, DeployID: s.status.Rules.GasTxID}: new(big.Int).Set(t.GasFee)}
	requests := map[string]BTCBasketRequest{t.FeePayer: {}}
	for i := 0; t.Operation == envelope.Transfer && i <= len(t.CMore); i++ {
		part := t.CPart(i)
		row := part.Confidential
		if row.FromC || row.Input != nil {
			continue
		}
		asset, ok := s.state.Assets[part.Ticker]
		if !ok || row.Public == nil || row.Public.Sign() <= 0 {
			return indexapi.ErrRequest
		}
		h := account.Holding{Owner: row.From, DeployID: asset.TxID}
		if due[h] == nil {
			due[h] = new(big.Int)
			q := requests[h.Owner]
			q.Debit = append(q.Debit, txcore.TieredPublicAsset{Ticker: part.Ticker})
			requests[h.Owner] = q
		}
		due[h].Add(due[h], row.Public)
	}
	for owner, q := range requests {
		s.owner = owner
		if err := c.basketFunds(ctx, s, q); err != nil {
			return err
		}
	}
	for h, q := range due {
		if b := s.state.Balances[h]; b == nil || b.Cmp(q) < 0 {
			return ErrBTCAccountPreflight
		}
	}
	return nil
}

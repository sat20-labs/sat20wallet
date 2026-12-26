//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/xaplib/wire"
)

// All fields are local. For ToT the recipient supplies only the ETH address.
type ETHMRequest struct {
	Mode           account.MMode
	Ticker         string
	DeployID       string
	Amount, GasFee *big.Int
	Recipient      ETHMInvoice
	Source         *ETHMAccount `json:"-"`
	// JointM replaces the single asset, Amount and Recipient with
	// an ordered list of receipts. Never send the openings.
	Receipts []ETHMReceipt `json:"-"`
}

// Only the prepared, locally evaluated calldata can reach the account
// signer. A draft carries no secret, private asset opening or prover.
type ETHMDraft struct {
	intent    account.MIntent
	quote     ETHAccountQuote
	owner, to [20]byte
	data      []byte
	query     indexapi.PlanViewRequest
}

func (d *ETHMDraft) Quote() ETHAccountQuote { return d.quote }

var ErrETHMPreflight = errors.New("Ethereum M operation or T GAS payment rejected")

func (c *IndexClient) PrepareETHM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r ETHMRequest) (*ETHMDraft, error) {
	return c.prepareETHM(ctx, w, sys, r, nil, nil)
}

// PrepareETHMExport binds a real BTC invoice to the hidden payment.
// The host transaction is an EIP-1559 transfer to the sender, as for T.
func (c *IndexClient) PrepareETHMExport(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r ETHMRequest, invoice BTCMInvoice) (*ETHMDraft, error) {
	if r.Mode != account.SendM || r.Recipient.Address != ([20]byte{}) || r.Recipient.View != ([32]byte{}) || len(r.Recipient.Signature) != 0 {
		return nil, indexapi.ErrRequest
	}
	return c.prepareETHM(ctx, w, sys, r, &invoice, nil)
}

func (c *IndexClient) prepareETHM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r ETHMRequest, btc *BTCMInvoice, native *NativeMInvoice) (*ETHMDraft, error) {
	if ctx == nil || w == nil || sys == nil || sys.PlanSystem() == nil || !validAccountAmount(r.GasFee) ||
		r.Mode.CreditOnly() != (r.Source == nil) {
		return nil, indexapi.ErrRequest
	}
	r.GasFee = new(big.Int).Set(r.GasFee)
	key := mSelection(r.Ticker, r.DeployID)
	joint := r.Mode == account.JointM
	if !joint && key == "" {
		return nil, indexapi.ErrRequest
	}
	if joint {
		if btc != nil || native != nil {
			return nil, indexapi.ErrRequest
		}
		if err := r.copyJoint(); err != nil {
			return nil, err
		}
		r.Recipient = r.Receipts[0].Recipient
	} else {
		if len(r.Receipts) != 0 || r.Mode < account.ToM || r.Mode > account.ToT && !r.Mode.IsMint() ||
			!validAccountAmount(r.Amount) || r.Amount.Sign() == 0 ||
			btc == nil && native == nil && r.Recipient.Address == ([20]byte{}) {
			return nil, indexapi.ErrRequest
		}
		r.Amount = new(big.Int).Set(r.Amount)
	}
	invoice := r.Recipient
	invoice.Signature = bytes.Clone(invoice.Signature)
	addr, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	from := common.HexToAddress(addr)
	if native != nil {
		invoice = ETHMInvoice{Address: from, View: native.View, Signature: bytes.Clone(native.Signature)}
	} else if btc != nil {
		invoice = ETHMInvoice{Address: from, View: btc.View, Signature: bytes.Clone(btc.Signature)}
	} else if joint && r.Receipts[0].Bitcoin != nil {
		invoice.Address = from
	}
	a := r.Source
	if a == nil {
		a, err = c.RestoreETHM(ctx, w, sys)
		if err != nil {
			return nil, err
		}
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	q.Owner, q.To = hex.EncodeToString(from[:]), hex.EncodeToString(invoice.Address[:])
	if a.local.instance != s.Instance || a.local.owner != q.Owner || a.local.sys != sys.PlanSystem() ||
		sys.Profile() != s.Rules.MProfile {
		return nil, indexapi.ErrInstance
	}
	domain, err := accounteth.HistoryDomain(s.Instance, a.heads.Genesis)
	if err != nil {
		return nil, indexapi.ErrInstance
	}
	k, err := btcMKeys(w, s.Rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	sender, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, k.ViewSecret)
	if err != nil {
		return nil, err
	}
	target := q.To
	if native != nil {
		target, err = c.nativeDestination(s, *native)
		if err != nil {
			return nil, err
		}
	} else if btc != nil {
		out, err := btcAccountRecipient(btc.Address, envelope.PlanBTCParams())
		if err != nil {
			return nil, err
		}
		if err := accountbtc.CheckInvoice(s.Rules.Bitcoin, out.PkScript, invoice.View, invoice.Signature); err != nil {
			return nil, err
		}
		if s.Rules.ETHGenesis != a.heads.Genesis {
			return nil, indexapi.ErrInstance
		}
		if err := c.checkBTCLock(ctx, s, out.PkScript, invoice.View); err != nil {
			return nil, err
		}
		target = account.BTCRoute(out.PkScript)
	} else if r.Mode == account.ToT {
		if invoice.View != ([32]byte{}) || len(invoice.Signature) != 0 {
			return nil, indexapi.ErrRequest
		}
		invoice.View = sender
	} else if !joint {
		if err := accounteth.CheckInvoice(x, domain, invoice.Address, invoice.View, invoice.Signature); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: q.ReplayEpoch}
	q.FeeFacts = true
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return nil, err
	}
	if p.Heads != a.heads {
		if r.Mode.CreditOnly() || a.heads.Genesis != p.Heads.Genesis || a.ProofRef() == "" {
			return nil, indexapi.ErrChanged
		}
		a, err = c.replayETHM(ctx, s, base, from, k, sys, ethMRead{target: btcPlanTarget{ref: a.ProofRef()}, recheck: true})
		if err != nil {
			return nil, err
		}
		if a.heads != p.Heads {
			return nil, indexapi.ErrChanged
		}
	}
	if b := a.bindings[target]; !joint && r.Mode != account.ToT && b.Ref != "" && b.View != invoice.View {
		return nil, ErrETHMPreflight
	}
	nonce, err := indexapi.DecimalUint(p.HostFees.Nonce)
	if err != nil {
		return nil, err
	}
	pre := &account.MView{Verifier: sys, Source: a.local.state, Target: a.bindings[target]}
	view := account.StateView{Private: pre, Assets: make(map[string]account.Asset), Balances: make(map[account.Holding]*big.Int)}
	// The only public holding needed for a private spend is fee GAS.
	// A ToM can additionally read its already disclosed T principal.
	names := []string{"gas"}
	var pos int
	var batch txcore.TieredPublicAsset
	if joint {
		if err := c.checkETHJoint(ctx, a, r, q, x, domain, sender, s); err != nil {
			return nil, err
		}
	} else if r.Mode.CreditOnly() {
		pre.Registry = a.local.registry
		pos = mAssetPosition(pre.Registry, key)
		if pos < 0 {
			return nil, indexapi.ErrNotFound
		}
		ticker := pre.Registry[pos].Terms.Ticker
		if r.Mode.IsMint() {
			mint, err := c.ETHMintBatch(ctx, ticker)
			if err != nil {
				return nil, err
			}
			if mint.Heads != a.heads || mint.Asset.TxID != pre.Registry[pos].TxID {
				return nil, indexapi.ErrChanged
			}
			if mint.Asset.Terms.MintOutputTier() != wire.TierAssetHidden || mint.Amount.Cmp(r.Amount) != 0 || mint.Minimum.Cmp(r.GasFee) > 0 {
				return nil, ErrETHMPreflight
			}
			view.Assets[ticker] = mint.Asset
			pre.Registry, pos = []account.Asset{mint.Asset}, 0
			batch = txcore.TieredPublicAsset{Ticker: ticker, Precision: mint.Asset.Terms.Precision, Amount: mint.Amount}
		} else if ticker != "gas" {
			names = append(names, ticker)
		}
	} else {
		// Recovery already indexed the authenticated receipts by ticker.
		// Only M to T needs to disclose that single registration.
		b := a.local.scan.holding(key)
		if b == nil {
			return nil, indexapi.ErrNotFound
		}
		if a.local.state.View != sender || a.local.state.Ref == "" {
			return nil, ErrETHMPreflight
		}
		left, err := a.Spendable(key)
		if err != nil {
			return nil, err
		}
		if left.Cmp(r.Amount) < 0 {
			if b.balance().Cmp(r.Amount) >= 0 {
				return nil, indexapi.ErrNotReady
			}
			return nil, ErrETHMPreflight
		}
		if r.Mode == account.ToT {
			pre.Registry = []account.Asset{b.asset}
		}
	}
	for _, t := range names {
		read := q
		read.FeeFacts = false
		row, err := c.ethBalanceRow(ctx, s, read, t, &a.heads)
		if err != nil {
			return nil, err
		}
		view.Assets[t] = *row.Asset
		holding := account.Holding{Owner: q.Owner, DeployID: row.Asset.TxID}
		bal := new(big.Int).Add(row.Spendable, row.Due)
		view.Balances[holding] = bal
		due := new(big.Int)
		if t == "gas" {
			due.Set(r.GasFee)
		}
		if r.Mode == account.ToM && row.Asset.TxID == pre.Registry[pos].TxID {
			due.Add(due, r.Amount)
		}
		if bal.Cmp(due) < 0 {
			return nil, ErrETHMPreflight
		}
	}
	st := account.MStatement{Context: x, FeePayer: q.Owner, Fee: r.GasFee,
		Intent: account.MIntent{From: q.Owner, To: target, Mode: r.Mode, Sender: sender, Recipient: invoice.View,
			Funding: accounteth.Binding(x, domain, from, nonce)}}
	var intent account.MIntent
	if joint {
		intent, pre.Verifier, err = a.proveETHJoint(ctx, sys, k, r)
		if err != nil {
			return nil, err
		}
		pre.Bindings = a.jointBindings(intent)
	} else if r.Mode.CreditOnly() {
		st.Intent.Count, st.Intent.Index, st.Intent.Amount = uint64(len(pre.Registry)), uint32(pos), r.Amount
		book, err := m.NewSnapshotBook(s.Rules.Bitcoin, pre.Registry)
		if err != nil {
			return nil, err
		}
		intent, err = sys.ProveM(st, book, m.Opening{}, k.ViewSecret, pos, r.Amount)
		if err != nil {
			return nil, err
		}
	} else {
		if err := a.local.PrepareIncome(ctx, r.Mode, key); err != nil {
			return nil, err
		}
		intent, pre.Verifier, err = a.local.proveBTCM(ctx, sys, k, st, BTCMRequest{Mode: r.Mode, Ticker: r.Ticker, DeployID: r.DeployID, Amount: r.Amount})
		if err != nil {
			return nil, err
		}
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return nil, err
	}
	if heads != a.heads {
		return nil, indexapi.ErrChanged
	}
	intent.UsePrior(pre.Target)
	var data []byte
	if joint {
		for n, row := range intent.LocalRows()[1] {
			st := pre.Bindings[row.Owner]
			intent.Joint.Recipients[n].Prior = st.Ref != "" && st.View == row.View
		}
		var auth []byte
		for n, row := range r.Receipts {
			if intent.Joint.Recipients[n].Prior || intent.Joint.SameInvoice(n) {
				continue
			}
			if b := row.Bitcoin; b != nil {
				auth = append(auth, byte(len(b.Signature)))
				auth = append(auth, b.Signature...)
			} else {
				auth = append(auth, row.Recipient.Signature...)
			}
		}
		data, err = accounteth.EncodeJoint(x, r.GasFee, intent, auth, s.MaxActionBytes)
		if err != nil {
			return nil, err
		}
	} else if r.Mode.IsMint() {
		signer, ok := w.backend.(ethMintSigner)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		g := accounteth.MintGrant{Context: x, Domain: domain, From: from, To: invoice.Address, Nonce: nonce,
			Fee: r.GasFee, Batch: batch, Intent: intent, Invoice: invoice.Signature}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sig, err := signer.SignETHMintGrant(g, s.MaxActionBytes)
		if err != nil {
			return nil, err
		}
		data, err = g.Encode(sig, s.MaxActionBytes)
		if err != nil {
			return nil, err
		}
	} else {
		auth := invoice.Signature
		if intent.Prior {
			auth = nil
		}
		data, err = accounteth.EncodeM(x, r.GasFee, intent, auth, s.MaxActionBytes)
		if err != nil {
			return nil, err
		}
	}
	tx, err := accounteth.ResolveHost(x, domain, data, from, invoice.Address, nonce, sha256.Sum256(data), heads.Ethereum.Height+1, s.MaxActionBytes)
	if err != nil || !tx.MatchIntent(&intent) {
		return nil, indexapi.ErrChanged
	}
	pre.ExportOK = s.ValidMExport(intent)
	result, err := account.EvaluateETH(tx, view, s.Rules, h)
	if err != nil {
		return nil, err
	}
	if !result.Accepted() || result.Private == nil || result.Fee.Cmp(r.GasFee) != 0 {
		return nil, ErrETHMPreflight
	}
	quote, err := quoteETHBytes(s, p, from, invoice.Address, data)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &ETHMDraft{intent: intent, quote: quote, owner: from, to: invoice.Address, data: data, query: q}, nil
}

// A different tip does not by itself invalidate a prepared debit.
// Verify the existing bytes against the original root and the current
// marker set, viewing bindings, ordinary accounts and public GAS balance.
func (d *ETHMDraft) recheck(ctx context.Context, w *HostWallet, c *IndexClient, sys *m.SnapshotSystem,
	s indexapi.AccountStatus, q indexapi.PlanViewRequest, heads accounteth.Heads, nonce uint64) error {
	x := envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	domain, err := accounteth.HistoryDomain(s.Instance, heads.Genesis)
	if err != nil {
		return indexapi.ErrInstance
	}
	tx, err := accounteth.ResolveHost(x, domain, d.data, d.owner, d.to, nonce, sha256.Sum256(d.data), heads.Ethereum.Height+1, s.MaxActionBytes)
	if err != nil || tx.Private == nil || tx.Private.Mode.CreditOnly() || !tx.MatchIntent(&d.intent) {
		return indexapi.ErrChanged
	}
	i := tx.Private
	ids, err := m.SpendMarkers(*i)
	if err != nil || len(ids) == 0 {
		return indexapi.ErrChanged
	}
	k, err := btcMKeys(w, s.Rules.Bitcoin)
	if err != nil {
		return err
	}
	defer k.Clear()
	a, err := c.replayETHM(ctx, s, q, d.owner, k, sys, ethMRead{target: btcPlanTarget{ref: i.Ref}, recheck: true, markers: ids})
	if err != nil {
		return err
	}
	if a.heads != heads {
		return indexapi.ErrChanged
	}
	verifier, err := sys.PlanSpendVerifier(a.local.scan.view, ids[0])
	if err != nil {
		return err
	}
	pre := &account.MView{Verifier: verifier, Source: a.local.state, Target: a.bindings[i.To], ExportOK: s.ValidMExport(*i)}
	if i.Mode == account.ToT {
		if uint64(i.Index) >= uint64(len(a.local.registry)) {
			return indexapi.ErrChanged
		}
		pre.Registry = []account.Asset{a.local.registry[i.Index]}
	}
	q.Owner, q.To = tx.FeePayer, hex.EncodeToString(d.to[:])
	if i.Joint != nil {
		pre.Verifier = verifier.PinJoint(ids)
		pre.Bindings = a.jointBindings(*i)
		if err := c.checkETHRecipients(ctx, q, heads, tx); err != nil {
			return err
		}
	}
	if _, rows := i.MExports(); len(rows) > 0 {
		for _, delivery := range rows {
			if script, ok := delivery.BTCRoute(); ok {
				if err := c.checkBTCLock(ctx, s, script, delivery.View); err != nil {
					return err
				}
			}
		}
	}
	row, err := c.ethBalanceRow(ctx, s, q, "gas", &heads)
	if err != nil {
		return err
	}
	key := account.Holding{Owner: tx.FeePayer, DeployID: row.Asset.TxID}
	view := account.StateView{Private: pre, Assets: map[string]account.Asset{"gas": *row.Asset},
		Balances: map[account.Holding]*big.Int{key: new(big.Int).Add(row.Spendable, row.Due)}}
	h, now, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return err
	}
	if now != heads {
		return indexapi.ErrChanged
	}
	result, err := account.EvaluateETH(tx, view, s.Rules, h)
	if err != nil {
		return err
	}
	if !result.Accepted() || result.Private == nil {
		return ErrETHMPreflight
	}
	return nil
}

func (w *HostWallet) SignETHM(ctx context.Context, c *IndexClient, network EthereumNetwork, sys *m.SnapshotSystem, d *ETHMDraft, budget EthereumFeeBudget) (*SignedEthereumCarrier, error) {
	if ctx == nil || c == nil || d == nil || len(d.data) == 0 || network.ChainID == nil ||
		network.ChainID.Cmp(big.NewInt(envelope.PlanETHID)) != 0 || network.Genesis != d.quote.Genesis {
		return nil, indexapi.ErrInstance
	}
	from, err := w.EthereumAddress()
	if err != nil || common.HexToAddress(from) != d.owner {
		return nil, indexapi.ErrInstance
	}
	nonce, err := indexapi.DecimalUint(d.quote.Nonce)
	if err != nil || nonce != budget.Nonce {
		return nil, indexapi.ErrChanged
	}
	gas, err := indexapi.DecimalUint(d.quote.EstimatedGas)
	if err != nil || gas > budget.GasLimit {
		return nil, indexapi.ErrRequest
	}
	fees, maxFee, err := ethereumCarrierFeeTemplate(network.ChainID, budget)
	if err != nil {
		return nil, err
	}
	s, base, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	if base.HostQuery != d.query.HostQuery || sys == nil || sys.Profile() != s.Rules.MProfile {
		return nil, indexapi.ErrInstance
	}
	q := base
	q.Owner, q.To, q.FeeFacts = d.query.Owner, d.query.To, true
	var pinned *accounteth.Heads
	check := func() error {
		p, err := c.accountPlanView(ctx, s, q, pinned)
		if err != nil {
			return err
		}
		if p.Heads.Genesis != d.quote.Genesis {
			return indexapi.ErrInstance
		}
		f := p.HostFees
		bal, ok := new(big.Int).SetString(f.BalanceWei, 10)
		if !ok || f.ChainID != big.NewInt(envelope.PlanETHID).String() || f.From != d.quote.From || f.Nonce != d.quote.Nonce || bal.Cmp(maxFee) < 0 {
			return indexapi.ErrChanged
		}
		if pinned == nil {
			if p.Heads != d.quote.Heads {
				if err := d.recheck(ctx, w, c, sys, s, base, p.Heads, nonce); err != nil {
					return err
				}
			}
			pinned = &p.Heads
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return nil, err
	}
	signed, err := w.SignEthereumIntent(ctx, ethereumCarrierTo(fees, d.to, d.data), maxFee)
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	return signed, nil
}

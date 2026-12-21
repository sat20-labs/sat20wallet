//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// The invoice authenticates the recipient key for this script. The
// Bitcoin transaction itself selects the exact output under that script.
type BTCBasketDestination struct {
	Point   envelope.OutPoint
	Invoice BTCMInvoice
}

// One independently registrable receipt. A second asset belongs in a
// second signed slot, even for an identical target and payment script.
type ETHBasketExport struct {
	Target    uint32
	PkScript  []byte
	Asset     txcore.TieredPublicAsset
	ToBTCC    *BTCMInvoice
	ToBTCM    *BTCBasketDestination
	ToBTCF    *PersonalRecipient
	ToNativeC *NativeMInvoice
	ToNativeM *NativeMInvoice
	ToNativeF *PersonalRecipient
}

// ETHBasketRecipient assigns a local payment to a T, C, M or F payee.
type ETHBasketRecipient struct {
	ToT    [20]byte
	ToC    *ETHMInvoice
	ToM    *ETHMInvoice
	ToF    *PersonalRecipient
	Assets []txcore.TieredPublicAsset
}

func (r ETHBasketRecipient) valid() bool {
	if len(r.Assets) == 0 {
		return false
	}
	if r.ToC != nil {
		return len(r.Assets) == 1 && r.ToT == ([20]byte{}) && r.ToM == nil && r.ToF == nil
	}
	if r.ToT != ([20]byte{}) {
		return r.ToM == nil && r.ToF == nil
	}
	return (r.ToM == nil) != (r.ToF == nil)
}

// A local T/C/M at ordinal zero uses the host to. ExportSlots may
// interleave exports with local payments, before any private change.
type ETHBasketRequest struct {
	// Destroy has no recipient. Only the same-tier remainder is spendable.
	Destroy []txcore.TieredPublicAsset `json:"-"`
	// Mint selects one full public batch without spending T principal.
	Mint          bool
	FPoints       []envelope.OutPoint // F inputs follow all M Points.
	ToF           *PersonalRecipient
	Points        []envelope.OutPoint
	Debit, Assets []txcore.TieredPublicAsset
	DebitC        *BasketCFunds `json:"-"`
	GasFee        *big.Int
	ToC           *ETHMInvoice
	ToM           *ETHMInvoice
	ToT           [20]byte
	Additional    []ETHBasketRecipient
	Exports       []ETHBasketExport
	ExportSlots   []uint32 // Optional zero-based ordinals, one per export.
}

// No seeds, openings or private asset list survive preparation.
type ETHBasketDraft struct {
	quote    ETHAccountQuote
	from, to [20]byte
	data     []byte
	query    indexapi.PlanViewRequest
	hold     *basketHold
}

// Cancel abandons an unsigned draft. A signing or signed draft cannot be cancelled.
func (d *ETHBasketDraft) Cancel() bool {
	return d != nil && d.hold != nil && d.hold.discard()
}

func (d *ETHBasketDraft) Quote() ETHAccountQuote { return d.quote }

func (c *IndexClient) checkBTCInvoicePoint(ctx context.Context, s ethBasketSession, m BTCBasketDestination) error {
	recipient, err := btcAccountRecipient(m.Invoice.Address, &chaincfg.RegressionNetParams)
	if err != nil || accountbtc.CheckInvoice(s.status.Rules.Bitcoin, recipient.PkScript, m.Invoice.View, m.Invoice.Signature) != nil {
		return indexapi.ErrRequest
	}
	return c.checkBTCTarget(ctx, s.status, s.heads, m.Point, m.Invoice.Address)
}

func (c *IndexClient) ethBasketFunds(ctx context.Context, s ethBasketSession, tx account.Transaction) error {
	names := []string{"gas"}
	if !tx.Basket.Move.Mint {
		for _, u := range tx.Basket.Move.Debit {
			names = append(names, u.Ticker)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	q := s.read
	q.Owner = s.owner
	q.To = hex.EncodeToString(tx.Basket.Scripts[0])
	for len(names) > 0 {
		n := min(len(names), indexapi.MaxItems)
		q.Tickers = names[:n]
		p, err := c.readPlanView(ctx, q, &s.heads)
		if err != nil {
			return err
		}
		for j, row := range p.Rows {
			if !ethRowValid(row, names[j], s.status.Rules, s.heads) || row.Asset == nil || s.state.Assets[row.Ticker].TxID != row.Asset.TxID {
				return indexapi.ErrChanged
			}
			s.state.Balances[account.Holding{Owner: s.owner, DeployID: row.Asset.TxID}] = new(big.Int).Add(row.Spendable, row.Due)
		}
		names = names[n:]
	}
	return nil
}

func (c *IndexClient) PrepareETHBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q ETHBasketRequest) (*ETHBasketDraft, error) {
	return c.prepareETHBasket(ctx, w, set, q, nil)
}

// ETHBasketJoint adds F authorizations to an ordinary request. All
// basket inputs and their contributions are listed once, in Parts.
type ETHBasketJoint struct {
	Heads   accounteth.Heads
	Parts   []AccountBasketPart
	Request ETHBasketRequest
}

func (ETHBasketJoint) String() string   { return "<XAP ETH joint payment>" }
func (ETHBasketJoint) GoString() string { return "<XAP ETH joint payment>" }

// PrepareETHBasketJoint keeps the existing EIP-1559 signer and draft.
// Only the last wallet (from) can debit T or C, consume M and pay GAS.
func (c *IndexClient) PrepareETHBasketJoint(ctx context.Context, wallets []*HostWallet, set *txcore.SemiVerifiers, approvals []ETHBasketJoint) (*ETHBasketDraft, error) {
	if !sameApproval(wallets, approvals) {
		return nil, indexapi.ErrRequest
	}
	a := approvals[0]
	q := a.Request
	if q.Mint || len(q.Points)+len(q.FPoints) != 0 {
		return nil, indexapi.ErrRequest
	}
	team := basketTeam{heads: a.Heads, wallets: wallets, parts: a.Parts}
	var err error
	q.Points, q.FPoints, err = team.sources(true)
	if err != nil {
		return nil, err
	}
	return c.prepareETHBasket(ctx, wallets[len(wallets)-1], set, q, &team)
}

func (c *IndexClient) prepareETHBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q ETHBasketRequest, team *basketTeam) (*ETHBasketDraft, error) {
	if !q.supportedModes() {
		return nil, indexapi.ErrUnsupported
	}
	return c.buildETHBasket(ctx, w, set, q, team)
}

// Keep the wallet's mode policy at the entry point. The protocol builder
// also serves the regtest fixtures for other issuers of signed originals.
func (c *IndexClient) buildETHBasket(ctx context.Context, w *HostWallet, set *txcore.SemiVerifiers, q ETHBasketRequest, team *basketTeam) (*ETHBasketDraft, error) {
	points := slices.Concat(q.Points, q.FPoints)
	if q.DebitC != nil && q.Mint || q.DebitC == nil && !q.Mint && len(points)+len(q.Debit) == 0 || q.GasFee == nil || q.GasFee.Sign() <= 0 || q.GasFee.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	local := len(q.Assets) != 0 || q.ToT != ([20]byte{}) || q.ToC != nil || q.ToM != nil || q.ToF != nil
	burn := len(q.Destroy) > 0
	if burn && (local || team != nil || q.Mint || len(points) != 1 || len(q.Debit) != 0 || q.DebitC != nil ||
		len(q.Additional)+len(q.Exports)+len(q.ExportSlots) != 0) {
		return nil, indexapi.ErrRequest
	}
	s, err := c.ethBasketSession(ctx, w)
	if err != nil {
		return nil, err
	}
	if burn {
		to, err := w.AccountFRecipient(s.status.Rules.Bitcoin)
		if err != nil {
			return nil, err
		}
		q.Assets, q.ToF, local = q.Destroy, &to, true
	}
	first := ETHBasketRecipient{ToT: q.ToT, ToC: q.ToC, ToM: q.ToM, ToF: q.ToF, Assets: q.Assets}
	if !local && (len(q.Exports) == 0 || len(q.Additional) != 0) ||
		q.Mint && (len(q.Exports) != 0 || len(q.Additional) != 0) ||
		len(q.Additional) != 0 && !xwire.NativeFEnabled {
		return nil, indexapi.ErrRequest
	}
	var recipients []ETHBasketRecipient
	if local {
		if len(q.Additional) >= envelope.MaxTxOutputs {
			return nil, indexapi.ErrRequest
		}
		recipients = append([]ETHBasketRecipient{first}, q.Additional...)
	}
	if len(q.Exports) > envelope.MaxTxOutputs-len(recipients) {
		return nil, indexapi.ErrRequest
	}
	// A strictly increasing list assigns each export one signed ordinal.
	// All unassigned slots receive the ordered local rows. Neither
	// the list nor a routing flag is part of calldata.
	slots := q.ExportSlots
	count := len(recipients) + len(q.Exports)
	if len(slots) == 0 {
		slots = make([]uint32, len(q.Exports))
		for i := range slots {
			slots[i] = uint32(len(recipients) + i)
		}
	} else {
		if !xwire.NativeFEnabled || len(slots) != len(q.Exports) {
			return nil, indexapi.ErrRequest
		}
		for i, n := range slots {
			if uint64(n) >= uint64(count) || i != 0 && n <= slots[i-1] {
				return nil, indexapi.ErrRequest
			}
		}
	}
	full := len(q.FPoints) != 0 || q.DebitC != nil
	for _, r := range recipients {
		if !r.valid() || r.ToC != nil && (q.Mint || len(points) == 0 && q.DebitC == nil) {
			return nil, indexapi.ErrRequest
		}
		full = full || r.ToF != nil || r.ToC != nil
	}
	if len(q.Exports) > 0 {
		seen := make(map[envelope.OutPoint]bool)
		for _, target := range q.Exports {
			if target.ToBTCC != nil || target.ToNativeC != nil {
				if len(points) == 0 && q.DebitC == nil || target.ToBTCC != nil && (target.ToNativeC != nil || target.Target != uint32(envelope.Regtest)) ||
					target.ToNativeC != nil && target.Target != account.PlanNativeChain || len(target.PkScript) != 0 || target.ToBTCF != nil || target.ToNativeF != nil || target.ToBTCM != nil || target.ToNativeM != nil {
					return nil, indexapi.ErrRequest
				}
				full = true
				continue
			}
			if target.ToBTCF != nil || target.ToNativeF != nil {
				if target.ToBTCF != nil && (target.ToNativeF != nil || target.Target != uint32(envelope.Regtest)) ||
					target.ToNativeF != nil && target.Target != account.PlanNativeChain || len(target.PkScript) != 0 || target.ToBTCM != nil || target.ToNativeM != nil {
					return nil, indexapi.ErrRequest
				}
				full = true
				continue
			}
			if target.ToNativeM != nil {
				if target.Target != account.PlanNativeChain || len(target.PkScript) != 0 || target.ToBTCM != nil {
					return nil, indexapi.ErrRequest
				}
				continue
			}
			if m := target.ToBTCM; m != nil {
				if target.Target != uint32(envelope.Regtest) || len(target.PkScript) != 0 || seen[m.Point] {
					return nil, indexapi.ErrRequest
				}
				seen[m.Point] = true
				continue
			}
			if target.Target != uint32(envelope.Regtest) && target.Target != account.PlanNativeChain || !txscript.IsPayToTaproot(target.PkScript) {
				return nil, indexapi.ErrRequest
			}
		}
	}
	rules := s.status.Rules
	if err = rules.UseBaskets(set); err != nil {
		return nil, indexapi.ErrInstance
	}
	if q.Mint {
		if len(points)+len(q.Debit) != 0 || (q.ToM == nil) == (q.ToF == nil) || len(q.Assets) != 1 {
			return nil, indexapi.ErrRequest
		}
		u := q.Assets[0]
		mint, err := c.ETHMintBatch(ctx, u.Ticker)
		if err != nil {
			return nil, err
		}
		if mint.Heads != s.heads || mint.Height != s.view.Height {
			return nil, indexapi.ErrChanged
		}
		if !validMintRow(mint.Asset, u, mint.Amount, full) || q.GasFee.Cmp(mint.Minimum) < 0 {
			return nil, indexapi.ErrRequest
		}
		s.state.Assets[u.Ticker] = mint.Asset
		q.Debit = q.Assets
	}
	x := s.view.Context
	to := q.ToT
	if len(slots) != 0 && slots[0] == 0 || q.ToF != nil {
		to = s.from
	} else if q.ToC != nil {
		to = q.ToC.Address
	} else if q.ToM != nil {
		to = q.ToM.Address
	}
	for _, r := range recipients {
		m := r.ToM
		if r.ToC != nil {
			if rules.CKey == "" {
				return nil, indexapi.ErrInstance
			}
			m = r.ToC
		}
		if m != nil {
			if err = accounteth.CheckInvoice(x, s.domain, m.Address, m.View, m.Signature); err != nil {
				return nil, err
			}
		}
	}
	fees := s.read
	fees.Owner, fees.To, fees.FeeFacts = s.owner, hex.EncodeToString(to[:]), true
	quoteQuery := fees
	if c.usingBalance() {
		quoteQuery.Tickers = []string{"gas"}
	}
	p, err := c.readPlanView(ctx, quoteQuery, &s.heads)
	if err != nil {
		return nil, err
	}
	nonce, err := indexapi.DecimalUint(p.HostFees.Nonce)
	if err != nil {
		return nil, err
	}
	binding := accounteth.Binding(x, s.domain, s.from, nonce)
	grant := [32]byte(binding[4:])
	keys, err := btcMKeys(w, rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer keys.Clear()
	if team != nil {
		defer team.clear()
		if err = team.prepareKeys(s.heads, rules.Bitcoin, w, keys); err != nil {
			return nil, err
		}
	}
	checkAssets := func(units []txcore.TieredPublicAsset) error {
		for _, a := range units {
			d, ok := s.state.Assets[a.Ticker]
			if !ok || d.Terms.Precision != a.Precision {
				return indexapi.ErrRequest
			}
		}
		return nil
	}
	if err = checkAssets(q.Debit); err != nil {
		return nil, err
	}
	totals := make(basketAmounts)
	body := txcore.TieredTransfer{Context: x, Fee: new(big.Int).Set(q.GasFee), ExtraFee: new(big.Int)}
	shape := txcore.Shape{Operation: envelope.Transfer}
	var prev []txcore.SemiPrevious
	if len(q.Debit) > 0 {
		if err := totals.collect(basketEntries(q.Debit)); err != nil {
			return nil, err
		}
		row := txcore.ETHDebitRow(grant)
		prev = append(prev, txcore.SemiPrevious{Context: x, ID: row.PreviousOutPoint, Output: txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: x.Chain, PublicAssets: q.Debit}})
		body.Inputs = append(body.Inputs, row)
		shape.Inputs = append(shape.Inputs, len(q.Debit))
	}
	var f fullWitness
	defer f.clear()
	if d := q.DebitC; d != nil {
		s.state.CDomain = s.domain
		s.state.Commitments = make(map[account.Holding][32]byte)
		err = c.fundETHC(ctx, &f, rules, s, d, keys)
		if err != nil {
			return nil, err
		}
		if err = totals.collect(basketEntries(d.Assets)); err != nil {
			return nil, err
		}
	}
	spends := make(map[envelope.OutPoint]txcore.SemiOpening)
	defer clear(spends)
	for i, id := range points {
		if _, dup := spends[id]; dup {
			return nil, indexapi.ErrRequest
		}
		read := s.read
		read.Baskets = &indexapi.ETHBasketQuery{Heads: s.heads, Point: &id, Limit: 1}
		page, err := c.readPlanView(ctx, read, &s.heads)
		if err != nil {
			return nil, err
		}
		row := page.Baskets[0]
		var opening txcore.SemiOpening
		if i >= len(q.Points) {
			if row.Origin != row.Coin.Origin {
				return nil, indexapi.ErrChanged
			}
			holder := keys
			if team != nil {
				n, ok := team.byPoint[id]
				if !ok {
					return nil, indexapi.ErrRequest
				}
				holder = team.keys[n]
			}
			opening, err = f.spend(ctx, c, s.status, s.heads, s.view, holder, row.Coin)
		} else {
			if row.Coin.SpentBy != "" || row.Coin.Owner != s.owner || row.Coin.MatureAt > s.view.Height {
				return nil, indexapi.ErrRequest
			}
			opening, err = c.openETHBasket(ctx, s, keys, row)
		}
		if err != nil {
			return nil, err
		}
		if err = totals.collect(opening.Assets); err != nil {
			return nil, err
		}
		s.state.Coins[id] = row.Coin
		prev = append(prev, row.Coin.Previous)
		spends[id] = opening
		body.Inputs = append(body.Inputs, envelope.TxIn{PreviousOutPoint: id, Sequence: ^uint32(0)})
		shape.Inputs = append(shape.Inputs, len(opening.Assets))
	}
	if err = c.reconcileBaskets(ctx, s.status, s.heads, x.Chain, points); err != nil {
		return nil, err
	}
	hold, err := c.holds.claim(x.Chain, points)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			hold.discard()
		}
	}()
	var openings []txcore.SemiOpening
	private := func(addr [20]byte, view [32]byte, entries []txcore.SemiEntry) error {
		opening, err := nativeOpening(uint32(len(body.Outputs)), entries...)
		if err != nil {
			return err
		}
		var lock []byte
		if xwire.NativeFEnabled && len(body.Outputs) != 0 {
			lock, err = txcore.EncodeEthereumEOACondition(x.Chain, addr)
			if err != nil {
				return err
			}
		}
		body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierAssetHidden, SpendChain: x.Chain, PublicCondition: lock,
			PaymentCommitment: txcore.EthereumSemiLocalPayment(addr), EncryptionKey: view, Group: uint32(len(openings)), EntryCount: len(entries)})
		shape.Outputs = append(shape.Outputs, len(entries))
		openings = append(openings, opening)
		return nil
	}
	for i, remote := 0, 0; i < count; i++ {
		if remote == len(slots) || slots[remote] != uint32(i) {
			r := recipients[i-remote]
			if err = checkAssets(r.Assets); err != nil {
				return nil, err
			}
			pay := basketEntries(r.Assets)
			if err = totals.allocate(pay); err != nil {
				return nil, err
			}
			switch {
			case r.ToC != nil:
				inv := r.ToC
				if s.state.Commitments == nil {
					s.state.Commitments = make(map[account.Holding][32]byte)
				}
				s.state.CDomain = s.domain
				name := r.Assets[0].Ticker
				h := account.Holding{Owner: hex.EncodeToString(inv.Address[:]), DeployID: s.state.Assets[name].TxID}
				if _, known := s.state.Commitments[h]; !known {
					if _, err = c.ethCRow(ctx, s, h.Owner, name); err != nil {
						return nil, err
					}
				}
				if err = f.credit(&body, x.Chain, inv.Address[:], inv.View, inv.Signature, r.Assets); err != nil {
					return nil, err
				}
			case r.ToF != nil:
				if err = f.receipt(&body, x.Chain, *r.ToF, pay); err != nil {
					return nil, err
				}
			case r.ToM != nil:
				if err = private(r.ToM.Address, r.ToM.View, pay); err != nil {
					return nil, err
				}
			default:
				lock, err := txcore.EncodeEthereumEOACondition(x.Chain, r.ToT)
				if err != nil {
					return nil, err
				}
				body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent, SpendChain: x.Chain, PublicCondition: lock, PublicAssets: r.Assets})
				shape.Outputs = append(shape.Outputs, len(pay))
			}
			continue
		}
		target := q.Exports[remote]
		remote++
		u := target.Asset
		units := []txcore.TieredPublicAsset{u}
		if err = checkAssets(units); err != nil {
			return nil, err
		}
		if err = totals.allocate(basketEntries(units)); err != nil {
			return nil, err
		}
		if inv := target.ToNativeC; inv != nil {
			lock, err := inv.basketLock(s.status)
			if err != nil || rules.CKey == "" {
				return nil, indexapi.ErrRequest
			}
			s.state.CDomain = s.domain
			if err = f.credit(&body, target.Target, lock, inv.View, inv.Signature, units); err != nil {
				return nil, err
			}
		} else if inv := target.ToBTCC; inv != nil {
			dest, err := btcAccountRecipient(inv.Address, &chaincfg.RegressionNetParams)
			if err != nil {
				return nil, err
			}
			if rules.CKey == "" || accountbtc.CheckInvoice(rules.Bitcoin, dest.PkScript, inv.View, inv.Signature) != nil {
				return nil, indexapi.ErrRequest
			}
			s.state.CDomain = s.domain
			if err = f.credit(&body, target.Target, dest.PkScript, inv.View, inv.Signature, units); err != nil {
				return nil, err
			}
		} else if target.ToBTCF != nil || target.ToNativeF != nil {
			to := target.ToBTCF
			if target.ToNativeF != nil {
				to = target.ToNativeF
			}
			if err := f.receipt(&body, target.Target, *to, basketEntries(units)); err != nil {
				return nil, err
			}
		} else if m := target.ToNativeM; m != nil {
			out, open, err := m.basketOutput(s.status, uint32(len(body.Outputs)), uint32(len(openings)), units)
			if err != nil {
				return nil, err
			}
			body.Outputs = append(body.Outputs, out)
			openings = append(openings, *open)
		} else if m := target.ToBTCM; m != nil {
			if err := c.checkBTCInvoicePoint(ctx, s, *m); err != nil {
				return nil, err
			}
			out, err := txcore.BTCBasketTarget(m.Point, m.Invoice.View, uint32(len(openings)))
			if err != nil {
				return nil, err
			}
			opening, err := nativeOpening(uint32(len(body.Outputs)), basketEntries(units)...)
			if err != nil {
				return nil, err
			}
			body.Outputs = append(body.Outputs, out)
			openings = append(openings, opening)
		} else {
			body.Outputs = append(body.Outputs, txcore.TieredTransferOutput{Tier: txcore.TierTransparent,
				SpendChain: target.Target, PublicCondition: target.PkScript, PublicAssets: units})
		}
		shape.Outputs = append(shape.Outputs, 1)
	}
	// Private change follows all authorized receipts and exports.
	// A joint transaction cannot leave an undistributed remainder.
	giveBack := func(k *PersonalKeys, rest []txcore.SemiEntry, hidden bool) error {
		if len(body.Outputs) >= envelope.MaxTxOutputs {
			return indexapi.ErrTooLarge
		}
		dest, e := k.Recipient()
		if e != nil {
			return e
		}
		if hidden {
			return f.receipt(&body, x.Chain, dest, rest)
		}
		return private(s.from, dest.ViewPublicKey, rest)
	}
	if team != nil {
		for i, part := range team.parts {
			change, e := part.remainder(s.state, spends)
			if e != nil {
				return nil, e
			}
			if len(change) == 0 {
				continue
			}
			if e = totals.allocate(change); e != nil {
				return nil, e
			}
			if e = giveBack(team.keys[i], change, len(part.FPoints) > 0); e != nil {
				return nil, e
			}
		}
	}
	rest, err := totals.remaining()
	if err != nil {
		return nil, err
	}
	if len(rest) > 0 {
		if team != nil || q.DebitC != nil && !basketChangeCovered(rest, spends) {
			return nil, indexapi.ErrRequest
		}
		if err = giveBack(keys, rest, full && (len(q.FPoints) > 0 || len(q.Points) == 0)); err != nil {
			return nil, err
		}
	}
	limit := min(s.status.MaxActionBytes, set.Budget().Bytes)
	var data []byte
	if full {
		_, data, err = f.prove(set, s.view, body, prev, spends, openings, nil, grant, keys.SenderRecovery, q.Mint, burn)
		if err != nil {
			return nil, fmt.Errorf("ETH basket proof: %w", err)
		}
	} else {
		var raw []byte
		if len(openings) > 0 {
			raw, err = txcore.EncodeSemiTransfer(s.view, body, shape, set.Budget(), keys.SenderRecovery, openings)
		} else {
			raw, err = txcore.EncodeTieredTransfer(body, limit)
		}
		if err != nil {
			return nil, fmt.Errorf("ETH basket body: %w", err)
		}
		draft, err := txcore.PackETHBasket(raw, q.Debit, grant, limit)
		if err != nil {
			return nil, fmt.Errorf("ETH basket carrier: %w", err)
		}
		if q.Mint {
			draft, err = draft.ForMint(q.ToM.Signature, limit)
			if err != nil {
				return nil, err
			}
		}
		data, err = set.ProveAccountBasket(s.view, prev, draft, spends, keys.SenderRecovery)
		if err != nil {
			return nil, fmt.Errorf("ETH basket proof: %w", err)
		}

	}
	if q.Mint {
		signer, ok := w.backend.(ethMintSigner)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		g := accounteth.MintGrant{Context: x, Domain: s.domain, From: s.from, To: to, Nonce: nonce, Basket: data}
		sig, err := signer.SignETHMintGrant(g, limit)
		if err != nil {
			return nil, err
		}
		data, err = g.Encode(sig, limit)
		if err != nil {
			return nil, err
		}
	}
	data, err = txcore.PackETHHost(data, s.from, to, limit)
	if err != nil {
		return nil, err
	}
	tx, err := accounteth.ResolveHost(x, s.domain, data, s.from, to, nonce, sha256.Sum256(data), s.view.Height, limit)
	if err != nil || tx.Basket == nil || tx.Basket.Move.Burn != burn {
		return nil, indexapi.ErrChanged
	}
	if err = c.checkETHRecipients(ctx, fees, s.heads, tx); err != nil {
		return nil, err
	}
	if err = c.ethBasketFunds(ctx, s, tx); err != nil {
		return nil, err
	}
	result, err := account.EvaluateETH(tx, s.state, rules, s.history)
	if err != nil {
		return nil, err
	}
	if !result.Accepted() || result.Fee.Cmp(q.GasFee) != 0 {
		return nil, fmt.Errorf("%w: %s %v", indexapi.ErrRequest, result.FeeFailure, result.Outcomes)
	}
	quote, err := quoteETHBytes(s.status, p, s.from, to, data)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	ready = true
	return &ETHBasketDraft{hold: hold, quote: quote, query: fees, from: s.from, to: to, data: data}, nil
}

func (w *HostWallet) SignETHBasket(ctx context.Context, c *IndexClient, network EthereumNetwork, d *ETHBasketDraft, budget EthereumFeeBudget) (*SignedEthereumCarrier, error) {
	if ctx == nil || c == nil || d == nil || len(d.data) == 0 || network.ChainID == nil || network.ChainID.Cmp(big.NewInt(1337)) != 0 || network.Genesis != d.quote.Genesis {
		return nil, indexapi.ErrInstance
	}
	from, err := w.EthereumAddress()
	if err != nil || common.HexToAddress(from) != d.from {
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
	check := func() error {
		p, err := c.readPlanView(ctx, d.query, &d.quote.Heads)
		if err != nil {
			return err
		}
		f := p.HostFees
		bal, ok := new(big.Int).SetString(f.BalanceWei, 10)
		if !ok || f.ChainID != "1337" || f.From != d.quote.From || f.Nonce != d.quote.Nonce || bal.Cmp(maxFee) < 0 {
			return indexapi.ErrChanged
		}
		return ctx.Err()
	}
	if err = d.hold.begin(c.holds); err != nil {
		return nil, err
	}
	var host string
	defer func() { d.hold.finish(host) }()
	if err = check(); err != nil {
		return nil, err
	}
	signed, err := w.SignEthereumIntent(ctx, ethereumCarrierTo(fees, d.to, d.data), maxFee)
	if err != nil {
		return nil, err
	}
	if err = check(); err != nil {
		return nil, err
	}
	host = signed.HostTxID()
	return signed, nil
}

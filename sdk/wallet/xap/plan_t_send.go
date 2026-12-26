//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/amount"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// BTCTPlan is one unsigned transfer. Only its reviewed funding can be
// spent, even if more suitable coins arrive before confirmation.
type BTCTPlan struct {
	status  indexapi.AccountStatus
	heads   accounteth.Heads
	request BTCAccountRequest
	draft   btcAccountDraft
	remote  bool
}

func (d *BTCTPlan) ID() string { return d.draft.tx.TxHash().String() }
func (d *BTCTPlan) RecipientSat() int64 {
	if len(d.request.Recipients) == 0 {
		return 0
	}
	return d.draft.tx.TxOut[0].Value
}
func (d *BTCTPlan) FeeSat() int64           { return d.draft.fee }
func (d *BTCTPlan) GasFee() *big.Int        { return new(big.Int).Set(d.request.Instruction.GasFee) }
func (d *BTCTPlan) Points() []wire.OutPoint { return slices.Clone(d.draft.fund.points) }

func tQuote(chain uint32, height uint64, precision uint8, inputs, outputs int, cross bool) (*big.Int, error) {
	rates, err := amount.FeeRatesAt(chain, height)
	if err != nil {
		return nil, err
	}
	fee := rates.NewFee()
	for i := 0; i < inputs+outputs; i++ {
		if err = fee.Add(amount.FeeTransparent, i < inputs); err != nil {
			return nil, err
		}
	}
	if cross {
		fee.AddSurcharge(rates.Cross)
	}
	return fee.Quote(precision, 0, new(big.Int))
}

// Plain is the wallet's unlocked L1 plain-sat classification. Check each
// candidate against original bytes and exclude live physical XAP receipts.
func (c *IndexClient) PlanBTCT(ctx context.Context, w *HostWallet, heads accounteth.Heads, plain map[string]int64, item txcore.TieredPublicAsset, dest uint32, to string, script []byte) (*BTCTPlan, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || nilWallet(w.backend) || item.Amount == nil || item.Amount.Sign() <= 0 || item.Amount.BitLen() > 128 || s.Chain != uint32(envelope.Regtest) {
		return nil, indexapi.ErrRequest
	}
	q.Limit = 1
	if _, err = c.readPlanView(ctx, q, &heads); err != nil {
		return nil, err
	}
	d := &BTCTPlan{status: s, heads: heads, remote: dest != s.Chain}
	gas, err := tQuote(s.Chain, heads.Bitcoin.Height+1, s.Rules.GasPrecision, 1, 1, d.remote)
	if err != nil {
		return nil, err
	}
	items := []txcore.TieredPublicAsset{item}
	d.request = BTCAccountRequest{Instruction: accountbtc.Instruction{Operation: envelope.Transfer, GasFee: gas, Outputs: []accountbtc.Output{{Vout: 0, Assets: items}}}, MaxCarrierBytes: s.MaxActionBytes}
	if !d.remote {
		d.request.Recipients = []string{to}
	} else if dest != account.PlanNativeChain && dest != accounteth.Chain {
		return nil, indexapi.ErrRequest
	}
	return c.fundBTCPlan(ctx, w, d, plain, dest, script)
}

// PlanBTCAction only creates a reviewed, unsigned public operation. Supply,
// issuer eligibility, fee inputs and the original are rechecked on signing.
func (c *IndexClient) PlanBTCAction(ctx context.Context, w *HostWallet, heads accounteth.Heads, plain map[string]int64, instruction accountbtc.Instruction) (*BTCTPlan, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || s.Chain != uint32(envelope.Regtest) {
		return nil, indexapi.ErrRequest
	}
	q.Limit = 1
	if _, err = c.readPlanView(ctx, q, &heads); err != nil {
		return nil, err
	}
	d := &BTCTPlan{status: s, heads: heads}
	height := heads.Bitcoin.Height + 1
	precision := s.Rules.GasPrecision
	switch instruction.Operation {
	case envelope.Deploy:
		if instruction.Terms == nil || s.Rules.CheckIssuance(*instruction.Terms, height) != nil {
			return nil, indexapi.ErrRequest
		}
		if _, _, e := c.AccountSupply(ctx, instruction.Terms.Ticker); !errors.Is(e, indexapi.ErrNotFound) {
			if e != nil {
				return nil, e
			}
			return nil, ErrBTCAccountPreflight
		}
		rates, e := amount.FeeRatesAt(s.Chain, height)
		if e != nil {
			return nil, e
		}
		fee := rates.NewFee()
		fee.AddSurcharge(rates.Deploy)
		instruction.GasFee, err = fee.Quote(precision, 0, new(big.Int))
	case envelope.Mint:
		quote, e := c.BTCMintBatch(ctx, w.Address(), instruction.Ticker)
		if e != nil {
			return nil, e
		}
		if quote.Heads != heads {
			return nil, indexapi.ErrChanged
		}
		if quote.Asset.Terms.MintOutputTier() != txcore.TierTransparent || instruction.Ticker == "gas" {
			return nil, indexapi.ErrUnsupported
		}
		instruction.GasFee = quote.Minimum
		instruction.Outputs = []accountbtc.Output{{Assets: []txcore.TieredPublicAsset{{Ticker: instruction.Ticker, Precision: quote.Asset.Terms.Precision, Amount: quote.Amount}}}}
		d.request.Recipients = []string{w.Address()}
	case envelope.Burn:
		if len(instruction.Outputs) != 1 || len(instruction.Outputs[0].Assets) != 1 {
			return nil, indexapi.ErrRequest
		}
		instruction.GasFee, err = tQuote(s.Chain, height, precision, 1, 0, false)
	default:
		return nil, indexapi.ErrRequest
	}
	if err != nil {
		return nil, err
	}
	d.request.Instruction = instruction
	d.request.MaxCarrierBytes = s.MaxActionBytes
	return c.fundBTCPlan(ctx, w, d, plain, s.Chain, nil)
}

func (d *BTCTPlan) Batch() (*big.Int, uint8) {
	a := d.request.Instruction
	if a.Operation != envelope.Mint {
		return nil, 0
	}
	item := a.Outputs[0].Assets[0]
	return new(big.Int).Set(item.Amount), item.Precision
}

func (c *IndexClient) fundBTCPlan(ctx context.Context, w *HostWallet, d *BTCTPlan, plain map[string]int64, dest uint32, script []byte) (*BTCTPlan, error) {
	s, heads := d.status, d.heads
	gas := d.request.Instruction.GasFee
	net := &chaincfg.RegressionNetParams
	own, err := btcWalletScript(w, net)
	if err != nil {
		return nil, err
	}
	coins, err := c.planCoins(ctx, w, heads, plain, nil)
	if err != nil {
		return nil, err
	}
	var total int64
	for _, coin := range coins {
		tx, e := indexapi.ReadBTCOriginal(coin.TxID, coin.Input.PreviousTransaction)
		if e != nil {
			return nil, e
		}
		op := wire.OutPoint{Hash: tx.TxHash(), Index: coin.Input.OutputIndex}
		if e = c.checkPlainCoins(ctx, s, []wire.OutPoint{op}); errors.Is(e, ErrBTCAccountPreflight) {
			continue
		} else if e != nil {
			return nil, e
		}
		d.request.Funding = append(d.request.Funding, coin.Input)
		total += coin.ValueSat
		due := btcAccountDust
		due += int64(len(d.request.Recipients)) * btcAccountDust
		if total <= due {
			continue
		}
		// The value fields have fixed width. Quote the complete signed
		// regtest carrier at 1 sat/vB, keeping the P2TR change above dust.
		build := func(fee int64) (btcAccountDraft, error) {
			d.request.Budget = BitcoinFeeBudget{FeeSat: fee, MaxFeeSat: fee, MinChangeSat: btcAccountDust}
			if !d.remote {
				return buildBTCAccount(w, net, s.Rules.Bitcoin, d.request)
			}
			fund, e := readBTCFees(d.request.Funding, own)
			if e != nil {
				return btcAccountDraft{}, e
			}
			base := wire.NewMsgTx(2)
			for _, point := range fund.points {
				base.AddTxIn(wire.NewTxIn(&point, nil, nil))
			}
			base.AddTxOut(wire.NewTxOut(total-fee, own))
			body := txcore.TieredTransfer{Context: s.Rules.Bitcoin, Fee: gas, ExtraFee: new(big.Int),
				Inputs:  []envelope.TxIn{{PreviousOutPoint: fund.points[0], Sequence: ^uint32(0)}},
				Outputs: []txcore.TieredTransferOutput{{Tier: txcore.TierTransparent, SpendChain: dest, PublicCondition: script, PublicAssets: d.request.Instruction.Outputs[0].Assets}}}
			built, e := BuildBTCAccountExport(base, s.Rules.Bitcoin, body, []uint64{0}, map[uint32]bool{s.Chain: true, account.PlanNativeChain: true, accounteth.Chain: true}, w, d.request.Funding, fee, s.MaxActionBytes)
			return btcAccountDraft{tx: built, fund: fund, fee: fee, change: total - fee}, e
		}
		probe, e := build(1)
		if e != nil {
			return nil, e
		}
		fee := int64((3*probe.tx.SerializeSizeStripped() + btcSignedTBytes(probe.tx) + 3) / 4)
		if total < due+fee {
			continue
		}
		d.draft, err = build(fee)
		if err != nil {
			return nil, err
		}
		if d.remote {
			p, e := c.PreviewBTCExport(ctx, w.Address(), d.draft.tx, d.request.Funding)
			if e != nil {
				return nil, e
			}
			if p.Heads != heads || p.FeeSat != fee || p.FeeFailure != "" || p.PaymentFailure != "" || p.Minimum.Cmp(gas) != 0 {
				return nil, ErrBTCAccountPreflight
			}
		}
		return d, nil
	}
	return nil, errors.New("insufficient verified plain Bitcoin funding")
}

func (c *IndexClient) SignBTCTPlan(ctx context.Context, w *HostWallet, d *BTCTPlan) (*SignedBTCAccount, error) {
	if d == nil || w == nil || d.draft.tx == nil {
		return nil, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	q.Limit = 1
	if _, err = c.readPlanView(ctx, q, &d.heads); err != nil {
		return nil, err
	}
	if s.HostQuery != d.status.HostQuery || s.Head != d.status.Head || q.ReplayEpoch != d.heads.ReplayEpoch {
		return nil, indexapi.ErrChanged
	}
	if err = c.checkPlainCoins(ctx, s, d.draft.fund.points); err != nil {
		return nil, err
	}
	if !d.remote {
		signed, e := c.SignBTCAccount(ctx, w, &chaincfg.RegressionNetParams, s.Rules.Bitcoin, d.request)
		if e != nil {
			return nil, e
		}
		if signed.HostTxID() != d.ID() || signed.FeeSat() != d.FeeSat() || signed.VBytes() != d.FeeSat() {
			return nil, indexapi.ErrChanged
		}
		return signed, nil
	}
	p, err := c.PreviewBTCExport(ctx, w.Address(), d.draft.tx, d.request.Funding)
	if err != nil {
		return nil, err
	}
	if p.Heads != d.heads || p.HostTxID != d.ID() || p.PaymentFailure != "" || p.FeeFailure != "" {
		return nil, indexapi.ErrChanged
	}
	final, err := signBTCExact(ctx, w, d.draft.tx.Copy(), d.draft.fund)
	if err != nil {
		return nil, err
	}
	signed, err := packBTCAccount(final, d.draft, s.Rules.Bitcoin, s.Genesis)
	if err != nil {
		return nil, err
	}
	if signed.HostTxID() != d.ID() || signed.VBytes() != d.FeeSat() || !bytes.Equal(final.TxOut[0].PkScript, d.draft.tx.TxOut[0].PkScript) {
		return nil, indexapi.ErrChanged
	}
	return signed, nil
}

func (c *IndexClient) planCoins(ctx context.Context, w *HostWallet, heads accounteth.Heads, plain map[string]int64, selected map[wire.OutPoint]int64) ([]BTCFundingCoin, error) {
	return collectFeeCoins(heads, plain, selected, func(after *indexapi.BTCFundCursor, ids []string) (BTCFundingPage, error) {
		return c.fundingFor(ctx, w.Address(), after, indexapi.MaxItems, ids)
	})
}

func collectFeeCoins(heads accounteth.Heads, plain map[string]int64, selected map[wire.OutPoint]int64, read func(*indexapi.BTCFundCursor, []string) (BTCFundingPage, error)) ([]BTCFundingCoin, error) {
	var coins []BTCFundingCoin
	// L1 already identified the wallet's ordinary sats. Add any physical
	// M inputs independently, then verify the exact set in bounded pages.
	ids := make([]wire.OutPoint, 0, len(plain)+len(selected))
	for text := range plain {
		id, err := envelope.ParseOutPoint(text)
		if err != nil {
			return nil, indexapi.ErrRequest
		}
		if _, ok := selected[id]; !ok {
			ids = append(ids, id)
		}
	}
	for id := range selected {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b wire.OutPoint) int {
		if a.Hash == b.Hash {
			return cmp.Compare(a.Index, b.Index)
		}
		return cmp.Compare(a.Hash.String(), b.Hash.String())
	})
	var sequence uint64
	for offset := 0; offset < len(ids); offset += indexapi.MaxItems {
		batch := ids[offset:min(len(ids), offset+indexapi.MaxItems)]
		names := make([]string, len(batch))
		for i, id := range batch {
			names[i] = id.String()
		}
		var after *indexapi.BTCFundCursor
		for {
			page, e := read(after, names)
			if e != nil {
				return nil, e
			}
			if offset == 0 && after == nil {
				sequence = page.sequence
			}
			if page.Heads != heads || sequence != page.sequence {
				return nil, indexapi.ErrChanged
			}
			for _, u := range page.Coins {
				if !u.HostReady {
					continue
				}
				tx, e := indexapi.ReadBTCOriginal(u.TxID, u.Input.PreviousTransaction)
				if e != nil {
					return nil, e
				}
				op := wire.OutPoint{Hash: tx.TxHash(), Index: u.Input.OutputIndex}
				if value, ok := selected[op]; ok {
					if value != 0 {
						return nil, indexapi.ErrChanged
					}
					selected[op] = u.ValueSat
					continue
				}
				if u.reserved || plain[op.String()] != u.ValueSat {
					continue
				}
				coins = append(coins, u)
			}
			after = page.Next
			if after == nil {
				break
			}
		}
	}
	slices.SortStableFunc(coins, func(a, b BTCFundingCoin) int { return cmp.Compare(b.ValueSat, a.ValueSat) })

	return coins, nil
}

// BTCRecipientSat quotes the same P2TR output used by the funding planner.
func BTCRecipientSat(recipient bool) int64 {
	if recipient {
		return btcAccountDust
	}
	return 0
}

// PlanBTCFees returns only additional plain inputs. The signer already
// includes each selected physical M outpoint exactly once.
func (c *IndexClient) PlanBTCFees(ctx context.Context, w *HostWallet, heads accounteth.Heads, plain map[string]int64, fee int64, outputs int, physical ...wire.OutPoint) ([]BitcoinFeeInput, []wire.OutPoint, int64, error) {
	if w == nil || fee <= 0 || fee > btcutil.MaxSatoshi || outputs < 0 || outputs > 2 {
		return nil, nil, 0, indexapi.ErrRequest
	}
	s, _, err := c.planRead(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	selected := make(map[wire.OutPoint]int64, len(physical))
	for _, id := range physical {
		if _, ok := selected[id]; ok {
			return nil, nil, 0, indexapi.ErrRequest
		}
		selected[id] = 0
	}
	coins, err := c.planCoins(ctx, w, heads, plain, selected)
	if err != nil {
		return nil, nil, 0, err
	}
	return pickFeeCoins(coins, selected, fee, outputs, func(op wire.OutPoint) error {
		return c.checkPlainCoins(ctx, s, []wire.OutPoint{op})
	})
}

func pickFeeCoins(coins []BTCFundingCoin, selected map[wire.OutPoint]int64, fee int64, outputs int, check func(wire.OutPoint) error) ([]BitcoinFeeInput, []wire.OutPoint, int64, error) {
	var picked []BitcoinFeeInput
	var points []wire.OutPoint
	var total int64
	recipient := BTCRecipientSat(outputs > 0)
	due := fee + int64(outputs)*btcAccountDust
	for _, value := range selected {
		if value <= 0 || value > btcutil.MaxSatoshi-total {
			return nil, nil, 0, indexapi.ErrChanged
		}
		total += value
	}
	if total == due || total >= due+btcAccountDust {
		return nil, nil, recipient, nil
	}
	for _, coin := range coins {
		tx, e := indexapi.ReadBTCOriginal(coin.TxID, coin.Input.PreviousTransaction)
		if e != nil {
			return nil, nil, 0, e
		}
		op := wire.OutPoint{Hash: tx.TxHash(), Index: coin.Input.OutputIndex}
		if check != nil {
			if e = check(op); errors.Is(e, ErrBTCAccountPreflight) {
				continue
			} else if e != nil {
				return nil, nil, 0, e
			}
		}
		if coin.ValueSat > btcutil.MaxSatoshi-total {
			return nil, nil, 0, indexapi.ErrChanged
		}
		picked = append(picked, coin.Input)
		points = append(points, op)
		total += coin.ValueSat
		if total == due || total >= due+btcAccountDust {
			return picked, points, recipient, nil
		}
	}
	return nil, nil, 0, errors.New("insufficient verified plain Bitcoin funding")
}

// BTCReceivePoint selects a verified plain output for incoming M only.
func (c *IndexClient) BTCReceivePoint(ctx context.Context, w *HostWallet, plain map[string]int64) (wire.OutPoint, error) {
	var zero wire.OutPoint
	s, q, err := c.planRead(ctx)
	if err != nil {
		return zero, err
	}
	q.Limit = 1
	page, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return zero, err
	}
	coins, err := c.planCoins(ctx, w, page.Heads, plain, nil)
	if err != nil {
		return zero, err
	}
	for i := len(coins) - 1; i >= 0; i-- {
		coin := coins[i]
		tx, e := indexapi.ReadBTCOriginal(coin.TxID, coin.Input.PreviousTransaction)
		if e != nil {
			return zero, e
		}
		op := wire.OutPoint{Hash: tx.TxHash(), Index: coin.Input.OutputIndex}
		if e = c.checkPlainCoins(ctx, s, []wire.OutPoint{op}); errors.Is(e, ErrBTCAccountPreflight) {
			continue
		} else if e != nil {
			return zero, e
		}

		return op, nil
	}
	return zero, indexapi.ErrNotReady
}

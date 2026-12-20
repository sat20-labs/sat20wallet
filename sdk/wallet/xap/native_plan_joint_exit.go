//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"context"

	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Reopen every selected input under the same heads used to reserve it.
// Nothing supplied by the preview substitutes for an opening.
func (c *IndexClient) signJointExit(ctx context.Context, w *HostWallet, v nativeTView, keys *PersonalKeys, x nativeExit, ops []wire.OutPoint, statuses []*NativeTStatus, prev map[wire.OutPoint]txscript.NativeXAPPrevout) (*wire.NativeXAPSemiSpendFull, error) {
	full := c.semi.Full()
	if full == nil || len(ops) < 2 || len(x.pay) != 1 {
		return nil, indexapi.ErrRequest
	}
	book, e := c.nativeMBook(ctx, v)
	if e != nil {
		return nil, e
	}
	self, e := CompactRecipient(keys)
	if e != nil {
		return nil, e
	}
	inputs := make([]txcore.SemiPrevious, len(ops))
	spends := make([]txcore.BasketSpend, len(ops))
	defer clear(spends)
	totals := make(basketAmounts)
	for i, op := range ops {
		p, err := c.semi.CExitPrior(book.View, op, prev[op])
		if err != nil {
			return nil, err
		}
		inputs[i] = p
		switch p.Output.Tier {
		case txcore.TierTransparent:
			spends[i].Assets = basketEntries(p.Output.PublicAssets)
		case txcore.TierAssetHidden:
			row, err := openNativeM(book, statuses[i], op.Index, keys)
			if err != nil {
				return nil, err
			}
			spends[i].Assets, spends[i].Seed = row.Assets, row.Seed
			clear(row.Seed[:])
		case txcore.TierFullyHidden:
			row, err := c.openNativeF(v, book.View, statuses[i], op.Index, keys.ViewSecret, self.OwnerRoot)
			if err != nil {
				return nil, err
			}
			if p.Full == nil || row.Recipient != self || row.Rho != p.Full.Rho || len(row.Assets) != p.Full.Entries {
				clear(row.Seed[:])
				return nil, indexapi.ErrChanged
			}
			spends[i] = txcore.BasketSpend{Assets: fullEntries(row).Assets, Seed: row.Seed, Secret: keys.SpendSecret}
			clear(row.Seed[:])
		default:
			return nil, indexapi.ErrRequest
		}
		if e = totals.collect(spends[i].Assets); e != nil {
			return nil, e
		}
	}
	if e = totals.allocate(x.pay); e != nil {
		return nil, e
	}
	rest, e := totals.remaining()
	if e != nil {
		return nil, e
	}
	seed, e := nativeOpening(0)
	if e != nil {
		return nil, e
	}
	defer clear(seed.Seed[:])
	out := txcore.TieredTransferOutput{SpendChain: x.dest}
	pay := txcore.BasketReceipt{Seed: seed.Seed, Assets: x.pay}
	defer clear(pay.Seed[:])
	if x.full != nil {
		out.Tier = txcore.TierFullyHidden
		pay.Recipient = txcore.Recipient{OwnerRoot: x.full.Owner, View: x.full.ViewPublicKey}
	} else {
		out.Tier, out.NativeTicker, out.PublicCondition = txcore.TierAmountHidden, x.pay[0].Name.Ticker, x.condition
		pay.Recipient.View = x.view
	}
	outputs := []txcore.TieredTransferOutput{out}
	receipts := []*txcore.BasketReceipt{&pay}
	if len(rest) > 0 {
		p := inputs[0].Output
		back := txcore.TieredTransferOutput{Tier: p.Tier, SpendChain: book.Context.Chain, NativeTicker: p.NativeTicker}
		var receipt *txcore.BasketReceipt
		if p.Tier == txcore.TierTransparent {
			back.PublicCondition = p.PublicCondition
			for _, a := range rest {
				d, ok := book.NativeAssets[a.Name.Ticker]
				if !ok {
					return nil, indexapi.ErrChanged
				}
				back.PublicAssets = append(back.PublicAssets, txcore.TieredPublicAsset{Ticker: a.Name.Ticker, Amount: a.Amount, Precision: d.Precision})
			}
		} else {
			next, err := nativeOpening(1)
			if err != nil {
				return nil, err
			}
			receipt = &txcore.BasketReceipt{Recipient: self, Seed: next.Seed, Assets: rest}
			clear(next.Seed[:])
			defer clear(receipt.Seed[:])
			if p.Tier == txcore.TierAssetHidden {
				back.PaymentCommitment, back.PublicCondition = p.PaymentCommitment, prev[ops[0]].Output.PkScript
				back.EncryptionKey = p.EncryptionKey
				if self.View != p.EncryptionKey {
					return nil, indexapi.ErrChanged
				}
			}
		}
		outputs, receipts = append(outputs, back), append(receipts, receipt)
	}
	draft, e := full.Baskets.BuildJointExit(book.View, inputs, spends, outputs, receipts, keys.SenderRecovery, c.semi.Slots(), x.auth)
	if e != nil {
		return nil, e
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	if inputs[0].Full != nil {
		if len(draft.Tags) != 32 {
			return nil, indexapi.ErrRequest
		}
		stacks := make([]wire.TxWitness, len(ops))
		stacks[0] = wire.TxWitness{draft.Tags}
		return wire.EncodeNativeXAPSemiSpendFull(draft.Base, stacks, draft.Proof, v.native, wire.TxVersion, limit)
	}
	_, frame, e := wire.ParseNativeXAPSpendBase(draft.Base, v.native, wire.TxVersion, limit)
	if e != nil {
		return nil, e
	}
	return w.SignNativeXAPSemi(frame, v.native, prev, txscript.SigHashDefault, draft.Proof, limit, c.semi.Slot())
}

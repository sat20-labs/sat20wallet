//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216 && (darwin || linux)

package xap

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Exercise the protocol interface with an F witness between ordinary
// signatures. No SDK payment request can express this ordering.
func (c *IndexClient) OrderedPayment(t *testing.T, w *HostWallet, ops [4]wire.OutPoint, amounts [5]*big.Int, fee *big.Int) *wire.NativeXAPFrame {
	t.Helper()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	ctx := t.Context()
	v, e := c.nativeTView(ctx)
	check(e)
	book, e := c.nativeMBook(ctx, v)
	check(e)
	keys, e := nativeMKeys(w, v)
	check(e)
	defer keys.Clear()
	self, e := CompactRecipient(keys)
	check(e)
	lock, e := nativeLock(w.Address(), 1)
	check(e)
	prev := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	in := make([]txcore.SemiPrevious, 4)
	spends := make([]txcore.BasketSpend, 4)
	defer clear(spends)
	for i, op := range ops {
		st, e := c.nativeTTransaction(ctx, v, op.Hash.String())
		check(e)
		if !st.Spendable(op.Index) {
			t.Fatalf("input %d is not ready", i)
		}
		prev[op] = st.Outputs[op.Index]
		p, e := c.semi.CExitPrior(book.View, op, prev[op])
		check(e)
		in[i] = p
		switch i {
		case 0:
			if p.Output.Tier != txcore.TierTransparent {
				t.Fatal("expected T input")
			}
			spends[i].Assets = basketEntries(p.Output.PublicAssets)
		case 2:
			if p.Output.NativeTicker != "gas" {
				t.Fatal("expected C input")
			}
			o, e := openNativeM(book, st, op.Index, keys)
			check(e)
			spends[i] = txcore.BasketSpend{Assets: o.Assets, Seed: o.Seed}
			clear(o.Seed[:])
		default:
			o, e := c.openNativeF(v, book.View, st, op.Index, keys.ViewSecret, self.OwnerRoot)
			check(e)
			if p.Full == nil || o.Rho != p.Full.Rho || o.Recipient != self {
				t.Fatal("wrong F predecessor")
			}
			spends[i] = txcore.BasketSpend{Assets: fullEntries(o).Assets, Seed: o.Seed, Secret: keys.SpendSecret}
			clear(o.Seed[:])
		}
	}
	out := make([]txcore.TieredTransferOutput, 5)
	pay := make([]*txcore.BasketReceipt, 5)
	for i, n := range amounts {
		a := []txcore.SemiEntry{{Name: spends[0].Assets[0].Name, Amount: n}}
		if i == 2 || i == 4 {
			out[i], e = nativeFPublic(book.View, lock, a)
			check(e)
			continue
		}
		o, e := nativeOpening(uint32(i))
		check(e)
		out[i] = txcore.TieredTransferOutput{Tier: txcore.TierFullyHidden, SpendChain: book.Context.Chain}
		pay[i] = &txcore.BasketReceipt{Recipient: self, Seed: o.Seed, Assets: a}
		clear(o.Seed[:])
		defer clear(pay[i].Seed[:])
		if i == 1 {
			out[i].Tier, out[i].PublicCondition = txcore.TierAssetHidden, lock
			pay[i].Recipient = txcore.Recipient{View: self.View}
		}
	}
	draft, e := c.semi.Full().Baskets.BuildCreation(book.View, in, spends, pay, keys.SenderRecovery, c.semi.Slot(), fee, nil, out)
	check(e)
	limit := min(indexapi.MaxSignedTransactionBytes, c.semi.Verifiers().Budget().Bytes)
	body, e := txcore.NativeMergeBody(book.Context, draft.Base, c.semi.Slots(), limit)
	check(e)
	if len(body.Outputs) != 5 || len(body.Recovery) != 3 || body.Outputs[0].Group != 0 || body.Outputs[1].Group != 1 || body.Outputs[3].Group != 2 {
		t.Fatal("receipt groups used the physical output index")
	}
	_, base, e := wire.ParseNativeXAPSpendBase(draft.Base, v.native, wire.TxVersion, limit)
	check(e)
	req := common.NativeXAPSemiSignRequest{NativeXAPTransparentSignRequest: common.NativeXAPTransparentSignRequest{
		Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: v.native, Base: base.BaseBytes(), TxID: base.TxID(),
		Previous: prev, HashType: txscript.SigHashDefault, MaxBytes: limit,
	}, Proof: draft.Proof, SpendSlot: c.semi.Slot()}
	signer, ok := w.backend.(interface {
		SignNativeFMerge(common.NativeXAPSemiSignRequest, []byte) ([]byte, error)
	})
	if !ok {
		t.Fatal("missing regtest signer")
	}
	raw, e := signer.SignNativeFMerge(req, draft.Tags)
	check(e)
	tx, frame, e := parseNativePayment(raw, v.native)
	check(e)
	if len(tx.TxIn) != 4 || len(tx.TxIn[0].Witness) != 1 || len(tx.TxIn[0].Witness[0]) != 64 ||
		len(tx.TxIn[1].Witness) != 2 || !bytes.Equal(tx.TxIn[1].Witness[1], draft.Proof) || len(tx.TxIn[2].Witness) != 1 ||
		len(tx.TxIn[2].Witness[0]) != 64 || len(tx.TxIn[3].Witness) != 0 {
		t.Fatal("unexpected witness positions")
	}
	for i, op := range ops {
		if tx.TxIn[i].PreviousOutPoint != op {
			t.Fatal("input reordered")
		}
	}
	cost, sats, _, e := c.semi.CheckFullPaid(book.View, tx, raw, prev)
	check(e)
	if cost.Cmp(fee) != 0 || sats != 0 {
		t.Fatal("mixed payment fee mismatch")
	}
	reject := func(change func(*wire.MsgTx)) {
		t.Helper()
		altered, _, e := parseNativePayment(raw, v.native)
		check(e)
		change(altered)
		bad, e := wire.EncodeNativeXAPSpendFull(altered, v.native, wire.TxVersion, limit)
		if e == nil {
			if _, _, _, e = c.semi.CheckFullPaid(book.View, altered, bad.FullBytes(), prev); e == nil {
				t.Fatal("altered payment passed verification")
			}
		}
	}
	reject(func(x *wire.MsgTx) { x.TxIn[0].Witness, x.TxIn[2].Witness = x.TxIn[2].Witness, x.TxIn[0].Witness })
	reject(func(x *wire.MsgTx) { x.TxIn[1].Witness, x.TxIn[3].Witness = x.TxIn[3].Witness, x.TxIn[1].Witness })
	reject(func(x *wire.MsgTx) { x.TxOut[0], x.TxOut[3] = x.TxOut[3], x.TxOut[0] })
	reject(func(x *wire.MsgTx) {
		x.TxOut[4].Assets[0].Amount.Value.Add(x.TxOut[4].Assets[0].Amount.Value, big.NewInt(1))
	})
	return frame
}

//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"bytes"
	"context"
	"math/big"
	"slices"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/indexapi"
)

// NativeTApproval binds one local wallet's review to the complete payment
// and both actual fees, including voluntary overpayment.
type NativeTApproval struct {
	Wallet *HostWallet
	Heads  accounteth.Heads
	Base   *wire.NativeXAPFrame
	GasFee *big.Int
	SatFee int64
}

type nativeTSigner interface {
	SignNativeTInputs(common.NativeXAPTransparentSignRequest, []int) ([]wire.TxWitness, error)
}

func (c *IndexClient) pinNativeJoint(ctx context.Context, v nativeTView) error {
	if c.usingBalance() {
		if c.pages.heads != v.heads {
			return indexapi.ErrChanged
		}
		return c.RefreshPayment(ctx)
	}
	_, err := c.readPlanView(ctx, indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, Limit: 1}, &v.heads)
	return err
}

// NativeTExitRequest selects one D3 asset. All input IDs, including
// their order, belong to the account and view approved for this exit.
type NativeTExitRequest struct {
	Heads  accounteth.Heads
	Inputs []wire.OutPoint
	Route  []byte
	Ticker string
	Amount *big.Int
}

// SignNativeTExit merges this wallet's mature T inputs into one
// fee-free DeAnchor. Return all other assets to the original lock.
func (c *IndexClient) SignNativeTExit(ctx context.Context, w *HostWallet, q NativeTExitRequest) (*wire.NativeXAPFrame, error) {
	const limit = min(indexapi.MaxSignedTransactionBytes, wire.MaxBlockPayload)
	if w == nil || nilWallet(w.backend) || len(q.Inputs) == 0 || q.Amount == nil || q.Amount.Sign() <= 0 || q.Amount.BitLen() > 128 {
		return nil, indexapi.ErrRequest
	}
	lock, err := nativeLock(w.Address(), 1)
	if err != nil {
		return nil, err
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	if v.heads != q.Heads {
		return nil, indexapi.ErrChanged
	}
	inputs := make([]*wire.TxIn, len(q.Inputs))
	for i, id := range q.Inputs {
		inputs[i] = wire.NewTxIn(&id, nil, nil)
	}
	prev, err := c.nativePrevouts(ctx, v, inputs, v.heads.Native.Height+1, false)
	if err != nil {
		return nil, err
	}
	var total wire.TxAssets
	for _, in := range inputs {
		out := prev[in.PreviousOutPoint].Output
		if out == nil || out.Value != 0 || out.SAssets != nil || len(out.Assets) == 0 || !bytes.Equal(out.PkScript, lock) {
			return nil, indexapi.ErrRequest
		}
		if err = total.Merge(out.Assets); err != nil {
			return nil, err
		}
	}
	pay, back, err := nativeTExitParts(wire.NewTxOut(0, total, lock), wire.AssetName{Protocol: "xap", Type: "f", Ticker: q.Ticker}, q.Amount)
	if err != nil {
		return nil, err
	}
	base, err := prepareDeAnchor(v.native, inputs, pay, q.Route, back, limit)
	if err != nil {
		return nil, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	signed, err := w.SignNativeXAPTransparent(base, v.native, prev, txscript.SigHashDefault, limit)
	if err != nil {
		return nil, err
	}
	if err = c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return signed, nil
}

// SignNativeTJoint collects signatures in one trusted SDK process. Each
// participant approves the same ordered Base from PrepareNativeTransfer.
// Only the fully verified result can be handed to BroadcastNativeT.
func (c *IndexClient) SignNativeTJoint(ctx context.Context, approvals []NativeTApproval) (*wire.NativeXAPFrame, error) {
	const limit = min(indexapi.MaxSignedTransactionBytes, wire.MaxBlockPayload)
	if len(approvals) < 2 || approvals[0].Base == nil || approvals[0].Base.BaseSize() > limit {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	raw := approvals[0].Base.BaseBytes()
	tx, base, err := wire.ParseNativeXAPTransparentBase(raw, v.native, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(base.BaseBytes(), raw) || !txscript.PlanLocalT(tx) || txscript.NativeTBurn(tx) || !txscript.PlanTOutputs(tx) || len(approvals) > len(tx.TxIn) {
		return nil, indexapi.ErrRequest
	}
	height := v.heads.Native.Height + 1
	prev, err := c.nativeInputs(ctx, v, tx, height)
	if err != nil {
		return nil, err
	}
	fixed := v.fixedGas()
	sats, gas, err := txscript.CheckNativeXAPTransparentTransferBalance(tx, prev, &fixed, height)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]int, len(approvals))
	signers := make([]nativeTSigner, len(approvals))
	for i, a := range approvals {
		if a.Heads != v.heads {
			return nil, indexapi.ErrChanged
		}
		w := a.Wallet
		if w == nil || nilWallet(w.backend) || a.Base == nil || a.Base.WitnessSize() != 0 ||
			a.Base.TxID() != base.TxID() || !bytes.Equal(a.Base.BaseBytes(), raw) ||
			a.GasFee == nil || a.GasFee.Cmp(gas) != 0 || a.SatFee != sats {
			return nil, indexapi.ErrRequest
		}
		if w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
			return nil, indexapi.ErrChanged
		}
		signer, ok := w.backend.(nativeTSigner)
		if !ok {
			return nil, indexapi.ErrUnsupported
		}
		lock, err := nativeLock(w.Address(), 1)
		if err != nil {
			return nil, err
		}
		if _, dup := owners[string(lock)]; dup {
			return nil, indexapi.ErrRequest
		}
		owners[string(lock)] = i
		signers[i] = signer
	}
	positions := make([][]int, len(approvals))
	var payer int
	for i, in := range tx.TxIn {
		owner, ok := owners[string(prev[in.PreviousOutPoint].Output.PkScript)]
		if !ok {
			return nil, indexapi.ErrRequest
		}
		positions[owner] = append(positions[owner], i)
		payer = owner
	}
	for _, group := range positions {
		if len(group) == 0 {
			return nil, indexapi.ErrRequest
		}
	}
	// Only inputs belonging to the final input owner may cover the fees.
	// All actual values and the aggregate range were checked above.
	var available int64
	funds := new(big.Int)
	for _, i := range positions[payer] {
		p := prev[tx.TxIn[i].PreviousOutPoint]
		available += p.Output.Value
		for _, a := range p.Output.Assets {
			if p.Assets[a.Name] == fixed {
				funds.Add(funds, a.Amount.Value)
			}
		}
	}
	if available < sats || funds.Cmp(gas) < 0 {
		return nil, indexapi.ErrRequest
	}
	if err := c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	for i, signer := range signers {
		w := approvals[i].Wallet
		stacks, err := signer.SignNativeTInputs(common.NativeXAPTransparentSignRequest{
			Wallet: w.id, PublicKey: bytes.Clone(w.publicKey), Context: v.native, Base: bytes.Clone(raw),
			TxID: base.TxID(), Previous: prev, HashType: txscript.SigHashDefault, MaxBytes: limit,
		}, slices.Clone(positions[i]))
		if err != nil {
			return nil, err
		}
		if len(stacks) != len(positions[i]) {
			return nil, wire.ErrInvalidNativeXAPFrame
		}
		for j, stack := range stacks {
			if len(stack) != 1 || len(stack[0]) != 64 {
				return nil, wire.ErrInvalidNativeXAPFrame
			}
			tx.TxIn[positions[i][j]].Witness = wire.TxWitness{bytes.Clone(stack[0])}
		}
	}
	full, err := wire.EncodeNativeXAPTransparentFull(tx, v.native, wire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	if full.TxID() != base.TxID() || full.WitnessID() == base.TxID() || !bytes.Equal(full.BaseBytes(), raw) {
		return nil, wire.ErrInvalidNativeXAPFrame
	}
	if err := txscript.CheckNativeXAPTransparentKeyPathSignatures(full.FullBytes(), v.native, wire.TxVersion, base.TxID(), full.WitnessID(), prev, limit); err != nil {
		return nil, err
	}
	if err := c.pinNativeJoint(ctx, v); err != nil {
		return nil, err
	}
	return full, nil
}

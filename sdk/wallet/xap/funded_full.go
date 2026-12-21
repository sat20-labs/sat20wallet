//go:build xapnative

package xap

import (
	ethcommon "github.com/ethereum/go-ethereum/common"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

func checkFundedModes(plan txcore.TieredTransfer) error {
	if singlePrivateMode {
		for _, out := range plan.Outputs {
			if tier := out.FeeTier(); tier != txcore.TierTransparent && tier != txcore.TierFullyHidden {
				return indexapi.ErrUnsupported
			}
		}
	}
	return nil
}

// BuildNativeFundedF proves the exact approved body and signs its transparent
// prevout with the ordinary wallet backend, which rechecks the registered lock.
func (w *HostWallet) BuildNativeFundedF(v txcore.View, slots map[byte]uint32, proof *txcore.NativeFConversion,
	source txcore.NativeFSource, previous map[snwire.OutPoint]snscript.NativeXAPPrevout, plan txcore.TieredTransfer,
	opening txcore.FullNativeOpening, owner *PersonalKeys, pay txcore.DevNativeFRecipient) (*snwire.NativeXAPSemiSpendFull, error) {
	return w.buildNativeFundedF(v, slots, proof, source, previous, plan, opening, owner, pay, nil)
}

func (w *HostWallet) buildNativeFundedF(v txcore.View, slots map[byte]uint32, proof *txcore.NativeFConversion,
	source txcore.NativeFSource, previous map[snwire.OutPoint]snscript.NativeXAPPrevout, plan txcore.TieredTransfer,
	opening txcore.FullNativeOpening, owner *PersonalKeys, pay txcore.DevNativeFRecipient, back *txcore.DevNativeFRecipient) (*snwire.NativeXAPSemiSpendFull, error) {
	defer clear(pay.Seed[:])
	if err := checkFundedModes(plan); err != nil {
		return nil, err
	}
	if proof == nil || owner == nil || owner.Universe != v.Context.Universe || pay.SpendChain != v.Context.Chain || len(previous) != 2 {
		return nil, indexapi.ErrRequest
	}
	budget := proof.Budget()
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	recipients := []txcore.Recipient{pay.Recipient}
	var body []byte
	var err error
	if back != nil {
		defer clear(back.Seed[:])
		recipients = append(recipients, back.Recipient)
		body, err = txcore.EncodeFundedSplit(v, plan, limit, owner.SenderRecovery, pay, *back)
	} else {
		body, err = txcore.EncodeFullNativeOutput(v, plan, limit, pay.Recipient, pay.Seed, owner.SenderRecovery, pay.Assets)
	}
	if err != nil {
		return nil, err
	}
	return w.authorizeFundedF(v, slots, proof, source, previous, plan, body, opening, owner, recipients, nil)
}

func (w *HostWallet) authorizeFundedF(v txcore.View, slots map[byte]uint32, proof *txcore.NativeFConversion,
	source txcore.NativeFSource, previous map[snwire.OutPoint]snscript.NativeXAPPrevout, plan txcore.TieredTransfer,
	body []byte, opening txcore.FullNativeOpening, owner *PersonalKeys, recipients []txcore.Recipient, lock []byte) (*snwire.NativeXAPSemiSpendFull, error) {
	if w == nil || nilWallet(w.backend) || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId ||
		proof == nil || owner == nil || owner.Universe != v.Context.Universe || len(previous) != len(plan.Inputs) {
		return nil, indexapi.ErrRequest
	}
	budget := proof.Budget()
	limit := min(budget.Bytes, indexapi.MaxSignedTransactionBytes)
	raw, err := txcore.NativeFPaymentBase(v, body, slots, budget, lock)
	if err != nil {
		return nil, err
	}
	chain, err := envelope.EncodeChainTag(v.Context.Chain)
	if err != nil {
		return nil, err
	}
	ctx := snwire.NativeXAPContext{Universe: v.Context.Universe, ExecChain: chain}
	slot, err := xwire.ResolveChainSlot(slots, v.Context.Chain)
	if err != nil {
		return nil, err
	}
	_, base, err := snwire.ParseNativeXAPSpendBase(raw, ctx, snwire.TxVersion, limit)
	if err != nil {
		return nil, err
	}
	in, err := snscript.PrepNativeFConvertInputs(raw, ctx, previous, source, slot, limit)
	if err != nil {
		return nil, err
	}
	witness, err := proof.ProveFundedRows(v, in, body, opening, owner.SpendSecret, recipients, owner.SenderRecovery)
	if err != nil {
		return nil, err
	}
	return signNativeFConvert(w, v, slots, proof, source, previous, base, ctx, slot, limit, plan.Fee, witness)
}

// BuildETHFundedF constructs calldata for the ordinary Ethereum payment wallet.
// The returned bytes still require the host wallet's signed self-publication.
func (w *HostWallet) BuildETHFundedF(v txcore.View, proof *txcore.NativeFConversion, source txcore.FullNativePrevious,
	public txcore.FullNativePublicInput, plan txcore.TieredTransfer, opening txcore.FullNativeOpening,
	owner *PersonalKeys, pay txcore.DevNativeFRecipient) ([]byte, error) {
	defer clear(pay.Seed[:])
	if err := checkFundedModes(plan); err != nil {
		return nil, err
	}
	if w == nil || proof == nil || owner == nil || owner.Universe != v.Context.Universe || pay.SpendChain != v.Context.Chain {
		return nil, indexapi.ErrRequest
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	locked, err := txcore.DecodeEthereumEOACondition(v.Context.Chain, public.Output)
	if err != nil || ethcommon.HexToAddress(address) != ethcommon.Address(locked) {
		return nil, indexapi.ErrRequest
	}
	budget := proof.Budget()
	body, err := txcore.EncodeFullNativeOutput(v, plan, budget.Bytes, pay.Recipient, pay.Seed, owner.SenderRecovery, pay.Assets)
	if err != nil {
		return nil, err
	}
	in, err := txcore.HostedFundedFInputs(v, source, []txcore.FullNativePublicInput{public}, body, budget)
	if err != nil {
		return nil, err
	}
	witness, err := proof.ProveFundedF(v, in, body, opening, owner.SpendSecret, pay.Recipient, owner.SenderRecovery)
	if err != nil {
		return nil, err
	}
	e := envelope.Envelope{Operation: envelope.Transfer, Data: body, Authorization: witness.AuthTag[:], Proofs: witness.Proof[:]}
	return envelope.Encode(e, budget.Bytes)
}

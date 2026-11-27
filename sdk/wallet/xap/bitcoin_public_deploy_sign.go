package xap

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// signRegtestBitcoinPublicDeploy is a development-only handoff for the first
// ordinary DEPLOY funded entirely by accepted fixed BTC Gas MINT outputs.
// The caller must already own the isolated, opted-in regtest service (its
// startup flag is not in the public identity), the authorized unlocked
// subaccount and the approval of these exact unsigned bytes and native fee.
// Inputs must not be mutated during the call. Facts are read here, never
// accepted from the caller. This does not reserve inputs or ticker, submit,
// or give an XAP acceptance result. No signed bytes are returned on failure.
func (c *IndexClient) signRegtestBitcoinPublicDeploy(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, base *wire.MsgTx, approvedUnsigned []byte, terms asset.PublicDeployTerms,
	funding []BitcoinFeeInput, gasInputs []envelope.OutPoint, change *txcore.TieredTransferOutput,
	changeVout *uint32, hostFeeSat int64) ([]byte, envelope.TxID, error) {
	fail := func(err error) ([]byte, envelope.TxID, error) { return nil, envelope.TxID{}, err }
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || wallet == nil || nilWallet(wallet.backend) || base == nil || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || q.Validate() != nil || len(base.TxOut) == 0 ||
		len(funding) == 0 || len(funding) > indexapi.MaxItems || len(base.TxIn) != len(funding) || len(gasInputs) != len(funding) ||
		len(approvedUnsigned) == 0 || len(approvedUnsigned) > indexapi.MaxSignedTransactionBytes ||
		n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes {
		return fail(indexapi.ErrRequest)
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil || n.Policy == nil || n.Policy.Instance() != (envelope.Context{Universe: u, Chain: btc}) {
		return fail(indexapi.ErrInstance)
	}
	for _, in := range base.TxIn {
		if in == nil || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return fail(indexapi.ErrRequest)
		}
	}
	for _, out := range base.TxOut {
		if out == nil {
			return fail(indexapi.ErrRequest)
		}
	}
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return fail(indexapi.ErrTooLarge)
	}
	// Freeze every caller-owned value used after the first read of the live
	// state. The existing codec detaches the reviewed terms and Gas change.
	base, approvedUnsigned = base.Copy(), bytes.Clone(approvedUnsigned)
	snapshot := *q.ExpectedView
	snapshot.Chains = slices.Clone(snapshot.Chains)
	q.ExpectedView = &snapshot
	n.Slots = maps.Clone(n.Slots)
	owned := make([]BitcoinFeeInput, len(funding))
	left := indexapi.MaxFeeTransactionBytes
	for i, f := range funding {
		if len(f.PreviousTransaction) == 0 || len(f.PreviousTransaction) > left {
			return fail(indexapi.ErrTooLarge)
		}
		left -= len(f.PreviousTransaction)
		owned[i] = BitcoinFeeInput{PreviousTransaction: bytes.Clone(f.PreviousTransaction), OutputIndex: f.OutputIndex}
	}
	if changeVout != nil {
		vout := *changeVout
		changeVout = &vout
	}
	raw, err := txcore.PackBTCPublicDeploy(n.Policy.Instance(), terms, gasInputs, change, changeVout, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	outer, err := envelope.Decode(raw, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	plan, err := txcore.ParseBTCPublicDeploy(outer, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	terms, gasInputs, change = plan.Terms(), plan.GasInputs(), plan.Change()

	before, err := c.ReadRegtestBitcoinPublicDeployInputs(ctx, q, n, base, owned, gasInputs, wallet)
	if err != nil {
		return fail(err)
	}
	want, err := BuildRegtestBitcoinPublicDeploy(base, terms, before.TermsView, n.Budget, before.Previous,
		change, changeVout, wallet, owned, before.Snapshot, before.HostFacts, hostFeeSat)
	if err != nil {
		return fail(err)
	}
	var checked bytes.Buffer
	if err := want.SerializeNoWitness(&checked); err != nil || !bytes.Equal(approvedUnsigned, checked.Bytes()) {
		return fail(indexapi.ErrRequest)
	}
	name, err := c.Names(ctx, indexapi.NameRequest{Query: q, Name: terms.Ticker, TickerOnly: true})
	if err != nil {
		return fail(err) // a typed occupied name can return unsupported, not an empty result
	}
	if len(name.Items) != 0 {
		return fail(errors.New("Bitcoin public deploy ticker is already registered"))
	}
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return fail(err)
	}
	fund, err := readBTCFees(owned, script)
	if err != nil {
		return fail(err)
	}
	if err := c.current(ctx, snapshot); err != nil {
		return fail(err)
	}
	key := wallet.backend.GetPubKey()
	if key == nil || !bytes.Equal(key.SerializeCompressed(), wallet.publicKey) || wallet.backend.GetAddress() != wallet.address ||
		wallet.backend.GetWalletId() != wallet.id || wallet.backend.GetSubAccount() != wallet.id.SubAccountId {
		return fail(indexapi.ErrInstance)
	}
	wantH := want.TxHash()
	final, err := signBTCExact(ctx, wallet, want, fund)
	if err != nil {
		return fail(err)
	}
	if final.TxHash() != wantH {
		return fail(indexapi.ErrRequest)
	}
	// Run the same ordered Live and native gettxout observations again. A
	// stable indexed head alone cannot detect a mempool spend at that head.
	// Always pass the original unsigned base so no witness leaves the wallet.
	after, err := c.ReadRegtestBitcoinPublicDeployInputs(ctx, q, n, base, owned, gasInputs, wallet)
	if err != nil {
		return fail(err)
	}
	if !after.Snapshot.Equal(before.Snapshot) || after.TermsView.Policy.GasRef != before.TermsView.Policy.GasRef ||
		after.TermsView.NativeDeployments["gas"] != before.TermsView.NativeDeployments["gas"] ||
		!reflect.DeepEqual(after.Previous, before.Previous) || !reflect.DeepEqual(after.HostFacts, before.HostFacts) {
		return fail(indexapi.ErrChanged)
	}
	var signed bytes.Buffer
	if err := final.Serialize(&signed); err != nil {
		return fail(err)
	}
	if signed.Len() > indexapi.MaxSignedTransactionBytes {
		return fail(indexapi.ErrTooLarge)
	}
	return signed.Bytes(), wantH, nil
}

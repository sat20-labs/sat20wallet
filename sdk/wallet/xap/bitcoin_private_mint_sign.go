package xap

import (
	"bytes"
	"context"
	"maps"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// signRegtestBitcoinMintDraft signs only the development flow's complete
// independently approved unsigned transaction, including the carrier. The
// caller must have approval for the pinned unlocked account and exact bytes,
// the previously authenticated change source, and the paired Base and proof
// from the local exact constructor. Neither the unsigned bytes nor the native
// signature establish proof validity or admission. Do not mutate inputs during
// the call. This does not reserve funding, submit, or return any W or XAP P.
func (c *IndexClient) signRegtestBitcoinMintDraft(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, plan btcMintReview, source btcPrivateMintGasSource,
	approvedUnsigned, completedBase, proof []byte, sender [32]byte) ([]byte, envelope.TxID, error) {
	defer clear(sender[:])
	fail := func(err error) ([]byte, envelope.TxID, error) { return nil, envelope.TxID{}, err }
	if c == nil || ctx == nil || wallet == nil || nilWallet(wallet.backend) || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || q.Validate() != nil || len(approvedUnsigned) == 0 ||
		plan.deployment.Issued == nil || plan.deployment.Terms.Supply == nil || plan.deployment.Terms.MintAmount == nil ||
		len(source.funding.PreviousTransaction) == 0 || len(source.facts.HostFacts.Inputs) != 1 {
		return fail(indexapi.ErrRequest)
	}
	if len(approvedUnsigned) > indexapi.MaxSignedTransactionBytes || len(source.funding.PreviousTransaction) > indexapi.MaxFeeTransactionBytes {
		return fail(indexapi.ErrTooLarge)
	}
	snapshot := *q.ExpectedView
	snapshot.Chains = slices.Clone(snapshot.Chains)
	q.ExpectedView = &snapshot
	n.Slots = maps.Clone(n.Slots)
	approved := bytes.Clone(approvedUnsigned)
	plan.deployment.Issued = new(big.Int).Set(plan.deployment.Issued)
	plan.deployment.Terms.Supply = new(big.Int).Set(plan.deployment.Terms.Supply)
	plan.deployment.Terms.MintAmount = new(big.Int).Set(plan.deployment.Terms.MintAmount)
	source.funding.PreviousTransaction = bytes.Clone(source.funding.PreviousTransaction)
	before := source.facts.HostFacts
	before.Inputs = slices.Clone(before.Inputs)
	before.Inputs[0].PkScript = bytes.Clone(before.Inputs[0].PkScript)
	source.facts.HostFacts = before
	account := *wallet
	account.publicKey = bytes.Clone(account.publicKey)
	checkAccount := func() bool {
		key := account.backend.GetPubKey()
		return key != nil && bytes.Equal(key.SerializeCompressed(), account.publicKey) &&
			account.backend.GetAddress() == account.address && account.backend.GetWalletId() == account.id &&
			account.backend.GetSubAccount() == account.id.SubAccountId
	}
	script, err := btcWalletScript(&account, &chaincfg.RegressionNetParams)
	if err != nil {
		return fail(err)
	}
	fund, err := readBTCFees([]BitcoinFeeInput{source.funding}, script)
	if err != nil {
		return fail(err)
	}
	// The accepted-change readers provide the original parent without witness.
	// Use those very bytes for the fee checks and the PSBT previous output.
	var parent bytes.Buffer
	if err := fund.txs[0].SerializeNoWitness(&parent); err != nil || !bytes.Equal(parent.Bytes(), source.funding.PreviousTransaction) {
		return fail(indexapi.ErrRequest)
	}
	// The binder rebuilds the carrier and exact native fee from this funding,
	// and ends by checking issuance, spend status and the entire pinned view.
	var rebuilt []byte
	switch plan.tier {
	case txcore.TierTransparent:
		if len(completedBase) != 0 || len(proof) != 0 {
			return fail(indexapi.ErrRequest)
		}
		rebuilt, err = c.bindRegtestBitcoinTransparentMintUnsigned(ctx, q, n, plan, source, &account)
	case txcore.TierAssetHidden, txcore.TierFullyHidden:
		rebuilt, err = c.bindRegtestBitcoinPrivateMintUnsigned(ctx, q, n, plan, source, &account, completedBase, proof, sender)
	default:
		return fail(indexapi.ErrUnsupported)
	}
	if err != nil {
		return fail(err)
	}
	if !bytes.Equal(rebuilt, approved) {
		return fail(indexapi.ErrRequest)
	}
	want := wire.NewMsgTx(wire.TxVersion)
	r := bytes.NewReader(rebuilt)
	if err := want.Deserialize(r); err != nil || r.Len() != 0 {
		return fail(indexapi.ErrRequest)
	}
	if !checkAccount() {
		return fail(indexapi.ErrInstance)
	}
	wantH := want.TxHash()
	final, err := signBTCExact(ctx, &account, want, fund)
	if err != nil {
		return fail(err)
	}
	var raw bytes.Buffer
	if err := final.SerializeNoWitness(&raw); err != nil || !bytes.Equal(raw.Bytes(), approved) || final.TxHash() != wantH {
		return fail(indexapi.ErrRequest)
	}
	raw.Reset()
	if err := final.Serialize(&raw); err != nil {
		return fail(err)
	}
	if raw.Len() > indexapi.MaxSignedTransactionBytes {
		return fail(indexapi.ErrTooLarge)
	}

	// Re-observe the same accepted issuance and selected H:vout after signing.
	// The index is never sent this draft or its signature.
	after, err := c.readRegtestBitcoinPublicMintIssuance(ctx, q, n, plan.deployID)
	if err != nil {
		return fail(err)
	}
	if !reflect.DeepEqual(after, plan.deployment) {
		return fail(indexapi.ErrChanged)
	}
	id := fund.points[0]
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: before.Chain, IDs: []string{id.String()}}); err != nil {
		return fail(err)
	}
	native, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: before.HostQuery, Inputs: []indexapi.FeeInput{
		{PreviousTransaction: source.funding.PreviousTransaction, OutputIndex: source.funding.OutputIndex},
	}})
	if err != nil {
		return fail(err)
	}
	if !reflect.DeepEqual(native, before) {
		return fail(indexapi.ErrChanged)
	}
	if err := c.current(ctx, snapshot); err != nil {
		return fail(err)
	}
	if !checkAccount() {
		return fail(indexapi.ErrInstance)
	}
	return raw.Bytes(), wantH, nil
}


// SignRegtestBitcoinMint signs an independently approved exact draft
// using the existing pinned issuance and funding rechecks. No seed or sender
// secret is stored in the draft; the caller supplies the local sender key.
// A successful native signature does not establish XAP acceptance.
func (c *IndexClient) SignRegtestBitcoinMint(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, draft *RegtestBitcoinMintDraft, approvedUnsigned []byte, sender [32]byte) ([]byte, envelope.TxID, error) {
	defer clear(sender[:])
	if draft == nil || q.ExpectedView == nil || !draft.source.facts.Snapshot.Equal(*q.ExpectedView) ||
		!bytes.Equal(draft.unsigned, approvedUnsigned) || draft.plan.tier != draft.plan.deployment.Terms.MintOutputTier() {
		return nil, envelope.TxID{}, indexapi.ErrRequest
	}
	return c.signRegtestBitcoinMintDraft(ctx, q, n, wallet, draft.plan, draft.source,
		approvedUnsigned, draft.completedBase, draft.proof, sender)
}

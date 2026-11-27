package xap

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"math/big"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// signRegtestBitcoinPaidMintInitial is a development-only handoff for the
// first permissionless T mint, funded by the selected DEPLOY's sole physical
// Gas change. The caller must already control the isolated opted-in service,
// the authorized unlocked subaccount, and approval of the exact unsigned
// bytes, deployment terms and native fee. This helper does not establish
// those permissions or accept caller-provided issuance or funding facts.
// No other native funding, reservation, retry, submission or XAP acceptance.
// Do not mutate inputs during the call. Failure returns no signed bytes.
func (c *IndexClient) signRegtestBitcoinPaidMintInitial(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, base *wire.MsgTx, approvedUnsigned []byte, deployP envelope.TxID, terms asset.PublicDeployTerms,
	gasID envelope.OutPoint, deployOriginal []byte, routing txcore.BTCPaidMintRouting, hostFeeSat int64) ([]byte, envelope.TxID, error) {
	fail := func(err error) ([]byte, envelope.TxID, error) { return nil, envelope.TxID{}, err }
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || wallet == nil || nilWallet(wallet.backend) || base == nil || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || q.Validate() != nil || len(base.TxIn) != 1 || len(base.TxOut) == 0 ||
		deployP == (envelope.TxID{}) || gasID.Hash == (envelope.TxID{}) || len(deployOriginal) == 0 ||
		len(deployOriginal) > indexapi.MaxFeeTransactionBytes || len(approvedUnsigned) == 0 ||
		len(approvedUnsigned) > indexapi.MaxSignedTransactionBytes || n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes ||
		hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi {
		return fail(indexapi.ErrRequest)
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	xctx := envelope.Context{Universe: u, Chain: btc}
	if err != nil || n.Policy == nil || n.Policy.Instance() != xctx {
		return fail(indexapi.ErrInstance)
	}
	in := base.TxIn[0]
	if in == nil || in.PreviousOutPoint != gasID || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
		return fail(indexapi.ErrRequest)
	}
	for _, out := range base.TxOut {
		if out == nil {
			return fail(indexapi.ErrRequest)
		}
	}
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes || terms.Supply != nil && (terms.Supply.BitLen()+7)/8 > n.Budget.Bytes {
		return fail(indexapi.ErrTooLarge)
	}
	chain, err := terms.MintChainFor(btc)
	if err != nil || chain != btc || terms.SelfMint || terms.Validate(btc) != nil {
		return fail(indexapi.ErrUnsupported)
	}

	// Freeze the reviewed candidate and its specific DEPLOY terms, which
	// are not repeated in the ticker-only mint intent. Detach the same pin,
	// original funding and explicit payout routes for both observations.
	base, approvedUnsigned = base.Copy(), bytes.Clone(approvedUnsigned)
	terms.MintChain = chain // normalize the omitted chain to the actual BTC tag
	terms.Supply, terms.MintAmount = new(big.Int).Set(terms.Supply), new(big.Int).Set(terms.MintAmount)
	snapshot := *q.ExpectedView
	snapshot.Chains = slices.Clone(snapshot.Chains)
	q.ExpectedView = &snapshot
	n.Slots = maps.Clone(n.Slots)
	original := bytes.Clone(deployOriginal)
	if routing.ChangeVout != nil {
		vout := *routing.ChangeVout
		routing.ChangeVout = &vout
	}

	deployment, before, err := c.ReadRegtestBitcoinPaidMintInitialIssuance(ctx, q, n, deployP, gasID, original, wallet)
	if err != nil {
		return fail(err)
	}
	if deployment.Host != (txcore.NativeDeployment{HostChain: btc, HostTxID: gasID.Hash.String()}) ||
		deployment.Issued == nil || deployment.Issued.Sign() != 0 || !reflect.DeepEqual(deployment.Terms, terms) ||
		!before.Snapshot.Equal(snapshot) || before.TermsView.Context != xctx || len(before.Previous) != 1 || before.Previous[0].ID != gasID {
		return fail(indexapi.ErrChanged)
	}
	gasInputs := []envelope.OutPoint{gasID}
	want, err := BuildRegtestBitcoinPaidMint(base, xctx, terms.Ticker, gasInputs, routing, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	var approved bytes.Buffer
	if err := want.SerializeNoWitness(&approved); err != nil || !bytes.Equal(approvedUnsigned, approved.Bytes()) {
		return fail(indexapi.ErrRequest)
	}
	// Reuse the shared issuance/window and exact Gas arithmetic against the
	// reviewed unsigned layout. Signature and inclusion evidence are separate.
	if _, err := txcore.CheckBTCPublicPaidMintTerms(before.TermsView, deployment, terms.Ticker, gasInputs, before.Previous,
		want, uint32(len(want.TxOut)-1), routing, n.Budget); err != nil {
		return fail(err)
	}
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return fail(err)
	}
	fund, err := readBTCFees([]BitcoinFeeInput{{PreviousTransaction: original, OutputIndex: gasID.Index}}, script)
	if err != nil {
		return fail(err)
	}
	var totalOut int64
	for _, out := range want.TxOut {
		totalOut += out.Value // already bounded by the builder, including its zero-sat carrier
	}
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return fail(errors.New("Bitcoin paid mint does not match the reviewed native fee"))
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
	// Re-read the zero-issuance prefix and native funding on the same pin.
	// The reader sends only original non-witness bytes, never this signature.
	afterDeploy, after, err := c.ReadRegtestBitcoinPaidMintInitialIssuance(ctx, q, n, deployP, gasID, original, wallet)
	if err != nil {
		return fail(err)
	}
	if !after.Snapshot.Equal(before.Snapshot) || !reflect.DeepEqual(afterDeploy, deployment) ||
		after.TermsView.Policy.GasRef != before.TermsView.Policy.GasRef ||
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

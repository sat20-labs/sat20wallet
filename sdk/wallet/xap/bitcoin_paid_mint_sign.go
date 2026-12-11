package xap

import (
	"bytes"
	"context"
	"reflect"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// Rebuild the exact reviewed T mint against the same accepted deployment
// and independently selected Gas source as the M/F path. The common signer
// rechecks the accepted issuance, source and account after signing too.
func (c *IndexClient) bindRegtestBitcoinTransparentMintUnsigned(ctx context.Context, q indexapi.Query, n CompactNetwork,
	plan btcMintReview, source btcPrivateMintGasSource, wallet *HostWallet) ([]byte, error) {

	if c == nil || ctx == nil || wallet == nil || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || q.Validate() != nil ||
		plan.tier != txcore.TierTransparent || plan.deployID == (envelope.TxID{}) ||
		plan.fee == nil || plan.fee.Sign() <= 0 || plan.extra == nil || plan.extra.Sign() != 0 ||
		plan.hostFeeSat <= 0 || plan.hostFeeSat > btcutil.MaxSatoshi ||
		len(plan.unsignedNative) == 0 || len(plan.unsignedNative) > indexapi.MaxSignedTransactionBytes ||
		n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	snapshot := *q.ExpectedView
	prev, err := source.fullNativeInput(snapshot, n)
	if err != nil {
		return nil, err
	}
	v := source.facts.TermsView
	deployment, err := c.readRegtestBitcoinPublicMintIssuance(ctx, q, n, plan.deployID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(deployment, plan.deployment) ||
		deployment.Terms.CheckMintMode(txcore.TierTransparent) != nil ||
		v.NativeDeployments[deployment.Terms.Ticker] != deployment.Host {
		return nil, indexapi.ErrChanged
	}
	var native wire.MsgTx
	r := bytes.NewReader(plan.unsignedNative)
	if err := native.Deserialize(r); err != nil || r.Len() != 0 ||
		len(native.TxIn) != 1 || native.TxIn[0] == nil ||
		native.TxIn[0].PreviousOutPoint != prev.ID || len(native.TxIn[0].Witness) != 0 ||
		len(native.TxIn[0].SignatureScript) != 0 {
		return nil, indexapi.ErrRequest
	}
	var original bytes.Buffer
	if err := native.SerializeNoWitness(&original); err != nil || !bytes.Equal(original.Bytes(), plan.unsignedNative) {
		return nil, indexapi.ErrRequest
	}
	routing, err := transparentMintRouting(plan.routes, len(native.TxOut))
	if err != nil {
		return nil, err
	}
	ids := []envelope.OutPoint{prev.ID}
	amounts, err := txcore.PlanBTCPaidMintAmounts(v, deployment.Terms, ids, source.facts.Previous, routing, n.Budget)
	if err != nil {
		return nil, err
	}
	tx, err := BuildRegtestBitcoinPaidMint(&native, v.Context, deployment.Terms.Ticker, ids, routing, amounts, n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	if deployment.Terms.SelfMint {
		if len(source.facts.Previous) != 1 || !bytes.Equal(deployment.IssuerPkScript, source.facts.Previous[0].Output.PublicCondition) || len(deployment.IssuerPkScript) == 0 {
			return nil, indexapi.ErrRequest
		}
		deployment.SelfMintAuthorized = true
	}
	payout, err := txcore.CheckBTCPublicPaidMintTerms(v, deployment, deployment.Terms.Ticker, ids,
		source.facts.Previous, tx, uint32(len(tx.TxOut)-1), routing, n.Budget)
	if err != nil {
		return nil, err
	}
	if payout.Fee == nil || payout.Fee.Cmp(plan.fee) != 0 {
		return nil, indexapi.ErrChanged
	}
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	fund, err := readBTCFees([]BitcoinFeeInput{source.funding}, script)
	if err != nil {
		return nil, err
	}
	var totalOut int64
	for _, out := range tx.TxOut {
		totalOut += out.Value // bounded by the shared native builder
	}
	if fund.points[0] != prev.ID || totalOut > fund.total || fund.total-totalOut != plan.hostFeeSat {
		return nil, indexapi.ErrRequest
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: v.Context.Chain, IDs: []string{prev.ID.String()}}); err != nil {
		return nil, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: source.facts.HostFacts.HostQuery,
		Inputs: []indexapi.FeeInput{{PreviousTransaction: source.funding.PreviousTransaction, OutputIndex: source.funding.OutputIndex}}})
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(facts, source.facts.HostFacts) {
		return nil, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return nil, err
	}
	var unsigned bytes.Buffer
	if err := tx.SerializeNoWitness(&unsigned); err != nil {
		return nil, err
	}
	return unsigned.Bytes(), nil
}

package xap

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// SignRegtestBitcoinPaidMintTransfer is a development-only handoff for the
// controlled local T fixture. Only the two real outputs of its one accepted
// MINT are spent, in business-then-Gas order, by the same authorized wallet A.
// The whole business batch goes to the separately approved regtest address B;
// the separate physical Gas remainder returns to A. B does not sign.
// The caller owns the isolated opted-in service, authorized unlocked wallet
// and exact unsigned approval. This does not prove those permissions, reserve
// coins, select fees, submit, or assert acceptance. Do not mutate arguments
// during the call. Failure returns no signed bytes.
func (c *IndexClient) SignRegtestBitcoinPaidMintTransfer(ctx context.Context, q indexapi.Query, n CompactNetwork,
	wallet *HostWallet, recipientAddress string, base *wire.MsgTx, approvedUnsigned, body []byte, vouts [2]uint32,
	mintedID, changeID envelope.OutPoint, originalMint, originalDeploy []byte, hostFeeSat int64) ([]byte, envelope.TxID, error) {
	fail := func(err error) ([]byte, envelope.TxID, error) { return nil, envelope.TxID{}, err }
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || wallet == nil || nilWallet(wallet.backend) || q.ExpectedView == nil ||
		q.Scope.Normalized() != indexapi.Live || q.Validate() != nil || base == nil || len(base.TxIn) != 2 || len(base.TxOut) != 2 ||
		mintedID.Hash == (envelope.TxID{}) || mintedID.Hash != changeID.Hash || mintedID == changeID ||
		vouts[0] >= 2 || vouts[1] >= 2 || vouts[0] == vouts[1] || n.Budget.Bytes <= 0 || n.Budget.Bytes > indexapi.MaxBytes ||
		len(body) == 0 || len(body) > n.Budget.Bytes || len(approvedUnsigned) == 0 || len(approvedUnsigned) > indexapi.MaxSignedTransactionBytes ||
		len(originalMint) == 0 || len(originalDeploy) == 0 || len(originalMint) > indexapi.MaxSignedTransactionBytes ||
		len(originalDeploy) > indexapi.MaxSignedTransactionBytes || hostFeeSat <= 0 || hostFeeSat > btcutil.MaxSatoshi {
		return fail(indexapi.ErrRequest)
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	xctx := envelope.Context{Universe: u, Chain: btc}
	if err != nil || n.Policy == nil || n.Policy.Instance() != xctx {
		return fail(indexapi.ErrInstance)
	}
	ids := [2]envelope.OutPoint{mintedID, changeID}
	for i, in := range base.TxIn {
		if in == nil || in.PreviousOutPoint != ids[i] || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return fail(indexapi.ErrRequest)
		}
	}
	network := &chaincfg.RegressionNetParams
	sender, err := btcWalletScript(wallet, network)
	if err != nil {
		return fail(err)
	}
	address, err := btcutil.DecodeAddress(recipientAddress, network)
	if err != nil || !address.IsForNet(network) {
		return fail(indexapi.ErrRequest)
	}
	recipient, err := txscript.PayToAddrScript(address)
	if err != nil || !txscript.IsPayToTaproot(recipient) || bytes.Equal(sender, recipient) {
		return fail(indexapi.ErrRequest)
	}
	locks := [2][]byte{recipient, sender}
	for i, vout := range vouts {
		out := base.TxOut[vout]
		if out == nil || out.Value <= 0 || !bytes.Equal(out.PkScript, locks[i]) {
			return fail(indexapi.ErrRequest)
		}
	}
	if base.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return fail(indexapi.ErrTooLarge)
	}

	// Detach the authorized plan, its same-chain source history, and the
	// exact view before any live read. Nothing here chooses a new route.
	base, approvedUnsigned, body = base.Copy(), bytes.Clone(approvedUnsigned), bytes.Clone(body)
	originalMint, originalDeploy = bytes.Clone(originalMint), bytes.Clone(originalDeploy)
	snapshot := *q.ExpectedView
	snapshot.Chains = slices.Clone(snapshot.Chains)
	q.ExpectedView = &snapshot
	n.Slots = maps.Clone(n.Slots)
	before, err := c.ReadRegtestBitcoinPaidMintTransferInputs(ctx, q, n, mintedID, changeID, originalMint, originalDeploy)
	if err != nil {
		return fail(err)
	}
	if !before.Snapshot.Equal(snapshot) || before.TermsView.Context != xctx || len(before.Previous) != len(ids) {
		return fail(indexapi.ErrChanged)
	}

	want, err := BuildRegtestBitcoinTransfer(base, xctx, body, vouts[:], nil, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	var approved bytes.Buffer
	if err := want.SerializeNoWitness(&approved); err != nil || !bytes.Equal(approvedUnsigned, approved.Bytes()) {
		return fail(indexapi.ErrRequest)
	}
	// The only two pre-existing outputs are the reviewed P2TR locks. The
	// builder appended exactly one carrier without modifying them or any vin.
	const carrier = 2
	if len(want.TxOut) != carrier+1 || want.TxOut[carrier] == nil || want.TxOut[carrier].Value != 0 {
		return fail(indexapi.ErrRequest)
	}
	payload, found, err := chainindex.OPReturn(want.TxOut[carrier].PkScript, n.Budget.Bytes)
	if err != nil || !found {
		return fail(indexapi.ErrRequest)
	}
	transfer, err := txcore.DecodeTieredTransfer(body, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	if len(transfer.Inputs) != len(ids) || len(transfer.Outputs) != len(locks) {
		return fail(indexapi.ErrUnsupported)
	}
	for i, p := range before.Previous {
		id := transfer.Inputs[i].PreviousOutPoint
		out := transfer.Outputs[i]
		if id.Hash == (envelope.TxID{}) || id != ids[i] || p.Record.ID != id || !p.Physical || !bytes.Equal(p.PkScript, sender) ||
			out.Tier != txcore.TierTransparent || out.SpendChain != btc || !bytes.Equal(out.PublicCondition, locks[i]) ||
			len(out.PublicAssets) != 1 || len(p.Record.Output.PublicAssets) != 1 {
			return fail(indexapi.ErrUnsupported)
		}
		source, dest := p.Record.Output.PublicAssets[0], out.PublicAssets[0]
		if dest.Ticker != source.Ticker || dest.Amount == nil || dest.Amount.Sign() <= 0 ||
			(i == 0 && (source.Ticker == "gas" || source.Amount == nil || dest.Amount.Cmp(source.Amount) != 0)) ||
			(i == 1 && source.Ticker != "gas") {
			return fail(indexapi.ErrRequest)
		}
	}
	// Verify the selected real deployment and the exact Gas remainder from
	// this actual raw carrier; no legacy AssetKey, private proof or fee guess.
	if _, err := txcore.VerifyBTCLocalTransparentTransfer(before.TermsView, before.Previous, payload, n.Budget); err != nil {
		return fail(err)
	}
	// Reconstruct the complete common T output vector from the reviewed
	// native transaction and the authenticated historical deployments.
	reviewed, err := txcore.ReconstructBTCTransparentTransaction(want, carrier, xctx, before.Precisions, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	reviewedFrame, err := reviewed.BuildFrame(nil, n.Budget.Bytes, false)
	if err != nil {
		return fail(err)
	}
	reviewedP, err := reviewed.HostedTxHash(xctx, btc, want.TxHash().String(), n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	fund, err := readBTCFees([]BitcoinFeeInput{{PreviousTransaction: originalMint, OutputIndex: mintedID.Index},
		{PreviousTransaction: originalMint, OutputIndex: changeID.Index}}, sender)
	if err != nil {
		return fail(err)
	}
	totalOut := want.TxOut[0].Value + want.TxOut[1].Value // bounded by the builder; carrier is zero sats
	if totalOut > fund.total || fund.total-totalOut != hostFeeSat {
		return fail(errors.New("Bitcoin paid mint transfer does not match the reviewed native fee"))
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
	// Re-read just the original public parents. Even without a new block, an
	// input may have been consumed in the mempool during signing.
	after, err := c.ReadRegtestBitcoinPaidMintTransferInputs(ctx, q, n, mintedID, changeID, originalMint, originalDeploy)
	if err != nil {
		return fail(err)
	}
	if !after.Snapshot.Equal(before.Snapshot) || after.TermsView.Policy.GasRef != before.TermsView.Policy.GasRef ||
		!maps.Equal(after.TermsView.NativeDeployments, before.TermsView.NativeDeployments) ||
		!maps.Equal(after.Precisions, before.Precisions) ||
		!reflect.DeepEqual(after.Previous, before.Previous) || !reflect.DeepEqual(after.HostFacts, before.HostFacts) {
		return fail(indexapi.ErrChanged)
	}
	// The actual signed native transaction and reauthenticated precision
	// must yield exactly the Base and P reviewed before signing. Returning
	// the native H below does not substitute H for the XAP action identity.
	actual, err := txcore.ReconstructBTCTransparentTransaction(final, carrier, xctx, after.Precisions, n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	actualFrame, err := actual.BuildFrame(nil, n.Budget.Bytes, false)
	if err != nil {
		return fail(err)
	}
	actualP, err := actual.HostedTxHash(xctx, btc, wantH.String(), n.Budget.Bytes)
	if err != nil {
		return fail(err)
	}
	if actualP != reviewedP || !bytes.Equal(actualFrame.BaseBytes(), reviewedFrame.BaseBytes()) {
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

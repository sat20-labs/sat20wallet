package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// ReadRegtestBitcoinPaidMintDeployGas reads one selected physical Gas change
// from a current ordinary BTC DEPLOY, for the first same-chain paid MINT.
// original is that DEPLOY's Bitcoin transaction, not a claimed Gas amount or
// a claim that it was accepted. The selected H:vout must belong to the pinned
// wallet's public BIP86 script and the DEPLOY must already be mature in the
// given live view. The indexer, not the native transaction, establishes XAP
// acceptance. There is no fallback to a short Gas MINT or another output.
//
// The result contains one previous record and its native fee facts. It does
// not prove a historical native witness, attest other assets are absent,
// reserve the output, select other funding, check issuance, or authorize
// signing. It does not call the wallet backend. Do not mutate arguments while
// the reads are in progress.
func (c *IndexClient) ReadRegtestBitcoinPaidMintDeployGas(ctx context.Context, q indexapi.Query, n CompactNetwork,
	id envelope.OutPoint, original []byte, wallet *HostWallet) (BitcoinPublicDeployInputFacts, error) {
	var zero BitcoinPublicDeployInputFacts
	btc := uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || wallet == nil || nilWallet(wallet.backend) || id.Hash == (envelope.TxID{}) {
		return zero, indexapi.ErrRequest
	}
	pinned, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return zero, err
	}
	snapshot := *pinned.ExpectedView
	head, ok := snapshot.Tip(btc)
	if !ok || head.Height < 0 {
		return zero, indexapi.ErrNotReady
	}
	mature := indexapi.Frontier{Height: -1}
	for _, chain := range snapshot.Chains {
		if chain.Chain == btc {
			mature = chain.Mature
			break
		}
	}
	if mature.Height < 0 {
		return zero, ErrPersonalImmature
	}

	network := &chaincfg.RegressionNetParams
	request := indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: snapshot.Instance, Chain: btc, Genesis: network.GenesisHash.String()},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: original, OutputIndex: id.Index}}}
	if err := request.Validate(); err != nil {
		return zero, err
	}
	script, err := btcWalletScript(wallet, network)
	if err != nil {
		return zero, err
	}
	fund, err := readBTCFees([]BitcoinFeeInput{{PreviousTransaction: original, OutputIndex: id.Index}}, script)
	if err != nil {
		return zero, err
	}
	if fund.points[0] != id {
		return zero, indexapi.ErrRequest
	}

	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: id.String()})
	if err != nil {
		return zero, err
	}
	if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != id.Hash.String() || pub.TxID == pub.HostTxID || pub.Output != 0 {
		return zero, indexapi.ErrUnsupported
	}
	if pub.Block.Height > uint64(mature.Height) {
		return zero, ErrPersonalImmature
	}
	if pub.Block.Height == uint64(mature.Height) && pub.Block.Hash != mature.Hash {
		return zero, indexapi.ErrChanged
	}
	p, err := indexapi.ParseTxID(pub.TxID)
	if err != nil {
		return zero, err
	}
	accepted, err := c.ReadBTCPublicDeployment(ctx, pinned, p, n)
	if err != nil {
		return zero, err
	}
	position, err := sutxo.BirthPosition(accepted.Origin.Block.Height, uint64(accepted.TxIndex))
	if err != nil {
		return zero, err
	}
	observed, err := indexapi.DecimalUint(pub.Position)
	if err != nil || observed != position || accepted.Origin.Block != pub.Block || accepted.Origin.HostTxID != pub.HostTxID ||
		!accepted.Origin.View.Equal(snapshot) {
		return zero, indexapi.ErrChanged
	}

	// The routing tail is outside the body used to derive P. Require the exact
	// envelope at the accepted position before binding it to the original H.
	block, err := c.ScanBlock(ctx, indexapi.ScanRequest{Query: pinned, Chain: btc, Height: pub.Block.Height,
		BlockHash: pub.Block.Hash, Limit: indexapi.MaxItems})
	if err != nil {
		return zero, err
	}
	var row *indexapi.Action
	for i := range block.Actions {
		if block.Actions[i].TxID != pub.TxID {
			continue
		}
		if row != nil {
			return zero, indexapi.ErrChanged
		}
		row = &block.Actions[i]
	}
	if row == nil || row.Position != pub.Position || !bytes.Equal(row.Envelope, pub.Envelope) || !bytes.Equal(row.Base, pub.Base) {
		return zero, indexapi.ErrChanged
	}

	parent := fund.txs[0]
	// Reverse publication does not give the carrier index. Locate the unique
	// accepted payload in this original H, never a payment by matching scripts.
	carrier := -1
	for i, out := range parent.TxOut {
		if raw, found, err := chainindex.OPReturn(out.PkScript, n.Budget.Bytes); err == nil && found && bytes.Equal(raw, row.Envelope) {
			if carrier >= 0 {
				return zero, indexapi.ErrRequest
			}
			carrier = i
		}
	}
	if carrier < 0 {
		return zero, indexapi.ErrRequest
	}
	xctx := n.Policy.Instance()
	deploy, raw, err := txcore.ReadBTCPublicDeploy(parent, uint32(carrier), xctx, id.Hash, n.Budget.Bytes)
	if err != nil || !bytes.Equal(raw, row.Envelope) {
		return zero, indexapi.ErrRequest
	}
	payout, err := deploy.PhysicalChange(xctx, id.Hash)
	change := deploy.Change() // exact positive Gas basket committed by DEPLOY, not a mint batch
	if err != nil || payout == nil || *payout != id || change == nil || !bytes.Equal(change.PublicCondition, fund.outs[0].PkScript) {
		return zero, indexapi.ErrRequest
	}

	gas, err := c.ResolveName(ctx, indexapi.NameRequest{Query: pinned, Name: "xap:f:gas", Chain: &btc})
	if err != nil {
		return zero, err
	}
	if gas.Naming == nil || gas.ID != indexapi.Hex(n.Policy.AssetKey()) {
		return zero, indexapi.ErrInstance
	}
	r, err := indexapi.DecimalUint(gas.Naming.Ref)
	if err != nil {
		return zero, err
	}
	ref := asset.Ref(r)
	view, compact, err := c.CompactPublicDeploymentView(ctx, pinned, btc, []asset.Ref{ref}, n)
	if err != nil {
		return zero, err
	}
	gasDeploy := view.NativeDeployments["gas"]
	if !compact.View.Equal(snapshot) || !view.GasReady || view.Context != xctx || view.Policy.GasRef != ref ||
		view.Assets[ref] != view.Policy.Gas || view.NativeAssets["gas"] != view.Policy.Gas ||
		gasDeploy.HostChain != btc || gasDeploy.HostTxID == pub.HostTxID {
		return zero, indexapi.ErrInstance
	}

	// The original host determines Base independently; the accepted Gas
	// definition is a validity check, not an identity input.
	tx, err := deploy.ReconstructTransaction(n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if len(tx.TxOut) != 1 || len(tx.TxOut[0].Assets) != 1 || tx.TxOut[0].Assets[0].Amount.Precision != int(view.Policy.Gas.Precision) {
		return zero, indexapi.ErrChanged
	}
	frame, err := tx.BuildFrame(nil, n.Budget.Bytes, false)
	if err != nil || !bytes.Equal(frame.BaseBytes(), pub.Base) {
		return zero, indexapi.ErrChanged
	}
	derived, _, err := deploy.CanonicalIDs(xctx, id.Hash, pub.Base, n.Budget.Bytes)
	if err != nil || derived != p {
		return zero, indexapi.ErrChanged
	}

	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: []string{id.String()}}); err != nil {
		return zero, err
	}
	// Only disclose public bytes committed by H, not the original witness.
	var noWitness bytes.Buffer
	if err := parent.SerializeNoWitness(&noWitness); err != nil {
		return zero, err
	}
	request.Inputs[0].PreviousTransaction = noWitness.Bytes()
	hostFacts, err := c.QueryFeeFacts(ctx, request)
	if err != nil {
		return zero, err
	}
	if hostFacts.Head != head {
		return zero, indexapi.ErrChanged
	}
	fact := hostFacts.Inputs[0]
	if !fact.Unspent {
		return zero, indexapi.ErrNotFound
	}
	if fact.Coinbase || fact.Confirmations != uint64(head.Height)-pub.Block.Height+1 {
		return zero, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	previous := txcore.SemiPrevious{ID: id, Context: xctx, Num: pub.Output, Output: *change}
	return BitcoinPublicDeployInputFacts{Snapshot: snapshot, TermsView: view, Previous: []txcore.SemiPrevious{previous}, HostFacts: hostFacts}, nil
}

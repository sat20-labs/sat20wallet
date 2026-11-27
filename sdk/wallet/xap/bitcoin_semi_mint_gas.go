package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// readRegtestBitcoinSemiMintGasChange selects the actual transparent Gas output
// of the accepted M mint for the next mint in the development fixture. priorID
// must be the T mint change previously verified by the caller. This read
// checks that M actually consumed it, not whether it or the M business output
// is currently available.
// The caller's raw block and H:vout are checked against accepted history and
// the original transaction and witness commitments. Return the same owned
// no-witness funding bytes used for the native query, not a second original.
// Nothing here reopens a private output, reserves funding, loads parameters,
// or approves a signature.
// Do not mutate arguments during the read.
func (c *IndexClient) readRegtestBitcoinSemiMintGasChange(ctx context.Context, q indexapi.Query, n CompactNetwork,
	deployID envelope.TxID, priorID, changeID envelope.OutPoint, rawBlock []byte, wallet *HostWallet) (btcPrivateMintGasSource, error) {
	var zero btcPrivateMintGasSource
	btc := uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || wallet == nil ||
		deployID == (envelope.TxID{}) || priorID.Hash == (envelope.TxID{}) || changeID.Hash == (envelope.TxID{}) ||
		priorID.Hash == changeID.Hash || len(rawBlock) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(rawBlock) > wire.MaxBlockPayload {
		return zero, indexapi.ErrTooLarge
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	xctx := envelope.Context{Universe: u, Chain: btc}
	if err != nil || n.Policy == nil || n.Policy.Instance() != xctx {
		return zero, indexapi.ErrInstance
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
	changeText := changeID.String()
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: changeText})
	if err != nil {
		return zero, err
	}
	if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != changeID.Hash.String() || pub.Output != 1 ||
		len(pub.SUTXOIDs) != 2 || pub.SUTXOIDs[1] != changeText || len(pub.Inputs) != 1 || pub.Inputs[0] != priorID.String() {
		return zero, indexapi.ErrUnsupported
	}
	// Wait for this fixture's chosen source block, without changing the same-
	// chain maturity rules applied by the indexer to ordinary outputs.
	mature := indexapi.Frontier{Height: -1}
	for _, chain := range snapshot.Chains {
		if chain.Chain == btc {
			mature = chain.Mature
			break
		}
	}
	if mature.Height < 0 || pub.Block.Height > uint64(mature.Height) {
		return zero, ErrPersonalImmature
	}
	if pub.Block.Height == uint64(mature.Height) && pub.Block.Hash != mature.Hash {
		return zero, indexapi.ErrChanged
	}
	pos, err := indexapi.DecimalUint(pub.Position)
	if err != nil {
		return zero, err
	}
	height, slot, err := sutxo.SplitBirthPosition(pos)
	if err != nil || height != pub.Block.Height || slot == 0 || slot >= sutxo.SystemTxIndex {
		return zero, indexapi.ErrChanged
	}
	host, err := readBitcoinFullMintSlot(rawBlock, pub.Block.Hash, slot, changeID.Hash)
	if err != nil {
		return zero, err
	}
	if len(host.TxIn) != 1 || host.TxIn[0].PreviousOutPoint != priorID {
		return zero, chainindex.ErrEvidence
	}
	// Publication has no carrier index. Find only the exact accepted payload,
	// never an output that happens to use the expected wallet's script.
	var carrier uint32
	found := false
	for i, out := range host.TxOut {
		raw, ok, err := chainindex.OPReturn(out.PkScript, n.Budget.Bytes)
		if err != nil || !ok || !bytes.Equal(raw, pub.Envelope) {
			continue
		}
		if found {
			return zero, chainindex.ErrEvidence
		}
		carrier, found = uint32(i), true
	}
	if !found {
		return zero, chainindex.ErrEvidence
	}
	// W is computed only from the original slot after its block's Merkle and
	// witness commitments have passed. A supplied loose transaction is not enough.
	mint, raw, err := txcore.ReadBTCPrivateMint(host, carrier, xctx, changeID.Hash, host.WitnessHash(), n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if mint.Tier() != txcore.TierAssetHidden {
		return zero, indexapi.ErrUnsupported
	}
	outs := mint.Outputs()
	if !bytes.Equal(raw, pub.Envelope) || mint.TxID().String() != pub.TxID || len(outs) != 2 ||
		!outs[0].Physical || outs[0].ID.String() != pub.SUTXOIDs[0] || !outs[1].Physical || outs[1].ID != changeID {
		return zero, chainindex.ErrEvidence
	}
	body, err := txcore.DecodePrivateMintBody(mint.BodyBytes(), xctx, n.Budget.Bytes)
	if err != nil || len(body.Outputs) != 2 {
		return zero, chainindex.ErrEvidence
	}
	change := body.Outputs[1]
	// The canonical body already checks a positive u128 Gas-only basket and
	// the original-host reader matches its full payment script to real vout.
	if host.TxOut[changeID.Index].Value <= 0 {
		return zero, chainindex.ErrEvidence
	}
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return zero, err
	}
	if !bytes.Equal(outs[1].PkScript, script) || !bytes.Equal(change.PublicCondition, script) {
		return zero, indexapi.ErrRequest
	}

	deployed, err := c.ReadBTCPublicDeployment(ctx, pinned, deployID, n)
	if err != nil {
		return zero, err
	}
	origin, terms := deployed.Origin, deployed.Terms
	target, err := terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc || terms.SelfMint || terms.Ticker != mint.Ticker() ||
		priorID.Hash.String() == origin.HostTxID {
		return zero, indexapi.ErrUnsupported
	}
	deployPos, err := sutxo.BirthPosition(origin.Block.Height, uint64(deployed.TxIndex))
	if err != nil || deployPos >= pos {
		return zero, indexapi.ErrChanged
	}
	ready, err := asset.MintMature(origin.Chain, origin.Block.Height, height)
	if err != nil || !ready || terms.MintWindow && (height < uint64(terms.MintStart) || height > uint64(terms.MintEnd)) {
		return zero, indexapi.ErrChanged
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
	gasPos, err := sutxo.BirthPosition(ref.Height(), uint64(ref.TxIndex()))
	if err != nil || gasPos >= deployPos {
		return zero, indexapi.ErrChanged
	}
	view, compact, err := c.CompactPublicDeploymentView(ctx, pinned, btc, []asset.Ref{ref}, n)
	if err != nil {
		return zero, err
	}
	gasDeploy := view.NativeDeployments["gas"]
	if !compact.View.Equal(snapshot) || !view.GasReady || view.Context != xctx || view.Policy.GasRef != ref ||
		view.Assets[ref] != view.Policy.Gas || view.NativeAssets["gas"] != view.Policy.Gas ||
		gasDeploy.HostChain != btc || gasDeploy.HostTxID == origin.HostTxID {
		return zero, indexapi.ErrInstance
	}
	// The public mint identity comes from the typed DEPLOY, not a legacy asset
	// key. The next mint reads the same public terms (precision and Issued)
	// separately with the fixed-view issuance reader.
	view.NativeDeployments[terms.Ticker] = txcore.NativeDeployment{HostChain: btc, HostTxID: origin.HostTxID}

	spent, err := c.Spent(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: []string{changeText}})
	if err != nil {
		return zero, err
	}
	if spent.Items[0].Spent {
		return zero, ErrPersonalSpent
	}
	var native bytes.Buffer
	if err := host.SerializeNoWitness(&native); err != nil {
		return zero, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: snapshot.Instance, Chain: btc},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: native.Bytes(), OutputIndex: changeID.Index}}})
	if err != nil {
		return zero, err
	}
	if facts.Head != head || height > uint64(head.Height) {
		return zero, indexapi.ErrChanged
	}
	fact := facts.Inputs[0]
	if !fact.Unspent {
		return zero, indexapi.ErrNotFound
	}
	if fact.Coinbase || fact.Confirmations != uint64(head.Height)-height+1 {
		return zero, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	previous := txcore.SemiPrevious{ID: changeID, Context: xctx, Num: 1, Output: change}
	return btcPrivateMintGasSource{
		facts:   BitcoinPublicDeployInputFacts{Snapshot: snapshot, TermsView: view, Previous: []txcore.SemiPrevious{previous}, HostFacts: facts},
		funding: BitcoinFeeInput{PreviousTransaction: native.Bytes(), OutputIndex: changeID.Index},
	}, nil
}

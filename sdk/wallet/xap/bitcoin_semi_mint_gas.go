package xap

import (
	"bytes"
	"context"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// ReadRegtestBitcoinMintGasChange selects a transparent Gas change from any
// accepted ordinary T/M/F MINT. The producer's own immutable BTC deployment
// determines its tier. The consumer may mint a different asset, and neither
// the historical input nor the producer's business payout need be unspent.
//
// The caller supplies the original block; the accepted publication fixes
// its position, H, Base and routes. T's omitted remainder is an accepted
// historical ledger fact, not a new fee quote. M/F reconstruct their Base
// from the actual carrier and witness-committed host. This is wallet source
// selection against an accepted pinned ledger, not independent historical
// proof verification, a reservation, or authority to spend.
func (c *IndexClient) ReadRegtestBitcoinMintGasChange(ctx context.Context, q indexapi.Query, n CompactNetwork,
	id envelope.OutPoint, original, rawBlock []byte, wallet *HostWallet) (BitcoinPublicDeployInputFacts, error) {
	var zero BitcoinPublicDeployInputFacts
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || wallet == nil || nilWallet(wallet.backend) ||
		id.Hash == (envelope.TxID{}) || len(original) == 0 || len(rawBlock) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(original) > indexapi.MaxSignedTransactionBytes || len(rawBlock) > wire.MaxBlockPayload {
		return zero, indexapi.ErrTooLarge
	}
	pinned, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return zero, err
	}
	xctx := n.Policy.Instance()
	snapshot := *pinned.ExpectedView
	head, ok := snapshot.Tip(btc)
	if !ok || head.Height < 0 || xctx.Chain != btc {
		return zero, indexapi.ErrChanged
	}
	pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: id.String()})
	if err != nil {
		return zero, err
	}
	if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != id.Hash.String() ||
		pub.Output != 1 || len(pub.SUTXOIDs) != 2 || pub.SUTXOIDs[1] != id.String() ||
		len(pub.Inputs) == 0 || pub.Block.Height > uint64(head.Height) {
		return zero, indexapi.ErrUnsupported
	}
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
	host, err := readBitcoinFullMintSlot(rawBlock, pub.Block.Hash, slot, id.Hash)
	if err != nil {
		return zero, err
	}
	var full bytes.Buffer
	if err := host.Serialize(&full); err != nil || !bytes.Equal(full.Bytes(), original) {
		return zero, chainindex.ErrEvidence
	}
	// Use the exact block-owned host and locate the unique accepted payload.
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
	if !found || uint64(id.Index) >= uint64(len(host.TxOut)) {
		return zero, chainindex.ErrEvidence
	}
	env, err := envelope.Decode(pub.Envelope, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if !txcore.BTCPaidMintFrame(env) {
		return zero, indexapi.ErrUnsupported
	}
	private, err := txcore.BTCPrivateMintFrame(env, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	acceptedBase, err := xwire.ParseBase(pub.Base, n.Budget.Bytes, false)
	if err != nil || acceptedBase.Context != xctx || len(acceptedBase.TxOut) != 2 {
		return zero, chainindex.ErrEvidence
	}
	// Only the explicit transparent Gas change is selectable. Its full
	// original value, lock and Gas precision must match the physical vout.
	change := acceptedBase.TxOut[1]
	native := host.TxOut[id.Index]
	if change == nil || native == nil || change.SAssets != nil || len(change.Assets) != 1 ||
		change.Assets[0].Name.Ticker != "gas" || change.Value != native.Value || native.Value <= 0 ||
		!bytes.Equal(change.PkScript, native.PkScript) ||
		xwire.CheckNativeXAPTransparentOutput(change, map[string]uint8{"gas": n.Policy.Precision()}) != nil {
		return zero, chainindex.ErrEvidence
	}
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return zero, err
	}
	if !bytes.Equal(change.PkScript, script) {
		return zero, indexapi.ErrRequest
	}
	var ticker string
	var tier txcore.DisclosureTier
	var inputs []envelope.OutPoint
	var ids []string
	var p envelope.TxID
	if private {
		mint, raw, err := txcore.ReadBTCPrivateMint(host, carrier, xctx, id.Hash, host.WitnessHash(), n.Slots,
			map[string]uint8{"gas": n.Policy.Precision()}, n.Budget.Bytes)
		if err != nil {
			return zero, err
		}
		outs := mint.Outputs()
		if !bytes.Equal(raw, pub.Envelope) || !bytes.Equal(mint.Base(), pub.Base) || len(outs) != 2 ||
			!outs[1].Physical || outs[1].ID != id || !bytes.Equal(outs[1].PkScript, script) {
			return zero, chainindex.ErrEvidence
		}
		ticker, tier, inputs, p = mint.Ticker(), mint.Tier(), mint.GasInputs(), mint.TxID()
		ids = []string{outs[0].ID.String(), outs[1].ID.String()}
	} else {
		mint, raw, err := txcore.ReadBTCPaidMint(host, carrier, xctx, id.Hash, n.Budget.Bytes)
		if err != nil {
			return zero, err
		}
		derived, outs, err := mint.CanonicalIDs(xctx, id.Hash, pub.Base, n.Budget.Bytes)
		if err != nil || !bytes.Equal(raw, pub.Envelope) || len(outs) != 2 || outs[1] != id {
			return zero, chainindex.ErrEvidence
		}
		ticker, tier, inputs, p = mint.Ticker(), txcore.TierTransparent, mint.GasInputs(), derived
		ids = []string{outs[0].String(), outs[1].String()}
	}
	if p.String() != pub.TxID || !slices.Equal(ids, pub.SUTXOIDs) || len(inputs) != len(pub.Inputs) {
		return zero, chainindex.ErrEvidence
	}
	for i, input := range inputs {
		if input.String() != pub.Inputs[i] {
			return zero, chainindex.ErrEvidence
		}
	}
	// The producer can have a different ticker than the next mint. Resolve
	// its exact immutable definition rather than borrowing the consumer's
	// issuer or allowing a private producer to be reinterpreted as T.
	chain := btc
	deployed, err := c.ResolvePublicDeployment(ctx, indexapi.NameRequest{Query: pinned, Name: ticker, TickerOnly: true, Chain: &chain}, n)
	if err != nil {
		return zero, err
	}
	origin, terms := deployed.Origin, deployed.Terms
	target, err := terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc || terms.Ticker != ticker ||
		terms.CheckMintMode(tier) != nil || !origin.View.Equal(snapshot) {
		return zero, indexapi.ErrChanged
	}
	deployPos, err := sutxo.BirthPosition(origin.Block.Height, uint64(deployed.TxIndex))
	if err != nil || deployPos >= pos {
		return zero, indexapi.ErrChanged
	}
	ready, err := asset.MintMature(btc, origin.Block.Height, height)
	if err != nil || !ready || terms.MintWindow && (height < uint64(terms.MintStart) || height > uint64(terms.MintEnd)) {
		return zero, indexapi.ErrChanged
	}
	if !private {
		// Rebuild from transaction data, then check the accepted economic facts.
		rebuilt, err := txcore.ReconstructBTCPaidMintTransaction(host, carrier, xctx, n.Budget.Bytes)
		if err != nil {
			return zero, err
		}
		if len(rebuilt.TxOut) != 2 || rebuilt.TxOut[0].Assets[0].Amount.Precision != int(terms.Precision) ||
			rebuilt.TxOut[0].Assets[0].Amount.Value.Cmp(terms.MintAmount) != 0 ||
			rebuilt.TxOut[1].Assets[0].Amount.Precision != int(n.Policy.Precision()) ||
			rebuilt.TxOut[1].Assets[0].Amount.Value.Cmp(change.Assets[0].Amount.Value) != 0 {
			return zero, chainindex.ErrEvidence
		}
		frame, err := rebuilt.BuildFrame(nil, n.Budget.Bytes, false)
		if err != nil || !bytes.Equal(frame.BaseBytes(), pub.Base) {
			return zero, chainindex.ErrEvidence
		}
	}
	gas, err := c.ResolveName(ctx, indexapi.NameRequest{Query: pinned, Name: "xap:f:gas", Chain: &chain})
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
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: []string{id.String()}}); err != nil {
		return zero, err
	}
	var stripped bytes.Buffer
	if err := host.SerializeNoWitness(&stripped); err != nil {
		return zero, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{
		Instance: snapshot.Instance, Chain: btc, Genesis: chaincfg.RegressionNetParams.GenesisHash.String()},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: stripped.Bytes(), OutputIndex: id.Index}}})
	if err != nil {
		return zero, err
	}
	if facts.Head != head || len(facts.Inputs) != 1 {
		return zero, indexapi.ErrChanged
	}
	fact := facts.Inputs[0]
	if !fact.Unspent {
		return zero, ErrPersonalSpent
	}
	value, err := indexapi.DecimalUint(fact.ValueSat)
	if err != nil || fact.Coinbase || !fact.MempoolSpendsChecked ||
		fact.Confirmations != uint64(head.Height)-height+1 ||
		fact.HostTxID != id.Hash.String() || fact.OutputIndex != id.Index ||
		value != uint64(native.Value) || !bytes.Equal(fact.PkScript, script) {
		return zero, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	previous := txcore.SemiPrevious{ID: id, Context: xctx, Num: 1, Output: txcore.TieredTransferOutput{
		Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: bytes.Clone(script),
		PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Set(change.Assets[0].Amount.Value), Precision: uint8(change.Assets[0].Amount.Precision)}},
	}}
	return BitcoinPublicDeployInputFacts{Snapshot: snapshot, TermsView: view, Previous: []txcore.SemiPrevious{previous}, HostFacts: facts}, nil
}

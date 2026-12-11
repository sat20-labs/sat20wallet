package xap

import (
	"bytes"
	"context"
	"maps"
	"math/big"
	"slices"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// BitcoinPaidMintTransferInputFacts describes two selected physical T inputs,
// business then Gas, in one pinned live view. It does not reserve either coin
// or approve a signature, fee, or future transaction.
type BitcoinPaidMintTransferInputFacts struct {
	Snapshot  indexapi.View
	TermsView txcore.View
	Previous  []txcore.BTCMixedTransparentPrevious
	HostFacts indexapi.FeeResponse
	Precisions map[string]uint8 // authenticated deployment precision, not inferred from output amounts
}

// ReadRegtestBitcoinPaidMintTransferInputs is for the isolated first ordinary
// BTC PublicMint funded only by its own accepted DEPLOY's Gas change. It
// reconstructs the two exact split payouts without treating the old DEPLOY
// output as a current UTXO. The caller supplies both public original Bitcoin
// transactions from the fixture's controlled collection path, in MINT then
// DEPLOY order. Do not mutate arguments during the read.
//
// The pinned indexer establishes acceptance. The original H commits to the
// carrier and actual payout scripts and sats, not the historical witness. No
// coin selection, wallet call, independent historical signature verification,
// signing or submission is performed.
func (c *IndexClient) ReadRegtestBitcoinPaidMintTransferInputs(ctx context.Context, q indexapi.Query, n CompactNetwork,
	mintedID, changeID envelope.OutPoint, originalMint, originalDeploy []byte) (BitcoinPaidMintTransferInputFacts, error) {
	var zero BitcoinPaidMintTransferInputFacts
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		mintedID.Hash == (envelope.TxID{}) || mintedID.Hash != changeID.Hash || mintedID == changeID ||
		len(originalMint) == 0 || len(originalDeploy) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(originalMint) > indexapi.MaxSignedTransactionBytes || len(originalDeploy) > indexapi.MaxSignedTransactionBytes {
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

	ids := [2]envelope.OutPoint{mintedID, changeID}
	idsText := []string{mintedID.String(), changeID.String()}
	var mintPub indexapi.PublicationResponse
	for i, id := range ids {
		pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: idsText[i]})
		if err != nil {
			return zero, err
		}
		if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != id.Hash.String() || pub.Output != uint32(i) ||
			!slices.Equal(pub.SUTXOIDs, idsText) || len(pub.Inputs) != 1 {
			return zero, indexapi.ErrUnsupported
		}
		if i == 0 {
			mintPub = pub
		} else if pub.TxID != mintPub.TxID || pub.Position != mintPub.Position || pub.Block != mintPub.Block ||
			!slices.Equal(pub.Inputs, mintPub.Inputs) || !bytes.Equal(pub.Envelope, mintPub.Envelope) {
			return zero, indexapi.ErrChanged
		}
	}
	birth, err := c.readRegtestFirstPaidMintSplitBirth(ctx, pinned, n, mintPub, ids, originalMint, originalDeploy)
	if err != nil {
		return zero, err
	}

	// Only the two new outputs are being selected to spend. Neither the old
	// DEPLOY raw bytes nor the MINT witness are sent to the fee endpoint.
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: idsText}); err != nil {
		return zero, err
	}
	var native bytes.Buffer
	if err := birth.host.SerializeNoWitness(&native); err != nil {
		return zero, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: snapshot.Instance, Chain: btc},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: native.Bytes(), OutputIndex: mintedID.Index},
			{PreviousTransaction: native.Bytes(), OutputIndex: changeID.Index}}})
	if err != nil {
		return zero, err
	}
	if facts.Head != head || mintPub.Block.Height > uint64(head.Height) {
		return zero, indexapi.ErrChanged
	}
	for _, fact := range facts.Inputs {
		if !fact.Unspent {
			return zero, indexapi.ErrNotFound
		}
		if fact.Coinbase || fact.Confirmations != uint64(head.Height)-mintPub.Block.Height+1 {
			return zero, indexapi.ErrChanged
		}
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	return BitcoinPaidMintTransferInputFacts{Snapshot: snapshot, TermsView: birth.view, Previous: birth.previous, HostFacts: facts, Precisions: maps.Clone(birth.precisions)}, nil
}

type btcFirstPaidMintSplitBirth struct {
	deployID envelope.TxID
	host     *wire.MsgTx
	view     txcore.View
	precisions map[string]uint8
	previous []txcore.BTCMixedTransparentPrevious
}

// Both routes are checked against the accepted producer and their actual
// outputs. Neither sibling payout nor the historical Gas input has to remain
// unspent. Callers check spend state only for inputs they are about to use.
func (c *IndexClient) readRegtestFirstPaidMintSplitBirth(ctx context.Context, pinned indexapi.Query, n CompactNetwork,
	mintPub indexapi.PublicationResponse, ids [2]envelope.OutPoint, originalMint, originalDeploy []byte) (btcFirstPaidMintSplitBirth, error) {
	var zero btcFirstPaidMintSplitBirth
	xctx := n.Policy.Instance()
	btc := xctx.Chain
	snapshot := *pinned.ExpectedView
	mintedID := ids[0]
	mintHost, mintCarrier, err := readRegtestPaidMintTransferOriginal(originalMint, mintedID.Hash, mintPub.Envelope, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	mint, raw, err := txcore.ReadBTCPaidMint(mintHost, mintCarrier, xctx, mintedID.Hash, n.Budget.Bytes)
	if err != nil || !bytes.Equal(raw, mintPub.Envelope) {
		return zero, indexapi.ErrChanged
	}
	mintP, outputs, err := mint.CanonicalIDs(xctx, mintedID.Hash, mintPub.Base, n.Budget.Bytes)
	gasInputs := mint.GasInputs()
	if err != nil || mintP.String() != mintPub.TxID || !slices.Equal(outputs, ids[:]) || len(gasInputs) != 1 ||
		len(mintHost.TxIn) != 1 || len(mintPub.Inputs) != 1 || gasInputs[0].String() != mintPub.Inputs[0] {
		return zero, indexapi.ErrUnsupported
	}
	deployGasID := gasInputs[0] // exact signed Gas ref, not a selected historical balance
	deployPub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: deployGasID.String()})
	if err != nil {
		return zero, err
	}
	if !deployPub.Current || deployPub.System || deployPub.Chain != btc || deployPub.HostTxID != deployGasID.Hash.String() ||
		deployPub.Output != 0 || len(deployPub.SUTXOIDs) != 1 {
		return zero, indexapi.ErrUnsupported
	}
	deployHost, deployCarrier, err := readRegtestPaidMintTransferOriginal(originalDeploy, deployGasID.Hash, deployPub.Envelope, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	deploy, raw, err := txcore.ReadBTCPublicDeploy(deployHost, deployCarrier, xctx, deployGasID.Hash, n.Budget.Bytes)
	if err != nil || !bytes.Equal(raw, deployPub.Envelope) {
		return zero, indexapi.ErrChanged
	}
	deployP, payout, err := deploy.CanonicalIDs(xctx, deployGasID.Hash, deployPub.Base, n.Budget.Bytes)
	change := deploy.Change()
	terms := deploy.Terms()
	if err != nil || deployP.String() != deployPub.TxID || payout == nil || *payout != deployGasID || change == nil ||
		terms.Ticker != mint.Ticker() || !txscript.IsPayToTaproot(change.PublicCondition) || deployHost.TxOut[deployGasID.Index].Value <= 0 {
		return zero, indexapi.ErrUnsupported
	}
	deployPos, err := c.checkRegtestFirstPaidMintPrefix(ctx, pinned, n, deployPub, mintPub, terms.Ticker)
	if err != nil {
		return zero, err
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
		gasDeploy.HostChain != btc || gasDeploy.HostTxID == deployPub.HostTxID {
		return zero, indexapi.ErrInstance
	}

	// Reconstruct the full DEPLOY Base from its own host, then compare
	// its precision with the independently authenticated Gas definition.
	deployTx, err := deploy.ReconstructTransaction(n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if len(deployTx.TxOut) != 1 || len(deployTx.TxOut[0].Assets) != 1 || deployTx.TxOut[0].Assets[0].Amount.Precision != int(view.Policy.Gas.Precision) {
		return zero, indexapi.ErrChanged
	}
	deployFrame, err := deployTx.BuildFrame(nil, n.Budget.Bytes, false)
	if err != nil || !bytes.Equal(deployFrame.BaseBytes(), deployPub.Base) {
		return zero, indexapi.ErrChanged
	}

	// The exact accepted MINT consumed this change, proving it was a valid,
	// unspent predecessor then. The registry-only view has no current spend
	// facts; project it at the original MINT height instead of clearing a
	// spent flag or asking gettxout about that historical input.
	historical := view
	historical.Height = mintPub.Block.Height
	deployment := txcore.BTCPublicMintDeployment{Host: txcore.NativeDeployment{HostChain: btc, HostTxID: deployPub.HostTxID},
		Terms: terms, Issued: new(big.Int), Height: deployPub.Block.Height}
	if terms.SelfMint {
		// This reader has the exact accepted mint and its DEPLOY change.
		// Bind issuer identity to that same pinned definition and actual last vin.
		chain := uint32(btc)
		accepted, err := c.ResolvePublicDeployment(ctx, indexapi.NameRequest{Query: pinned, Name: terms.Ticker, TickerOnly: true, Chain: &chain}, n)
		if err != nil {
			return zero, err
		}
		if accepted.Origin.TxID != deployPub.TxID || accepted.Origin.HostTxID != deployPub.HostTxID ||
			len(mintHost.TxIn) == 0 || mintHost.TxIn[len(mintHost.TxIn)-1].PreviousOutPoint != deployGasID ||
			!txscript.IsPayToTaproot(accepted.IssuerPkScript) || !bytes.Equal(accepted.IssuerPkScript, change.PublicCondition) {
			return zero, indexapi.ErrChanged
		}
		deployment.SelfMintAuthorized = true
	}
	prior := []txcore.SemiPrevious{{ID: deployGasID, Context: xctx, Num: 0, Output: *change}}
	minted, err := txcore.CheckBTCPublicPaidMintTerms(historical, deployment, mint.Ticker(), gasInputs, prior,
		mintHost, mintCarrier, mint.Routing(), n.Budget)
	if err != nil {
		return zero, err
	}
	if minted.Deployment != deployment.Host || minted.Transaction == nil || len(minted.Vouts) != len(ids) || len(minted.Transaction.TxOut) != len(ids) || minted.Fee == nil || minted.Fee.Sign() <= 0 {
		return zero, indexapi.ErrChanged
	}
	mintFrame, err := minted.Transaction.BuildFrame(nil, n.Budget.Bytes, false)
	if err != nil || !bytes.Equal(mintFrame.BaseBytes(), mintPub.Base) {
		return zero, indexapi.ErrChanged
	}
	previous := make([]txcore.BTCMixedTransparentPrevious, len(ids))
	tickers := [2]string{terms.Ticker, "gas"}
	for i, id := range ids {
		desc := minted.OutputDescriptor(i)
		canonical := minted.Transaction.TxOut[i]
		out := mintHost.TxOut[id.Index] // exact route and bounds checked by ReadBTCPaidMint
		if minted.Vouts[i] != id.Index || canonical.Value != out.Value || desc.Tier != txcore.TierTransparent || desc.SpendChain != btc ||
			len(desc.PublicAssets) != 1 || desc.PublicAssets[0].Ticker != tickers[i] || out.Value <= 0 ||
			!txscript.IsPayToTaproot(out.PkScript) || !bytes.Equal(desc.PublicCondition, out.PkScript) {
			return zero, indexapi.ErrChanged
		}
		previous[i] = txcore.BTCMixedTransparentPrevious{Record: txcore.SemiPrevious{ID: id, Context: xctx, Num: uint32(i), Output: desc},
			PkScript: bytes.Clone(out.PkScript), Physical: true}
	}
	// The historical accepted deployment supplies both identity and precision.
	// Return the complete registry to the common transfer verifier as well as
	// the carrier reconstruction; no caller must supplement it from a draft.
	view.NativeDeployments[terms.Ticker] = deployment.Host
	view.NativeAssets[terms.Ticker] = txcore.Asset{Precision: terms.Precision}
	return btcFirstPaidMintSplitBirth{deployID: deployP, host: mintHost, view: view,
		precisions: map[string]uint8{"gas": view.Policy.Gas.Precision, terms.Ticker: terms.Precision}, previous: previous}, nil
}

// readRegtestBitcoinFirstPaidMintGasChange reads only the actual Gas change
// chosen for the next mint. The first T producer's historical economics are
// reconstructed by the same helper as the T pair reader; the sibling business
// output is not selected or tested for spendability. Return the same owned
// no-witness original used for the native query, at the verified change vout.
// This is not a funding reservation or approval to sign. Do not mutate
// arguments during the read.
func (c *IndexClient) readRegtestBitcoinFirstPaidMintGasChange(ctx context.Context, q indexapi.Query, n CompactNetwork,
	deployID envelope.TxID, changeID envelope.OutPoint, originalMint, originalDeploy []byte, wallet *HostWallet) (btcPrivateMintGasSource, error) {
	var zero btcPrivateMintGasSource
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || wallet == nil ||
		deployID == (envelope.TxID{}) || changeID.Hash == (envelope.TxID{}) || len(originalMint) == 0 || len(originalDeploy) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(originalMint) > indexapi.MaxSignedTransactionBytes || len(originalDeploy) > indexapi.MaxSignedTransactionBytes {
		return zero, indexapi.ErrTooLarge
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil || n.Policy == nil || n.Policy.Instance() != (envelope.Context{Universe: u, Chain: btc}) {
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
		len(pub.SUTXOIDs) != 2 || pub.SUTXOIDs[1] != changeText || len(pub.Inputs) != 1 {
		return zero, indexapi.ErrUnsupported
	}
	mintedID, err := indexapi.ParseOutPoint(pub.SUTXOIDs[0])
	if err != nil || mintedID.Hash != changeID.Hash || mintedID == changeID {
		return zero, indexapi.ErrChanged
	}
	// This fixture only selects a change in the pinned maturity frontier,
	// without imposing new maturity rules on ordinary same-chain outputs.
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
	birth, err := c.readRegtestFirstPaidMintSplitBirth(ctx, pinned, n, pub, [2]envelope.OutPoint{mintedID, changeID}, originalMint, originalDeploy)
	if err != nil {
		return zero, err
	}
	if birth.deployID != deployID {
		return zero, indexapi.ErrChanged
	}
	change := birth.previous[1]
	script, err := btcWalletScript(wallet, &chaincfg.RegressionNetParams)
	if err != nil {
		return zero, err
	}
	if !bytes.Equal(change.PkScript, script) {
		return zero, indexapi.ErrRequest
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: []string{changeText}}); err != nil {
		return zero, err
	}
	var native bytes.Buffer
	if err := birth.host.SerializeNoWitness(&native); err != nil {
		return zero, err
	}
	facts, err := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Instance: snapshot.Instance, Chain: btc},
		Inputs: []indexapi.FeeInput{{PreviousTransaction: native.Bytes(), OutputIndex: changeID.Index}}})
	if err != nil {
		return zero, err
	}
	if facts.Head != head || pub.Block.Height > uint64(head.Height) {
		return zero, indexapi.ErrChanged
	}
	fact := facts.Inputs[0]
	if !fact.Unspent {
		return zero, indexapi.ErrNotFound
	}
	if fact.Coinbase || fact.Confirmations != uint64(head.Height)-pub.Block.Height+1 {
		return zero, indexapi.ErrChanged
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	return btcPrivateMintGasSource{
		facts:   BitcoinPublicDeployInputFacts{Snapshot: snapshot, TermsView: birth.view, Previous: []txcore.SemiPrevious{change.Record}, HostFacts: facts},
		funding: BitcoinFeeInput{PreviousTransaction: native.Bytes(), OutputIndex: change.Record.ID.Index},
	}, nil
}

// Both endpoints of the interval must be exact accepted block rows. No row
// at or after this MINT contributes to its historical cumulative issuance.
func (c *IndexClient) checkRegtestFirstPaidMintPrefix(ctx context.Context, pinned indexapi.Query, n CompactNetwork,
	deploy, mint indexapi.PublicationResponse, ticker string) (uint64, error) {
	start, err := indexapi.DecimalUint(deploy.Position)
	if err != nil {
		return 0, err
	}
	end, err := indexapi.DecimalUint(mint.Position)
	if err != nil || start >= end || deploy.TxID == mint.TxID || deploy.Block.Height > mint.Block.Height ||
		deploy.Block.Height == mint.Block.Height && deploy.Block.Hash != mint.Block.Hash {
		return 0, indexapi.ErrChanged
	}
	seen := [2]bool{}
	publications, positions := [2]indexapi.PublicationResponse{deploy, mint}, [2]uint64{start, end}
	xctx := n.Policy.Instance()
	for height := deploy.Block.Height; ; height++ {
		request := indexapi.ScanRequest{Query: pinned, Chain: deploy.Chain, Height: height, Limit: indexapi.MaxItems}
		if height == deploy.Block.Height {
			request.BlockHash = deploy.Block.Hash
		} else if height == mint.Block.Height {
			request.BlockHash = mint.Block.Hash
		}
		block, err := c.ScanBlock(ctx, request)
		if err != nil {
			return 0, err
		}
		if !block.Done {
			return 0, indexapi.ErrChanged
		}
		for _, row := range block.Actions {
			pos, err := indexapi.DecimalUint(row.Position)
			if err != nil {
				return 0, err
			}
			for i, pub := range publications {
				if row.TxID != pub.TxID && pos != positions[i] {
					continue
				}
				if seen[i] || row.TxID != pub.TxID || pos != positions[i] || !bytes.Equal(row.Envelope, pub.Envelope) || !bytes.Equal(row.Base, pub.Base) {
					return 0, indexapi.ErrChanged
				}
				seen[i] = true
			}
			if pos > start && pos < end {
				priorTicker, err := acceptedRegtestBitcoinMintTicker(row, xctx, n)
				if err != nil {
					return 0, err
				}
				if priorTicker == ticker {
					return 0, indexapi.ErrUnsupported
				}
			}
		}
		if height == mint.Block.Height {
			break
		}
	}
	if !seen[0] || !seen[1] {
		return 0, indexapi.ErrChanged
	}
	return start, nil
}

// Read only the controlled original and locate the carrier by its exact
// accepted payload, never by searching payment scripts or a chosen route.
func readRegtestPaidMintTransferOriginal(original []byte, h envelope.TxID, payload []byte, maxBytes int) (*wire.MsgTx, uint32, error) {
	tx := wire.NewMsgTx(wire.TxVersion)
	r := bytes.NewReader(original)
	if err := tx.Deserialize(r); err != nil || r.Len() != 0 || tx.TxHash() != h {
		return nil, 0, indexapi.ErrRequest
	}
	var canonical bytes.Buffer
	if err := tx.Serialize(&canonical); err != nil || !bytes.Equal(canonical.Bytes(), original) {
		return nil, 0, indexapi.ErrRequest
	}
	var carrier uint32
	found := false
	for i, out := range tx.TxOut {
		raw, ok, err := chainindex.OPReturn(out.PkScript, maxBytes)
		if err != nil || !ok || !bytes.Equal(raw, payload) {
			continue
		}
		if found {
			return nil, 0, indexapi.ErrChanged
		}
		carrier, found = uint32(i), true
	}
	if !found {
		return nil, 0, indexapi.ErrChanged
	}
	return tx, carrier, nil
}

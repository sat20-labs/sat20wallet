package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// BitcoinPublicDeployInputFacts are read-only observations for the unsigned
// regtest builder. Previous follows the chosen XAP order, HostFacts the exact
// native vin order. Neither is a reservation, signing approval, or proof of
// validity at a future inclusion height. Recheck the view and funding before
// using an actual signer or submitting.
type BitcoinPublicDeployInputFacts struct {
	Snapshot  indexapi.View
	TermsView txcore.View
	Previous  []txcore.SemiPrevious
	HostFacts indexapi.FeeResponse
}

// ReadRegtestBitcoinPublicDeployInputs checks the first ordinary deployment's
// explicit funding in a trusted isolated BTC regtest instance. Every vin must
// match a caller-selected, currently accepted physical output of the fixed
// short Gas MINT; no Gas change, pure-sat vin, or automatic coin selection.
// A SUTXO not_found would only say that there is no current XAP binding and
// must not qualify a coin as pure sats here. These queries say nothing about
// another overlay protocol. The caller owns the original public parent bytes;
// H binds the carrier and payout, and the pinned indexer supplies acceptance.
// This does not independently verify a historical witness. The SDK neither
// reads a node directly nor invokes the wallet backend here.
// No input arguments may be mutated during the call.
func (c *IndexClient) ReadRegtestBitcoinPublicDeployInputs(ctx context.Context, q indexapi.Query, n CompactNetwork,
	base *wire.MsgTx, funding []BitcoinFeeInput, gasInputs []envelope.OutPoint, wallet *HostWallet) (BitcoinPublicDeployInputFacts, error) {
	var zero BitcoinPublicDeployInputFacts
	btc := uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || base == nil || wallet == nil || nilWallet(wallet.backend) ||
		len(funding) == 0 || len(funding) > indexapi.MaxItems || len(funding) != len(base.TxIn) || len(gasInputs) != len(funding) {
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
		Inputs: make([]indexapi.FeeInput, len(funding))}
	for i, f := range funding {
		request.Inputs[i] = indexapi.FeeInput{PreviousTransaction: f.PreviousTransaction, OutputIndex: f.OutputIndex}
	}
	if err := request.Validate(); err != nil { // bound originals before parsing, as in the unsigned builder
		return zero, err
	}
	script, err := btcWalletScript(wallet, network)
	if err != nil {
		return zero, err
	}
	fund, err := readBTCFees(funding, script)
	if err != nil {
		return zero, err
	}
	native := make(map[envelope.OutPoint]int, len(fund.points))
	for i, id := range fund.points {
		in := base.TxIn[i]
		if in == nil || in.PreviousOutPoint != id || id.Hash == (envelope.TxID{}) || len(in.SignatureScript) != 0 || len(in.Witness) != 0 {
			return zero, indexapi.ErrRequest
		}
		native[id] = i
	}
	vin := make([]int, len(gasInputs))
	ids := make([]string, len(gasInputs))
	for i, id := range gasInputs {
		j, found := native[id]
		if !found {
			return zero, indexapi.ErrRequest
		}
		delete(native, id) // all actual vins must be covered, without duplicates
		vin[i], ids[i] = j, id.String()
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
	deploy := view.NativeDeployments["gas"]
	if !compact.View.Equal(snapshot) || !view.GasReady || view.Context != n.Policy.Instance() || view.Policy.GasRef != ref ||
		view.Assets[ref] != view.Policy.Gas || view.NativeAssets["gas"] != view.Policy.Gas || deploy.HostChain != btc {
		return zero, indexapi.ErrInstance
	}
	var batch *big.Int
	for _, record := range compact.Assets {
		if record.Ref != gas.Naming.Ref {
			continue
		}
		_, key, definition, issued, err := record.Values()
		if err != nil {
			return zero, err
		}
		// Each distinct accepted short MINT creates exactly one whole batch.
		// The cumulative amount is only a consistency check, never a balance
		// or a computation of the amount that can be minted next.
		if key != n.Policy.AssetKey() || issued.Cmp(new(big.Int).Mul(definition.MintAmount, big.NewInt(int64(len(ids))))) < 0 {
			return zero, indexapi.ErrInstance
		}
		batch = definition.MintAmount
		break
	}
	if batch == nil || batch.Sign() <= 0 {
		return zero, indexapi.ErrNotReady
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: pinned, Chain: btc, IDs: ids}); err != nil {
		return zero, err
	}
	previous := make([]txcore.SemiPrevious, len(ids))
	confirmations := make([]uint64, len(funding))
	for i, text := range ids {
		pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: pinned, SUTXOID: text})
		if err != nil {
			return zero, err
		}
		j := vin[i]
		id := fund.points[j]
		if !pub.Current || pub.System || pub.Chain != btc || pub.HostTxID != id.Hash.String() || pub.TxID == pub.HostTxID || pub.HostTxID == deploy.HostTxID || pub.Output != 0 {
			return zero, indexapi.ErrUnsupported
		}
		pos, err := indexapi.DecimalUint(pub.Position)
		if err != nil {
			return zero, err
		}
		_, slot, err := sutxo.SplitBirthPosition(pos)
		if err != nil || slot == 0 || slot >= sutxo.SystemTxIndex {
			return zero, indexapi.ErrRequest
		}
		eligible, err := asset.MintMature(btc, ref.Height(), pub.Block.Height)
		if err != nil || !eligible || pub.Block.Height > uint64(mature.Height) {
			return zero, ErrPersonalImmature
		}
		if pub.Block.Height == uint64(mature.Height) && pub.Block.Hash != mature.Hash {
			return zero, indexapi.ErrChanged
		}
		parent := fund.txs[j]
		matches := 0
		var carrier uint32
		for vout := range parent.TxOut {
			mint, err := txcore.ReadBTCMint(parent.TxOut, uint32(vout), n.Budget.Bytes)
			if err == nil && mint.Ticker == "gas" && mint.Vout == id.Index && bytes.Equal(mint.Payload, pub.Envelope) && bytes.Equal(mint.PkScript, fund.outs[j].PkScript) {
				matches++
				carrier = uint32(vout)
			}
		}
		if matches != 1 {
			return zero, indexapi.ErrRequest
		}
		mintTx, err := txcore.ReconstructBTCGasMintTransaction(view.Context, parent.TxOut, carrier, n.Budget.Bytes)
		if err != nil {
			return zero, err
		}
		amount := mintTx.TxOut[0].Assets[0].Amount
		if amount.Precision != int(view.Policy.Gas.Precision) || amount.Value.Cmp(batch) != 0 {
			return zero, indexapi.ErrChanged
		}
		frame, err := mintTx.BuildFrame(nil, n.Budget.Bytes, false)
		if err != nil || !bytes.Equal(frame.BaseBytes(), pub.Base) {
			return zero, indexapi.ErrChanged
		}
		p, err := mintTx.HostedTxHash(view.Context, btc, pub.HostTxID, n.Budget.Bytes)
		if err != nil || p.String() != pub.TxID {
			return zero, indexapi.ErrChanged
		}
		previous[i] = txcore.SemiPrevious{ID: id, Context: view.Context, Num: pub.Output, Output: txcore.TieredTransferOutput{
			Tier: txcore.TierTransparent, SpendChain: btc, PublicCondition: bytes.Clone(fund.outs[j].PkScript),
			PublicAssets: []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Set(batch), Precision: uint8(amount.Precision)}},
		}}
		confirmations[j] = uint64(head.Height) - pub.Block.Height + 1 // the publication is on this current pinned chain
		// Only send bytes committed by H, not native witnesses or any private wallet material.
		var raw bytes.Buffer
		if err := parent.SerializeNoWitness(&raw); err != nil {
			return zero, err
		}
		request.Inputs[j].PreviousTransaction = raw.Bytes()
	}
	hostFacts, err := c.QueryFeeFacts(ctx, request)
	if err != nil {
		return zero, err
	}
	if hostFacts.Head != head {
		return zero, indexapi.ErrChanged
	}
	for i, fact := range hostFacts.Inputs {
		if !fact.Unspent {
			return zero, indexapi.ErrNotFound
		}
		if fact.Coinbase || fact.Confirmations != confirmations[i] {
			return zero, indexapi.ErrChanged
		}
	}
	if err := c.current(ctx, snapshot); err != nil {
		return zero, err
	}
	return BitcoinPublicDeployInputFacts{Snapshot: snapshot, TermsView: view, Previous: previous, HostFacts: hostFacts}, nil
}

package xap

import (
	"context"
	"fmt"
	"math/big"
	"reflect"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// ReadRegtestBitcoinPaidMintInitialIssuance is for the isolated first ordinary
// BTC PublicMint fixture funded by the selected DEPLOY's own Gas change. It
// reads the accepted cumulative count in one pinned live view and returns
// zero issuance only if no prior mint for this deployment was accepted. The
// caller selects the public DEPLOY P and its H:vout and supplies the public
// original transaction from the fixture's controlled collection path. Do not
// mutate arguments during the read.
//
// Neither this observation nor the accompanying Gas facts establish future
// eligibility, absence of pending or competing mint transactions, or signing
// authorization. This is not a general issuance or historical replay reader.
func (c *IndexClient) ReadRegtestBitcoinPaidMintInitialIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID, gasID envelope.OutPoint, original []byte, wallet *HostWallet) (txcore.BTCPublicMintDeployment, BitcoinPublicDeployInputFacts, error) {
	return c.readRegtestBitcoinInitialMintIssuance(ctx, q, n, p, gasID, original, wallet, true)
}

// All first-mint paths consume the actual mature DEPLOY Gas change. The
// general constructor selects T, M or F exclusively from accepted terms.
func (c *IndexClient) readRegtestBitcoinInitialMintIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID, gasID envelope.OutPoint, original []byte, wallet *HostWallet, transparentOnly bool) (txcore.BTCPublicMintDeployment, BitcoinPublicDeployInputFacts, error) {
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	fail := func(err error) (txcore.BTCPublicMintDeployment, BitcoinPublicDeployInputFacts, error) {
		return txcore.BTCPublicMintDeployment{}, BitcoinPublicDeployInputFacts{}, err
	}
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		p == (envelope.TxID{}) || gasID.Hash == (envelope.TxID{}) || len(original) == 0 || wallet == nil {
		return fail(indexapi.ErrRequest)
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	xctx := envelope.Context{Universe: u, Chain: btc}
	if err != nil || n.Policy == nil || n.Policy.Instance() != xctx {
		return fail(indexapi.ErrInstance)
	}
	accepted, err := c.ReadBTCPublicDeployment(ctx, q, p, n)
	if err != nil {
		return fail(err)
	}
	origin := accepted.Origin
	if origin.HostTxID != gasID.Hash.String() {
		return fail(indexapi.ErrRequest)
	}
	target, err := accepted.Terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc {
		return fail(indexapi.ErrUnsupported)
	}
	tier := accepted.Terms.MintOutputTier()
	if transparentOnly && tier != txcore.TierTransparent ||
		tier != txcore.TierTransparent && tier != txcore.TierAssetHidden && tier != txcore.TierFullyHidden {
		return fail(indexapi.ErrUnsupported)
	}
	issuance, err := c.readRegtestBitcoinMintCount(ctx, q, n, accepted, true)
	if err != nil {
		return fail(err)
	}
	// This existing reader binds the exact accepted previous output to the
	// original H and finishes by checking native BTC head and the entire live
	// view again. Do not substitute caller-provided head or funding facts.
	snapshot := origin.View
	q.ExpectedView = &snapshot
	head, _ := snapshot.Tip(btc) // the issuance read already checked this tip
	gas, err := c.ReadRegtestBitcoinPaidMintDeployGas(ctx, q, n, gasID, original, wallet)
	if err != nil {
		return fail(err)
	}
	if !gas.Snapshot.Equal(snapshot) || gas.HostFacts.Head != head {
		return fail(indexapi.ErrChanged)
	}
	return issuance, gas, nil
}

// readRegtestBitcoinPublicMintIssuance reads the accepted cumulative total
// for an explicitly selected public DEPLOY P. T, M and F share its fixed
// batch and quota. It does not read funding, select outputs, or promise that
// another batch will be eligible at its actual inclusion height.
func (c *IndexClient) readRegtestBitcoinPublicMintIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID) (txcore.BTCPublicMintDeployment, error) {
	var zero txcore.BTCPublicMintDeployment
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || p == (envelope.TxID{}) {
		return zero, indexapi.ErrRequest
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil || n.Policy == nil || n.Policy.Instance() != (envelope.Context{Universe: u, Chain: btc}) {
		return zero, indexapi.ErrInstance
	}
	accepted, err := c.ReadBTCPublicDeployment(ctx, q, p, n)
	if err != nil {
		return zero, err
	}
	origin := accepted.Origin
	target, err := accepted.Terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc {
		return zero, indexapi.ErrUnsupported
	}
	issuance, err := c.readRegtestBitcoinMintCount(ctx, q, n, accepted, false)
	if err != nil {
		return zero, err
	}
	if err := c.current(ctx, origin.View); err != nil {
		return zero, err
	}
	return issuance, nil
}

// The ordinary name index already owns the cumulative accepted count.
// Match its immutable definition and exact P/H to the caller-selected
// historical DEPLOY in the same view; do not rescan every accepted block.
func (c *IndexClient) readRegtestBitcoinMintCount(ctx context.Context, q indexapi.Query, n CompactNetwork,
	accepted BTCPublicDeploymentSnapshot, requireInitial bool) (txcore.BTCPublicMintDeployment, error) {
	var zero txcore.BTCPublicMintDeployment
	origin := accepted.Origin
	snapshot := origin.View
	q.ExpectedView = &snapshot
	xctx := n.Policy.Instance()
	head, ok := snapshot.Tip(xctx.Chain)
	if !ok || head.Height < 0 || origin.Block.Height > uint64(head.Height) {
		return zero, indexapi.ErrChanged
	}
	chain := origin.Chain
	current, err := c.ResolvePublicDeployment(ctx, indexapi.NameRequest{
		Query: q, Name: accepted.Terms.Ticker, TickerOnly: true, Chain: &chain,
	}, n)
	if err != nil {
		return zero, err
	}
	if current.Origin.TxID != origin.TxID || current.Origin.HostTxID != origin.HostTxID ||
		current.Origin.Chain != origin.Chain || current.Origin.Block != origin.Block ||
		current.TxIndex != accepted.TxIndex || !current.Origin.View.Equal(snapshot) ||
		!reflect.DeepEqual(current.Terms, accepted.Terms) || current.Issued == nil {
		return zero, indexapi.ErrChanged
	}
	if requireInitial && current.Issued.Sign() != 0 {
		return zero, fmt.Errorf("%w: %s already has an accepted mint", indexapi.ErrUnsupported, accepted.Terms.Ticker)
	}
	return txcore.BTCPublicMintDeployment{Host: txcore.NativeDeployment{HostChain: origin.Chain, HostTxID: origin.HostTxID},
		Terms: current.Terms, Issued: new(big.Int).Set(current.Issued), Height: origin.Block.Height,
		IssuerPkScript: current.IssuerPkScript}, nil
}

// An accepted row is already authenticated by the indexer. Read only the
// canonical issuance discriminator and public ticker; never try a fallback
// for an unknown or invalid MINT. Non-issuance operations do not affect it.
func acceptedRegtestBitcoinMintTicker(row indexapi.Action, ctx envelope.Context, n CompactNetwork) (string, error) {
	ticker, _, err := acceptedRegtestBitcoinMintIdentity(row, ctx, n)
	return ticker, err
}

func acceptedRegtestBitcoinMintIdentity(row indexapi.Action, ctx envelope.Context, n CompactNetwork) (string, txcore.DisclosureTier, error) {
	e, err := envelope.Decode(row.Envelope, n.Budget.Bytes)
	if err != nil || e.Operation != envelope.Mint {
		return "", 0, err
	}
	if txcore.BTCPaidMintFrame(e) {
		private, err := txcore.BTCPrivateMintFrame(e, n.Budget.Bytes)
		if err != nil {
			return "", 0, err
		}
		if private {
			m, err := txcore.ParseBTCPrivateMint(row.Envelope, ctx, n.Budget.Bytes)
			return m.Ticker(), m.Tier(), err
		}
		m, err := txcore.ParseBTCPaidMint(e, n.Budget.Bytes)
		if err != nil {
			return "", 0, err
		}
		if m.Context() != ctx {
			return "", 0, indexapi.ErrInstance
		}
		return m.Ticker(), txcore.TierTransparent, nil
	}
	if txcore.BTCMintFrame(e) {
		ok, err := btcGasNoPrivate(row, e, ctx, n)
		if err != nil {
			return "", 0, err
		}
		if ok {
			return "gas", txcore.TierTransparent, nil
		}
	}
	return "", 0, fmt.Errorf("%w: unrecognized accepted Bitcoin MINT", indexapi.ErrUnsupported)
}

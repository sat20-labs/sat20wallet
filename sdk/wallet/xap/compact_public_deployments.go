package xap

import (
	"bytes"
	"context"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// CompactPublicDeploymentView resolves existing public registrations and their
// actual DEPLOY host identities in one caller-pinned live indexer view. Only
// the explicitly selected refs enter the returned native ticker maps. Never
// select refs based on decrypted M/F holdings: the request reveals the refs.
// This checks accepted index history, not raw host inclusion or spendability.
func (c *IndexClient) CompactPublicDeploymentView(ctx context.Context, q indexapi.Query, chain uint32,
	publicRefs []asset.Ref, n CompactNetwork) (txcore.View, indexapi.CompactResponse, error) {
	fail := func(err error) (txcore.View, indexapi.CompactResponse, error) {
		return txcore.View{}, indexapi.CompactResponse{}, err
	}
	if c == nil || ctx == nil || q.ExpectedView == nil || len(publicRefs) == 0 || len(publicRefs) > indexapi.MaxItems {
		return fail(indexapi.ErrRequest)
	}
	request := indexapi.CompactRequest{Query: q, Chain: chain, Refs: make([]string, 0, len(publicRefs))}
	wanted := make(map[string]asset.Ref, len(publicRefs))
	for _, ref := range publicRefs {
		if ref.TxIndex() == sutxo.SystemTxIndex {
			return fail(indexapi.ErrRequest)
		}
		refText := indexapi.RefText(ref)
		request.Refs = append(request.Refs, refText)
		wanted[refText] = ref
	}
	v, snapshot, err := c.CompactSnapshot(ctx, request, n)
	if err != nil {
		return fail(err)
	}
	q.ExpectedView = &snapshot.View
	nativeAssets := make(map[string]txcore.Asset, len(publicRefs))
	deployments := make(map[string]txcore.NativeDeployment, len(publicRefs))
	for _, a := range snapshot.Assets {
		ref, selected := wanted[a.Ref]
		if !selected {
			continue
		}
		// CompactSnapshot already checks Naming, canonical registration, the
		// full AssetKey, issuer chain from the pinned slots, and exact definition.
		ticker := a.Naming.Ticker
		meta, ok := v.NativeAssets[ticker]
		if !ok || meta != v.Assets[ref] {
			return fail(indexapi.ErrAmbiguousName)
		}
		deployContext := envelope.Context{Universe: v.Context.Universe, Chain: a.Naming.IssuanceChain}
		deployment, err := c.compactPublicDeployment(ctx, q, ref, a.Naming, deployContext, n)
		if err != nil {
			return fail(err)
		}
		nativeAssets[ticker] = meta
		deployments[ticker] = deployment
	}
	v.NativeAssets, v.NativeDeployments = nativeAssets, deployments
	return v, snapshot, nil
}

func (c *IndexClient) compactPublicDeployment(ctx context.Context, q indexapi.Query, ref asset.Ref,
	naming *indexapi.AssetNaming, deployContext envelope.Context, n CompactNetwork) (txcore.NativeDeployment, error) {
	var zero txcore.NativeDeployment
	row, blockHash, err := c.compactDeploymentAction(ctx, q, deployContext.Chain, ref)
	if err != nil {
		return zero, err
	}
	e, err := envelope.Decode(row.Envelope, n.Budget.Bytes)
	if err != nil || e.Operation != envelope.Deploy {
		return zero, indexapi.ErrRequest
	}
	// The only supported proof-free DEPLOY is fixed BTC regtest Gas, which
	// uses its native ID and has no legacy issuer witness. Match the indexer's
	// registration read: parse its body only, and attach the legacy witness
	// only for a proof-bearing compact DEPLOY, which uses the body ID.
	var b txcore.Body
	fixedGas := len(e.Proofs) == 0
	if fixedGas {
		valid, profileErr := btcGasNoPrivate(row, e, deployContext, n)
		if profileErr != nil {
			return zero, profileErr
		}
		if !valid {
			return zero, indexapi.ErrUnsupported
		}
		b, err = txcore.Parse(e.Data, n.Budget)
	} else {
		if row.TxID != e.TxID() {
			return zero, indexapi.ErrRequest
		}
		b, err = txcore.ParseEnvelope(e, n.Budget)
	}
	if err != nil || b.Context != deployContext || b.Deployment == nil {
		return zero, indexapi.ErrRequest
	}
	registration, err := b.Deployment.Encode(n.Budget.Bytes)
	if err != nil || !bytes.Equal(registration, naming.Registration) {
		return zero, indexapi.ErrRequest
	}
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: row.TxID})
	if err != nil {
		return zero, err
	}
	if origin.System || origin.Chain != deployContext.Chain || origin.Block.Height != ref.Height() ||
		origin.Block.Hash != blockHash || fixedGas && origin.HostTxID != row.TxID {
		return zero, indexapi.ErrChanged
	}
	return txcore.NativeDeployment{HostChain: origin.Chain, HostTxID: origin.HostTxID}, nil
}

func (c *IndexClient) compactDeploymentAction(ctx context.Context, q indexapi.Query, chain uint32,
	ref asset.Ref) (indexapi.Action, string, error) {
	position, err := sutxo.BirthPosition(ref.Height(), uint64(ref.TxIndex()))
	if err != nil {
		return indexapi.Action{}, "", err
	}
	scan := indexapi.ScanRequest{Query: q, Chain: chain, Height: ref.Height(), Limit: indexapi.MaxItems}
	var previous uint64
	for {
		page, err := c.CompactBlock(ctx, scan)
		if err != nil {
			return indexapi.Action{}, "", err
		}
		for i, row := range page.Actions {
			pos, _ := indexapi.DecimalUint(row.Position) // already checked by CompactBlock
			if i == 0 && scan.Offset != 0 && pos <= previous {
				return indexapi.Action{}, "", indexapi.ErrRequest
			}
			switch {
			case pos == position:
				return row, page.BlockHash, nil
			case pos > position:
				return indexapi.Action{}, "", indexapi.ErrNotFound
			}
			previous = pos
		}
		if page.Done {
			return indexapi.Action{}, "", indexapi.ErrNotFound
		}
		scan.BlockHash, scan.Offset = page.BlockHash, page.NextOffset
	}
}

// BTCPublicDeploymentSnapshot is an SDK read of the immutable terms from an
// accepted v1 DEPLOY. Origin contains the checked native host chain and H as
// well as P, the block, and the pinned view. TxIndex is the original position
// in that block, not an offset in the list of accepted XAP actions.
type BTCPublicDeploymentSnapshot struct {
	Terms   asset.PublicDeployTerms
	Origin  indexapi.ActionOriginResponse
	TxIndex uint32
}

// ReadBTCPublicDeployment reads one explicitly public P in a caller-pinned
// live BTC regtest view. Do not select P by resolving decrypted holdings.
// This checks accepted index history only, not raw Bitcoin evidence, the
// current issued amount, issuer authorization or spendability.
func (c *IndexClient) ReadBTCPublicDeployment(ctx context.Context, q indexapi.Query, p envelope.TxID,
	n CompactNetwork) (BTCPublicDeploymentSnapshot, error) {
	var zero BTCPublicDeploymentSnapshot
	if q.ExpectedView == nil || p == (envelope.TxID{}) {
		return zero, indexapi.ErrRequest
	}
	q, err := c.beginBTCGas(ctx, q, n)
	if err != nil {
		return zero, err
	}
	xctx := n.Policy.Instance()
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: p.String()})
	if err != nil {
		return zero, err
	}
	if origin.System || origin.Chain != xctx.Chain {
		return zero, indexapi.ErrUnsupported
	}
	block, err := c.ScanBlock(ctx, indexapi.ScanRequest{
		Query: q, Chain: origin.Chain, Height: origin.Block.Height, BlockHash: origin.Block.Hash, Limit: indexapi.MaxItems,
	})
	if err != nil {
		return zero, err
	}
	var row *indexapi.Action
	for i := range block.Actions {
		if block.Actions[i].TxID != origin.TxID {
			continue
		}
		if row != nil {
			return zero, indexapi.ErrChanged
		}
		row = &block.Actions[i]
	}
	if row == nil {
		return zero, indexapi.ErrChanged
	}
	pos, err := indexapi.DecimalUint(row.Position)
	if err != nil {
		return zero, err
	}
	height, index, err := sutxo.SplitBirthPosition(pos)
	if err != nil || height != origin.Block.Height || index == 0 || index == sutxo.SystemTxIndex {
		return zero, indexapi.ErrRequest
	}
	e, err := envelope.Decode(row.Envelope, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if !txcore.BTCPublicDeployFrame(e) {
		return zero, indexapi.ErrUnsupported
	}
	d, err := txcore.ParseBTCPublicDeploy(e, n.Budget.Bytes)
	if err != nil {
		return zero, err
	}
	if d.Context() != xctx {
		return zero, indexapi.ErrInstance
	}
	h, err := indexapi.ParseTxID(origin.HostTxID)
	if err != nil {
		return zero, err
	}
	derived, _, err := d.HostedIDs(xctx, h)
	if err != nil {
		return zero, err
	}
	if derived != p {
		return zero, indexapi.ErrChanged
	}
	return BTCPublicDeploymentSnapshot{Terms: d.Terms(), Origin: origin, TxIndex: uint32(index)}, nil
}

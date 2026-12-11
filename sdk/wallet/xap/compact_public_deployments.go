package xap

import (
	"bytes"
	"context"
	"math/big"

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
		if _, duplicate := wanted[refText]; duplicate {
			return fail(indexapi.ErrRequest)
		}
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
		if a.Naming == nil {
			return fail(indexapi.ErrChanged)
		}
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
		if _, duplicate := deployments[ticker]; duplicate {
			return fail(indexapi.ErrAmbiguousName)
		}
		nativeAssets[ticker] = meta
		deployments[ticker] = deployment
		delete(wanted, a.Ref)
	}
	if len(wanted) != 0 {
		return fail(indexapi.ErrChanged)
	}
	if err := c.current(ctx, snapshot.View); err != nil {
		return fail(err)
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
	// uses the common hosted Base and has no legacy issuer witness. Match the indexer's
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
		origin.Block.Hash != blockHash {
		return zero, indexapi.ErrChanged
	}
	if fixedGas {
		h, err := indexapi.ParseTxID(origin.HostTxID)
		if err != nil {
			return zero, err
		}
		p, err := txcore.CheckBTCGasDeployBase(e, deployContext, h, row.Base, n.Budget)
		if err != nil || p.String() != row.TxID {
			return zero, indexapi.ErrChanged
		}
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
	Issued  *big.Int // populated only by the pinned name query, not a historical DEPLOY read
	Origin  indexapi.ActionOriginResponse
	TxIndex uint32
	IssuerPkScript []byte // authenticated DEPLOY payer, from the pinned name view
}

// ResolvePublicDeployment resolves a public ticker or canonical AssetName
// through the existing name index, then checks its canonical DEPLOY action
// in the same pinned view. The returned Terms include the authenticated
// MintMode; the wallet never guesses it from a receiving address or request.
// As with ReadBTCPublicDeployment, this is accepted-history observation,
// not independent native source authentication or a mint authorization.
func (c *IndexClient) ResolvePublicDeployment(ctx context.Context, q indexapi.NameRequest, n CompactNetwork) (BTCPublicDeploymentSnapshot, error) {
	var zero BTCPublicDeploymentSnapshot
	if c == nil || ctx == nil || n.Policy == nil {
		return zero, indexapi.ErrRequest
	}
	pinned, err := c.beginBTCGas(ctx, q.Query, n)
	if err != nil {
		return zero, err
	}
	q.Query = pinned
	d, issued, issuer, err := c.client.ResolvePublicDeployment(ctx, q, n.Policy.Instance(), n.Budget.Bytes)
	if err != nil { return zero, err }
	if err := c.current(ctx, d.Origin.View); err != nil { return zero, err }
	return BTCPublicDeploymentSnapshot{Terms:d.Terms, Issued:issued, Origin:d.Origin, TxIndex:d.TxIndex, IssuerPkScript:issuer}, nil
}

// ReadBTCPublicDeployment reads a canonical accepted deployment in a pinned view.
func (c *IndexClient) ReadBTCPublicDeployment(ctx context.Context, q indexapi.Query, p envelope.TxID,
 n CompactNetwork) (BTCPublicDeploymentSnapshot, error) {
 var zero BTCPublicDeploymentSnapshot
 if q.ExpectedView == nil || p == (envelope.TxID{}) { return zero, indexapi.ErrRequest }
 q, err := c.beginBTCGas(ctx, q, n)
 if err != nil { return zero, err }
 d, err := indexapi.ReadPublicDeployment(ctx, c, q, p, n.Policy.Instance(), n.Budget.Bytes)
 if err != nil { return zero, err }
 if err := c.current(ctx, d.Origin.View); err != nil { return zero, err }
 return BTCPublicDeploymentSnapshot{Terms: d.Terms, Origin: d.Origin, TxIndex: d.TxIndex}, nil
}

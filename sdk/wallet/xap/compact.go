package xap

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"sort"

	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/gas"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

type CompactNetwork struct {
	Policy *gas.Policy
	Slots  map[byte]uint32
	Budget txcore.Budget
}
type CompactCoin struct {
	ID        envelope.OutPoint
	BirthSlot byte
	SUTXO     txcore.SUTXO
}
type CompactSpend struct {
	Coin CompactCoin
	Keys *PersonalKeys
}

// All witness data is local. HTTP only carries NoteIDs, references and pinned
// views; a caller cannot provide its own authenticated input commitments.
type CompactRequest struct {
	Query indexapi.Query
	Chain uint32
	// Parents is the complete, parent-first prefix of already verified local
	// actions. It is never published as an indexed balance. A new, unpublished
	// AssetRef and multiple issuances of one asset are not simulated.
	Parents    []*PreparedAction
	Inputs     []CompactSpend
	Outputs    []txcore.OutputWitness
	Deployment *asset.Registration
	Mint       *txcore.MintData
	Authority  [32]byte
	ExtraFee   *big.Int
	Sender     [32]byte
}

func CompactRecipient(k *PersonalKeys) (txcore.Recipient, error) {
	r, e := k.Recipient()
	if e != nil {
		return txcore.Recipient{}, e
	}
	return txcore.Recipient{View: r.ViewPublicKey, OwnerRoot: r.Owner}, nil
}
func (c *IndexClient) CompactSnapshot(ctx context.Context, q indexapi.CompactRequest, network CompactNetwork) (txcore.View, indexapi.CompactResponse, error) {
	if e := q.Validate(); e != nil {
		return txcore.View{}, indexapi.CompactResponse{}, e
	}
	pinned, status, err := c.pin(ctx, q.Query)
	if err != nil {
		return txcore.View{}, indexapi.CompactResponse{}, err
	}
	q.Query = pinned
	if err = checkNetwork(status, network); err != nil {
		return txcore.View{}, indexapi.CompactResponse{}, err
	}
	_, _, _, rule, err := status.Identity.Binding()
	if err != nil {
		return txcore.View{}, indexapi.CompactResponse{}, err
	}
	var r indexapi.CompactResponse
	if e := c.call(ctx, "/v1/xap/compact/view", q, &r); e != nil {
		return txcore.View{}, r, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return txcore.View{}, r, e
	}
	if r.TickerRule != rule {
		return txcore.View{}, r, indexapi.ErrInstance
	}
	v, e := r.Core(q, network.Policy, network.Slots)
	if e != nil {
		return txcore.View{}, r, e
	}
	// Pin every historical source lookup to the membership snapshot, including
	// callers which did not supply an ExpectedView themselves.
	q.ExpectedView = &r.View
	if e = c.bindSourceAnchors(ctx, q.Query, q.Chain, v.Sources); e != nil {
		return txcore.View{}, r, e
	}
	if e = c.bindMintAnchor(ctx, q.Query, &v); e != nil {
		return txcore.View{}, r, e
	}
	return v, r, nil
}

// Sources come from authenticated original members, not wallet hints. This
// also serves recovery, so it does not require the originals to remain unspent
// or currently spendable. Admission checks remain with the spending callers.
func (c *IndexClient) bindSourceAnchors(ctx context.Context, q indexapi.Query, chain uint32, sources map[envelope.OutPoint]txcore.InputSource) error {
	if q.ExpectedView == nil {
		return indexapi.ErrRequest
	}
	anchors := make(map[txcore.InputSource][32]byte)
	for id, source := range sources {
		if source.Chain == chain {
			if source.AnchorHash != ([32]byte{}) {
				return indexapi.ErrRequest
			}
			continue
		}
		key := source
		key.ShortID = 0
		key.AnchorHash = [32]byte{}
		hash, found := anchors[key]
		if !found {
			var err error
			hash, err = c.sourceAnchor(ctx, q, source)
			if err != nil {
				return err
			}
			anchors[key] = hash
		}
		if source.AnchorHash != ([32]byte{}) && source.AnchorHash != hash {
			return indexapi.ErrChanged
		}
		source.AnchorHash = hash
		sources[id] = source
	}
	return nil
}
func checkNetwork(status indexapi.Status, n CompactNetwork) error {
	if n.Policy == nil || n.Policy.Instance().Universe == ([32]byte{}) {
		return indexapi.ErrRequest
	}
	b, slots, p, _, err := status.Identity.Binding()
	if err != nil {
		return err
	}
	fp, err := n.Policy.Fingerprint()
	if err != nil {
		return err
	}
	if b != n.Budget || fp != p || len(slots) != len(n.Slots) {
		return indexapi.ErrInstance
	}
	for s, c := range slots {
		if n.Slots[s] != c {
			return indexapi.ErrInstance
		}
	}
	return nil
}
func checkedProfile(status indexapi.Status, v *txcore.Verifier, shape txcore.Shape, n CompactNetwork) error {
	if v == nil || v.Budget() != n.Budget || v.Shape().Relation() != shape.Relation() {
		return ErrPersonalProfile
	}
	if e := shape.Validate(n.Budget); e != nil {
		return e
	}
	fp, e := v.Fingerprint()
	return personalFingerprint(status, shape.Relation(), fp, e)
}
func sortedRefs(set map[asset.Ref]bool) []string {
	refs := make([]asset.Ref, 0, len(set))
	for ref := range set {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i] < refs[j] })
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = indexapi.RefText(r)
	}
	return out
}
func addOutputRefs(set map[asset.Ref]bool, outs []txcore.OutputWitness) {
	for _, o := range outs {
		for _, a := range o.Assets {
			set[a.Ref] = true
		}
	}
}
func (c *IndexClient) witnesses(ctx context.Context, q indexapi.Query, chain uint32, ins []CompactSpend, outs []txcore.OutputWitness, extra []asset.Ref, mintRef string, n CompactNetwork, parents []*PreparedAction) (txcore.View, []txcore.InputWitness, indexapi.CompactResponse, error) {
	fail := func(e error) (txcore.View, []txcore.InputWitness, indexapi.CompactResponse, error) {
		return txcore.View{}, nil, indexapi.CompactResponse{}, e
	}
	if n.Policy == nil {
		return fail(indexapi.ErrRequest)
	}
	if len(parents) > 0 {
		if err := c.checkPreparedActions(ctx, parents); err != nil {
			return fail(err)
		}
	}
	refs := map[asset.Ref]bool{}
	for _, ref := range extra {
		refs[ref] = true
	}
	addOutputRefs(refs, outs)
	request := indexapi.CompactRequest{Query: q, Chain: chain, MintRef: mintRef}
	for _, in := range ins {
		if in.Keys == nil || in.Keys.Universe != n.Policy.Instance().Universe || in.Coin.SUTXO.SpendChain != chain {
			return fail(indexapi.ErrRequest)
		}
		if e := in.Coin.SUTXO.CheckOwner(in.Keys.SpendSecret); e != nil {
			return fail(e)
		}
		request.Inputs = append(request.Inputs, indexapi.Hex(in.Coin.ID))
		for _, a := range in.Coin.SUTXO.Assets {
			refs[a.Ref] = true
		}
	}
	request.Refs = sortedRefs(refs)
	v, r, e := c.snapshotWithParents(ctx, request, n, parents)
	if e != nil {
		return fail(e)
	}
	inputs := make([]txcore.InputWitness, len(ins))
	members := make(map[envelope.OutPoint]indexapi.SUTXO, len(r.Members))
	for _, member := range r.Members {
		id, err := indexapi.ParseOutPoint(member.ID)
		if err != nil {
			return fail(err)
		}
		members[id] = member
	}
	for i, in := range ins {
		if _, spent := v.Spent[in.Coin.ID]; spent {
			return fail(ErrPersonalSpent)
		}
		if m, external := members[in.Coin.ID]; external && !m.Spendable {
			return fail(ErrPersonalImmature)
		}
		cm, e := in.Coin.SUTXO.Commitment(v.Context.Universe)
		if e != nil {
			return fail(e)
		}
		record := v.SUTXOs[in.Coin.ID]
		if cm != record.Commitment {
			return fail(indexapi.ErrRequest)
		}
		inputs[i] = txcore.InputWitness{ID: in.Coin.ID, SUTXO: in.Coin.SUTXO.Clone(), SpendSecret: in.Keys.SpendSecret}
	}
	return v, inputs, r, nil
}
func (c *IndexClient) PrepareCompact(ctx context.Context, r CompactRequest, n CompactNetwork, p *txcore.Prover, verifier *txcore.Verifier) (*PreparedAction, error) {
	if p == nil || verifier == nil || r.ExtraFee == nil || (r.Deployment != nil && r.Mint != nil) {
		return nil, indexapi.ErrRequest
	}
	q, status, xctx, e := c.beginPersonal(ctx, r.Query, r.Chain)
	if e != nil {
		return nil, e
	}
	if e = checkNetwork(status, n); e != nil {
		return nil, e
	}
	mintRef := ""
	var refs []asset.Ref
	if r.Mint != nil {
		mintRef = indexapi.RefText(r.Mint.Ref)
		refs = append(refs, r.Mint.Ref)
	}
	v, inputs, _, e := c.witnesses(ctx, q, r.Chain, r.Inputs, r.Outputs, refs, mintRef, n, r.Parents)
	if e != nil {
		return nil, e
	}
	shape := txcore.Shape{Operation: envelope.Transfer}
	if r.Deployment != nil {
		shape.Operation = envelope.Deploy
	}
	if r.Mint != nil {
		shape.Operation = envelope.Mint
	}
	for _, in := range inputs {
		shape.Inputs = append(shape.Inputs, len(in.SUTXO.Assets))
	}
	for _, o := range r.Outputs {
		shape.Outputs = append(shape.Outputs, len(o.Assets))
	}
	if e = checkedProfile(status, verifier, shape, n); e != nil {
		return nil, e
	}
	var action envelope.Envelope
	switch shape.Operation {
	case envelope.Deploy:
		action, e = p.BuildDeploy(v, *r.Deployment, r.Authority, inputs, r.Outputs, r.ExtraFee, r.Sender)
	case envelope.Mint:
		action, e = p.BuildMint(v, *r.Mint, r.Authority, inputs, r.Outputs, r.ExtraFee, r.Sender)
	default:
		action, e = p.Build(v, inputs, r.Outputs, r.ExtraFee, r.Sender)
	}
	if e != nil {
		return nil, e
	}
	result, e := verifier.Verify(v, action)
	if e != nil {
		return nil, e
	}
	var key [32]byte
	if result.Issuance != nil {
		key = result.Issuance.AssetKey
	}
	return c.sealPersonal(ctx, q, status, xctx, action, key, result, v, r.Parents)
}
func (c *IndexClient) CompactBlock(ctx context.Context, q indexapi.ScanRequest) (indexapi.CompactBlock, error) {
	if e := q.Validate(); e != nil {
		return indexapi.CompactBlock{}, e
	}
	var r indexapi.CompactBlock
	if e := c.call(ctx, "/v1/xap/compact/block", q, &r); e != nil {
		return r, e
	}
	if e := c.checkView(q.Query, r.View); e != nil {
		return r, e
	}
	if _, e := indexapi.ParseBlockFee(r.Chain, r.TotalFee); e != nil {
		return r, e
	}
	if r.Fee != nil {
		return r, indexapi.ErrRequest // no synthetic fee output in the current protocol
	}
	tip, ok := r.View.Tip(q.Chain)
	if !ok || tip.Height < 0 || r.Chain != q.Chain || r.Height != q.Height || r.Height > uint64(tip.Height) || len(r.Actions) > q.Limit || uint64(r.NextOffset) != uint64(q.Offset)+uint64(len(r.Actions)) || !r.Done && len(r.Actions) == 0 {
		return r, indexapi.ErrRequest
	}
	if _, e := indexapi.ParseID(r.BlockHash); e != nil {
		return r, e
	}
	if q.BlockHash != "" && q.BlockHash != r.BlockHash {
		return r, indexapi.ErrChanged
	}
	if r.Height == uint64(tip.Height) && r.BlockHash != tip.Hash {
		return r, indexapi.ErrChanged
	}
	var previous uint64
	for i, a := range r.Actions {
		pos, e := indexapi.DecimalUint(a.Position)
		if e != nil {
			return r, indexapi.ErrRequest
		}
		height, tx, e := sutxo.SplitBirthPosition(pos)
		if e != nil || height != r.Height || tx == sutxo.SystemTxIndex || i > 0 && pos <= previous || len(a.Envelope) == 0 {
			return r, indexapi.ErrRequest
		}
		previous = pos
		if _, e = indexapi.ParseTxID(a.TxID); e != nil {
			return r, e
		}
		if e = a.BTCSettlement.Validate(r.Chain, a.Envelope, indexapi.MaxBytes); e != nil {
			return r, e
		}
	}
	return r, nil
}

// Recovery reads accepted bytes plus authenticated original input records. It
// deliberately allows spent originals: cold recovery is not spending admission.
func (c *IndexClient) RecoverCompactAction(ctx context.Context, q indexapi.Query, chain uint32, a indexapi.Action, n CompactNetwork, keys *PersonalKeys) ([]CompactCoin, error) {
	return c.recoverCompactAction(ctx, q, chain, a, n, keys, nil, true)
}

// RecoverPreparedAction opens locally verified ciphertext without claiming the
// outputs are on-chain or available outside this explicitly supplied package.
func (c *IndexClient) RecoverPreparedAction(ctx context.Context, p *PreparedAction, n CompactNetwork, keys *PersonalKeys) ([]CompactCoin, error) {
	if p == nil {
		return nil, indexapi.ErrRequest
	}
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &p.view}
	a := indexapi.Action{TxID: indexapi.Hex(p.txID), Envelope: p.Bytes()}
	return c.recoverCompactAction(ctx, q, p.context.Chain, a, n, keys, p.parents, false)
}

func (c *IndexClient) recoverCompactAction(ctx context.Context, q indexapi.Query, chain uint32, a indexapi.Action, n CompactNetwork, keys *PersonalKeys, parents []*PreparedAction, historical bool) ([]CompactCoin, error) {
	if keys == nil || n.Policy == nil || keys.Universe != n.Policy.Instance().Universe {
		return nil, indexapi.ErrInstance
	}
	q, status, xctx, e := c.beginPersonal(ctx, q, chain)
	if e != nil {
		return nil, e
	}
	if e = checkNetwork(status, n); e != nil {
		return nil, e
	}
	env, e := envelope.Decode(a.Envelope, status.Identity.MaxActionBytes)
	if e != nil {
		return nil, e
	}
	const btcRegtest = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if xctx.Chain == btcRegtest && txcore.BTCPublicDeployFrame(env) {
		return nil, c.checkScannedBTCPublicDeploy(ctx, q, a, env, xctx, n)
	}
	if xctx.Chain == btcRegtest && txcore.BTCPaidMintFrame(env) {
		private, err := txcore.BTCPrivateMintFrame(env, n.Budget.Bytes)
		if err != nil {
			return nil, err
		}
		if private {
			// Native M/F openings are not legacy CompactCoin witnesses.
			// Do not hide them from an account scan or reinterpret their
			// immutable public deployment as a legacy AssetRef. The raw
			// block recovery API handles their actual host identity.
			return nil, indexapi.ErrUnsupported
		}
		mint, err := txcore.ParseBTCPaidMint(env, n.Budget.Bytes)
		if err != nil {
			return nil, err
		}
		return nil, c.checkScannedBTCPhysicalAction(ctx, q, a, xctx, n, func(h envelope.TxID) (envelope.TxID, error) {
			p, _, err := mint.CanonicalIDs(xctx, h, a.Base, n.Budget.Bytes)
			return p, err
		})
	}
	if xctx.Chain == btcRegtest {
		full, err := txcore.BTCFullMintSpendFrame(env, n.Budget.Bytes)
		if err != nil {
			return nil, err
		}
		if full {
			// The F predecessor is consumed, but all successors are
			// physical public BTC outputs. Verify the accepted action
			// identity before omitting it from the private recovery scan.
			layout, err := txcore.ParseBTCFullMintSpendLayout(env, xctx, n.Budget.Bytes)
			if err != nil {
				return nil, err
			}
			return nil, c.checkScannedBTCPhysicalAction(ctx, q, a, xctx, n, func(h envelope.TxID) (envelope.TxID, error) {
				p, _, err := layout.CanonicalLocalTransparentIDs(xctx, h, a.Base, n.Budget.Bytes)
				return p, err
			})
		}
	}
	// For the current inbound M profile, every BTC-local output is
	// transparent. Check the accepted shared identity rather than decoding
	// the compact carrier as a legacy private coin. The receiving chain
	// recovers its actual Anchor output independently.
	if historical && xctx.Chain == btcRegtest {
		if layout, err := txcore.ParseBTCMixedTransfer(env, n.Budget.Bytes); err == nil && layout.RequiresSemiCreationBase() {
			return nil, c.checkScannedBTCPhysicalAction(ctx, q, a, xctx, n, func(h envelope.TxID) (envelope.TxID, error) {
				p, _, err := layout.CheckSemiCreationBase(xctx, h, a.Base, n.Budget.Bytes)
				return p, err
			})
		}
	}
	if native, err := btcGasNoPrivate(a, env, xctx, n); err != nil || native {
		if err == nil && native {
			err = c.checkScannedBTCPhysicalAction(ctx, q, a, xctx, n, func(h envelope.TxID) (envelope.TxID, error) {
				if txcore.BTCGasDeployFrame(env) {
					return txcore.CheckBTCGasDeployBase(env, xctx, h, a.Base, n.Budget)
				}
				_, p, _, err := txcore.CheckBTCGasMintBase(env, xctx, h, a.Base, n.Budget.Bytes)
				return p, err
			})
		}
		return nil, err
	}
	var bodies []txcore.Body
	if txcore.PSXTRecognized(env.Data) {
		_, bs, err := txcore.DecodePSXT(env, n.Budget)
		if err != nil {
			return nil, err
		}
		bodies = bs[:]
	} else {
		b, err := txcore.Parse(env.Data, n.Budget)
		if err != nil {
			return nil, err
		}
		bodies = []txcore.Body{b}
	}
	request := indexapi.CompactRequest{Query: q, Chain: chain}
	refs := map[asset.Ref]bool{}
	outputs := 0
	for _, b := range bodies {
		for _, in := range b.Inputs {
			request.Inputs = append(request.Inputs, in.ID.String())
		}
		if b.Mint != nil {
			refs[b.Mint.Ref] = true
		}
		for _, o := range b.Outputs {
			outputs++
			for _, d := range o.Assets {
				if d.Kind == txcore.PublicEntry {
					refs[d.Ref] = true
				}
			}
		}
	}
	if outputs == 0 {
		return nil, nil
	}
	// Membership is read at the pinned current view, but a confirmed
	// action's fee/proof context is its original inclusion height. Never
	// derive it from the current tip, target spend domain or a wallet hint.
	var originalHeight uint64
	if historical {
		pos, err := indexapi.DecimalUint(a.Position)
		if err != nil {
			return nil, err
		}
		height, tx, err := sutxo.SplitBirthPosition(pos)
		if err != nil || tx == sutxo.SystemTxIndex {
			return nil, indexapi.ErrRequest
		}
		origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: a.TxID})
		if err != nil {
			return nil, err
		}
		if origin.System || origin.Chain != chain || origin.Block.Height != height {
			return nil, indexapi.ErrChanged
		}
		originalHeight = origin.Block.Height
	}
	recipient, e := CompactRecipient(keys)
	if e != nil {
		return nil, e
	}
	slot, err := xwire.ResolveChainSlot(n.Slots, chain)
	if err != nil {
		return nil, indexapi.ErrRequest
	}
	for attempt := 0; attempt <= n.Budget.Bytes/32; attempt++ {
		request.Refs = sortedRefs(refs)
		v, _, err := c.snapshotWithParents(ctx, request, n, parents)
		if err != nil {
			return nil, err
		}
		if historical {
			v.Height = originalHeight
		}
		bs, id, err := txcore.RecoveryBodies(v, env, n.Budget)
		if err != nil {
			return nil, err
		}
		if indexapi.Hex(id) != a.TxID {
			return nil, indexapi.ErrRequest
		}
		var result []CompactCoin
		var missing *txcore.MissingAsset
		offset := uint32(0)
		for _, b := range bs {
			var coins []txcore.Coin
			for g := range b.Groups {
				got, e := txcore.OpenGroup(v, b, g, keys.ViewSecret, recipient)
				if e == nil {
					coins = append(coins, got...)
				} else if errors.As(e, &missing) {
					break
				}
			}
			if missing != nil {
				break
			}
			for _, coin := range coins {
				result = append(result, CompactCoin{ID: envelope.OutPoint{Hash: id, Index: offset + coin.Index}, BirthSlot: slot, SUTXO: coin.SUTXO})
			}
			offset += uint32(len(b.Outputs))
		}
		if missing != nil {
			if refs[missing.Ref] {
				return nil, missing
			}
			refs[missing.Ref] = true
			continue
		}
		if err = c.current(ctx, *q.ExpectedView); err != nil {
			return nil, err
		}
		return result, nil
	}
	return nil, indexapi.ErrTooLarge
}

// checkScannedBTCPublicDeploy distinguishes a currently accepted v1 DEPLOY
// with only optional transparent Gas change from the fixed Gas carrier. This
// does not inspect the native outputs, recover a coin or attest spendability.
func (c *IndexClient) checkScannedBTCPublicDeploy(ctx context.Context, q indexapi.Query, a indexapi.Action,
	e envelope.Envelope, xctx envelope.Context, n CompactNetwork) error {
	if q.ExpectedView == nil {
		return indexapi.ErrRequest
	}
	d, err := txcore.ParseBTCPublicDeploy(e, n.Budget.Bytes)
	if err != nil {
		return err
	}
	if d.Context() != xctx {
		return indexapi.ErrInstance
	}
	return c.checkScannedBTCPhysicalAction(ctx, q, a, xctx, n, func(h envelope.TxID) (envelope.TxID, error) {
		p, _, err := d.CanonicalIDs(xctx, h, a.Base, n.Budget.Bytes)
		return p, err
	})
}

// Verify the exact accepted action and its shared Base at the pinned view.
// This is a scan filter for all-public successors, not native spend authority
// or a substitute for the transparent balance and host-ownership APIs.
func (c *IndexClient) checkScannedBTCPhysicalAction(ctx context.Context, q indexapi.Query, a indexapi.Action,
	xctx envelope.Context, n CompactNetwork, identity func(envelope.TxID) (envelope.TxID, error)) error {
	if q.ExpectedView == nil || identity == nil {
		return indexapi.ErrRequest
	}
	p, err := indexapi.ParseTxID(a.TxID)
	if err != nil || p == (envelope.TxID{}) {
		return indexapi.ErrRequest
	}
	pos, err := indexapi.DecimalUint(a.Position)
	if err != nil {
		return err
	}
	height, tx, err := sutxo.SplitBirthPosition(pos)
	if err != nil || tx == 0 || tx == sutxo.SystemTxIndex {
		return indexapi.ErrRequest
	}
	q, err = c.beginBTCGas(ctx, q, n) // recheck the same view and configured BTC regtest genesis
	if err != nil {
		return err
	}
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: a.TxID})
	if err != nil {
		return err
	}
	if origin.System || origin.Chain != xctx.Chain || origin.Block.Height != height {
		return indexapi.ErrChanged
	}
	h, err := indexapi.ParseTxID(origin.HostTxID)
	if err != nil {
		return err
	}
	expected, err := identity(h)
	if err != nil {
		return err
	}
	if expected != p {
		return indexapi.ErrChanged
	}
	// Origin supplies H and the exact block, but not the transaction position
	// or raw envelope. Check that those match the accepted block row as well.
	block, err := c.ScanBlock(ctx, indexapi.ScanRequest{
		Query: q, Chain: origin.Chain, Height: height, BlockHash: origin.Block.Hash, Limit: indexapi.MaxItems,
	})
	if err != nil {
		return err
	}
	for _, row := range block.Actions {
		if row.Position == a.Position {
			if row.TxID == a.TxID && bytes.Equal(row.Envelope, a.Envelope) && bytes.Equal(row.Base, a.Base) {
				return nil
			}
			break
		}
	}
	return indexapi.ErrChanged
}

// Obsolete fixture entry point. Fee accounting cannot be recovered as a coin.
func RecoverCompactFee(block indexapi.CompactBlock, n CompactNetwork) (*CompactCoin, error) {
	if block.Fee != nil {
		return nil, indexapi.ErrRequest
	}
	return nil, nil
}

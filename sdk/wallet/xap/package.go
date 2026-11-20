package xap

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	btctxscript "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	sntxscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// A package is a caller-owned, parent-first list, not a queue or a public
// balance. Only already verified PreparedActions may contribute local outputs.
// Issuance snapshots are not simulated: repeated issuance of the same asset
// and references to an as-yet unlocated deployment are not supported.
type preparedFacts struct {
	view        indexapi.View
	context     envelope.Context
	created     map[envelope.OutPoint]txcore.Record
	locked      map[envelope.OutPoint]bool
	spent       map[envelope.OutPoint]struct{}
	external    []envelope.OutPoint
	sources     map[envelope.OutPoint]txcore.InputSource
	commitments map[envelope.OutPoint][32]byte
}

func localPackage(actions []*PreparedAction) (preparedFacts, error) {
	f := preparedFacts{created: make(map[envelope.OutPoint]txcore.Record), locked: make(map[envelope.OutPoint]bool), spent: make(map[envelope.OutPoint]struct{}), sources: make(map[envelope.OutPoint]txcore.InputSource), commitments: make(map[envelope.OutPoint][32]byte)}
	if len(actions) == 0 || actions[0] == nil {
		return f, indexapi.ErrRequest
	}
	f.view, f.context = actions[0].view, actions[0].context
	seen := make(map[envelope.TxID]*PreparedAction)
	issued := make(map[[32]byte]bool)
	for _, p := range actions {
		if p == nil || len(p.raw) == 0 || p.context != f.context || seen[p.txID] != nil || len(p.sources) != len(p.inputs) || len(p.commitments) != len(p.inputs) || len(p.created) != len(p.sutxoIDs) {
			return f, indexapi.ErrRequest
		}
		if !p.view.Equal(f.view) {
			return f, indexapi.ErrChanged
		}
		for _, parent := range p.parents {
			if parent == nil || seen[parent.txID] != parent {
				return f, indexapi.ErrRequest
			}
		}
		if p.assetKey != ([32]byte{}) {
			if issued[p.assetKey] {
				return f, indexapi.ErrUnsupported
			}
			issued[p.assetKey] = true
		}
		locked := false
		if p.mintSource != nil {
			source := *p.mintSource
			if source.Chain == f.context.Chain || source.ShortID != 0 || source.AnchorHash == ([32]byte{}) {
				return f, indexapi.ErrRequest
			}
			height, err := source.AnchorHeight()
			depth, depthErr := asset.MintDepth(source.Chain)
			tip, ok := f.view.Tip(source.Chain)
			if err != nil || depthErr != nil || !ok || tip.Height < 0 || uint64(tip.Height) < height+depth {
				locked = true
			}
		}
		for _, id := range p.inputs {
			if _, spent := f.spent[id]; spent {
				return f, ErrPersonalSpent
			}
			source, ok := p.sources[id]
			cm, hasCommitment := p.commitments[id]
			if !ok || !hasCommitment {
				return f, indexapi.ErrRequest
			}
			if record, local := f.created[id]; local {
				if f.locked[id] {
					return f, ErrPersonalImmature
				}
				if source != (txcore.InputSource{Chain: f.context.Chain}) || record.Description.SpendChain != f.context.Chain || record.Commitment != cm {
					return f, indexapi.ErrRequest
				}
			} else {
				f.external = append(f.external, id)
				f.sources[id], f.commitments[id] = source, cm
				if source.Chain != f.context.Chain {
					height, err := source.AnchorHeight()
					depth, depthErr := asset.MintDepth(source.Chain)
					tip, ok := f.view.Tip(source.Chain)
					if err != nil || depthErr != nil || !ok || tip.Height < 0 || uint64(tip.Height) < height+depth {
						locked = true
					}
				}
			}
			f.spent[id] = struct{}{}
		}
		for i, id := range p.sutxoIDs {
			record, ok := p.created[id]
			_, duplicate := f.created[id]
			_, consumedBeforeBirth := f.spent[id]
			if !ok || duplicate || consumedBeforeBirth || id.Hash != p.txID || id.Index != uint32(i) || record.Validate() != nil {
				return f, indexapi.ErrRequest
			}
			f.created[id] = record
			f.locked[id] = locked
		}
		seen[p.txID] = p
	}
	return f, nil
}

func (c *IndexClient) checkPreparedActions(ctx context.Context, actions []*PreparedAction) error {
	if c == nil || ctx == nil {
		return indexapi.ErrRequest
	}
	f, err := localPackage(actions)
	if err != nil {
		return err
	}
	if f.view.Instance != c.instance {
		return indexapi.ErrInstance
	}
	if err = c.current(ctx, f.view); err != nil {
		return err
	}
	for _, p := range actions {
		if p.mintSource == nil {
			continue
		}
		hash, err := c.sourceAnchor(ctx, indexapi.Query{Scope: indexapi.Live, ExpectedView: &f.view}, *p.mintSource)
		if err != nil {
			return err
		}
		if hash != p.mintSource.AnchorHash {
			return indexapi.ErrChanged
		}
	}
	// Recheck every external ancestor input, not just the final child's inputs.
	// Package outputs have no asserted birth position and are never queried as
	// if they were already accepted by the indexer.
	for start := 0; start < len(f.external); start += indexapi.MaxItems {
		end := start + indexapi.MaxItems
		if end > len(f.external) {
			end = len(f.external)
		}
		q := indexapi.IDsRequest{Query: indexapi.Query{Scope: indexapi.Live, ExpectedView: &f.view}}
		for _, id := range f.external[start:end] {
			q.IDs = append(q.IDs, indexapi.Hex(id))
		}
		r, err := c.SUTXOs(ctx, q)
		if err != nil {
			return err
		}
		sources := make(map[envelope.OutPoint]txcore.InputSource, len(r.Items))
		for i, item := range r.Items {
			if item.Error != nil {
				return item.Error
			}
			m := item.SUTXO
			id := f.external[start+i]
			if m.SpendChain != f.context.Chain {
				return indexapi.ErrRequest
			}
			if m.Spent {
				return ErrPersonalSpent
			}
			if !m.Spendable {
				return ErrPersonalImmature
			}
			cm, err := indexapi.ParseID(m.Commitment)
			if err != nil || cm != f.commitments[id] {
				return indexapi.ErrChanged
			}
			position, err := indexapi.DecimalUint(m.Position)
			if err != nil {
				return err
			}
			height, tx, err := sutxo.SplitBirthPosition(position)
			if err != nil || height != m.BirthHeight {
				return indexapi.ErrRequest
			}
			// The slot was authenticated when sealing this immutable instance.
			short, err := sutxo.NewShortID(sutxo.ShortID(f.sources[id].ShortID).Slot(), height, uint32(tx), id.Index)
			if err != nil {
				return err
			}
			sources[id] = txcore.InputSource{Chain: m.BirthChain, BirthHeight: m.BirthHeight, ShortID: uint64(short)}
		}
		if err = c.bindSourceAnchors(ctx, q.Query, f.context.Chain, sources); err != nil {
			return err
		}
		for id, source := range sources {
			if f.sources[id] != source {
				return indexapi.ErrChanged
			}
		}
	}
	return c.current(ctx, f.view)
}

func (c *IndexClient) snapshotWithParents(ctx context.Context, q indexapi.CompactRequest, n CompactNetwork, parents []*PreparedAction) (txcore.View, indexapi.CompactResponse, error) {
	if len(parents) == 0 {
		return c.CompactSnapshot(ctx, q, n)
	}
	fail := func(err error) (txcore.View, indexapi.CompactResponse, error) {
		return txcore.View{}, indexapi.CompactResponse{}, err
	}
	if q.Validate() != nil || n.Policy == nil {
		return fail(indexapi.ErrRequest)
	}
	f, err := localPackage(parents)
	if err != nil {
		return fail(err)
	}
	if f.context.Chain != q.Chain || f.context.Universe != n.Policy.Instance().Universe {
		return fail(indexapi.ErrInstance)
	}
	if q.ExpectedView == nil || !q.ExpectedView.Equal(f.view) {
		return fail(indexapi.ErrChanged)
	}
	local := make(map[envelope.OutPoint]txcore.Record)
	request := q
	request.Inputs = nil
	for _, text := range q.Inputs {
		id, parseErr := indexapi.ParseOutPoint(text)
		record, found := f.created[id]
		if parseErr != nil || !found {
			request.Inputs = append(request.Inputs, text)
			continue
		}
		if _, spent := f.spent[id]; spent {
			return fail(ErrPersonalSpent)
		}
		if f.locked[id] {
			return fail(ErrPersonalImmature)
		}
		if record.Description.SpendChain != q.Chain {
			return fail(indexapi.ErrRequest)
		}
		local[id] = record
	}
	v, r, err := c.CompactSnapshot(ctx, request, n)
	if err != nil {
		return fail(err)
	}
	for id, record := range local {
		v.SUTXOs[id] = record.Clone()
		// No birth height or short locator is asserted for a local output.
		// Same-chain authorization uses its real long ID and original record.
		v.Sources[id] = txcore.InputSource{Chain: q.Chain}
	}
	for id := range f.spent {
		v.Spent[id] = struct{}{}
	}
	return v, r, nil
}

// SignedPackageItem pairs immutable XAP intent with a locally checked native
// signature. Supply the full package in parent-first order, including roots.
type SignedPackageItem struct {
	Action  *PreparedAction
	Carrier SignedCarrier
}

var ErrPackageRejected = errors.New("ordered transaction package stopped after host rejection")

// BroadcastPackage validates the entire external-input snapshot and both XAP
// and native ordering before submitting anything. Each subsequent native tx
// must spend the previous BTC/SN change or use the next nonce of the same ETH
// sender. This is ordered submission, not atomic acceptance. The returned slice
// contains only attempted transactions; rejected/unknown stops the package.
// No view refresh, re-signing, fee adjustment or automatic resend occurs after
// the first submission, including when our own parent changes the live view.
func (c *IndexClient) BroadcastPackage(ctx context.Context, items []SignedPackageItem) ([]indexapi.BroadcastResponse, error) {
	if c == nil || ctx == nil || len(items) == 0 || items[0].Action == nil {
		return nil, indexapi.ErrRequest
	}
	chain := items[0].Action.context.Chain
	actions := make([]*PreparedAction, len(items))
	raw := make([][]byte, len(items))
	ids := make([]string, len(items))
	for i, item := range items {
		if item.Action == nil || item.Action.context.Chain != chain {
			return nil, indexapi.ErrRequest
		}
		var err error
		raw[i], ids[i], err = submissionBytes(chain, item.Carrier)
		if err != nil {
			return nil, err
		}
		if item.Carrier.TxID() != item.Action.txID {
			return nil, indexapi.ErrRequest
		}
		actions[i] = item.Action
	}
	if err := checkNativePackage(chain, items, raw); err != nil {
		return nil, err
	}
	host, err := c.submissionHost(ctx, chain)
	if err != nil {
		return nil, err
	}
	if err = c.checkPreparedActions(ctx, actions); err != nil {
		return nil, err
	}
	results := make([]indexapi.BroadcastResponse, 0, len(items))
	for i := range items {
		if err = ctx.Err(); err != nil {
			return results, err
		}
		response, err := c.broadcastBytes(ctx, host, raw[i], ids[i])
		if response.HostTxID != "" {
			results = append(results, response)
		}
		if err != nil {
			return results, err
		}
		switch response.Result {
		case "rejected":
			return results, ErrPackageRejected
		case "unknown":
			return results, ErrBroadcastUnknown
		}
	}
	return results, nil
}

func checkNativePackage(chain uint32, items []SignedPackageItem, raw [][]byte) error {
	bad := func(i int) error {
		return fmt.Errorf("native package ordering at item %d: %w", i, indexapi.ErrRequest)
	}
	switch chain >> 8 {
	case 0:
		var previous *btcwire.MsgTx
		spent := make(map[btcwire.OutPoint]bool)
		for i, data := range raw {
			tx := btcwire.NewMsgTx(2)
			r := bytes.NewReader(data)
			if tx.Deserialize(r) != nil || r.Len() != 0 || len(tx.TxOut) != 2 {
				return bad(i)
			}
			change := tx.TxOut[1]
			if change.Value <= 0 || change.Value != items[i].Carrier.(*SignedBitcoinCarrier).ChangeSat() || !btctxscript.IsPayToTaproot(change.PkScript) {
				return bad(i)
			}
			linked := i == 0
			for _, in := range tx.TxIn {
				if spent[in.PreviousOutPoint] {
					return bad(i)
				}
				spent[in.PreviousOutPoint] = true
				if previous != nil && in.PreviousOutPoint.Hash == previous.TxHash() && in.PreviousOutPoint.Index == 1 {
					linked = bytes.Equal(previous.TxOut[1].PkScript, change.PkScript)
				}
			}
			if !linked {
				return bad(i)
			}
			previous = tx
		}
	case 1:
		var previous *snwire.MsgTx
		spent := make(map[snwire.OutPoint]bool)
		for i, data := range raw {
			tx := snwire.NewMsgTx(2)
			r := bytes.NewReader(data)
			if tx.Deserialize(r) != nil || r.Len() != 0 || len(tx.TxOut) != 2 {
				return bad(i)
			}
			change := tx.TxOut[1]
			if change.Value <= 0 || change.Value != items[i].Carrier.(*SignedSatoshiNetCarrier).ChangeSat() || len(change.Assets) != 0 || !sntxscript.IsPayToTaproot(change.PkScript) {
				return bad(i)
			}
			linked := i == 0
			for _, in := range tx.TxIn {
				if spent[in.PreviousOutPoint] {
					return bad(i)
				}
				spent[in.PreviousOutPoint] = true
				if previous != nil && in.PreviousOutPoint.Hash == previous.TxHash() && in.PreviousOutPoint.Index == 1 {
					linked = bytes.Equal(previous.TxOut[1].PkScript, change.PkScript)
				}
			}
			if !linked {
				return bad(i)
			}
			previous = tx
		}
	case 2:
		var previous *types.Transaction
		var owner ethcommon.Address
		for i, data := range raw {
			tx := new(types.Transaction)
			if tx.UnmarshalBinary(data) != nil || tx.Type() != types.DynamicFeeTxType {
				return bad(i)
			}
			sender, err := types.Sender(types.NewLondonSigner(tx.ChainId()), tx)
			if err != nil {
				return bad(i)
			}
			if previous != nil && (sender != owner || tx.ChainId().Cmp(previous.ChainId()) != 0 || previous.Nonce() == ^uint64(0) || tx.Nonce() != previous.Nonce()+1) {
				return bad(i)
			}
			owner, previous = sender, tx
		}
	default:
		return indexapi.ErrUnsupported
	}
	return nil
}

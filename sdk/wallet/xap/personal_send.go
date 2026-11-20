package xap

import (
	"bytes"
	"context"
	"errors"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

var (
	ErrPersonalFunds    = errors.New("insufficient XAP asset inputs")
	ErrPersonalSpent    = errors.New("XAP Note already consumed")
	ErrPersonalImmature = errors.New("XAP Note or its dependency is not mature")
	ErrPersonalProfile  = errors.New("requested action relation is not enabled")
)

type PersonalRecipient struct{ Universe, Owner, ViewPublicKey [32]byte }

// PreparedAction contains immutable public intent, not secrets, a host signature
// or accepted balance. Fresh signing/submission requires its checked live view.
type PreparedAction struct {
	raw              []byte
	txID             envelope.TxID
	assetKey         [32]byte
	sutxoIDs, inputs []envelope.OutPoint
	sources          map[envelope.OutPoint]txcore.InputSource
	mintSource       *txcore.InputSource
	commitments      map[envelope.OutPoint][32]byte
	created          map[envelope.OutPoint]txcore.Record
	parents          []*PreparedAction
	context          envelope.Context
	view             indexapi.View
}

func (p *PreparedAction) Bytes() []byte {
	if p == nil {
		return nil
	}
	return bytes.Clone(p.raw)
}
func (p *PreparedAction) TxID() envelope.TxID {
	if p == nil {
		return [32]byte{}
	}
	return p.txID
}
func (p *PreparedAction) AssetKey() [32]byte {
	if p == nil {
		return [32]byte{}
	}
	return p.assetKey
}
func (p *PreparedAction) SUTXOIDs() []envelope.OutPoint {
	if p == nil {
		return nil
	}
	return append([]envelope.OutPoint(nil), p.sutxoIDs...)
}
func (p *PreparedAction) InputIDs() []envelope.OutPoint {
	if p == nil {
		return nil
	}
	return append([]envelope.OutPoint(nil), p.inputs...)
}
func (p *PreparedAction) Context() envelope.Context {
	if p == nil {
		return envelope.Context{}
	}
	return p.context
}
func cloneSendView(v indexapi.View) indexapi.View {
	v.Chains = append([]indexapi.ChainView(nil), v.Chains...)
	return v
}
func (p *PreparedAction) View() indexapi.View {
	if p == nil {
		return indexapi.View{}
	}
	return cloneSendView(p.view)
}
func (p *PreparedAction) Envelope() (envelope.Envelope, error) {
	if p == nil || len(p.raw) == 0 {
		return envelope.Envelope{}, indexapi.ErrRequest
	}
	return envelope.Decode(bytes.Clone(p.raw), len(p.raw))
}
func (c *IndexClient) CheckPrepared(ctx context.Context, p *PreparedAction) error {
	if c == nil || p == nil {
		return indexapi.ErrRequest
	}
	actions := append([]*PreparedAction(nil), p.parents...)
	return c.checkPreparedActions(ctx, append(actions, p))
}
func (c *IndexClient) beginPersonal(ctx context.Context, q indexapi.Query, chain uint32) (indexapi.Query, indexapi.Status, envelope.Context, error) {
	if q.Scope.Normalized() != indexapi.Live {
		return q, indexapi.Status{}, envelope.Context{}, indexapi.ErrRequest
	}
	q, s, err := c.pin(ctx, q)
	if err != nil {
		return q, s, envelope.Context{}, err
	}
	found := false
	for _, h := range s.Identity.Hosts {
		found = found || h.Chain == chain
	}
	if !found {
		return q, s, envelope.Context{}, indexapi.ErrRequest
	}
	u, err := indexapi.ParseID(s.Identity.Universe)
	return q, s, envelope.Context{Universe: u, Chain: chain}, err
}
func personalFingerprint(s indexapi.Status, name string, fp [32]byte, err error) error {
	if err != nil {
		return err
	}
	for _, r := range s.Identity.Relations {
		if r.Name == name {
			if r.Fingerprint != indexapi.Hex(fp) {
				return indexapi.ErrInstance
			}
			return nil
		}
	}
	return ErrPersonalProfile
}
func (c *IndexClient) sealPersonal(ctx context.Context, q indexapi.Query, s indexapi.Status, xctx envelope.Context, e envelope.Envelope, key [32]byte, result txcore.Result, v txcore.View, parents []*PreparedAction) (*PreparedAction, error) {
	raw, err := envelope.Encode(e, s.Identity.MaxActionBytes)
	if err != nil {
		return nil, err
	}
	if result.TxID != e.TxHash() {
		return nil, indexapi.ErrRequest
	}
	if q.ExpectedView == nil {
		return nil, indexapi.ErrRequest
	}
	sealedSources := make(map[envelope.OutPoint]txcore.InputSource, len(result.SpentSUTXOIDs))
	commitments := make(map[envelope.OutPoint][32]byte, len(result.SpentSUTXOIDs))
	for _, input := range result.SpentSUTXOIDs {
		source, ok := v.Sources[input]
		if !ok {
			return nil, indexapi.ErrNotReady
		}
		record, ok := v.SUTXOs[input]
		if !ok {
			return nil, indexapi.ErrNotReady
		}
		sealedSources[input] = source
		commitments[input] = record.Commitment
	}
	created := make(map[envelope.OutPoint]txcore.Record, len(result.Outputs))
	outputs := make([]envelope.OutPoint, len(result.Outputs))
	for i, output := range result.Outputs {
		outputs[i] = output.ID
		created[output.ID] = output.Record.Clone()
	}
	p := &PreparedAction{raw: bytes.Clone(raw), txID: result.TxID, assetKey: key, sutxoIDs: outputs, inputs: append([]envelope.OutPoint(nil), result.SpentSUTXOIDs...), sources: sealedSources, commitments: commitments, created: created, parents: append([]*PreparedAction(nil), parents...), context: xctx, view: cloneSendView(*q.ExpectedView)}
	if e.Operation == envelope.Mint && v.Issuance != nil && v.Issuance.Chain != xctx.Chain {
		s := v.Issuance
		source := s.Source()
		p.mintSource = &source
	}
	if err = c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

package wallet

import (
	"context"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var errRGB11CoreBehind = fmt.Errorf("%w: Core has not applied this carrier evidence height", errRGB11StaleLocal)

type rgb11PublicationFrontierKey struct{}

type rgb11RecoveryFrontierKey struct{}
type rgb11SpliceRecipientFrontierKey struct{}

type rgb11RecoveryFrontier struct {
	epoch               uint64
	settlement          *rgb11AccountSettlement
	replay              *l1CarrierPoint
	observation         l1CarrierPoint
	spends              map[string]l1CarrierPoint
	spliceReanchors     map[string]rgbSpliceReanchor
	unstableFrontier    *l1CarrierPoint
	requireExactTip     bool
	requireMined        *l1CarrierPoint
	minedRecipientPoint string
	minedWitness        string
	spliceEvidence      *rgb11CandidateEvidence
}

type rgb11CarrierPublication struct {
	point l1CarrierPoint
	view  l1PublicationView
}

type l1PublicationView struct {
	point                           l1CarrierPoint
	pending                         l1CarrierPoint
	reorg, application, publication uint64
	core                            bool
}

func rgb11PublishFrontierFromCtx(ctx context.Context) *rgb11CarrierPublication {
	if ctx == nil {
		return nil
	}
	publication, _ := ctx.Value(rgb11PublicationFrontierKey{}).(*rgb11CarrierPublication)
	return publication
}

func withRGB11PublicationFrontier(ctx context.Context, publication *rgb11CarrierPublication) context.Context {
	if publication == nil {
		return ctx
	}
	return context.WithValue(ctx, rgb11PublicationFrontierKey{}, publication)
}

// A real fixed-source candidate samples the existing block consumer before
// reading Bitcoin evidence. No tip RPC is used for local-only test providers,
// and ordinary assets never enter this path.
func (p *rgb11Manager) captureRGB11PublicationView(provider rgb11wallet.BitcoinEvidenceProvider) (*l1PublicationView, error) {
	source, ok := provider.(*indexerBitcoinEvidenceProvider)
	if !ok || source.client == nil {
		return nil, nil
	}
	if _, ok := source.client.(rgb11BitcoinEvidenceRPC); !ok {
		return nil, nil
	}
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	view, err := owner.l1PublicationViewLocked()
	if err != nil {
		return nil, err
	}
	return &view, nil
}

func (p *Manager) l1PublicationViewLocked() (l1PublicationView, error) {
	view := l1PublicationView{reorg: p.l1CarrierReorgEpoch.Load(), application: p.l1CarrierApplyGeneration,
		publication: p.l1CarrierPublicationGeneration.Load(), core: p.IsServerMode()}
	if view.core {
		_, view.point = p.coreL1BranchState()
	}
	return view, nil
}

func (p *rgb11Manager) captureRGB11PublicationFrontier(provider *indexerBitcoinEvidenceProvider) (*rgb11CarrierPublication, error) {
	view, err := p.captureRGB11PublicationView(provider)
	if err != nil || view == nil {
		return nil, err
	}
	tip, err := provider.GetTip()
	if err != nil {
		return nil, err
	}
	return newRGB11CarrierPublication(view, tip)
}

func newRGB11CarrierPublication(view *l1PublicationView, tip *rgb11wallet.BitcoinTip) (*rgb11CarrierPublication, error) {
	if view == nil {
		return nil, nil
	}
	point, err := rgb11PublicationPoint(tip)
	if err != nil {
		return nil, err
	}
	return &rgb11CarrierPublication{point: *point, view: *view}, nil
}

func rgb11PublicationPoint(tip *rgb11wallet.BitcoinTip) (*l1CarrierPoint, error) {
	if tip == nil {
		return nil, ErrRGB11Inconsistent
	}
	point := l1CarrierPoint{Height: tip.Height, Hash: tip.BlockHash}
	if !point.valid() {
		return nil, fmt.Errorf("%w: invalid RGB carrier publication tip", ErrRGB11Inconsistent)
	}
	return &point, nil
}

func verifyRGB11PublicationPoint(provider *indexerBitcoinEvidenceProvider, publication *rgb11CarrierPublication) error {
	if publication == nil {
		return nil
	}
	point := publication.point
	hash, err := provider.blockHashAt(point.Height)
	if err != nil {
		return err
	}
	if hash != point.Hash {
		return fmt.Errorf("%w: RGB carrier publication branch changed", errRGB11StaleLocal)
	}
	return nil
}

// The reservation and Locker are already held. Serialize only local state
// with the consumer's Pending/ACK publication: starting a block later than
// the operation's evidence before the Locker becomes visible is not safe.
func (p *rgb11Manager) stageRGB11CommitFrontier(batch indexer.WriteBatch, publication *rgb11CarrierPublication,
	recovery *rgb11RecoveryFrontier, anchor ...*rgb11FirstAnchor) (func(bool), error) {
	var first *rgb11FirstAnchor
	if len(anchor) != 0 {
		first = anchor[0]
	}
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	release := owner.l1CarrierFrontierMu.Unlock
	dropFirst := func() bool {
		if first == nil || !first.pending {
			return false
		}
		if !first.newCarrier {
			publication = nil // the ordinary commit did not require a new carrier publication
		}
		first = nil
		return true
	}
	if first != nil && (publication == nil || owner.IsServerMode() ||
		owner.l1CarrierReorgEpoch.Load() != first.epoch || !p.scopeStates.firstRGB11AnchorReady(first.scope, first.auth)) {
		if !dropFirst() {
			release()
			return nil, errRGB11FirstAnchorPending
		}
	}
	if !owner.IsServerMode() && p.rgb11ScopeState().ReconciliationState == "reorging" &&
		((publication != nil && (first == nil || first.newCarrier)) || recovery != nil && len(recovery.spends) != 0) {
		release()
		return nil, errL1BranchRecoveryInProgress
	}
	if recovery != nil {
		// Recheck only local state while reservation + Locker are held. A
		// completed rewind of an identical-looking cursor also changes the
		// epoch, so it cannot reinsert an observation from the old branch.
		if _, err := p.checkRGB11SpendFrontierLocked(recovery); err != nil {
			release()
			return nil, err
		}
	}
	if publication == nil {
		return func(bool) { release() }, nil
	}
	point := publication.point
	now, err := owner.l1PublicationViewLocked()
	if err != nil {
		release()
		return nil, err
	}
	if now != publication.view || owner.l1CarrierRewinds != 0 ||
		owner.l1CarrierApplyActive != 0 || now.pending.valid() ||
		(now.core && owner.l1CarrierHighestApplied > now.point.Height) ||
		now.point.Height > point.Height || (now.point.valid() && now.point.Height == point.Height && now.point != point) {
		if first != nil && !first.newCarrier && dropFirst() {
			return func(bool) { release() }, nil
		}
		release()
		return nil, fmt.Errorf("%w: Bitcoin consumer changed before publishing its newly protected input", errRGB11StaleLocal)
	}
	if first != nil {
		// The proof, exact live protection, and this first scoped cursor
		// share Flush. Existing (including corrupt) bytes are not replaced.
		if _, err := p.loadRGB11L1MonitorCheckpoint(); !errors.Is(err, indexer.ErrKeyNotFound) {
			if !dropFirst() {
				release()
				if err != nil {
					return nil, err
				}
				return nil, errRGB11StaleLocal
			}
			if publication == nil {
				return func(bool) { release() }, nil
			}
		}
	}
	if first != nil {
		raw, err := encodeRGB11L1MonitorCheckpoint(first.checkpoint)
		if err == nil {
			err = p.projectionStore.StageLocalMetadata(batch, p.l1MonitorMetadataKey(), raw)
		}
		if err != nil {
			release()
			return nil, err
		}
	}
	finish := func(committed bool) {
		if committed && (first == nil || first.newCarrier) {
			owner.l1CarrierPublicationGeneration.Add(1)
		}
		release()
	}
	if now.core {
		if err := owner.requireCoreL1Branch(); err != nil && (recovery == nil || recovery.replay == nil) {
			release()
			return nil, err
		}
		if now.point.Height != point.Height {
			release()
			return nil, errRGB11CoreBehind
		}
		if !now.point.valid() {
			// The existing Core idle consumer can save H without a hash.
			// Anchor exactly its existing H in the same batch as the new
			// carrier. Do not advance a block or replace a known hash.
			owner.status.Lock()
			state := snapshotStatusLocked(owner.status)
			if state.BlockHashMapL1 == nil {
				state.BlockHashMapL1 = make(map[int]string)
			}
			state.BlockHashMapL1[int(point.Height)] = point.Hash
			raw, err := EncodeToBytes(&state)
			if err == nil {
				err = batch.Put([]byte(DB_KEY_STATUS), raw)
			}
			if err != nil {
				owner.status.Unlock()
				release()
				return nil, err
			}
			return func(committed bool) {
				if committed {
					owner.status.BlockHashMapL1 = state.BlockHashMapL1
				}
				owner.status.Unlock()
				finish(committed)
			}, nil
		}
		return finish, nil
	}
	// Client publications use their existing fixed-source evidence recheck
	// and the local commit gate. They have no block application to await.
	return finish, nil
}

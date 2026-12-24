package wallet

import (
	"context"
	"errors"
	"fmt"
	"time"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// A candidate operation owns the complete local read/build/commit interval.
// Network evidence stays outside the short reservation commit gate. A stale
// local read is safe to rebuild only before any candidate has been published.
type rgb11CandidateKind uint8

const (
	rgb11AcceptCandidate rgb11CandidateKind = iota
	rgb11PrepareCandidate
	rgb11RefreshCandidate
)

// Only refresh may rebuild on a proven extension of the canonical chain.
type rgb11RefreshContext struct {
	context.Context
	work *rgb11LocalWork
}

type rgb11CandidateFactsKey struct{}
type rgb11MonitorRefreshKey struct{}
type rgb11TxAdvanceKey struct{}

type rgb11RecoveryEpochKey struct{}

// Forced replay spans an initial resolution, a journal builder and a final
// resolution. All three may contribute Bitcoin facts to the same commit.
func rgb11TrackedCandidateFacts(ctx context.Context) *rgb11CandidateEvidence {
	if ctx == nil {
		return nil
	}
	facts, _ := ctx.Value(rgb11CandidateFactsKey{}).(*rgb11CandidateEvidence)
	return facts
}

func (p *rgb11Manager) rgb11CandidateFactSource(ctx context.Context) rgb11wallet.BitcoinEvidenceProvider {
	if facts := rgb11TrackedCandidateFacts(ctx); facts != nil {
		return facts
	}
	return p.evidence
}

var errRGB11TipAdvanced = errors.New("Bitcoin chain advanced during RGB11 refresh")

type rgb11CandidateOp struct {
	kind            rgb11CandidateKind
	points          []string
	requestID       string
	raw             []byte
	expectedTxID    string
	expectedVout    *uint32
	localTransferID string
}

type rgb11CandidateResult struct {
	current   *RGB11WalletSnapshot
	candidate *RGB11WalletSnapshot
	resolved  *RGB11WalletSnapshot
	receipt   *rgb11wallet.ValidationReceipt
	refresh   *RGB11RefreshResult
}

func (p *rgb11Manager) runRGB11Candidate(ctx context.Context,
	op rgb11CandidateOp) (*rgb11CandidateResult, error) {
	if p == nil || p.engineStore == nil ||
		p.projectionStore == nil || p.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Keep the original operation and its selected wallet fixed across attempts.
	op.raw = append([]byte(nil), op.raw...)
	if op.expectedVout != nil {
		vout := *op.expectedVout
		op.expectedVout = &vout
	}
	walletID, err := p.RGB11WalletID()
	if err != nil {
		return nil, err
	}
	scope := p.rgb11ScopeKey()

	lastRetry := errRGB11StaleLocal
	var deferSpliceAbsence bool
	firstAnchor := rgb11FirstAnchorFrom(ctx)
	monitor := op.kind == rgb11RefreshCandidate && ctx.Value(rgb11MonitorRefreshKey{}) != nil
	var advance *rgb11TxAdvance
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		actualID, err := p.RGB11WalletID()
		if err != nil {
			return nil, err
		}
		if actualID != walletID || p.rgb11ScopeKey() != scope {
			return nil, errAccountSnapshotChanged
		}
		var current *RGB11WalletSnapshot
		fork, _ := ctx.Value(rgb11ReplayKey{}).(*RGB11L1ReorgEvent)
		branch, _ := ctx.Value(rgb11ForkCommitKey{}).(*rgb11ForkCommit)
		if firstAnchor != nil || fork == nil && (ctx.Value(rgb11ReplayKey{}) != nil || ctx.Value(rgb11RecoveryAnchorKey{}) != nil) {
			current, err = p.readRGB11Local(walletID)
		} else {
			seed := rgbSelection{fork: fork, points: op.points, refresh: op.kind == rgb11RefreshCandidate && op.expectedTxID == "", requests: []string{op.requestID}, txs: []string{op.expectedTxID}, transfers: []string{op.localTransferID}}
			if hits, ok := ctx.Value(rgb11MonitorRefreshKey{}).(rgbSelection); monitor && ok {
				seed = hits
			}
			if point, ok := ctx.Value(rgb11SplicePointKey{}).(string); ok {
				seed.points = []string{point}
				seed.refresh = false
			}
			if branch != nil {
				branch.bindings = rgbWitnessSet{before: branch.before}
				branch.spends = make(map[string]*rgb11wallet.BitcoinTxStatus)
				seed.bindings = &branch.bindings
			}
			seed.addRaw(op.raw)
			current, err = p.readRGBWindow(walletID, seed)
		}
		if err != nil {
			return nil, err
		}
		attemptCtx := context.WithValue(ctx, rgb11RecoveryEpochKey{}, p.accountManagementOwner().l1CarrierReorgEpoch.Load())
		if deferSpliceAbsence {
			attemptCtx = context.WithValue(attemptCtx, deferSpliceAbsenceKey{}, true)
		}
		var selection *rgb11LocalWork
		if op.kind == rgb11RefreshCandidate {
			selection = newRGB11LocalWork(ctx)
			if selection != nil {
				for _, point := range op.points {
					selection.points[point] = true
				}
			}
		}
		if op.kind == rgb11RefreshCandidate && (ctx.Value(rgb11RecoveryAnchorKey{}) != nil || branch != nil || firstAnchor != nil || monitor && attempt > 0) {
			// A retry starts a new window and must never reuse stale facts.
			facts := newRGB11CandidateEvidence(p.evidence)
			if branch != nil {
				facts.pairedTx = true
				facts.observedTip = &rgb11wallet.BitcoinTip{Height: branch.after.Tip.Height, BlockHash: branch.after.Tip.Hash}
			}
			if advance != nil {
				status := advance.status
				facts.statuses[status.TxID] = &status
				attemptCtx = context.WithValue(attemptCtx, rgb11TxAdvanceKey{}, advance)
				advance = nil
			}
			attemptCtx = context.WithValue(attemptCtx, rgb11CandidateFactsKey{}, facts)
		}
		if op.kind == rgb11RefreshCandidate {
			attemptCtx = rgb11RefreshContext{attemptCtx, selection}
		}
		result := &rgb11CandidateResult{current: current}
		var first *rgb11ResolvedRecoveryProjection
		switch op.kind {
		case rgb11AcceptCandidate:
			result.candidate, result.receipt, _, err = p.buildRGB11AcceptedConsignmentCandidateWithID(
				attemptCtx, current, op.requestID, op.raw, op.expectedTxID, op.expectedVout, op.localTransferID, nil)
		case rgb11PrepareCandidate:
			result.candidate, result.receipt, err = p.buildRGB11PreparedReceiveCandidate(
				attemptCtx, current, op.requestID, op.raw, op.expectedTxID, op.expectedVout, op.localTransferID)
		case rgb11RefreshCandidate:
			first, err = p.resolveRGB11Local(attemptCtx, current, selection, true)
			if err == nil {
				var view *rgb11wallet.LocalProjection
				view, err = rgb11wallet.SplitLocalProjection(current.ProjectionRecords, first.faults...)
				if err == nil {
					work := *current
					work.ProjectionRecords = view.Records
					var history map[string]bool
					if selection == nil {
						history = p.rgb11HistoryOnlyReceives(current, view)
					}
					result.candidate, result.refresh, err = p.buildRGB11RefreshCandidate(attemptCtx, &work, time.Now().Unix(), history)
					if err == nil {
						result.candidate.ProjectionRecords, err = view.Merge(result.candidate.ProjectionRecords)
					}
				}
			}
		default:
			return nil, ErrRGB11Inconsistent
		}
		if err != nil {
			if op.kind == rgb11RefreshCandidate {
				if errors.Is(err, errRGB11TipAdvanced) {
					lastRetry = err
					continue
				}
				return result, fmt.Errorf("build RGB11 refresh candidate: %w", err)
			}
			return nil, err
		}
		if firstAnchor != nil {
			first := *firstAnchor
			first.complete = result.refresh != nil && result.refresh.Unresolved == 0 && result.refresh.Pending == 0 &&
				result.refresh.Conflicted == 0 && result.refresh.Reorged == 0
			attemptCtx = rgb11RefreshContext{context.WithValue(attemptCtx, rgb11FirstAnchorKey{}, &first), selection}
		}
		if first != nil && len(first.faults) == 0 && result.candidate != nil && current.Version == result.candidate.Version &&
			!rgb11SnapshotChanged(current, result.candidate) {
			// Only an identical refresh candidate can reuse this attempt's
			// resolution. Publication still rechecks chain evidence and the
			// local baseline before atomically committing the fresh lock plan.
			if selection.idle() && branch == nil {
				result.resolved = current
				return result, nil
			}
			result.resolved, err = p.publishRGB11CandidateSnapshot(attemptCtx, current, first)
		} else {
			result.resolved, err = p.applyRGB11CandidateSnapshot(attemptCtx, current, result.candidate)
		}
		if op.kind == rgb11RefreshCandidate && errors.Is(err, errSpliceAbsenceChanged) && !deferSpliceAbsence {
			// This optional negative can never grant credit or spend a lock.
			// Rebuild once without a negative verdict; an unrelated valid scope
			// need not wait for the exact old producer to be queryable.
			deferSpliceAbsence, lastRetry = true, err
			continue
		}
		if monitor && errors.As(err, &advance) {
			lastRetry = err
			continue
		}
		if errors.Is(err, errRGB11StaleLocal) || errors.Is(err, errRGB11TipAdvanced) {
			lastRetry = err
			// Neither the result nor evidence/lock plan from this attempt is usable.
			continue
		}
		if err != nil {
			if op.kind == rgb11RefreshCandidate {
				return result, fmt.Errorf("apply RGB11 refresh candidate: %w", err)
			}
			return nil, err
		}
		return result, nil
	}
	return nil, fmt.Errorf("RGB11 candidate changed during three attempts: %w", lastRetry)
}

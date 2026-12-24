package wallet

import (
	"context"
	"errors"
)

func (p *Manager) runRGB11LocalActionWake(localCtx context.Context, spliceEndLoaded bool) bool {
	// Core's block consumer lives in Transcend. The SDK
	// client only reconciles its existing asset scopes.
	p.monitorL1LocalState(localCtx, nil)
	if !spliceEndLoaded {
		p.mutex.RLock()
		walletOpen := p.wallet != nil
		p.mutex.RUnlock()
		if walletOpen {
			if err := p.loadSpliceHoldEnds(); err == nil {
				spliceEndLoaded = true
			} else if localCtx.Err() == nil {
				Log.Warningf("recover local RGB splice catalog holds: %v", err)
			}
		}
	}
	p.retrySpliceHoldEnds()
	return spliceEndLoaded
}

func (p *Manager) monitorL1LocalState(ctx context.Context, consumer *l1CarrierMonitor) {
	p.driveRGB11ColdStartup()
	var effects l1CarrierEffects
	var rewound bool
	if consumer != nil {
		if consumer.halted {
			return
		}
		effects = l1CarrierEffects{apply: p.CheckL1Block, rewind: p.RewindL1State,
			spliceRecipients: p.utxoLockerL1.rgb11SpliceRecipientPoints, applySpliceBlock: p.applySpliceBlockOutputs}
		if err := consumer.load(); err != nil {
			consumer.report(ctx, err)
			return
		}
		consumer.loadSpliceRefreshes()
		// Replaying an interrupted rewind needs no indexer and may restore
		// locks that change the monitor work decision below.
		rewound = consumer.cursor != nil && consumer.cursor.Rewind != nil
		if err := consumer.finishRewind(ctx, effects); err != nil {
			consumer.report(ctx, err)
			return
		}
	}
	// A genuinely idle wallet has no reason to query the chain. A pending
	// block remains work even if some earlier application removed every lock.
	rgbCarriers, managedInputs, settingsHistory, workErr := p.utxoLockerL1.l1MonitorWork()
	if workErr != nil {
		if consumer != nil && consumer.cursor != nil {
			point := consumer.cursor.last()
			if consumer.hasPending() {
				point = *consumer.cursor.Pending
			}
			consumer.report(ctx, &l1CarrierLocalFailure{point: point, step: "inspect local L1 locker", cause: workErr})
		} else {
			Log.Warningf("cannot inspect local L1 locker: %v", workErr)
		}
		return
	}
	coreFork, coreTip := p.coreL1BranchState()
	spliceRecipients := managedInputs && p.utxoLockerL1.hasRGB11SpliceRecipientWork()
	var clientReceipts []rgb11SpliceRecvRow
	if spliceRecipients && !p.IsServerMode() && consumer == nil {
		var err error
		clientReceipts, err = p.pendingRGB11SpliceReceipts()
		if err != nil {
			Log.Warningf("read client RGB11 splice receipts: %v", err)
		}
		spliceRecipients = len(clientReceipts) != 0
	}
	rgbNeeded := rgbCarriers || spliceRecipients || p.coreSpliceReady()
	if !rgbNeeded {
		addresses := p.localL1AssetAddresses()
		if coreFork != nil && len(addresses) == 0 {
			// Let the normal scoped reconciler prove the standalone
			// wallet is empty; a closed/missing catalog is not evidence.
			rgbNeeded = true
		}
		for _, address := range addresses {
			view, err := p.localL1AssetView(address)
			if err != nil {
				Log.Warningf("inspect local RGB chain work: %v", err)
			}
			if coreFork != nil && (err != nil || view == nil) {
				return // unknown, not an empty Core projection
			}
			if rgb11MonitorHasLocalWork(view) {
				rgbNeeded = true
				break // the reconciler independently validates every scope
			}
		}
	}
	if coreFork != nil {
		if !coreFork.readyAt(coreTip) {
			return
		}
		if !rgbNeeded {
			if ctx.Err() != nil {
				return
			}
			// The block consumer already proved the branch and there are
			// no remaining protocol projections to revalidate.
			if err := p.acknowledgeCoreL1Branch(coreFork, coreTip); err != nil {
				Log.Warningf("save Core L1 branch recovery: %v", err)
			}
			return
		}
	}
	needsBlocks := rgbCarriers || managedInputs || rewound
	needsConsumer := consumer != nil && (needsBlocks || consumer.hasPending() || consumer.awaitingAncestry() || consumer.hasRGBPublication() || consumer.forkHint() != nil ||
		(consumer.cursor != nil && (rgbNeeded || settingsHistory || p.utxoLockerL1.hasL1CarrierSpendHistory())))
	punishEvents := p.hasRGBPunishEvents()
	poolWork := p.hasRGBPoolWork()
	if !rgbNeeded && !needsConsumer && !punishEvents && (!managedInputs || !p.IsServerMode()) && !p.hasRGBSTPIndexWork() && !p.hasRGBForceWork() && !poolWork {
		return
	}
	tip, err := p.readBitcoinMonitorTip()
	if poolWork && (tip == nil || err != nil) {
		p.pauseRGBPoolQuotes()
	}
	if err != nil && ctx.Err() == nil {
		Log.Warningf("Bitcoin monitor tip unavailable: %v", err)
	}
	p.observeRGBSTPTip(tip)
	if needsConsumer {
		ready, err := consumer.consume(ctx, tip, needsBlocks, effects)
		if err != nil {
			consumer.report(ctx, err)
			return
		}
		if !ready {
			return // do not publish a later asset tip when application is behind
		}
	}
	var fork *l1CarrierFork
	if consumer != nil && tip != nil {
		fork = consumer.forkHint()
	}
	if coreFork != nil {
		// No additional network call: the already-observed source must
		// agree with the block consumer's last acknowledged tip.
		if tip == nil || l1CarrierPoint(tip.point) != coreTip {
			return
		}
		fork = &l1CarrierFork{Ancestor: coreFork.EarliestAncestor, OldTip: coreFork.OldTip}
	}
	if spliceRecipients && fork == nil && tip != nil && ctx.Err() == nil {
		var err error
		if clientReceipts != nil {
			err = p.reconcileSpliceReceiptRows(ctx, tip, clientReceipts)
		} else {
			err = p.reconcileRGB11SpliceRecipients(ctx, tip)
		}
		if err != nil {
			Log.Warningf("RGB11 splice recipient observation: %v", err)
		}
	}
	refreshSplices := func() {
		if consumer != nil && tip != nil && ctx.Err() == nil {
			p.takeSpliceRepairs(consumer)
			if err := p.refreshConsumedSplices(ctx, consumer, tip); err != nil && ctx.Err() == nil {
				Log.Warningf("reconcile locally consumed RGB splice receipt: %v", err)
			}
		}
	}
	if fork == nil {
		// Exact B work must not be blocked by an unrelated scope's
		// ordinary refresh. A successful B refresh also avoids a repeat
		// request for the same already reconciled proof below.
		refreshSplices()
	}
	if fork == nil && ctx.Err() == nil {
		if err := p.refreshCoreSpliceTracks(ctx, tip); err != nil {
			Log.Warningf("reconcile Core-consumed RGB splice receipt: %v", err)
		}
	}
	if rgbNeeded || fork != nil {
		if err := p.reconcileRGB11AtTip(ctx, tip, fork); err != nil {
			if ctx.Err() == nil {
				Log.Warningf("RGB11 L1 monitor tick failed: %v", err)
			}
			// A Core rewind must not be acknowledged until its effects
			// commit. An unrelated wallet observation cannot stop normal
			// STP work with independent, current funding evidence.
			if fork != nil || tip == nil {
				return
			}
		}
	}
	if fork != nil && ctx.Err() == nil {
		if coreFork != nil {
			if err := p.acknowledgeCoreL1Branch(coreFork, coreTip); err != nil {
				Log.Warningf("save Core L1 branch recovery: %v", err)
				return
			} else if err := p.refreshCoreSpliceTracks(ctx, tip); err != nil {
				Log.Warningf("reconcile Core-consumed RGB splice receipt: %v", err)
				return
			}
		} else if err := consumer.acknowledgeFork(); err != nil {
			consumer.report(ctx, err)
			return
		} else {
			refreshSplices()
		}
	}
	if ctx.Err() == nil {
		p.offerRGBSTPIndex(tip)
		p.processRGBSplices(ctx, tip)
		p.processRGBForceCloses(ctx, tip)
		if tip != nil && punishEvents {
			p.processRGBPunishEvents(ctx)
		}
		if poolWork || p.hasRGBPoolWork() {
			p.publishRGBPoolSources(ctx, tip)
		}
	}
}

// This is a wallet execution boundary. Reading, importing and reconciling
// allocations alone never confer permission to submit a transaction.
func (p *Manager) observeRGBScope(ctx context.Context, scope *rgb11Manager, tip *bitcoinMonitorTip, forced *RGB11L1ReorgEvent) error {
	var resume bool
	if forced == nil && !p.IsServerMode() && scope.rgb11ScopeState().coldStartup == 0 {
		view, err := scope.localL1AssetView()
		resume = err == nil && view != nil && view.pendingChain
	}
	advanced, err := scope.applyL1MonitorTick(ctx, tip.point, tip.hashAt, forced, tip)
	if err != nil {
		var moved *rgbMovedReceipt
		if errors.As(err, &moved) {
			ctx = context.WithValue(ctx, rgb11CandidateFactsKey{}, moved.facts)
			if _, err := scope.refreshClientSpliceAnchor(ctx, tip.point, tip.hashAt, moved.proof, moved.archive); err != nil {
				return err
			}
			return errRGB11StaleLocal
		}
		return err
	}
	if resume && advanced && ctx.Err() == nil && scope.requireRGB11CurrentL1Branch() == nil {
		p.resumeRGBSends(ctx, scope)
	}
	return nil
}

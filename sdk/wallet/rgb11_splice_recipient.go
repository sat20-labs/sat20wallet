package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// The receiving account is an immutable local fact, not the selected account
// at confirmation time. The private package never leaves this wallet.
type rgb11SpliceRecipient struct {
	Scope   AccountManagedDataScope
	Address string
	Channel string
	// Used only to determine whether this local channel still owes terminal
	// publication. It is never sent to another wallet or used to sign.
	OriginReservation int64 `json:"origin_reservation,omitempty"`
	Point             string
	Value             int64
	Script            []byte
	Asset             indexer.AssetName
	Amount            string
	Package           []byte
	Unsigned          []byte
}

type rgb11SpliceRecipientCompletion struct {
	Receipt     []byte
	Witness     []byte
	Mined       l1CarrierPoint
	Allocation  [32]byte
	CoreWitness string `json:"CoreWitness,omitempty"`
}

func readRGB11SpliceCompletion(raw []byte) (*rgb11SpliceRecipientCompletion, error) {
	var completion rgb11SpliceRecipientCompletion
	if err := json.Unmarshal(raw, &completion); err != nil || len(completion.Receipt) == 0 ||
		len(completion.Witness) == 0 || !completion.Mined.valid() || completion.Allocation == ([32]byte{}) {
		return nil, ErrRGB11Inconsistent
	}
	return &completion, nil
}

func rgb11SpliceRecipientPrefix() string { return GetDBKeyPrefix() + "rgb11-splice-recipient/" }
func rgb11SpliceRecipientKey(point string) []byte {
	return []byte(rgb11SpliceRecipientPrefix() + point)
}
func rgb11SpliceCatalogPrefix() string { return GetDBKeyPrefix() + "rgb11-splice-catalog-open/" }

func rgb11SpliceCatalogKey(record *rgb11SpliceRecipient) []byte {
	return []byte(rgb11SpliceCatalogPrefix() + record.Scope.ID() + "/" + record.Point)
}

func rgbSpliceOriginEndPrefix() string { return GetDBKeyPrefix() + "rgb11-splice-origin-ended/" }

func rgb11SpliceOriginEndKey(point string) []byte {
	return []byte(rgbSpliceOriginEndPrefix() + point)
}

func rgb11SpliceRecipientCompleteKey(point string) []byte {
	return []byte(GetDBKeyPrefix() + "rgb11-splice-recipient-complete/" + point)
}

func (rgb11STPProtocol) checkSpliceRecipient(p *Manager, channel *Channel, address string) error {
	if _, _, err := p.rgb11SpliceDestination(channel, address); err != nil {
		return err
	}
	return p.requireRGB11SpliceRecvFrontier()
}

// A client saves exact recipient custody before signing. The existing
// reservation monitor later verifies the original signed transaction.
func (p *Manager) requireRGB11SpliceRecvFrontier() error {
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	return p.needRGBSpliceRecvFrontierLocked()
}

func (p *Manager) needRGBSpliceRecvFrontierLocked() error {
	if p.rgbManager == nil {
		return ErrRGB11Inconsistent
	}
	if err := p.rgbManager.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	if p.IsServerMode() {
		_, tip := p.coreL1BranchState()
		if tip.valid() {
			return nil
		}
	} else {
		return nil
	}
	return fmt.Errorf("RGB11 splice-out requires the wallet's Bitcoin checkpoint before signing: %w", errL1BranchRecoveryInProgress)
}

func (p *Manager) rgb11SpliceDestination(channel *Channel, address string) (localRGB11Account, uint64, error) {
	owner := channel.LocalWallet()
	if owner == nil {
		return localRGB11Account{}, 0, ErrRGB11WalletLocked
	}
	if !p.IsServerMode() && address != owner.GetAddress() {
		return localRGB11Account{}, 0, fmt.Errorf("RGB11 splice-out requires the Bitcoin address of this channel's linked local wallet account")
	}
	scope, ok := p.localRGB11ScopeForAddress(address)
	if ok && scope.walletID == owner.GetId() {
		if account, current := p.materializeLocalRGB11Scope(scope); current &&
			walletFingerprint(account.Wallet) == walletFingerprint(owner) {
			script, err := AddrToPkScript(address, GetChainParam())
			if err == nil && txscript.IsPayToTaproot(script) {
				return account, scope.generation, nil
			}
		}
	}
	return localRGB11Account{}, 0, fmt.Errorf("RGB11 splice-out requires a Bitcoin address of an account in this channel's local wallet")
}

func (rgb11STPProtocol) protectSpliceRecipient(p *Manager, resv *SplicingReservation, tx *wire.MsgTx) error {
	account, generation, err := p.rgb11SpliceDestination(resv.Channel, resv.DestAddr)
	if err != nil {
		return err
	}
	target, err := AddrToPkScript(account.Address, GetChainParam())
	if err != nil || resv.SplicingOutput == nil || resv.SplicingAmt == nil {
		return ErrRGB11AssetPreservation
	}
	var body bytes.Buffer
	if err := tx.SerializeNoWitness(&body); err != nil {
		return err
	}
	rawPackage := resv.AssetProofs[rgb11wallet.Protocol]
	pkg, err := rgb11wallet.DecodeChannelPackage(rawPackage)
	if err != nil || pkg == nil || len(pkg.Steps) != 1 || len(pkg.Steps[0].Sources) == 0 {
		return ErrRGB11AssetPreservation
	}
	claim := &rgb11SpliceRecipient{Scope: p.localAccountScopeForWallet(account.Wallet),
		Address: account.Address, Channel: resv.ChannelId, OriginReservation: resv.Id,
		Point: resv.SplicingOutput.OutPointStr,
		Value: resv.SplicingOutput.Value(), Script: target, Asset: pkg.Steps[0].Sources[0].AssetName,
		Amount: resv.SplicingAmt.String(), Package: rawPackage, Unsigned: body.Bytes()}
	_, err = claim.validate(tx)
	if err != nil {
		return err
	}
	return p.persistRGB11SpliceRecipient(claim, account.WalletID, generation)
}

func (r *rgb11SpliceRecipient) validate(tx *wire.MsgTx) (*rgb11wallet.ChannelPackage, error) {
	point, err := wire.NewOutPointFromString(r.Point)
	if err != nil || point.String() != r.Point || tx == nil || point.Hash != tx.TxHash() ||
		uint64(point.Index) >= uint64(len(tx.TxOut)) || len(r.Script) == 0 || r.Value <= 0 ||
		tx.TxOut[point.Index] == nil || tx.TxOut[point.Index].Value != r.Value ||
		!bytes.Equal(tx.TxOut[point.Index].PkScript, r.Script) {
		return nil, ErrRGB11AssetPreservation
	}
	original, err := decodeRGB11BroadcastTx(r.Unsigned)
	if err != nil || original.HasWitness() || !sameRGB11UnsignedTx(original, tx) {
		return nil, ErrRGB11AssetPreservation
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(r.Package)
	if err != nil || pkg == nil || len(pkg.Steps) != 1 {
		return nil, ErrRGB11AssetPreservation
	}
	step := pkg.Steps[0]
	bound, err := decodeRGB11BroadcastTx(step.Tx)
	if err != nil || !sameRGB11UnsignedTx(bound, tx) || step.Context.ChannelID != r.Channel ||
		step.Context.Operation != string(STPOpSpliceOut) || len(step.Sources) == 0 || step.Sources[0].AssetName != r.Asset {
		return nil, ErrRGB11AssetPreservation
	}
	matches := 0
	for _, assignment := range step.Assignments {
		if assignment.OutputIndex == point.Index {
			if assignment.Amount.Sign() <= 0 || assignment.Amount.String() != r.Amount {
				return nil, ErrRGB11AssetPreservation
			}
			matches++
		}
	}
	if matches != 1 {
		return nil, ErrRGB11AssetPreservation
	}
	return pkg, nil
}

func (p *Manager) persistRGB11SpliceRecipient(r *rgb11SpliceRecipient, walletID int64, generation uint64) (errRet error) {
	// Serialize with automatic wallet/module removal, then re-derive the
	// same receiving account. Its stable identity alone isn't authority if
	// the catalog already removed it.
	p.rgbReservationMu.Lock()
	defer p.rgbReservationMu.Unlock()
	if r.OriginReservation > 0 {
		if _, running := p.rgbSpliceOriginFlights[r.OriginReservation]; running {
			return errRGBSpliceOriginBusy
		}
		// A retry cannot resurrect an explicitly ended signature dispatch.
		if _, err := p.db.Read(rgb11SpliceOriginEndKey(r.Point)); err == nil {
			return ErrRGB11AssetPreservation
		} else if !errors.Is(err, indexer.ErrKeyNotFound) {
			return err
		}
		defer func() {
			if errRet == nil {
				if p.rgbSpliceOriginFlights == nil {
					p.rgbSpliceOriginFlights = make(map[int64]rgbSpliceOriginFlight)
				}
				p.rgbSpliceOriginFlights[r.OriginReservation] = rgbSpliceOriginFlight{channel: r.Channel, point: r.Point}
			}
		}()
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	info := p.walletInfoMap[walletID]
	if p.accountGeneration != generation || !p.matchesSpliceCatalogScope(info, r) {
		return ErrRGB11OperationScopeChanged
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	locker := p.utxoLockerL1
	if locker == nil {
		return ErrRGB11Inconsistent
	}
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	if err := p.needRGBSpliceRecvFrontierLocked(); err != nil {
		return err
	}
	key := rgb11SpliceRecipientKey(r.Point)
	for _, existing := range [][]byte{key, rgb11SpliceRecipientCompleteKey(r.Point)} {
		previous, err := p.db.Read(existing)
		if err == nil {
			if !bytes.Equal(existing, key) {
				completion, err := readRGB11SpliceCompletion(previous)
				if err != nil || !bytes.Equal(completion.Receipt, raw) {
					return ErrRGB11AssetPreservation
				}
				return nil
			}
			if !bytes.Equal(previous, raw) {
				return ErrRGB11AssetPreservation
			}
			if _, owns := locker.protectedSources[string(key)][r.Point]; !owns || !locker.protectedInputActive(r.Point) {
				return ErrRGB11AssetPreservation
			}
			return nil
		}
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			return err
		}
	}
	if locker.inputLocked(r.Point) {
		return ErrRGB11AssetPreservation
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, raw); err != nil {
		return err
	}
	if err := batch.Put(rgb11SpliceCatalogKey(r), raw); err != nil {
		return err
	}
	if err := locker.persistProtectedInputsLocked(batch, protectedInputSources{string(key): {r.Point: {}}}); err != nil {
		return err
	}
	if locker.spliceRecipients == nil {
		locker.spliceRecipients = make(map[string]spliceCarrier)
	}
	locker.spliceRecipients[r.Point] = spliceCarrier{script: bytes.Clone(r.Script), value: r.Value}
	return nil
}

func readRGB11SpliceRecipient(key, raw []byte) (*rgb11SpliceRecipient, error) {
	var value rgb11SpliceRecipient
	if err := json.Unmarshal(raw, &value); err != nil || string(key) != string(rgb11SpliceRecipientKey(value.Point)) {
		return nil, ErrRGB11Inconsistent
	}
	return &value, nil
}

type rgb11SpliceRecvRow struct{ key, raw []byte }

func (p *Manager) pendingRGB11SpliceReceipts() ([]rgb11SpliceRecvRow, error) {
	var rows []rgb11SpliceRecvRow
	err := p.db.BatchRead([]byte(rgb11SpliceRecipientPrefix()), false, func(key, raw []byte) error {
		rows = append(rows, rgb11SpliceRecvRow{bytes.Clone(key), bytes.Clone(raw)})
		return nil
	})
	if err == nil && !p.IsServerMode() {
		rows = slices.DeleteFunc(rows, func(row rgb11SpliceRecvRow) bool {
			record, err := readRGB11SpliceRecipient(row.key, row.raw)
			return err == nil && p.hasActiveSpliceOrigin(record)
		})
	}
	return rows, err
}

func (p *Manager) hasActiveSpliceOrigin(record *rgb11SpliceRecipient) bool {
	// Restoration installs the initialized channel by replacing the live
	// entry under the catalog lock. The phase itself can change in place,
	// so use its durable value and the exact signed origin validation.
	p.mutex.RLock()
	resv := p.splicingChannelMap[record.OriginReservation]
	ready := resv != nil && resv.ChannelId == record.Channel && resv.Channel != nil
	p.mutex.RUnlock()
	if !ready {
		return false
	}
	origin, err := p.readSignedSpliceOrigin(record)
	// Legacy origins still perform their own recipient observation. A
	// typed ordinary Out has transferred that responsibility to this
	// shared RGB monitor and must not suppress its own pending receipt.
	return err == nil && origin != nil && origin.Status == RS_SPLICINGOUT_BROADCASTED &&
		origin.SettlementRef == ([32]byte{}) && splicingRecipientProtocol(origin.AssetName) != nil
}

func (p *Manager) reconcileRGB11SpliceRecipients(ctx context.Context, tip *bitcoinMonitorTip) error {
	rows, err := p.pendingRGB11SpliceReceipts()
	if err != nil {
		return err
	}
	return p.reconcileSpliceReceiptRows(ctx, tip, rows)
}

func (p *Manager) reconcileSpliceReceiptRows(ctx context.Context, tip *bitcoinMonitorTip, rows []rgb11SpliceRecvRow) error {
	var result error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := readRGB11SpliceRecipient(row.key, row.raw)
		if err == nil && !p.IsServerMode() {
			// A may have taken responsibility since reading the pending rows.
			if p.hasActiveSpliceOrigin(record) {
				continue
			}
			current, err := p.db.Read(row.key)
			if errors.Is(err, indexer.ErrKeyNotFound) {
				continue // the normal path already archived this receipt
			}
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			if !bytes.Equal(current, row.raw) {
				result = errors.Join(result, ErrRGB11AssetPreservation)
				continue
			}
			if tip == nil {
				_, err := p.observeClientSplice(ctx, record, row.raw, nil)
				result = errors.Join(result, err)
				continue
			}
		}
		if err == nil {
			var signed *wire.MsgTx
			signed, err = p.signedSpliceOrigin(record)
			if err == nil {
				// The on-ACK fast path removes its completed pending row first.
				// Restore the original recovery for a missed in-memory block or
				// failed local publish. A retained signed origin still requires
				// the full mined witness to be identical, not just the txid.
				_, err = p.observeRGB11SpliceRecipient(ctx, tip, record, row.raw, signed)
			}
		}
		result = errors.Join(result, err)
	}
	return result
}

// A prior forced replay can correctly leave B orphaned with no receive
// transfer row. Only an authenticated exact subsequent block inclusion wakes
// that scope; an ordinary absent proof never becomes polling work.
func (p *Manager) refreshConsumedSplices(ctx context.Context, consumer *l1CarrierMonitor, tip *bitcoinMonitorTip) error {
	if len(consumer.spliceRefreshes) == 0 || consumer.cursor == nil || consumer.hasPending() ||
		consumer.awaitingAncestry() || consumer.cursor.Rewind != nil || consumer.forkHint() != nil ||
		consumer.cursor.last() != l1CarrierPoint(tip.point) {
		return nil
	}
	var result error
	for point, observed := range consumer.spliceRefreshes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if consumer.cursor.SpliceRecipients[point] != observed.mined ||
			consumer.cursor.SpliceRecipientWitnesses[point] != observed.wtxid {
			delete(consumer.spliceRefreshes, point)
			continue
		}
		done, err := p.refreshOneConsumedSplice(ctx, tip, point, observed)
		if done {
			delete(consumer.spliceRefreshes, point)
		}
		result = errors.Join(result, err)
	}
	return result
}

func (p *Manager) refreshOneConsumedSplice(ctx context.Context, tip *bitcoinMonitorTip, point string, event l1SpliceWitness) (bool, error) {
	key := rgb11SpliceRecipientCompleteKey(point)
	raw, err := p.db.Read(key)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return true, nil // still-pending recipient uses its original observer
	}
	if err != nil {
		return false, err
	}
	archive, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return true, err // malformed archive cannot authorize further work
	}
	signed, err := decodeRGB11BroadcastTx(archive.Witness)
	if err != nil || !signed.HasWitness() {
		return true, ErrRGB11AssetPreservation
	}
	if signed.WitnessHash().String() != event.wtxid {
		return true, nil // alternate mined witness; no RPC and no credit
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(point), archive.Receipt)
	if err != nil {
		return true, err
	}
	if _, err := record.validate(signed); err != nil {
		return true, err
	}
	if archive.Mined == event.mined {
		// The archive records what this client accepted on Bitcoin.
		// A compensated account import may restore older projection
		// bytes, so it is not itself proof that B is still materialized.
		if err := p.verifyRGB11SpliceCompletion(record, archive, nil); err == nil {
			p.noteSpliceHoldEnd(point)
			return true, nil
		} else if !errors.Is(err, errRGB11SpliceRecipientProof) && !errors.Is(err, indexer.ErrKeyNotFound) {
			return false, err
		}
	}
	scope, err := p.rgb11SpliceRecipientManager(record)
	if err != nil {
		return false, err
	}
	if current, ok := scope.evidence.(*indexerBitcoinEvidenceProvider); ok && current != nil && tip.source != nil {
		scope.evidence = &indexerBitcoinEvidenceProvider{client: tip.source, genesis: current.genesis}
	}
	ctx = context.WithValue(ctx, rgb11ChainObservationKey{}, true)
	ctx = context.WithValue(ctx, rgb11SplicePointKey{}, point)
	_, err = runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return scope, nil }, func(manager *rgb11Manager) (struct{}, error) {
			_, err := manager.RefreshRGB11State(ctx)
			return struct{}{}, err
		})
	if err != nil {
		var isolated *rgb11IsolatedProofDamage
		return errors.As(err, &isolated), err
	}
	current, err := p.db.Read(key)
	if err != nil {
		return false, err
	}
	after, err := readRGB11SpliceCompletion(current)
	if err != nil {
		return false, err
	}
	if after.Mined != event.mined {
		return false, nil
	}
	if err := p.verifyRGB11SpliceCompletion(record, after, nil); err != nil {
		return false, err
	}
	p.noteSpliceHoldEnd(point)
	return true, nil
}

// Exact queued hints from account compensation are not new chain authority.
// Transfer the event only with the existing consumer's matching block proof.
func (p *Manager) takeSpliceRepairs(consumer *l1CarrierMonitor) {
	p.rgbSpliceRepairs.Range(func(key, hint any) bool {
		point, witness := key.(string), hint.(*l1SpliceWitness)
		if consumer.cursor != nil && consumer.cursor.SpliceRecipients[point] == witness.mined &&
			consumer.cursor.SpliceRecipientWitnesses[point] == witness.wtxid {
			consumer.noteSpliceRefresh(point, *witness)
		}
		p.rgbSpliceRepairs.CompareAndDelete(key, hint)
		return true
	})
}

func rgbSpliceRecipientPoint(resv *SplicingReservation) (string, error) {
	tx := resv.SplicingTx
	if tx == nil {
		return "", ErrRGB11AssetPreservation
	}
	// Derive the point from the original package: SplicingOutput is a
	// transient planner field and is absent when a reservation is reloaded.
	pkg, err := rgb11wallet.DecodeChannelPackage(resv.AssetProofs[rgb11wallet.Protocol])
	if err != nil || pkg == nil || len(pkg.Steps) != 1 {
		return "", ErrRGB11AssetPreservation
	}
	script, err := AddrToPkScript(resv.DestAddr, GetChainParam())
	if err != nil {
		return "", err
	}
	var point string
	for _, allocation := range pkg.Steps[0].Assignments {
		vout := allocation.OutputIndex
		if uint64(vout) >= uint64(len(tx.TxOut)) {
			return "", ErrRGB11AssetPreservation
		}
		if bytes.Equal(script, tx.TxOut[vout].PkScript) {
			if point != "" {
				return "", ErrRGB11AssetPreservation
			}
			point = (&wire.OutPoint{Hash: tx.TxHash(), Index: vout}).String()
		}
	}
	if point == "" {
		return "", ErrRGB11AssetPreservation
	}
	return point, nil
}

func (rgb11STPProtocol) settleSpliceRecipient(p *Manager, resv *SplicingReservation,
	importSettlement func() error, finish func(indexer.WriteBatch) error) error {
	tx := resv.SplicingTx
	point, err := rgbSpliceRecipientPoint(resv)
	if err != nil {
		return err
	}
	saved, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	var shared *rgb11CandidateEvidence
	if !p.IsServerMode() && resv.SettlementRef == ([32]byte{}) && errors.Is(err, indexer.ErrKeyNotFound) {
		shared, err = p.observeClientSpliceReceipt(point, tx)
		if err != nil {
			return err
		}
		saved, err = p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	}
	if errors.Is(err, indexer.ErrKeyNotFound) && resv.SettlementRef != ([32]byte{}) {
		return errRGB11SpliceInPending
	}
	if err != nil {
		return fmt.Errorf("RGB11 splice-out recipient settlement not recorded: %w", err)
	}
	complete, err := readRGB11SpliceCompletion(saved)
	if err != nil {
		return err
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(point), complete.Receipt)
	if err != nil || record.Channel != resv.ChannelId ||
		!bytes.Equal(record.Package, resv.AssetProofs[rgb11wallet.Protocol]) {
		return ErrRGB11AssetPreservation
	}
	observed, err := decodeRGB11BroadcastTx(complete.Witness)
	if err != nil || !equalSTPBitcoinTx(tx, observed) {
		return ErrRGB11AssetPreservation
	}
	// A missing, orphaned or not-yet-reapplied receipt is handled by the
	// existing local observation path. This callback never starts a second
	// status/raw block observation or publishes an unproven completion.
	if err := p.verifyRGB11SpliceCompletion(record, complete, nil); err != nil {
		return err
	}
	if shared == nil || len(resv.AssetProofs) != 1 {
		if err := importSettlement(); err != nil {
			return err
		}
	} else if err := (rgb11STPProtocol{}).importChannelSettlement(p, tx, record.Package, nil, shared); err != nil {
		return err
	}
	return p.verifyRGB11SpliceCompletion(record, complete, finish)
}

func (p *Manager) observeClientSpliceReceipt(point string, expected *wire.MsgTx) (*rgb11CandidateEvidence, error) {
	key := rgb11SpliceRecipientKey(point)
	raw, err := p.db.Read(key)
	if err != nil {
		return nil, err
	}
	record, err := readRGB11SpliceRecipient(key, raw)
	if err != nil {
		return nil, err
	}
	p.actionMonitorLock.Lock()
	ctx := p.actionMonitorContext
	p.actionMonitorLock.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	return p.observeClientSplice(ctx, record, raw, expected)
}

func (p *Manager) observeClientSplice(ctx context.Context, record *rgb11SpliceRecipient, raw []byte,
	expected *wire.MsgTx) (*rgb11CandidateEvidence, error) {
	signed, err := p.signedSpliceOrigin(record)
	if err != nil {
		return nil, err
	}
	if signed != nil && expected != nil && !equalSTPBitcoinTx(signed, expected) {
		return nil, ErrRGB11AssetPreservation
	}
	if signed == nil {
		signed = expected // a supplied full witness constrains B even if A is not on disk
	}
	if signed != nil && !signed.HasWitness() {
		return nil, ErrRGB11AssetPreservation
	}
	var observed *rgb11AccountWitnessEvidence
	var source IndexerRPCClient
	if p.l1IndexerClient != nil {
		point, err := wire.NewOutPointFromString(record.Point)
		if err != nil || point == nil {
			return nil, ErrRGB11AssetPreservation
		}
		source = p.l1IndexerClient.bitcoinMonitorSource()
		fact, ok := readAccountWitnessEvidence(newIndexerBitcoinEvidenceProvider(source), point.Hash.String())
		if !ok {
			return nil, nil // ordinary pending confirmation needs only the exact tx lookup
		}
		observed = &fact
	}
	tip, err := p.readBitcoinTipCtx(ctx)
	if err != nil {
		return nil, err
	}
	if observed != nil && (tip == nil || tip.source != source) {
		return nil, errRGB11StaleLocal
	}
	facts := &clientSpliceFacts{observed: observed}
	_, err = p.observeRGB11SpliceRecipient(ctx, tip, record, raw, signed, facts)
	return facts.shared, err
}

type clientSpliceFacts struct {
	observed *rgb11AccountWitnessEvidence
	shared   *rgb11CandidateEvidence
	archive  *rgb11SpliceRecipientCompletion
}

func (p *Manager) observeRGB11SpliceRecipient(ctx context.Context, tip *bitcoinMonitorTip,
	record *rgb11SpliceRecipient, raw []byte, expected *wire.MsgTx, facts ...*clientSpliceFacts) (bool, error) {
	if tip == nil || tip.source == nil {
		return false, nil
	}
	point, err := wire.NewOutPointFromString(record.Point)
	if err != nil || point == nil {
		return false, ErrRGB11AssetPreservation
	}
	evidence := newIndexerBitcoinEvidenceProvider(tip.source)
	txid := point.Hash.String()
	var status *rgb11wallet.BitcoinTxStatus
	var exactRaw []byte
	epoch := p.l1CarrierReorgEpoch.Load()
	if !p.IsServerMode() {
		var observed rgb11AccountWitnessEvidence
		if len(facts) != 0 && facts[0] != nil && facts[0].observed != nil {
			observed = *facts[0].observed
		} else {
			var ok bool
			observed, ok = readAccountWitnessEvidence(evidence, txid)
			if !ok {
				return false, nil
			}
		}
		if expected != nil {
			var signed bytes.Buffer
			if err := expected.Serialize(&signed); err != nil || !bytes.Equal(signed.Bytes(), observed.raw) {
				return false, ErrRGB11AssetPreservation
			}
		}
		exactRaw = observed.raw
		status = &rgb11wallet.BitcoinTxStatus{TxID: txid, Confirmed: true, Confirmations: observed.confirmations,
			BlockHeight: observed.block.Height, BlockHash: observed.block.Hash}
	} else {
		status, err = evidence.GetTxStatus(txid)
		if errors.Is(err, indexer.ErrKeyNotFound) {
			return false, nil
		}
		if err != nil || status == nil || !status.Confirmed {
			return false, err
		}
		epoch = p.l1CarrierReorgEpoch.Load()
	}
	if status.TxID != txid || status.BlockHeight <= 0 || status.BlockHeight > tip.point.Height ||
		status.Confirmations <= 0 || status.InMempool || !canonicalSettlementTxID(status.BlockHash) {
		return false, ErrRGB11AssetPreservation
	}
	mined := expected
	if exactRaw == nil || expected == nil {
		mined, err = exactRGB11SpliceMinedWitness(tip, status, txid)
		if err != nil {
			return false, err
		}
		if exactRaw != nil {
			var actual bytes.Buffer
			if err := mined.Serialize(&actual); err != nil || !bytes.Equal(actual.Bytes(), exactRaw) {
				return false, ErrRGB11AssetPreservation
			}
		}
	} else {
		hash, err := tip.hashAt(status.BlockHeight)
		if err != nil || hash != status.BlockHash {
			return false, ErrRGB11AssetPreservation
		}
		if status.BlockHeight != tip.point.Height {
			hash, err = tip.hashAt(tip.point.Height)
			if err != nil || hash != tip.point.Hash {
				return false, ErrRGB11AssetPreservation
			}
		} else if hash != tip.point.Hash {
			return false, ErrRGB11AssetPreservation
		}
	}
	if expected != nil && !equalSTPBitcoinTx(mined, expected) {
		return false, ErrRGB11AssetPreservation
	}
	pkg, err := record.validate(mined)
	if err != nil {
		return false, err
	}
	recipient, err := p.rgb11SpliceRecipientManager(record)
	if err != nil {
		return false, err
	}
	recipient.evidence = evidence
	accepted := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
	frontier := &rgb11RecoveryFrontier{epoch: epoch, observation: l1CarrierPoint(tip.point), requireExactTip: true, requireMined: &accepted, minedRecipientPoint: record.Point, minedWitness: mined.WitnessHash().String()}
	var localMaterial *stpRGBEvidenceView
	var archive *rgb11SpliceRecipientCompletion
	if !p.IsServerMode() {
		if len(facts) != 0 && facts[0] != nil {
			archive = facts[0].archive
		}
		if archive != nil {
			if !bytes.Equal(archive.Receipt, raw) || !bytes.Equal(archive.Witness, exactRaw) {
				return false, ErrRGB11AssetPreservation
			}
		} else if err := p.requireSpliceBlockCustody(rgb11SpliceRecipientKey(record.Point), record.Point); err != nil {
			return false, err
		}
		frontier.spliceEvidence = newRGB11CandidateEvidence(evidence)
		frontier.spliceEvidence.statuses[txid] = status
		utxo, err := frontier.spliceEvidence.GetUTXO(record.Point)
		if err != nil || utxo == nil || utxo.OutPoint != record.Point || utxo.Confirmations <= 0 ||
			utxo.Value != record.Value || !bytes.Equal(utxo.PkScript, record.Script) {
			return false, ErrRGB11AssetPreservation
		}
		spend, err := frontier.spliceEvidence.GetOutspend(record.Point)
		if err != nil || spend == nil || spend.Spent || spend.SpendingTx != "" {
			return false, ErrRGB11AssetPreservation
		}
		material, err := p.acceptedSpliceEvidence(record, mined, *status, frontier.observation)
		if err != nil {
			return false, err // absent historical material remains pending
		}
		for id, fact := range material.facts.rawTxs {
			if fact.err == nil && len(fact.raw) != 0 {
				frontier.spliceEvidence.rawTxs[id] = fact.raw
			}
		}
		if expected == nil {
			// Without a fully signed local origin, check every input with
			// the existing verifier. Reuse accepted historical prevouts.
			chains := &settlementChains{ctx: ctx, bitcoin: frontier.spliceEvidence, l1: make(map[string]*wire.MsgTx)}
			if err := chains.verifyBitcoinSpend(mined); err != nil {
				return false, err
			}
		}
		recipient.evidence = &spliceBlockEvidence{BitcoinEvidenceProvider: material, tx: mined, output: utxo}
		localMaterial = material
	}
	ctx = context.WithValue(ctx, rgb11SpliceRecipientFrontierKey{}, frontier)
	done, err := runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return recipient, nil },
		func(manager *rgb11Manager) (bool, error) {
			if archive != nil {
				id, err := manager.RGB11WalletID()
				if err != nil {
					return false, err
				}
				before, err := manager.readRGBWindow(id, rgbSelection{points: []string{record.Point}})
				if err != nil {
					return false, err
				}
				proof, err := manager.projectionStore.LoadProof(record.Point, record.Asset)
				if err != nil {
					return false, err
				}
				return manager.publishObservedSpliceReceipt(ctx, before, proof, mined,
					frontier.spliceEvidence.utxos[record.Point].Confirmations)
			}
			if _, err := retryRGB11Projection(ctx, func() (*RGB11ImportResult, error) {
				return manager.importObservedRGB11ChannelTransferAttempt(ctx, mined, pkg, record.Point)
			}); err != nil {
				return false, err
			}
			if err := p.completeRGB11SpliceRecipient(manager, record, raw, mined, frontier); err != nil {
				return false, err
			}
			return true, nil
		})
	if done && err == nil && archive == nil && localMaterial != nil && len(facts) != 0 && facts[0] != nil {
		shared := frontier.spliceEvidence
		shared.observedTip = &rgb11wallet.BitcoinTip{Height: tip.point.Height, BlockHash: tip.point.Hash}
		for id, fact := range localMaterial.facts.statuses {
			if fact.err == nil && fact.value != nil && fact.value.Confirmed {
				shared.statuses[id] = fact.value
			}
		}
		for i, input := range mined.TxIn {
			shared.outspends[input.PreviousOutPoint.String()] = &rgb11wallet.BitcoinOutspend{
				Spent: true, SpendingTx: txid, Vin: uint32(i)}
		}
		facts[0].shared = shared
	}
	return done, err
}

var errRGB11SpliceRecipientProof = errors.New("RGB11 splice-out has no current verified recipient allocation")

func (p *Manager) rgb11SpliceRecipientManager(record *rgb11SpliceRecipient) (*rgb11Manager, error) {
	scope, ok := p.localRGB11ScopeForAddress(record.Address)
	if !ok {
		return nil, ErrRGB11OperationScopeChanged
	}
	account, current := p.materializeLocalRGB11Scope(scope)
	if !current || p.localAccountScopeForWallet(account.Wallet).ID() != record.Scope.ID() {
		return nil, ErrRGB11OperationScopeChanged
	}
	return p.newScopedRGB11Manager(account)
}

func rgb11SpliceRecvProofID(proof *rgb11wallet.AllocationProof) ([32]byte, error) {
	immutable := *proof
	immutable.Status, immutable.PolicyStatus, immutable.PolicyReason, immutable.Confirmations = "", "", "", 0
	raw, err := json.Marshal(immutable)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

// Called by the existing scoped reorg recovery after validating the same
// Opout, consignment and observed Bitcoin transaction. Neither mempool
// visibility nor confirmation alone is receipt evidence. An archived splice
// must still match both the full signed bytes and B's immutable allocation.
func (p *rgb11Manager) verifyRGB11ArchivedSpliceWitness(proof *rgb11wallet.AllocationProof, raw []byte, status *rgb11wallet.BitcoinTxStatus) (bool, error) {
	archive, err := p.matchArchivedSpliceWitness(proof, raw, status)
	return archive != nil, err
}

func (p *rgb11Manager) matchArchivedSpliceWitness(proof *rgb11wallet.AllocationProof, raw []byte, status *rgb11wallet.BitcoinTxStatus) (*rgb11SpliceRecipientCompletion, error) {
	if !validRGB11ObservedTxStatus(status, proof.WitnessTxID) || (!status.Confirmed && !status.InMempool) {
		return nil, nil
	}
	saved, err := p.Manager.db.Read(rgb11SpliceRecipientCompleteKey(proof.OutPoint))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil // ordinary wallet allocation, not this receipt path
	}
	if err != nil {
		return nil, err
	}
	completion, err := readRGB11SpliceCompletion(saved)
	if err != nil {
		return nil, err
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(proof.OutPoint), completion.Receipt)
	if err != nil {
		return nil, err
	}
	if p.scopeAccount().Wallet == nil || p.Manager.localAccountScopeForWallet(p.scopeAccount().Wallet).ID() != record.Scope.ID() ||
		proof.AssetName != record.Asset {
		return nil, nil // never use another scope's historical confirmation
	}
	identity, err := rgb11SpliceRecvProofID(proof)
	if err != nil {
		return nil, err
	}
	if identity != completion.Allocation || !bytes.Equal(raw, completion.Witness) {
		return nil, fmt.Errorf("%w: current Bitcoin witness is not the exact RGB11 splice-out receipt", ErrRGB11AssetPreservation)
	}
	return completion, nil
}

// A displaced archived receipt retains verified ownership even if the
// indexer can no longer read its producer. A receipt is not evidence that
// the outpoint currently exists, is unspent, or belongs to the new branch.
func (p *rgb11Manager) hasDisplacedSplice(proof *rgb11wallet.AllocationProof) (displaced, reappeared bool, err error) {
	key := rgb11SpliceRecipientCompleteKey(proof.OutPoint)
	raw, err := p.Manager.db.Read(key)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	archive, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return false, false, err
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(proof.OutPoint), archive.Receipt)
	if err != nil {
		return false, false, err
	}
	if p.scopeAccount().Wallet == nil || p.Manager.localAccountScopeForWallet(p.scopeAccount().Wallet).ID() != record.Scope.ID() || proof.AssetName != record.Asset {
		return false, false, nil
	}
	identity, err := rgb11SpliceRecvProofID(proof)
	if err != nil || identity != archive.Allocation {
		return false, false, err
	}
	if proof.Status == "orphaned" && proof.Confirmations == 0 {
		// Keep an already unavailable exact receipt through a later RPC
		// failure, even when its old block is outside the retained window.
		return true, false, nil
	}
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	if !owner.IsServerMode() {
		return p.rgb11ScopeState().ReconciliationState == "reorging", false, nil
	}
	fork, tip := owner.coreL1BranchState()
	if !tip.valid() || archive.Mined.Height > tip.Height ||
		(fork != nil && (!fork.readyAt(tip) || archive.Mined.Height <= fork.EarliestAncestor.Height)) {
		return false, false, nil
	}
	track, err := owner.readCoreSpliceTrack(proof.OutPoint)
	if err != nil {
		return false, false, err
	}
	if track.Original == archive.Mined && track.bindsArchive(archive) && track.Replaced {
		return true, track.Mined.valid() && track.MinedWTx == track.WTxID, nil
	}
	owner.status.RLock()
	actual := owner.status.BlockHashMapL1[int(archive.Mined.Height)]
	owner.status.RUnlock()
	// A real fork may have already advanced beyond an older, unindexed
	// receipt. This can only withhold B, never positively prove absence.
	if actual == "" && fork != nil {
		return true, true, nil
	}
	return canonicalSettlementTxID(actual) && actual != archive.Mined.Hash, false, nil
}

func bitcoinOutputIsAbsent(err error) bool {
	// The pinned bitcoind adapter copies JSON-RPC's "-5: ..." notice
	// into the per-item REST error field. Require the exact no-tx form,
	// not unavailable backend, missing txindex, HTTP, or generic -5.
	return err != nil && (errors.Is(err, errBTCOutpointAbsent) ||
		strings.HasPrefix(err.Error(), "-5: No such mempool or blockchain transaction."))
}

type rgbSpliceReanchor struct {
	archive *rgb11SpliceRecipientCompletion
	mined   l1CarrierPoint
	witness string
	core    *rgb11RecoveryFrontier
}

var errSpliceRemineUnverified = errors.New("Bitcoin consumer has not verified the archived RGB splice witness")

func (p *rgb11Manager) matchSpliceRemine(point string, change rgbSpliceReanchor) (bool, error) {
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	return p.matchSpliceRemineLocked(point, change)
}

// Without an authenticated full witness neither a client nor Core can
// reanchor an archive. A positive different witness always stays unavailable.
func (p *rgb11Manager) matchSpliceRemineLocked(point string, change rgbSpliceReanchor) (bool, error) {
	owner := p.accountManagementOwner()
	sameInclusion := change.mined == change.archive.Mined
	if !owner.IsServerMode() {
		if badge := change.core; badge != nil && badge.spliceEvidence != nil && badge.minedRecipientPoint == point &&
			badge.requireMined != nil && *badge.requireMined == change.mined && badge.minedWitness == change.witness {
			_, err := p.checkRGB11SpendFrontierLocked(badge)
			return err == nil, err
		}
		if sameInclusion {
			return false, nil // the original archived witness is already bound
		}
		return false, errSpliceRemineUnverified
	}
	if owner.l1CarrierRewinds != 0 || owner.l1CarrierApplyActive != 0 {
		return false, errSpliceRemineUnverified
	}
	owner.status.RLock()
	known := owner.status.BlockHashMapL1[int(change.mined.Height)]
	owner.status.RUnlock()
	if known != "" && known != change.mined.Hash {
		return false, errSpliceRemineUnverified
	}
	matched, err := owner.coreSpliceMatches(point, change.mined, change.witness, change.archive)
	if matched || err != nil {
		return matched, err
	}
	if known == "" && sameInclusion {
		matched, err := owner.coreSpliceArchiveMatches(point, change.mined, change.witness)
		if err != nil {
			return false, err
		}
		if !matched {
			return false, errSpliceRemineUnverified
		}
	}
	if change.core != nil {
		badge := change.core
		if badge.epoch != owner.l1CarrierReorgEpoch.Load() || badge.minedRecipientPoint != point ||
			badge.requireMined == nil || *badge.requireMined != change.mined || badge.minedWitness != change.witness ||
			owner.l1CarrierRewinds != 0 || owner.l1CarrierApplyActive != 0 {
			return false, errSpliceRemineUnverified
		}
		if err := owner.requireCoreL1Branch(); err != nil {
			return false, err
		}
		window, err := p.rgb11SpendWindowLocked(badge)
		if err != nil {
			return false, err
		}
		return len(window) != 0 && badge.matchesSpendWindow(window), nil
	}
	if sameInclusion {
		return false, nil // original archive already proved; no new Core anchor from txid
	}
	return false, errSpliceRemineUnverified
}

// Only the existing projection publication can adopt a new anchor. The raw
// producer and exact status were already verified on the fixed source. Under
// the same reservation/frontier transaction recheck the locally consumed
// witness (not another RPC) before B's confirmed proof and archive are visible.
func (p *rgb11Manager) stageSpliceReanchors(batch indexer.WriteBatch, changes map[string]rgbSpliceReanchor) error {
	for point, change := range changes {
		if matched, err := p.matchSpliceRemineLocked(point, change); err != nil || !matched {
			return fmt.Errorf("%w: %v", errRGB11StaleLocal, err)
		}
		key := rgb11SpliceRecipientCompleteKey(point)
		raw, err := p.Manager.db.Read(key)
		if err != nil {
			return err
		}
		current, err := readRGB11SpliceCompletion(raw)
		if err != nil {
			return err
		}
		if current.Allocation != change.archive.Allocation ||
			!bytes.Equal(current.Receipt, change.archive.Receipt) || !bytes.Equal(current.Witness, change.archive.Witness) {
			return ErrRGB11AssetPreservation
		}
		if current.Mined == change.mined {
			continue // another publisher already adopted the exact same witness
		}
		if current.Mined != change.archive.Mined {
			return errRGB11StaleLocal
		}
		previous := *current
		current.Mined = change.mined
		if p.accountManagementOwner().IsServerMode() {
			current.CoreWitness = change.witness
			if err := stageCoreSpliceIndex(batch, point, &previous, current); err != nil {
				return err
			}
		}
		updated, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := batch.Put(key, updated); err != nil {
			return err
		}
	}
	return nil
}

// Reuse the verified exact splice witness and its current recipient output
// when the existing allocation only needs a new confirmation location.
func (p *rgb11Manager) publishObservedSpliceReceipt(ctx context.Context, before *RGB11WalletSnapshot,
	proof *rgb11wallet.AllocationProof, mined *wire.MsgTx, confirmations int64) (bool, error) {
	badge, _ := ctx.Value(rgb11SpliceRecipientFrontierKey{}).(*rgb11RecoveryFrontier)
	if badge == nil || badge.requireMined == nil ||
		(!p.accountManagementOwner().IsServerMode() && badge.spliceEvidence == nil) ||
		proof == nil || proof.OutPoint != badge.minedRecipientPoint || confirmations <= 0 ||
		badge.minedWitness != mined.WitnessHash().String() ||
		proof.Status == "spending" {
		return false, nil
	}
	saved, err := p.Manager.db.Read(rgb11SpliceRecipientCompleteKey(proof.OutPoint))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return false, nil // initial unarchived observation keeps its old path
	}
	if err != nil {
		return false, err
	}
	archive, err := readRGB11SpliceCompletion(saved)
	if err != nil {
		return false, err
	}
	original, err := decodeRGB11BroadcastTx(archive.Witness)
	if err != nil || !equalSTPBitcoinTx(original, mined) {
		return false, ErrRGB11AssetPreservation
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(proof.OutPoint), archive.Receipt)
	if err != nil || p.Manager.localAccountScopeForWallet(p.scopeAccount().Wallet).ID() != record.Scope.ID() || record.Asset != proof.AssetName {
		return false, ErrRGB11AssetPreservation
	}
	if _, err := record.validate(mined); err != nil {
		return false, err
	}
	identity, err := rgb11SpliceRecvProofID(proof)
	if err != nil || identity != archive.Allocation {
		return false, ErrRGB11AssetPreservation
	}
	local, err := rgb11wallet.SplitLocalProjection(before.ProjectionRecords, p.rgb11ScopeState().ProofFaults...)
	if err != nil {
		return false, err
	}
	if local.Points[proof.OutPoint] {
		return false, errRGB11SpliceRecipientProof
	}
	confirmed := *proof
	confirmed.Status, confirmed.Confirmations = "valid", confirmations
	candidate := *before
	updated, err := rgb11wallet.UpdateProjectionSnapshotProofs(local.Records,
		[]rgb11wallet.SnapshotProofUpdate{{OutPoint: proof.OutPoint, AssetName: proof.AssetName,
			Status: confirmed.Status, Confirmations: confirmations}})
	if err != nil {
		return false, err
	}
	candidate.ProjectionRecords, err = local.Merge(updated)
	if err != nil {
		return false, err
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(local.Records)
	if err != nil {
		return false, err
	}
	reason := sdkcommon.UtxoLockRGBPending
	if !rgb11ReservedInputOutpoints(transfers)[proof.OutPoint] &&
		rgb11ProofIsAvailable(&confirmed, rgb11ProofConfirmationRequirements(transfers)) {
		reason = sdkcommon.UtxoLockRGB
	}
	reasons := map[string]string{proof.OutPoint: reason}
	// This is a confirmation of one existing allocation, not a lifecycle
	// reconstruction. Never reclassify sibling markers or reservation owners.
	lockPlan := rgb11LockPlan{Reasons: reasons, LocalObservation: true}
	resolved := &rgb11ResolvedRecoveryProjection{
		snapshot: &candidate, recoveryEpoch: badge.epoch, spendObservation: badge.observation,
		localObservation: true, checkEvidence: ctx.Err, lockReasons: reasons,
		preserveFaults: true, faults: local.Faults,
		spliceReanchors: map[string]rgbSpliceReanchor{proof.OutPoint: {
			archive: archive, mined: *badge.requireMined, witness: badge.minedWitness, core: badge,
		}},
	}
	ctx, err = p.pinRGB11RecoverySpends(ctx, before, resolved, &lockPlan, nil)
	if err != nil {
		return false, err
	}
	check := ctx.Err
	if badge.spliceEvidence != nil {
		if p.accountManagementOwner().IsServerMode() {
			check = func() error { return badge.spliceEvidence.verifyStable(ctx) }
		} else {
			check = func() error { return badge.checkClientSpliceTip(ctx) }
		}
	}
	err = p.importRGB11ReservationSnapshotWithMutation(ctx, &candidate, nil, reasons, &lockPlan,
		check, before, false, resolved, nil)
	return err == nil, err
}

// Must be called with the exact local proof snapshot and Locker held. A
// confirmed subsequent spend is valid history, not an orphaned receipt.
func recipientSpliceProofCurrent(scope *rgb11Manager, record *rgb11SpliceRecipient, txid string) ([32]byte, error) {
	proof, err := scope.projectionStore.LoadProof(record.Point, record.Asset)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	if err != nil {
		return [32]byte{}, err
	}
	if proof == nil || proof.OutPoint != record.Point || proof.AssetName != record.Asset || proof.WitnessTxID != txid ||
		proof.CarrierBinding == nil || proof.CarrierBinding.OutPoint != record.Point ||
		proof.CarrierBinding.LogicalAddress != record.Address ||
		!bytes.Equal(proof.CarrierBinding.ActualPkScript, record.Script) || proof.Confirmations <= 0 {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	for _, fault := range scope.rgb11ScopeState().ProofFaults {
		if fault.OutPoint == record.Point {
			return [32]byte{}, errRGB11SpliceRecipientProof
		}
	}
	receipt, err := scope.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil {
		return [32]byte{}, err
	}
	hash, err := receipt.Hash()
	if err != nil || hash != proof.ValidationHash {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	matches := 0
	for _, allocation := range receipt.Allocations {
		if allocation.OutPoint == record.Point && allocation.AssetName == record.Asset &&
			allocation.OperationID == proof.OperationID && allocation.AssignmentType == proof.AssignmentType &&
			allocation.AssignmentIndex == proof.AssignmentIndex && allocation.StateClass == proof.StateClass &&
			bytes.Equal(allocation.StateData, proof.StateData) && bytes.Equal(allocation.SealDisclosure, proof.SealDisclosure) &&
			allocation.Amount.String() == record.Amount {
			matches++
		}
	}
	if matches != 1 {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	identity, err := rgb11SpliceRecvProofID(proof)
	if err != nil {
		return [32]byte{}, err
	}
	if proof.Status == "spending" && scope.Manager.utxoLockerL1.confirmedL1InputSpent(record.Point) {
		return identity, nil
	}
	if proof.Status != "valid" && proof.Status != "settled" {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	output, err := scope.projectionStore.LoadOutput(record.Point)
	if err != nil {
		return [32]byte{}, err
	}
	if output == nil || output.OutPointStr != record.Point || output.Value() != record.Value ||
		!bytes.Equal(output.OutValue.PkScript, record.Script) {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	amount := output.GetAsset(&record.Asset)
	if amount == nil || amount.String() != record.Amount {
		return [32]byte{}, errRGB11SpliceRecipientProof
	}
	return identity, nil
}

func (p *Manager) verifyRGB11SpliceCompletion(record *rgb11SpliceRecipient, completion *rgb11SpliceRecipientCompletion, finish func(indexer.WriteBatch) error, observed ...l1SpliceWitness) error {
	scope, err := p.rgb11SpliceRecipientManager(record)
	if err != nil {
		return err
	}
	_, err = runRGB11ManagedOperationWithManager(p, context.Background(), rgb11ManagedOperationReconcile,
		func() (*rgb11Manager, error) { return scope, nil }, func(manager *rgb11Manager) (bool, error) {
			release := manager.LockReservationCommit()
			defer release()
			saved, err := p.db.Read(rgb11SpliceRecipientCompleteKey(record.Point))
			if err != nil {
				return false, err
			}
			current, err := readRGB11SpliceCompletion(saved)
			if err != nil || current.Mined != completion.Mined || current.Allocation != completion.Allocation ||
				!bytes.Equal(current.Receipt, completion.Receipt) || !bytes.Equal(current.Witness, completion.Witness) {
				return false, ErrRGB11AssetPreservation
			}
			locker := manager.Manager.utxoLockerL1
			locker.mutex.Lock()
			defer locker.mutex.Unlock()
			if err := locker.reload(); err != nil {
				return false, err
			}
			p.l1CarrierFrontierMu.Lock()
			defer p.l1CarrierFrontierMu.Unlock()
			guard := &rgb11RecoveryFrontier{epoch: p.l1CarrierReorgEpoch.Load(), requireExactTip: true,
				requireMined: &completion.Mined, minedRecipientPoint: record.Point, minedWitness: completion.CoreWitness}
			if p.IsServerMode() {
				window, err := manager.rgb11SpendWindowLocked(guard)
				if err != nil {
					return false, err
				}
				if len(window) == 0 {
					return false, recoverySpendBranchError(guard)
				}
			} else if err := manager.requireRGB11CurrentL1Branch(); err != nil {
				return false, err
			}
			point, err := wire.NewOutPointFromString(record.Point)
			if err != nil || point == nil {
				return false, ErrRGB11AssetPreservation
			}
			identity, err := recipientSpliceProofCurrent(manager, record, point.Hash.String())
			if err != nil {
				return false, err
			}
			if identity != completion.Allocation {
				return false, errRGB11SpliceRecipientProof
			}
			if finish == nil {
				if len(observed) == 1 && p.IsServerMode() {
					return true, p.retireCoreSpliceTrack(record.Point, current, observed[0])
				}
				return true, nil // read-only exact projection check; never release a hold
			}
			batch, err := NewAtomicWriteBatch(p.db)
			if err != nil {
				return false, err
			}
			defer batch.Close()
			if err := finish(batch); err != nil {
				return false, err
			}
			if err := batch.Delete(rgb11SpliceCatalogKey(record)); err != nil {
				return false, err
			}
			if err := batch.Delete(rgb11SpliceOriginEndKey(record.Point)); err != nil {
				return false, err
			}
			return true, batch.Flush()
		})
	return err
}

func exactRGB11SpliceMinedWitness(tip *bitcoinMonitorTip, status *rgb11wallet.BitcoinTxStatus, txid string) (*wire.MsgTx, error) {
	hash, err := tip.hashAt(status.BlockHeight)
	if err != nil || hash != status.BlockHash {
		return nil, ErrRGB11AssetPreservation
	}
	parentHash, err := tip.hashAt(status.BlockHeight - 1)
	if err != nil {
		return nil, err
	}
	block, err := readVerifiedL1Block(tip, l1CarrierPoint{Height: status.BlockHeight, Hash: hash},
		l1CarrierPoint{Height: status.BlockHeight - 1, Hash: parentHash})
	if err != nil {
		return nil, err
	}
	// Check the witness on every exact RGB splice read. Another manager
	// may archive an apparently pending receipt while this RPC is in flight.
	if !blockchain.IsCoinBase(block.Transactions()[0]) || blockchain.ValidateWitnessCommitment(block) != nil {
		return nil, ErrRGB11AssetPreservation
	}
	var observed *wire.MsgTx
	for _, transaction := range block.Transactions() {
		tx := transaction.MsgTx()
		if tx.TxID() == txid {
			if observed != nil || !tx.HasWitness() {
				return nil, ErrRGB11AssetPreservation
			}
			observed = tx
		}
	}
	if observed == nil {
		return nil, ErrRGB11AssetPreservation
	}
	if hash, err := tip.hashAt(tip.point.Height); err != nil || hash != tip.point.Hash {
		return nil, ErrRGB11AssetPreservation
	}
	return observed, nil
}

var errRGBSpliceOriginBusy = errors.New("RGB splice origin is still being published locally")

type rgbSpliceOriginFlight struct {
	channel, point string
	ended          bool
}

type rgbSpliceEndWrite struct {
	record     *rgb11SpliceRecipient
	completion *rgb11SpliceRecipientCompletion
}

// This is a local lifecycle fact, not a peer ACK. Publish it only from the
// originating call's final defer. A transient write error keeps the exact
// positive fact for the existing local action tick rather than guessing.
func (p *Manager) finishSpliceOrigin(resv *SplicingReservation) {
	if !resv.AssetRecipientBound || resv.SplicingOutput == nil {
		return
	}
	p.rgbReservationMu.Lock()
	flight, active := p.rgbSpliceOriginFlights[resv.Id]
	if active && flight.channel == resv.ChannelId && flight.point == resv.SplicingOutput.OutPointStr {
		flight.ended = true
		p.rgbSpliceOriginFlights[resv.Id] = flight
		p.rgbSpliceEndsPending.Store(true)
	}
	p.rgbReservationMu.Unlock()
	if active {
		p.retrySpliceOriginEnds()
	}
}

func (p *Manager) retrySpliceOriginEnds() {
	if !p.rgbSpliceEndsPending.Load() {
		return
	}
	p.rgbReservationMu.Lock()
	var written []string
	pending := false
	for id, flight := range p.rgbSpliceOriginFlights {
		if !flight.ended {
			continue
		}
		if err := p.writeSpliceOriginEnd(id, flight); err != nil {
			pending = true
			continue
		}
		delete(p.rgbSpliceOriginFlights, id)
		written = append(written, flight.point)
	}
	p.rgbSpliceEndsPending.Store(pending)
	p.rgbReservationMu.Unlock()
	for _, point := range written {
		// Read the other side AFTER this commit. A second manager can
		// finish B after our preflight read but before the End write.
		p.queueSpliceHoldEnd(point)
	}
}

// The caller owns the reservation gate. A real A journal supersedes this end
// fact; the existing exact A terminal path still owns its own retirement.
func (p *Manager) writeSpliceOriginEnd(id int64, flight rgbSpliceOriginFlight) error {
	_, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, id)))
	if err == nil {
		return nil
	}
	if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	key := rgb11SpliceRecipientKey(flight.point)
	raw, err := p.db.Read(key)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		saved, err := p.db.Read(rgb11SpliceRecipientCompleteKey(flight.point))
		if err != nil {
			return err
		}
		completion, err := readRGB11SpliceCompletion(saved)
		if err != nil {
			return err
		}
		raw = completion.Receipt
	} else if err != nil {
		return err
	}
	record, err := readRGB11SpliceRecipient(key, raw)
	if err != nil || record.OriginReservation != id || record.Channel != flight.channel {
		return ErrRGB11AssetPreservation
	}
	hold, err := p.db.Read(rgb11SpliceCatalogKey(record))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil // already retired; do not recreate an end record
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(hold, raw) {
		return ErrRGB11AssetPreservation
	}
	hash := sha256.Sum256(raw)
	endKey := rgb11SpliceOriginEndKey(flight.point)
	old, err := p.db.Read(endKey)
	if err == nil {
		if !bytes.Equal(old, hash[:]) {
			return ErrRGB11AssetPreservation
		}
		return nil
	}
	if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	return p.db.Write(endKey, hash[:])
}

// The index contains outstanding End facts only, not chain receipts or
// history. Read it once when the existing L1 worker first has an open wallet;
// the writers below also check this point immediately after either commit.
func (p *Manager) loadSpliceHoldEnds() error {
	var points []string
	prefix := rgbSpliceOriginEndPrefix()
	if err := p.db.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
		point, ok := strings.CutPrefix(string(key), prefix)
		if !ok || len(raw) != sha256.Size {
			return nil // malformed optional end must never remove a hold
		}
		parsed, err := wire.NewOutPointFromString(point)
		if err == nil && parsed != nil && parsed.String() == point {
			points = append(points, point)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, point := range points {
		p.queueSpliceHoldEnd(point)
	}
	return nil
}

func (p *Manager) loadSpliceEndJob(point string) (rgbSpliceEndWrite, error) {
	var job rgbSpliceEndWrite
	end, err := p.db.Read(rgb11SpliceOriginEndKey(point))
	if err != nil {
		return job, err
	}
	raw, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if err != nil {
		return job, err
	}
	completion, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return job, err
	}
	hash := sha256.Sum256(completion.Receipt)
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(point), completion.Receipt)
	if err != nil || record.OriginReservation <= 0 || !bytes.Equal(end, hash[:]) {
		return job, ErrRGB11AssetPreservation
	}
	hold, err := p.db.Read(rgb11SpliceCatalogKey(record))
	if err != nil {
		return job, err
	}
	if !bytes.Equal(hold, completion.Receipt) {
		return job, ErrRGB11AssetPreservation
	}
	return rgbSpliceEndWrite{record: record, completion: completion}, nil
}

type spliceHoldEndToken struct{ fresh byte }

func (p *Manager) noteSpliceHoldEnd(point string) {
	p.rgbSpliceEndJobs.Store(point, &spliceHoldEndToken{})
}

func (p *Manager) queueSpliceHoldEnd(point string) {
	if p.trySpliceHoldEnd(point) {
		p.noteSpliceHoldEnd(point)
	}
}

// A missing archive is normal while B is still pending. B's writer checks
// again after commit. Unlike an explicit absence, a transient exact-record
// read cannot discard a ready pair discovered by the once-only startup scan.
func (p *Manager) trySpliceHoldEnd(point string) (retry bool) {
	job, err := p.loadSpliceEndJob(point)
	if err != nil {
		return !errors.Is(err, indexer.ErrKeyNotFound) &&
			!errors.Is(err, ErrRGB11AssetPreservation) && !errors.Is(err, ErrRGB11Inconsistent)
	}
	// A ready pair may be temporarily blocked by branch, catalog or DB
	// state. Reuse the existing L1 local worker, with no provider call.
	return p.retireEndedSpliceHold(job) != nil
}

func (p *Manager) retrySpliceHoldEnds() {
	p.rgbSpliceEndJobs.Range(func(key, token any) bool {
		point := key.(string)
		if !p.trySpliceHoldEnd(point) {
			p.rgbSpliceEndJobs.CompareAndDelete(point, token)
		}
		return true
	})
}

func (p *Manager) retireEndedSpliceHold(job rgbSpliceEndWrite) error {
	signed, err := decodeRGB11BroadcastTx(job.completion.Witness)
	if err != nil || !signed.HasWitness() {
		return ErrRGB11AssetPreservation
	}
	if _, err := job.record.validate(signed); err != nil {
		return err
	}
	return p.verifyRGB11SpliceCompletion(job.record, job.completion, func(indexer.WriteBatch) error {
		// Retest the exact bytes under the shared reservation/frontier
		// gate before the same atomic transaction drops hold and End.
		current, err := p.loadSpliceEndJob(job.record.Point)
		if err != nil {
			return err
		}
		if !bytes.Equal(current.completion.Receipt, job.completion.Receipt) {
			return ErrRGB11AssetPreservation
		}
		retire, err := p.mayRetireSpliceCatalog(job.record, job.completion.Receipt, signed)
		if err != nil {
			return err
		}
		if !retire {
			return errRGBSpliceOriginBusy
		}
		return nil // only the directory hold, never A business state
	})
}

// A recipient receipt does not authorize removal of its origin's catalog
// hold. Every backend can be shared, so a missing runtime or A row is never
// positive authority, even in native mode.
func (p *Manager) mayRetireSpliceCatalog(record *rgb11SpliceRecipient, receipt []byte, mined *wire.MsgTx) (bool, error) {
	if record.OriginReservation <= 0 {
		return false, nil // older/local fixture records carry no origin authority
	}
	if flight, active := p.rgbSpliceOriginFlights[record.OriginReservation]; active && !flight.ended {
		return false, nil
	}
	row, err := p.readSignedSpliceOrigin(record)
	if err != nil {
		return false, err
	}
	if row == nil {
		ended, endErr := p.db.Read(rgb11SpliceOriginEndKey(record.Point))
		if endErr == nil {
			hash := sha256.Sum256(receipt)
			if !bytes.Equal(ended, hash[:]) {
				return false, ErrRGB11AssetPreservation
			}
			return true, nil
		}
		if !errors.Is(endErr, indexer.ErrKeyNotFound) {
			return false, endErr
		}
		return false, nil
	}
	if !equalSTPBitcoinTx(row.SplicingTx, mined) {
		return false, ErrRGB11AssetPreservation
	}
	return row.GetStatus() == RS_CLOSED, nil
}

func (p *Manager) completeRGB11SpliceRecipient(scope *rgb11Manager, record *rgb11SpliceRecipient,
	raw []byte, mined *wire.MsgTx, frontier *rgb11RecoveryFrontier) (errRet error) {
	// After B's durable commit (and after releasing its locks), recheck
	// an End concurrently written by another Manager. If this process
	// stops first, the durable startup repair sees the same exact pair.
	defer func() {
		if errRet == nil && record.OriginReservation > 0 {
			p.queueSpliceHoldEnd(record.Point)
		}
	}()
	release := scope.LockReservationCommit()
	defer release()
	// A failure to establish A's end affects only the catalog hold. The
	// separately verified B output must remain usable on this branch.
	retireCatalog, _ := p.mayRetireSpliceCatalog(record, raw, mined)
	locker := p.utxoLockerL1
	locker.mutex.Lock()
	defer locker.mutex.Unlock()
	if err := locker.reload(); err != nil {
		return err
	}
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	if _, err := scope.checkRGB11SpendFrontierLocked(frontier); err != nil {
		return recoverySpendBranchError(frontier)
	}
	identity, err := recipientSpliceProofCurrent(scope, record, mined.TxID())
	if err != nil {
		return err
	}
	key, complete := rgb11SpliceRecipientKey(record.Point), rgb11SpliceRecipientCompleteKey(record.Point)
	current, err := p.db.Read(key)
	pending := err == nil
	var existing *rgb11SpliceRecipientCompletion
	var full bytes.Buffer
	if err := mined.Serialize(&full); err != nil {
		return err
	}
	if errors.Is(err, indexer.ErrKeyNotFound) {
		previous, readErr := p.db.Read(complete)
		if readErr != nil {
			return readErr
		}
		var decodeErr error
		existing, decodeErr = readRGB11SpliceCompletion(previous)
		if decodeErr != nil || !bytes.Equal(existing.Receipt, raw) || !bytes.Equal(existing.Witness, full.Bytes()) ||
			existing.Allocation != identity {
			return ErrRGB11AssetPreservation
		}
		if existing.Mined == *frontier.requireMined && !retireCatalog {
			return nil
		}
	} else if err != nil {
		return err
	} else {
		_, claimed := locker.protectedSources[string(key)][record.Point]
		if !bytes.Equal(current, raw) || !claimed ||
			(!isRGB11ExactCarrierMarker(locker.lockmap[record.Point]) && !locker.confirmedL1InputSpent(record.Point)) {
			return ErrRGB11AssetPreservation
		}
	}
	completion := &rgb11SpliceRecipientCompletion{Receipt: raw, Witness: full.Bytes(), Mined: *frontier.requireMined, Allocation: identity}
	if p.IsServerMode() {
		if frontier.minedWitness != mined.WitnessHash().String() {
			return ErrRGB11AssetPreservation
		}
		completion.CoreWitness = frontier.minedWitness
	}
	payload, err := json.Marshal(completion)
	if err != nil {
		return err
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if p.IsServerMode() {
		if err := stageCoreSpliceIndex(batch, record.Point, existing, completion); err != nil {
			return err
		}
	}
	if err := batch.Put(complete, payload); err != nil {
		return err
	}
	if retireCatalog {
		if err := batch.Delete(rgb11SpliceCatalogKey(record)); err != nil {
			return err
		}
		if err := batch.Delete(rgb11SpliceOriginEndKey(record.Point)); err != nil {
			return err
		}
	}
	if !pending {
		return batch.Flush()
	}
	if err := batch.Delete(key); err != nil {
		return err
	}
	if err := locker.persistProtectedInputsLocked(batch, protectedInputSources{string(key): nil}); err != nil {
		return err
	}
	delete(locker.spliceRecipients, record.Point)
	return nil
}

// Only the address and sat value are needed before an allocation is published.
// The full receipt remains at its original key for the settlement verifier.
type spliceCarrier struct {
	script []byte
	value  int64
	err    error
}

func (p *UtxoLocker) loadSpliceCarriers(sources protectedInputSources) map[string]spliceCarrier {
	var carriers map[string]spliceCarrier
	prefix := rgb11SpliceRecipientPrefix()
	for source, points := range sources {
		point, ok := strings.CutPrefix(source, prefix)
		if !ok {
			continue
		}
		if _, ok := points[point]; !ok {
			continue
		}
		if carriers == nil {
			carriers = make(map[string]spliceCarrier)
		}
		key := []byte(source)
		raw, err := p.db.Read(key)
		if err == nil {
			var receipt *rgb11SpliceRecipient
			receipt, err = readRGB11SpliceRecipient(key, raw)
			if err == nil {
				carriers[point] = spliceCarrier{script: receipt.Script, value: receipt.Value}
				continue
			}
		}
		// Keep the claimed point in the monitor even if its receipt is
		// unreadable. Never classify it as plain sats on a read failure.
		carriers[point] = spliceCarrier{err: err}
	}
	return carriers
}

func (p *UtxoLocker) hasRGB11SpliceRecipientWork() bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return len(p.spliceRecipients) != 0
}

func (p *UtxoLocker) rgb11SpliceRecipientPoints() map[string]struct{} {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if len(p.spliceRecipients) == 0 {
		return nil
	}
	claimed := make(map[string]struct{}, len(p.spliceRecipients))
	for point := range p.spliceRecipients {
		claimed[point] = struct{}{}
	}
	return claimed
}

package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
)

type stpChannelArchive struct {
	mu            sync.RWMutex
	generation    atomic.Uint64
	repairPending atomic.Bool
	rewinding     atomic.Bool
	restoring     atomic.Bool
	runtime       atomic.Pointer[rgbSTPRuntimeCache]
}

var errSTPChannelRestoreUnavailable = errors.New("channel historical evidence is not available for restoration")

const stpChannelWitnessPrefix = "stp-rgb-payment-witness:"

// These records are immutable proof material for the already accepted channel
// only. They never answer current ownership, confirmation or spend queries
// for admission, settlement or any other RGB operation.
type stpRGBPaymentWitness struct {
	Tx    []byte
	Mined rgb11wallet.BitcoinTxStatus
}

type stpRGBChannelEvidenceRuntime struct {
	history           stpRGBConfirmedHistory
	localPlan         *stpRGBLocalHistoryPlan
	witnessGeneration uint64
	paymentWitnesses  map[string]*stpRGBPaymentWitness
}

func stpRGBPaymentWitnessKey(f *stpRGBReservationEvidence, id string) []byte {
	return []byte(GetDBKeyPrefix() + stpChannelWitnessPrefix + f.channelID + ":" + id)
}

func (r *stpRGBPaymentWitness) valid(id string) bool {
	if r == nil || r.Mined.TxID != id || !r.Mined.Confirmed || r.Mined.InMempool ||
		r.Mined.BlockHeight <= 0 || r.Mined.Confirmations <= 0 || !validSTPRGBBatchHash(r.Mined.BlockHash) {
		return false
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	reader := bytes.NewReader(r.Tx)
	if tx.Deserialize(reader) != nil || reader.Len() != 0 || tx.TxID() != id {
		return false
	}
	return true
}

func (r *stpRGBPaymentWitness) install(f *stpRGBReservationEvidence, id string) bool {
	if !r.valid(id) {
		return false
	}
	f.rawTxs[id] = stpRGBRawFact{raw: r.Tx}
	f.statuses[id] = stpRGBStatusFact{value: &r.Mined}
	return true
}

// txid-only bundles have no local bytes. Unlike embedded Prepared witnesses
// they require positive historical observations even when the txid is known.
func referencedSTPChannelWitnesses(materials []stpRGBMaterial) (map[string]bool, error) {
	refs := make(map[string]bool)
	for _, material := range materials {
		container, err := consignment.Decode(material.raw)
		if err != nil {
			return nil, err
		}
		bundles, _ := container.Value.Field("bundles")
		for _, bundle := range bundles.Unwrap().Items {
			witness, ok := bundle.Unwrap().Field("pubWitness")
			witness = witness.Unwrap()
			if !ok || witness.Name != "txid" || witness.Inner == nil {
				continue
			}
			raw, ok := witness.Inner.Bytes()
			if !ok || len(raw) != chainhash.HashSize {
				return nil, errSTPRGBEvidenceMissing
			}
			var hash chainhash.Hash
			copy(hash[:], raw)
			refs[hash.String()] = true
		}
	}
	return refs, nil
}

func sourceSTPChannelWitnesses(f *stpRGBReservationEvidence, sources []string, embedded map[string]bool) (map[string]bool, error) {
	ids := make(map[string]bool)
	for _, source := range sources {
		if f.ownSplice != nil {
			if _, owned := f.ownSplice.roots[source]; owned {
				continue // exact wallet candidate does not claim mined source bytes
			}
		}
		point, err := wire.NewOutPointFromString(source)
		if err != nil {
			return nil, err
		}
		id := point.Hash.String()
		if len(f.prepared[id]) == 0 && !embedded[id] {
			ids[id] = true
		}
	}
	return ids, nil
}

func (p *Manager) onKnownSTPBranch(status *rgb11wallet.BitcoinTxStatus) bool {
	if p.status == nil {
		return true
	}
	p.status.RLock()
	defer p.status.RUnlock()
	hash := p.status.BlockHashMapL1[int(status.BlockHeight)]
	return hash == "" || hash == status.BlockHash
}

func (p *Manager) loadSTPChannelWitnesses(f *stpRGBReservationEvidence, ids map[string]bool) []string {
	var missing []string
	p.stpArchive.mu.RLock()
	defer p.stpArchive.mu.RUnlock()
	for id := range ids {
		if f.archiveGeneration == p.stpArchive.generation.Load() &&
			f.statuses[id].value != nil && len(f.rawTxs[id].raw) != 0 {
			continue // Already installed through an exact prior accepted observation.
		}
		record := p.storedSTPRGBPaymentWitness(f, id)
		if f.archiveGeneration != p.stpArchive.generation.Load() || record == nil || !p.onKnownSTPBranch(&record.Mined) || !record.install(f, id) {
			missing = append(missing, id)
			continue
		}
		p.cacheSTPRGBPaymentWitness(f.channel, id, record, f.archiveGeneration)
	}
	slices.Sort(missing)
	return missing
}

// Only the existing accepted reservation may reuse its real mined bytes.
// No outspend or UTXO response is carried into later protocol messages.
func (p *Manager) reuseSpliceWitnesses(f, prior *stpRGBReservationEvidence) error {
	p.stpArchive.mu.RLock()
	defer p.stpArchive.mu.RUnlock()
	if !prior.archiveBound || prior.archiveGeneration != p.stpArchive.generation.Load() || p.stpArchive.rewinding.Load() {
		return errSTPRGBEvidenceMissing
	}
	f.manager, f.archiveGeneration, f.archiveBound = p, prior.archiveGeneration, true
	for id, status := range prior.statuses {
		raw := prior.rawTxs[id]
		if raw.err != nil || status.err != nil || status.value == nil || !p.onKnownSTPBranch(status.value) {
			continue
		}
		record := &stpRGBPaymentWitness{Tx: raw.raw, Mined: *status.value}
		if record.install(f, id) && prior.admissionWitnesses[id] {
			if f.admissionWitnesses == nil {
				f.admissionWitnesses = make(map[string]bool)
			}
			f.admissionWitnesses[id] = true // existing archive write after the accepted commitment
		}
	}
	return nil
}

// An already settled local splice receipt can attest history for its exact
// carrier without a separate STP witness row. The normal settlement verifier
// distinguishes a current or genuinely later spent receipt from an orphan.
// Unsigned parents, a txid, and a reservation's phase cannot do that.
func (p *Manager) useLocallySettledSTPWitness(f *stpRGBReservationEvidence, sources, missing []string) []string {
	if p.db == nil || p.rgbManager == nil {
		return missing
	}
	for _, source := range sources {
		if len(missing) == 0 {
			break
		}
		point, err := wire.NewOutPointFromString(source)
		if err != nil || point.String() != source {
			continue
		}
		id := point.Hash.String()
		if !slices.Contains(missing, id) {
			continue
		}
		raw, err := p.db.Read(rgb11SpliceRecipientCompleteKey(source))
		if err != nil {
			continue
		}
		if p.installSettledSpliceWitness(f, source, id, "", raw) {
			missing = slices.DeleteFunc(missing, func(candidate string) bool { return candidate == id })
		}
	}
	return missing
}

func (p *Manager) installSettledSpliceWitness(f *stpRGBReservationEvidence, source, id, channel string, raw []byte) bool {
	complete, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return false
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(source), complete.Receipt)
	if err != nil || channel != "" && record.Channel != channel {
		return false
	}
	signed, err := decodeRGB11BroadcastTx(complete.Witness)
	if err != nil || !signed.HasWitness() || signed.TxID() != id {
		return false
	}
	witness := &stpRGBPaymentWitness{Tx: complete.Witness, Mined: rgb11wallet.BitcoinTxStatus{
		TxID: id, Confirmed: true, Confirmations: 1,
		BlockHeight: complete.Mined.Height, BlockHash: complete.Mined.Hash,
	}}
	if !p.onKnownSTPBranch(&witness.Mined) ||
		f.tip != nil && (complete.Mined.Height > f.tip.Height ||
			complete.Mined.Height == f.tip.Height && complete.Mined.Hash != f.tip.BlockHash) {
		return false
	}
	if _, err := record.validate(signed); err != nil || p.verifyRGB11SpliceCompletion(record, complete, nil) != nil {
		return false
	}
	return f.archiveGeneration == p.stpArchive.generation.Load() && witness.install(f, id)
}

// A later splice can spend a channel output of the same transaction whose
// signed witness was saved with a different, wallet-owned recipient output.
func (p *Manager) loadSettledSpliceHistory(f *stpRGBReservationEvidence, missing []string) error {
	base := string(rgb11SpliceRecipientCompleteKey(""))
	unresolved := missing[:0]
	for _, id := range missing {
		var rows []rgb11SpliceRecvRow
		err := p.db.BatchRead([]byte(base+id+":"), false, func(key, raw []byte) error {
			rows = append(rows, rgb11SpliceRecvRow{bytes.Clone(key), bytes.Clone(raw)})
			return nil
		})
		if err != nil {
			return err
		}
		for _, row := range rows {
			source := strings.TrimPrefix(string(row.key), base)
			if p.installSettledSpliceWitness(f, source, id, f.channelID, row.raw) {
				break
			}
		}
		if f.statuses[id].value == nil {
			unresolved = append(unresolved, id)
		}
	}
	// A device restored before confirmation has no original splice receipt.
	// Recover only parents of this observed, mined recipient transaction.
	return p.recoverSTPChannelWitnesses(f, unresolved)
}

// Only channel recovery and the confirmed recipient monitor fetch missing
// history. Lock, unlock and splice negotiation never call this path.
func (p *Manager) recoverSTPChannelWitnesses(f *stpRGBReservationEvidence, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	evidence, err := stpRGB11Evidence(p)
	if err != nil {
		return err
	}
	provider := rgb11wallet.ScopedBitcoinEvidence(evidence)
	if indexed, ok := provider.(*indexerBitcoinEvidenceProvider); ok {
		if batch, ok := indexed.bitcoinBatchRPC(); ok {
			err := fillSTPRGBEvidenceBatch(f, batch, nil, keys, f.genesisHash)
			if err == nil {
				return p.keepSTPRGBPaymentWitnesses(f, keys)
			}
			if !errors.Is(err, errRGB11BulkUnsupported) {
				return err
			}
		}
	}
	for _, id := range keys {
		raw, rawErr := provider.GetRawTx(id)
		status, statusErr := provider.GetTxStatus(id)
		f.rawTxs[id] = stpRGBRawFact{raw: raw, err: rawErr}
		f.statuses[id] = stpRGBStatusFact{value: status, err: statusErr}
	}
	return p.keepSTPRGBPaymentWitnesses(f, keys)
}

func (p *Manager) keepSTPRGBPaymentWitnesses(f *stpRGBReservationEvidence, keys []string) error {
	for _, id := range keys {
		raw, status := f.rawTxs[id], f.statuses[id]
		if raw.err != nil || status.err != nil || status.value == nil || !p.onKnownSTPBranch(status.value) {
			return fmt.Errorf("%w: channel recovery lacks canonical transaction %s", errSTPRGBEvidenceMissing, id)
		}
		record := &stpRGBPaymentWitness{Tx: raw.raw, Mined: *status.value}
		if !record.install(f, id) {
			return fmt.Errorf("%w: invalid historical channel transaction %s", errSTPRGBEvidenceMissing, id)
		}
		if err := p.rememberSTPRGBPaymentWitness(f, id, record); err != nil {
			return err
		}
	}
	return nil
}

func (p *Manager) storedSTPRGBPaymentWitness(f *stpRGBReservationEvidence, id string) *stpRGBPaymentWitness {
	c := f.channel
	if c != nil {
		state, release := p.lockRGBSTPRuntime(c)
		var record *stpRGBPaymentWitness
		if state.witnessGeneration == f.archiveGeneration {
			record = state.paymentWitnesses[id]
		}
		release()
		if record != nil {
			return record
		}
	}
	if p.db == nil {
		return nil
	}
	raw, err := p.db.Read(stpRGBPaymentWitnessKey(f, id))
	var record stpRGBPaymentWitness
	if err != nil || DecodeFromBytes(raw, &record) != nil {
		return nil
	}
	return &record
}

func (p *Manager) rememberSTPRGBPaymentWitness(f *stpRGBReservationEvidence, id string, record *stpRGBPaymentWitness) error {
	p.stpArchive.mu.Lock()
	defer p.stpArchive.mu.Unlock()
	if p.stpArchive.rewinding.Load() || f.archiveGeneration != p.stpArchive.generation.Load() || !p.onKnownSTPBranch(&record.Mined) {
		return fmt.Errorf("%w: channel history changed during recovery", errSTPRGBEvidenceMissing)
	}
	if old := p.storedSTPRGBPaymentWitness(f, id); old != nil &&
		old.Mined.BlockHash == record.Mined.BlockHash && old.Mined.BlockHeight == record.Mined.BlockHeight && bytes.Equal(old.Tx, record.Tx) && old.valid(id) {
		p.cacheSTPRGBPaymentWitness(f.channel, id, old, f.archiveGeneration)
		return nil
	}
	if p.db != nil && f.channelID != "" {
		encoded, err := EncodeToBytes(record)
		if err != nil {
			return err
		}
		if err := p.db.Write(stpRGBPaymentWitnessKey(f, id), encoded); err != nil {
			return err
		}
	}
	p.cacheSTPRGBPaymentWitness(f.channel, id, record, f.archiveGeneration)
	return nil
}

func (p *Manager) cacheSTPRGBPaymentWitness(c *Channel, id string, record *stpRGBPaymentWitness, generation uint64) {
	if c == nil {
		return
	}
	state, release := p.lockRGBSTPRuntime(c)
	defer release()
	if state.paymentWitnesses == nil || state.witnessGeneration != generation {
		state.witnessGeneration = generation
		state.paymentWitnesses = make(map[string]*stpRGBPaymentWitness)
	}
	state.paymentWitnesses[id] = record
}

// Persist only confirmed facts from a validated RGB admission. Calls with only
// a stored proof have no admission dependencies and perform no archive writes.
func (view *stpRGBEvidenceView) archiveAdmission(p *Manager) error {
	if view == nil || view.facts == nil {
		return nil
	}
	f := view.facts
	for id := range f.admissionWitnesses {
		status, raw := f.statuses[id], f.rawTxs[id]
		if status.err != nil || status.value == nil || !status.value.Confirmed || raw.err != nil {
			continue // A pending or unavailable source is never historical proof.
		}
		record := &stpRGBPaymentWitness{Tx: raw.raw, Mined: *status.value}
		if !record.valid(id) {
			return fmt.Errorf("%w: malformed confirmed channel transaction %s", errSTPRGBEvidenceMissing, id)
		}
		if err := p.rememberSTPRGBPaymentWitness(f, id, record); err != nil {
			return err
		}
	}
	return nil
}

// A detected Bitcoin fork invalidates all in-flight views, without having to
// find every cloned channel object. Drop only orphanable durable records. No
// channel business lock, Bitcoin provider, or recovery worker is used here.
func (p *Manager) rewindSTPChannelWitnesses(commonHeight int64) error {
	p.stpArchive.mu.Lock()
	defer p.stpArchive.mu.Unlock()
	p.stpArchive.generation.Add(1)
	p.stpArchive.rewinding.Store(true) // fail closed if durable invalidation must retry
	if p.db != nil {
		var keys [][]byte
		err := p.db.BatchRead([]byte(GetDBKeyPrefix()+stpChannelWitnessPrefix), false, func(key, raw []byte) error {
			var record stpRGBPaymentWitness
			if err := DecodeFromBytes(raw, &record); err != nil || record.Mined.BlockHeight > commonHeight {
				keys = append(keys, bytes.Clone(key))
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(keys) != 0 {
			wb, err := NewAtomicWriteBatch(p.db)
			if err != nil {
				return err
			}
			defer wb.Close()
			for _, key := range keys {
				if err := wb.Delete(key); err != nil {
					return err
				}
			}
			if err := wb.Flush(); err != nil {
				return err
			}
			// Do not download against the old branch while its checkpoint is
			// rewinding. The next existing heartbeat consumes this signal once.
			p.stpArchive.repairPending.Store(true)
		}
	}
	p.stpArchive.rewinding.Store(false)
	return nil
}

// Check current RGB funding independently of L2 credits. Channel change
// can be unspent in the mempool before the recipient settles on Bitcoin.
func (p *Manager) recoverPeerChannelMaterial(channel *Channel) error {
	view, err := p.channelMaterialRestoreView(channel)
	if err != nil {
		return err
	}
	raw := channel.AssetFunding[rgb11wallet.Protocol]
	if len(raw) == 0 || p.IsServerMode() || !channel.IsPrivateChannel() || channel.Status != CS_READY {
		return nil
	}
	inventory, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil {
		return err
	}
	return p.checkRGBFundingUTXOs(view, inventory.Sources...)
}

// For accepted channel funding, validate the saved proof and require the
// exact output to be unspent, including in the mempool.
func (p *Manager) checkRGBFundingUTXOs(view stpAssetEvidenceView, sources ...rgb11wallet.ChannelFunding) error {
	rgb, ok := view.(*stpRGBEvidenceView)
	if !ok || rgb == nil || rgb.facts == nil {
		return errSTPRGBEvidenceMissing
	}
	evidence, err := stpRGB11Evidence(p)
	if err != nil {
		return err
	}
	provider := rgb11wallet.ScopedBitcoinEvidence(evidence)
	for _, source := range sources {
		proof, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, rgb, nativeproof.Prepared, GetChainParam().Name)
		if err != nil {
			return err
		}
		out, err := provider.GetUTXO(source.OutPoint)
		if err != nil {
			return err
		}
		if out == nil || out.OutPoint != source.OutPoint || out.Value != source.Value || proof.Value != source.Value ||
			!bytes.Equal(out.PkScript, source.PkScript) {
			return fmt.Errorf("%w: unavailable channel funding %s", errSTPRGBEvidenceMissing, source.OutPoint)
		}
	}
	return rgb.complete()
}

func (p *Manager) prepareChannelMaterialRestore(channel *Channel) (stpAssetEvidenceView, error) {
	channel.Mutex.RLock()
	f, inventories, packages, err := captureSTPRGBEvidence(channel, nil, nil, nil, nil, nil, nil)
	channel.Mutex.RUnlock()
	if err != nil || f == nil {
		return nil, err
	}
	f.manager = p
	if err := p.prepareAcceptedSTPMaterial(f, inventories, packages, p.recoverSTPChannelWitnesses); err != nil {
		return nil, err
	}
	return f.useView(), nil
}

// The same successful SDK channel restore runs for the standalone wallet
// and Transcend. Do not await legacy proof repair while unlocking wallets or
// installing channels; an unrelated or already self-contained channel has no
// network dependency. The ordinary wallet task lifecycle joins this worker.
func (p *Manager) startSTPChannelMaterialRestore() {
	channels := p.GetAllChannels()
	if len(channels) == 0 || p.rgbManager == nil {
		return
	}
	if !p.stpArchive.restoring.CompareAndSwap(false, true) {
		p.stpArchive.repairPending.Store(true) // coalesce a genuine second trigger
		return
	}
	stop, ok := p.beginAccountBackgroundTask()
	if !ok {
		p.stpArchive.restoring.Store(false)
		p.stpArchive.repairPending.Store(true)
		return
	}
	go func() {
		defer p.finishAccountBackgroundTask()
		defer p.stpArchive.restoring.Store(false)
		// Providers can come up after wallet unlock. Only failed downloads
		// retry; a complete channel or an invalid local proof never does.
		for attempt, delay := range []time.Duration{0, 3 * time.Second, 15 * time.Second} {
			if delay != 0 {
				timer := time.NewTimer(delay)
				select {
				case <-stop:
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			for id, channel := range channels {
				select {
				case <-stop:
					return
				default:
				}
				err := p.recoverSTPChannelMaterial(channel)
				if err == nil {
					delete(channels, id)
				} else if !errors.Is(err, errSTPChannelRestoreUnavailable) || attempt == 2 {
					delete(channels, id)
					Log.Warningf("restore channel %s proof material: %v", id, err)
				}
			}
			if len(channels) == 0 {
				return
			}
		}
	}()
}

// Exactly one accepted history plan per live channel. Its inputs, locally
// constructed txids and mined anchors must all match. This saves duplicate RGB
// graph discovery across handshake phases; new commitments and peer proofs
// still go through their normal deterministic verification.
type stpRGBLocalHistoryPlan struct {
	key                [32]byte
	generation         uint64
	required, embedded map[string]bool
	anchors            map[string]RGB11L1ChainPoint
}

func acceptedSTPHistoryKey(f *stpRGBReservationEvidence, inventories, packages [][]byte) [32]byte {
	h := sha256.New()
	var length [8]byte
	count := func(n int) { binary.BigEndian.PutUint64(length[:], uint64(n)); h.Write(length[:]) }
	field := func(b []byte) { count(len(b)); h.Write(b) }
	field([]byte(f.genesisHash))
	for _, group := range [][][]byte{inventories, packages} {
		count(len(group))
		for _, b := range group {
			field(b)
		}
	}
	count(len(f.prepared))
	for _, id := range slices.Sorted(maps.Keys(f.prepared)) {
		field([]byte(id))
		field(f.prepared[id]) // txid alone does not commit to witness bytes
	}
	var key [32]byte
	h.Sum(key[:0])
	return key
}

func (p *Manager) reuseAcceptedSTPHistory(f *stpRGBReservationEvidence, key [32]byte) bool {
	c := f.channel
	if c == nil {
		return false
	}
	state, release := p.lockRGBSTPRuntime(c)
	plan := state.localPlan
	release()
	if plan == nil || plan.key != key || plan.generation != f.archiveGeneration || len(p.loadSTPChannelWitnesses(f, plan.required)) != 0 {
		return false
	}
	for id, anchor := range plan.anchors {
		if status := f.statuses[id].value; status == nil || status.BlockHash != anchor.Hash || status.BlockHeight != anchor.Height {
			return false
		}
	}
	f.localHistory = plan.embedded
	return true
}

func (f *stpRGBReservationEvidence) rememberAcceptedSTPHistory(key [32]byte, required map[string]bool) {
	c, p := f.channel, f.manager
	if c == nil || p == nil {
		return
	}
	anchors := make(map[string]RGB11L1ChainPoint, len(required))
	for id := range required {
		if status := f.statuses[id].value; status != nil {
			anchors[id] = RGB11L1ChainPoint{Height: status.BlockHeight, Hash: status.BlockHash}
		} else {
			return
		}
	}
	state, release := p.lockRGBSTPRuntime(c)
	state.localPlan = &stpRGBLocalHistoryPlan{key: key, generation: f.archiveGeneration, required: required, embedded: f.localHistory, anchors: anchors}
	release()
}

package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/seals"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// A single-carrier expansion adopts authenticated private funding. A fresh
// reopen can recover its exact confirmed server-main carrier from the existing
// closed backup, without projecting it or counting it in the new channel yet.
func (p *Manager) prepareSTPRGBExpansionEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte) (*STPRGBReservationEvidence, error) {
	return p.prepareExpandEvidence(channel, asset, point, request, nil)
}

func (p *Manager) prepareExpandEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, reads *expandReads) (*STPRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB evidence channel")
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, []string{point}, nil, request, nil, nil)
	owner := channel.LocalWallet()
	if facts != nil {
		facts.manager = p
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		return nil, err
	}
	closedFunding, err := p.prepareSTPRGBClosedChannelSource(facts, owner, asset, point)
	if err != nil {
		return nil, err
	}
	if len(closedFunding) != 0 {
		inventories = append(inventories, closedFunding)
	}
	if reads == nil {
		if err := p.querySTPRGBEvidence(facts, inventories, packages); err != nil {
			return nil, err
		}
		return facts, nil
	}
	if reads.rgbProvider == nil {
		provider, err := stpRGB11Evidence(p)
		if err != nil {
			return nil, err
		}
		reads.rgbProvider = rgb11wallet.ScopedBitcoinEvidence(provider)
	}
	p.status.RLock()
	height := p.status.SyncHeightL1
	block := p.status.BlockHashMapL1[height]
	p.status.RUnlock()
	if height == reads.rgbHeight && block == reads.rgbBlock {
		maps.Copy(facts.rawTxs, reads.rawTxs)
		maps.Copy(facts.statuses, reads.statuses)
	}
	if err := queryRGBEvidence(facts, inventories, packages, reads.rgbProvider, true, true); err != nil {
		return nil, err
	}
	// Mempool spends can change between anchors at the same Bitcoin tip.
	// Keep outpoint observations in this reservation only.
	reads.rawTxs = maps.Clone(facts.rawTxs)
	maps.DeleteFunc(reads.rawTxs, func(_ string, fact stpRGBRawFact) bool {
		return fact.err != nil || len(fact.raw) == 0
	})
	reads.statuses = maps.Clone(facts.statuses)
	maps.DeleteFunc(reads.statuses, func(_ string, fact stpRGBStatusFact) bool {
		return fact.err != nil || fact.value == nil || !fact.value.Confirmed
	})
	reads.rgbHeight, reads.rgbBlock = height, block
	return facts, nil
}

// PrepareSTPRGBSplicingEvidence queries only RGB facts before the caller takes
// its original business lock. The short read lock copies query dependencies;
// no business mutation, signing, import, or peer request occurs here.
func (p *Manager) PrepareSTPRGBSplicingEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, prior *STPRGBReservationEvidence) (*STPRGBReservationEvidence, error) {
	return p.prepareSTPRGBSplicingEvidence(channel, asset, inputs, funding, request, prior, false)
}

// PrepareSTPRGBPeerSplicingInEvidence independently checks public registration
// and passes the same authenticated name binding into Bitcoin proof collection.
func (p *Manager) PrepareSTPRGBPeerSplicingInEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte) (*STPRGBReservationEvidence, error) {
	return p.prepareSTPRGBSplicingEvidence(channel, asset, inputs, funding, request, nil, true)
}

func (p *Manager) prepareSTPRGBSplicingEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, prior *STPRGBReservationEvidence,
	requirePublic bool) (*STPRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB evidence channel")
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, inputs, funding, request, prior, nil)
	owner := channel.LocalWallet()
	if facts != nil {
		facts.manager = p
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if requirePublic && asset != nil && asset.Protocol == rgb11wallet.Protocol {
		if asset.Type != indexer.ASSET_TYPE_FT {
			return nil, ErrRGB11PublicIdentityMismatch
		}
		if _, err := p.rgb11WalletAsset(asset); err != nil {
			return nil, err
		}
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		if requirePublic && asset != nil && asset.Protocol == rgb11wallet.Protocol {
			return nil, stpRGBPublicFundingNameError(asset, err)
		}
		return nil, err
	}
	if requirePublic && facts.fundingName != nil {
		facts.peerFundingHash = sha256.Sum256(funding[rgb11wallet.Protocol])
		if err := p.requireRGB11PublicRegistrationForID(asset, facts.fundingName.contractID); err != nil {
			return nil, err
		}
	}
	// Client-owned sources are local projection objects. Copy their exact
	// material before querying; peer inventories are already request-owned.
	if asset != nil && asset.Protocol == rgb11wallet.Protocol && len(inputs) != 0 && len(funding[rgb11wallet.Protocol]) == 0 {
		local, err := facts.useView().localFundingAsset(p, asset)
		if err != nil {
			return nil, err
		}
		manager, scopeErr := p.stpRGB11Scope(owner)
		if scopeErr != nil {
			Log.Debugf("RGB STP evidence rejected: manager=%d phase=scope", p.debugID)
			return nil, scopeErr
		}
		var sources []rgb11wallet.ChannelFunding
		for _, point := range inputs {
			output, loadErr := manager.projectionStore.LoadOutput(point)
			if loadErr != nil {
				manager.traceRGB11Broadcast("stp-funding-load", "", loadErr)
				return nil, loadErr
			}
			source, sourceErr := manager.stpRGB11Funding(output, local)
			if sourceErr != nil {
				return nil, sourceErr
			}
			sources = append(sources, source)
		}
		if len(sources) != 0 {
			raw, encodeErr := rgb11wallet.EncodeChannelInventory(sources)
			if encodeErr != nil {
				return nil, encodeErr
			}
			inventories = append(inventories, raw)
		}
	}
	if err := p.querySTPRGBEvidenceWithReuse(facts, inventories, packages, asset != nil && asset.Protocol == rgb11wallet.Protocol); err != nil {
		return nil, err
	}
	return facts, nil
}

// Each independent incoming request refreshes chain observations. Only exact
// locally constructed bytes from this same runtime reservation may survive;
// stale status/outspend/UTXO observations never do.
func (p *Manager) PrepareSTPRGBSplicingReservationEvidence(resv *SplicingReservation, request []byte) (*STPRGBReservationEvidence, error) {
	if resv == nil || resv.Channel == nil {
		return nil, fmt.Errorf("missing RGB reservation evidence context")
	}
	channel := resv.Channel
	channel.Mutex.RLock()
	var asset *indexer.AssetName
	if resv.AssetName != nil {
		value := resv.AssetName.AssetName
		asset = &value
	}
	var points []string
	for _, input := range resv.SplicingInputs {
		if input != nil {
			points = append(points, input.OutPointStr)
		}
	}
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, points, resv.AssetFunding, request, resv.RGBEvidence, resv.OldChannel)
	if facts != nil {
		facts.manager = p
		facts.reservation = resv
		facts.reservationID = resv.Id
		facts.reservationStatus = resv.Status
		facts.reservationFunding = append([]byte(nil), resv.AssetFunding[rgb11wallet.Protocol]...)
		// Only an RGB splice constructs a new RGB inventory package. A plain
		// splice retains the prior RGB package, captured and queried above;
		// it must not grant that old package provenance for its new plain tx.
		if asset != nil && asset.Protocol == rgb11wallet.Protocol && resv.SplicingTx != nil {
			if err == nil {
				err = facts.captureConstructedProof(resv.SplicingTx, resv.Channel.AssetFunding[rgb11wallet.Protocol], true)
			}
		}
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		return nil, err
	}
	if err := p.querySTPRGBEvidenceWithReuse(facts, inventories, packages, asset != nil && asset.Protocol == rgb11wallet.Protocol); err != nil {
		return nil, err
	}
	return facts, nil
}

// PrepareSTPRGBPaymentReservationEvidence refreshes only the RGB query
// dependencies of one unlock reservation. Mutable chain facts never survive
// a separate request; locally constructed provenance remains phase-local.
func (p *Manager) PrepareSTPRGBPaymentReservationEvidence(resv *PaymentReservation, request []byte) (*STPRGBReservationEvidence, error) {
	if resv == nil || resv.Channel == nil {
		return nil, fmt.Errorf("missing RGB payment evidence context")
	}
	channel := resv.Channel
	channel.Mutex.RLock()
	var asset *indexer.AssetName
	if resv.AssetName != nil {
		value := resv.AssetName.AssetName
		asset = &value
	}
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, nil, nil, request, resv.RGBEvidence, resv.OldChannel)
	if facts != nil {
		facts.manager = p
		facts.paymentReservation = resv
		facts.paymentOldChannel = resv.OldChannel
		facts.reservationID = resv.Id
		facts.reservationStatus = resv.Status
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if err := p.querySTPRGBEvidence(facts, inventories, packages); err != nil {
		return nil, err
	}
	return facts, nil
}

func stpRGBPublicFundingNameError(asset *indexer.AssetName, err error) error {
	switch {
	case errors.Is(err, ErrRGB11PublicIdentityMismatch):
		return err
	case errors.Is(err, dkvs.ErrRecordNotFound):
		return fmt.Errorf("%w: %s", ErrRGB11PublicRegistrationRequired, asset.String())
	default:
		return fmt.Errorf("%w: %v", ErrRGB11PublicDataUnavailable, err)
	}
}

// Resolve and copy the authenticated record outside the channel lock. Local
// signing phases cannot fall back to DKVS if the captured name is absent.
func (p *Manager) captureSTPRGBFundingName(f *STPRGBReservationEvidence, asset *indexer.AssetName) error {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol {
		return nil
	}
	if _, err := dkvs.RGB11NameKey(asset.Ticker); err != nil {
		return ErrRGB11PublicIdentityMismatch
	}
	record, id, err := p.readRGB11Name(asset.Ticker)
	if err != nil {
		return err
	}
	copy := *record
	copy.Value = bytes.Clone(record.Value)
	copy.PubKey = bytes.Clone(record.PubKey)
	copy.Signature = bytes.Clone(record.Signature)
	copy.FeeProof = bytes.Clone(record.FeeProof)
	f.fundingName = &stpRGBFundingName{chain: *asset, contractID: id, record: &copy}
	return nil
}

func captureSTPRGBEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	funding map[string][]byte, request []byte, prior *STPRGBReservationEvidence, old *Channel) (*STPRGBReservationEvidence, [][]byte, [][]byte, error) {
	hasRGB := asset != nil && asset.Protocol == rgb11wallet.Protocol
	hasRGB = hasRGB || len(channel.AssetFunding[rgb11wallet.Protocol]) != 0 || len(funding[rgb11wallet.Protocol]) != 0
	if !hasRGB {
		for _, commit := range []*ChannelCommitment{channel.LocalCommitment, channel.RemoteCommitment} {
			if commit != nil && len(commit.AssetProofs[rgb11wallet.Protocol]) != 0 {
				hasRGB = true
			}
		}
	}
	if !hasRGB {
		return nil, nil, nil, nil
	}
	owner := channel.LocalWallet()
	if owner == nil || channel.LocalCommitment == nil || channel.RemoteCommitment == nil {
		return nil, nil, nil, fmt.Errorf("missing RGB capture owner or commitments")
	}
	f := newSTPRGBReservationEvidence()
	f.channel, f.channelID, f.network = channel, channel.ChannelId, GetChainParam().Name
	f.manager = channel.manager
	f.height, f.entropy = uint64(channel.CommitHeight)+1, channel.AssetEntropy
	f.capturedStatus, f.capturedHeight, f.capturedResvID = channel.Status, channel.CommitHeight, channel.ResvId
	f.capturedInventory = append([]byte(nil), channel.AssetFunding[rgb11wallet.Protocol]...)
	f.capturedLocalProof = append([]byte(nil), channel.LocalCommitment.AssetProofs[rgb11wallet.Protocol]...)
	f.capturedRemoteProof = append([]byte(nil), channel.RemoteCommitment.AssetProofs[rgb11wallet.Protocol]...)
	f.walletID, f.account = owner.GetId(), owner.GetSubAccount()
	f.paymentKey = append([]byte(nil), owner.GetPaymentPubKey().SerializeCompressed()...)
	f.requestHash, f.selectedInputs = sha256.Sum256(request), append([]string(nil), inputs...)
	f.prepared = make(map[string][]byte)
	// Provenance belongs to this exact reservation, never a different channel.
	if prior != nil {
		if prior.channel != channel || prior.channelID != channel.ChannelId || prior.capturedResvID != channel.ResvId && prior.capturedResvID != 0 {
			return nil, nil, nil, fmt.Errorf("RGB evidence belongs to a different reservation")
		}
		for id, raw := range prior.prepared {
			f.prepared[id] = append([]byte(nil), raw...)
		}
	}
	var inventories, packages [][]byte
	for _, raw := range [][]byte{channel.AssetFunding[rgb11wallet.Protocol], funding[rgb11wallet.Protocol]} {
		if len(raw) != 0 {
			inventories = append(inventories, append([]byte(nil), raw...))
		}
	}
	captureCommit := func(commit *ChannelCommitment) error {
		if commit == nil {
			return nil
		}
		if raw := commit.AssetProofs[rgb11wallet.Protocol]; len(raw) != 0 {
			packages = append(packages, append([]byte(nil), raw...))
			if err := f.captureConstructedProof(commit.CommitTx, raw, false); err != nil {
				return err
			}
		}
		if raw := commit.RecoveryProofs[rgb11wallet.Protocol]; len(raw) != 0 {
			packages = append(packages, append([]byte(nil), raw...))
		}
		if child := commit.RGBClientRecovery; child != nil {
			if raw := child.AssetProofs[rgb11wallet.Protocol]; len(raw) != 0 {
				packages = append(packages, append([]byte(nil), raw...))
				if err := f.captureConstructedProof(child.CommitTx, raw, false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, commit := range []*ChannelCommitment{channel.LocalCommitment, channel.RemoteCommitment} {
		if err := captureCommit(commit); err != nil {
			return nil, nil, nil, err
		}
	}
	remote := channel.RemoteCommitment
	if old != nil {
		remote = old.RemoteCommitment
		if err := captureCommit(old.LocalCommitment); err != nil {
			return nil, nil, nil, err
		}
		if err := captureCommit(old.RemoteCommitment); err != nil {
			return nil, nil, nil, err
		}
		if raw := old.AssetFunding[rgb11wallet.Protocol]; len(raw) != 0 {
			inventories = append(inventories, append([]byte(nil), raw...))
		}
	}
	if remote != nil && remote.CommitTx != nil {
		f.oldRemoteTxID = remote.CommitTx.TxID()
		f.oldRemoteProof = append([]byte(nil), remote.AssetProofs[rgb11wallet.Protocol]...)
	}
	return f, inventories, packages, nil
}

// Persisted commitment bytes are previously constructed, signed obligations,
// not arbitrary absent chain transactions. Match their canonical final tx and
// exact channel context before preserving their local Prepared provenance.
func (f *STPRGBReservationEvidence) captureConstructedProof(tx *wire.MsgTx, raw []byte, inventory bool) error {
	if len(raw) == 0 || tx == nil {
		return nil
	}
	if inventory {
		inv, err := rgb11wallet.DecodeChannelInventory(raw)
		if err != nil {
			return err
		}
		raw = inv.LastPackage
		if len(raw) == 0 {
			return nil
		}
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return err
	}
	unsigned := tx.Copy()
	for _, input := range unsigned.TxIn {
		input.Witness = nil
	}
	var encoded bytes.Buffer
	if err := unsigned.Serialize(&encoded); err != nil {
		return err
	}
	if !bytes.Equal(encoded.Bytes(), pkg.Steps[len(pkg.Steps)-1].Tx) {
		return fmt.Errorf("stored RGB obligation changed its canonical parent")
	}
	for _, step := range pkg.Steps {
		if step.Context.ChannelID != f.channelID || step.Context.BitcoinNetwork != f.network || step.Context.Entropy != f.entropy {
			return fmt.Errorf("stored RGB obligation changed its captured channel context")
		}
	}
	// Matching the final transaction does not establish local provenance
	// for its entire history. Each ancestor needs independent capture or
	// positive chain facts, even when its RGB history is valid.
	f.prepared[unsigned.TxID()] = append([]byte(nil), encoded.Bytes()...)
	return nil
}

// A splice phase can reuse transaction bytes observed during discovery.
// Expansion also shares chain observations between discovery and collection.
type stpRGBSpliceReads struct {
	rgb11wallet.BitcoinEvidenceProvider
	genesis string
	raw     map[string][]byte
	facts   *STPRGBReservationEvidence
}

func (r *stpRGBSpliceReads) GetGenesisHash() (string, error) {
	return r.genesis, nil
}

func (r *stpRGBSpliceReads) GetRawTx(txid string) ([]byte, error) {
	if raw, ok := r.raw[txid]; ok {
		return bytes.Clone(raw), nil
	}
	raw, err := r.BitcoinEvidenceProvider.GetRawTx(txid)
	if err == nil && len(raw) != 0 {
		reader := bytes.NewReader(raw)
		tx := wire.NewMsgTx(wire.TxVersion)
		if tx.Deserialize(reader) == nil && reader.Len() == 0 && tx.TxID() == txid {
			r.raw[txid] = bytes.Clone(raw)
		}
	}
	return raw, err
}

func (r *stpRGBSpliceReads) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetTxStatus(id)
	}
	fact, ok := r.facts.statuses[id]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetTxStatus(id)
		r.facts.statuses[id] = fact
	}
	return fact.value, fact.err
}

func (r *stpRGBSpliceReads) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetOutspend(point)
	}
	fact, ok := r.facts.outspends[point]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetOutspend(point)
		r.facts.outspends[point] = fact
	}
	return fact.value, fact.err
}

func (r *stpRGBSpliceReads) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetUTXO(point)
	}
	fact, ok := r.facts.utxos[point]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetUTXO(point)
		r.facts.utxos[point] = fact
	}
	return fact.value, fact.err
}

func (p *Manager) querySTPRGBEvidence(f *STPRGBReservationEvidence, inventories, packages [][]byte) error {
	return p.querySTPRGBEvidenceWithReuse(f, inventories, packages, false)
}

type stpRGBMaterial struct {
	raw       []byte
	validator *rgb11wallet.RGB11ConsensusValidator
}

func stpRGBEvidenceMaterials(inventories, packages [][]byte) ([]stpRGBMaterial, []string, error) {
	var materials []stpRGBMaterial
	var points []string
	seen := make(map[[32]byte]bool)
	addMaterial := func(raw []byte, encodedReveals [][]byte) error {
		digest := sha256.New()
		var length [8]byte
		writeField := func(field []byte) {
			binary.BigEndian.PutUint64(length[:], uint64(len(field)))
			digest.Write(length[:])
			digest.Write(field)
		}
		writeField(raw)
		var reveals []seals.GraphBlindSeal
		for _, encoded := range encodedReveals {
			seal, err := seals.DecodeGraphBlindSeal(encoded)
			if err != nil {
				return err
			}
			reveals = append(reveals, seal)
			writeField(encoded)
		}
		var key [32]byte
		digest.Sum(key[:0])
		if !seen[key] {
			seen[key] = true
			materials = append(materials, stpRGBMaterial{raw, rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)})
		}
		return nil
	}
	addSource := func(source rgb11wallet.ChannelFunding) error {
		points = append(points, source.OutPoint)
		return addMaterial(source.Consignment, source.Reveals)
	}
	for _, raw := range inventories {
		inv, err := rgb11wallet.DecodeChannelInventory(raw)
		if err != nil {
			return nil, nil, err
		}
		for _, source := range inv.Sources {
			if err := addSource(source); err != nil {
				return nil, nil, err
			}
		}
		if len(inv.LastPackage) != 0 {
			packages = append(packages, inv.LastPackage)
		}
	}
	for _, raw := range packages {
		pkg, err := rgb11wallet.DecodeChannelPackage(raw)
		if err != nil {
			return nil, nil, err
		}
		for _, source := range pkg.Funding {
			if err := addSource(source); err != nil {
				return nil, nil, err
			}
		}
		for _, step := range pkg.Steps {
			for _, source := range step.Sources {
				if err := addSource(source); err != nil {
					return nil, nil, err
				}
			}
			if err := addMaterial(step.Consignment, step.Reveals); err != nil {
				return nil, nil, err
			}
		}
	}
	return materials, points, nil
}

type stpRGBEvidenceKeys struct {
	txids, points map[string]bool
}

func stpRGBDiscoverEvidence(materials []stpRGBMaterial, sources []string,
	evidence rgb11wallet.BitcoinEvidenceProvider, afterEach func() error) (stpRGBEvidenceKeys, error) {
	keys := stpRGBEvidenceKeys{txids: make(map[string]bool), points: make(map[string]bool)}
	for _, point := range sources {
		keys.points[point] = true
	}
	for _, m := range materials {
		report, err := m.validator.ValidatePreparedHistoryConsignmentReport(context.Background(), m.raw, evidence)
		if err != nil {
			return keys, err
		}
		if afterEach != nil {
			if err := afterEach(); err != nil {
				return keys, err
			}
		}
		addAllocation := func(allocation rgb11wallet.ValidatedAllocation) {
			keys.points[allocation.OutPoint] = true
			if allocation.WitnessTxID != "" {
				keys.txids[allocation.WitnessTxID] = true
			}
		}
		for _, allocation := range report.HistoricalAllocations {
			addAllocation(allocation.Allocation)
		}
		for _, allocation := range report.Allocations {
			addAllocation(allocation)
		}
		for _, edge := range report.Consumers {
			if edge.WitnessTxID != "" {
				keys.txids[edge.WitnessTxID] = true
			}
		}
		for _, id := range report.WitnessTxIDs {
			keys.txids[id] = true
		}
	}
	for point := range keys.points {
		parsed, err := wire.NewOutPointFromString(point)
		if err != nil {
			return keys, err
		}
		keys.txids[parsed.Hash.String()] = true
	}
	return keys, nil
}

func (p *Manager) querySTPRGBEvidenceWithReuse(f *STPRGBReservationEvidence, inventories, packages [][]byte, rgbSplice bool) error {
	evidence, err := stpRGB11Evidence(p)
	if err != nil {
		return err
	}
	return queryRGBEvidence(f, inventories, packages, rgb11wallet.ScopedBitcoinEvidence(evidence), rgbSplice, false)
}

func queryRGBEvidence(f *STPRGBReservationEvidence, inventories, packages [][]byte,
	evidence rgb11wallet.BitcoinEvidenceProvider, rgbSplice, expanding bool) error {
	var genesisHash string
	var err error
	if rgbSplice {
		// The configured Bitcoin network is authoritative for RGB splice proofs.
		genesisHash = GetChainParam().GenesisHash.String()
		if provider, ok := evidence.(*indexerBitcoinEvidenceProvider); ok {
			if batch, supported := provider.bitcoinBatchRPC(); supported {
				materials, sources, err := stpRGBEvidenceMaterials(inventories, packages)
				if err != nil {
					return err
				}
				used, err := querySTPRGBEvidenceBatch(f, materials, sources, batch, genesisHash)
				if used || err != nil {
					return err
				}
			}
		}
	}

	if !rgbSplice {
		genesisHash, err = evidence.GetGenesisHash()
		if err != nil {
			return err
		}
	}
	f.genesisHash = genesisHash
	if rgbSplice {
		raw := make(map[string][]byte, len(f.rawTxs))
		for id, fact := range f.rawTxs {
			if fact.err == nil && len(fact.raw) != 0 {
				raw[id] = fact.raw
			}
		}
		scoped := &stpRGBSpliceReads{BitcoinEvidenceProvider: evidence, genesis: genesisHash, raw: raw}
		if expanding {
			scoped.facts = f
		}
		evidence = scoped
	}
	materials, sources, err := stpRGBEvidenceMaterials(inventories, packages)
	if err != nil {
		return err
	}
	keys, err := stpRGBDiscoverEvidence(materials, sources, evidence, nil)
	if err != nil {
		return err
	}
	for point := range keys.points {
		if _, ok := f.outspends[point]; !ok {
			value, queryErr := evidence.GetOutspend(point)
			if value != nil {
				copy := *value
				value = &copy
			}
			f.outspends[point] = stpRGBOutspendFact{value: value, err: queryErr}
		}
		if _, ok := f.utxos[point]; !ok {
			utxo, utxoErr := evidence.GetUTXO(point)
			if utxo != nil {
				copy := *utxo
				copy.PkScript = append([]byte(nil), copy.PkScript...)
				utxo = &copy
			}
			f.utxos[point] = stpRGBUTXOFact{value: utxo, err: utxoErr}
		}
	}
	for id := range keys.txids {
		if _, ok := f.rawTxs[id]; !ok {
			raw, queryErr := evidence.GetRawTx(id)
			f.rawTxs[id] = stpRGBRawFact{raw: bytes.Clone(raw), err: queryErr}
		}
		if _, ok := f.statuses[id]; !ok {
			status, statusErr := evidence.GetTxStatus(id)
			if status != nil {
				copy := *status
				status = &copy
			}
			f.statuses[id] = stpRGBStatusFact{value: status, err: statusErr}
		}
	}
	return verifySTPRGBEvidence(f, materials, sources, false)
}

func verifySTPRGBEvidence(f *STPRGBReservationEvidence, materials []stpRGBMaterial, sources []string, batched bool) error {
	// Core can tolerate an embedded Prepared witness after a resolver error;
	// sticky missing must reject any such network absence before the business
	// phase may sign, except for the exact locally constructed obligations.
	view := f.useView()
	keys, err := stpRGBDiscoverEvidence(materials, sources, view, view.complete)
	if err != nil {
		return err
	}
	if !batched {
		return view.complete()
	}
	for id := range keys.txids {
		if _, ok := f.rawTxs[id]; !ok {
			return fmt.Errorf("%w: transaction %s not covered by collection", errSTPRGBEvidenceMissing, id)
		}
	}
	for point := range keys.points {
		if _, ok := f.utxos[point]; !ok {
			return fmt.Errorf("%w: output %s not covered by collection", errSTPRGBEvidenceMissing, point)
		}
	}
	return view.complete()
}

package wallet

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"sort"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// STPAssetChannelProtocol is the optional evidence boundary for channel assets.
// Ordinary UTXO protocols need no sidecar. Proof verification returns a
// transaction-local output view only, never imports ordinary wallet balances.
// Bitcoin script authorization remains the responsibility of STP's signers.
type STPAssetChannelProtocol interface {
	VerifyChannelProof(*Manager, *Channel, *wire.MsgTx, []byte, STPAssetOperation) ([]*TxOutput, error)
	BuildChannelRecovery(*Manager, STPAssetRecoveryRequest) (*STPAssetRecoveryPlan, error)
}

// STPAssetFundingProtocol carries proof inventory through the existing funding
// messages. ValidateChannelFunding returns the normalized, merged inventory to
// persist; it must reject hidden known co-carried assets and changed carriers.
type STPAssetFundingProtocol interface {
	PrepareChannelFunding(*Manager, *Channel, *AssetName, []*TxOutput) ([]byte, error)
	ValidateChannelFunding(*Manager, *Channel, *AssetName, []*TxOutput, []byte) ([]byte, error)
}

// STPAssetExpansionFunding authenticates an already confirmed channel carrier.
// Expansion has no new Bitcoin transaction on which BindSplice could attach
// evidence, so the protocol must explicitly bind its full allocation here.
type STPAssetExpansionFunding interface {
	BuildExpansionAnchorProof(*Manager, *Channel, *AssetName, *TxOutput) ([]byte, error)
}

// channel metadata is derived from authenticated genesis material. An indexer's
// absence of a client-validated asset must not be filled with guessed metadata.
type STPAssetFundingMetadata interface {
	TickerFromFunding(*Manager, *indexer.AssetName, []byte) (*indexer.TickerInfo, error)
}

func (p *Manager) GetSTPFundingTickerInfo(asset *indexer.AssetName, funding map[string][]byte) (*indexer.TickerInfo, error) {
	return p.getSTPFundingTickerInfo(asset, funding, nil)
}

func (p *Manager) getSTPFundingTickerInfo(asset *indexer.AssetName, funding map[string][]byte,
	view stpAssetEvidenceView) (*indexer.TickerInfo, error) {
	if asset == nil {
		return nil, fmt.Errorf("missing funding asset")
	}
	protocol, err := STPAssetProtocolFor(asset, STPOpSpliceIn)
	if err != nil {
		return nil, err
	}
	protocol = stpProtocolWithAssetView(protocol, view)
	if proofAdapter, ok := protocol.(STPAssetFundingMetadata); ok && len(funding[asset.Protocol]) != 0 {
		info, err := proofAdapter.TickerFromFunding(p, asset, funding[asset.Protocol])
		if err != nil {
			return nil, err
		}
		if info == nil || info.AssetName != *asset {
			return nil, fmt.Errorf("channel funding metadata identity mismatch")
		}
		return info, nil
	}
	if view != nil {
		return view.verifiedFundingTicker(p, asset)
	}
	info := p.getTickerInfo(asset)
	if info == nil {
		return nil, fmt.Errorf("can't get ticker %s info", asset.String())
	}
	return info, nil
}

// STPAssetJournalProtocol verifies a channel lifecycle obligation even when a
// full asset exit leaves the next commitment with Bitcoin-only outputs.
type STPAssetJournalProtocol interface {
	VerifyChannelJournalContext(*Manager, *Channel) error
}

// STPAssetSettlementProtocol imports only outputs independently established by
// the protocol's ordinary current-chain validator. Candidate package validation
// itself is never a wallet ownership receipt.
type STPAssetSettlementProtocol interface {
	ImportChannelSettlement(*Manager, *wire.MsgTx, []byte) error
}

// Prepared funding can leave ordinary wallet change in a confirmed ancestor
// even when the peer publishes the commitment before finishing its RPC reply.
type STPAssetPreparedFundingSettlement interface {
	ImportPreparedChannelFunding(*Manager, STPPreparedFundingSettlement) error
}

// The coordinator has validated the prepared record and its channel
// identity. Each adapter interprets only its own funding obligations.
type STPPreparedFundingSettlement struct {
	Channel   *Channel
	Candidate *ChannelInDB
	Parents   []*wire.MsgTx
}

type STPAssetRecoveryRequest struct {
	Channel          *Channel
	Commitment       *ChannelCommitment
	Operation        STPAssetOperation
	Branch           string
	OutputIndexes    []int
	RecipientScript  []byte
	CommitmentScript []byte
	ScriptType       int
	CSVDelay         uint32
	Height           uint32
	// Ordinary Core delayed sweeps require an independent Bootstrap signature.
	// Client and Bootstrap-owned delayed outputs use the single-signature path.
	CoSignedSweep bool
	FeeRate       int64
	Inputs        []*TxOutput
	FeeInputs     []*TxOutput
	PrevTxs       []*wire.MsgTx
}

type STPAssetRecoveryPlan struct {
	Tx          *wire.MsgTx
	PrevFetcher txscript.PrevOutputFetcher
	Fee         int64
	AssetProofs map[string][]byte
	// NoProtocolAssets is returned only after validating that none of the
	// selected inputs carries this protocol's state. STP may then use its
	// ordinary Bitcoin recovery constructor for those inputs.
	NoProtocolAssets bool
}

func (p *Manager) buildSTPChannelRecovery(req STPAssetRecoveryRequest) (*STPAssetRecoveryPlan, error) {
	return p.buildSTPRecoveryWithAssetView(req, nil)
}

func (p *Manager) buildSTPRecoveryWithAssetView(req STPAssetRecoveryRequest, view stpAssetEvidenceView) (*STPAssetRecoveryPlan, error) {
	if req.Commitment == nil {
		return nil, fmt.Errorf("missing recovery commitment")
	}
	var result *STPAssetRecoveryPlan
	for _, registered := range stpAssetProtocols.ordered {
		protocol := stpProtocolWithAssetView(registered, view)
		builder, proofAdapter := protocol.(STPAssetChannelProtocol)
		if !proofAdapter {
			continue
		}
		proof := req.Commitment.AssetProofs[protocol.Protocol()]
		if len(proof) == 0 {
			for _, balances := range []map[AssetName]*Decimal{req.Commitment.LocalBalance, req.Commitment.RemoteBalance} {
				for asset, amount := range balances {
					if asset.Protocol == protocol.Protocol() && amount.Sign() != 0 {
						return nil, fmt.Errorf("channel recovery proof is missing")
					}
				}
			}
			continue
		}
		plan, err := builder.BuildChannelRecovery(p, req)
		if err != nil {
			return nil, err
		}
		if plan == nil {
			return nil, fmt.Errorf("missing channel recovery plan")
		}
		if plan.NoProtocolAssets {
			continue
		}
		if result != nil {
			return nil, fmt.Errorf("multiple channel recovery plans require a combined transaction")
		}
		if plan.Tx == nil || plan.PrevFetcher == nil || len(plan.AssetProofs[protocol.Protocol()]) == 0 {
			return nil, fmt.Errorf("incomplete channel recovery plan")
		}
		result = plan
	}
	if err := completeSTPAssetView(view); err != nil {
		return nil, err
	}
	if result != nil {
		req.Commitment.RecoveryProofs = cloneSTPAssetProofs(result.AssetProofs)
	}
	return result, nil
}

// A reservation's legacy DataInDB does not contain its complete transient
// RevocationInfo. channel assets therefore retain the complete signed candidate
// and private funding context in one independent durable value before a
// signature leaves this node or an older commitment secret is disclosed.
type stpCommitmentRecord struct {
	Version           uint32
	ChannelID         string
	Height            uint64
	Role              string
	AssetFunding      map[string][]byte
	AssetEntropy      [32]byte
	Commitment        *ChannelCommitment
	Channel           *ChannelInDB
	RevokedPrevious   bool
	RGBRecovery       bool
	RGBRecoveryHash   [32]byte
	rgbRecoveryRaw    []byte
	rgbRecoveryKey    []byte
	rgbRecoveryLeaves rgbSTPProofLeaves
}

func stpCommitmentKey(channel *Channel, role string) []byte {
	return []byte(fmt.Sprintf("%sstp-commitment-%s-%d-%d-%s", GetDBKeyPrefix(), channel.ChannelId, channel.FundingTime, channel.CommitHeight+1, role))
}

func needsProofJournal(channel *Channel, commitment *ChannelCommitment) bool {
	return (channel != nil && (len(channel.AssetFunding) != 0 || hasRGBOwnerMaterial(channel))) ||
		(commitment != nil && len(commitment.AssetProofs) != 0)
}

func (p *Manager) verifySTPJournalContext(channel *Channel, commitment *ChannelCommitment) error {
	return p.verifyJournalContextWithView(channel, commitment, nil)
}

func (p *Manager) verifyJournalContextWithView(channel *Channel, commitment *ChannelCommitment, view stpAssetEvidenceView) error {
	if channel == nil || commitment == nil {
		return fmt.Errorf("missing channel journal context")
	}
	for protocol, inventory := range channel.AssetFunding {
		if len(inventory) == 0 {
			return fmt.Errorf("missing %s channel inventory", protocol)
		}
		if verifier, ok := stpProtocolWithAssetView(stpAssetProtocols.byName[protocol], view).(STPAssetJournalProtocol); ok {
			if err := verifier.VerifyChannelJournalContext(p, channel); err != nil {
				return err
			}
		} else if len(commitment.AssetProofs[protocol]) == 0 {
			return fmt.Errorf("missing %s channel lifecycle verifier", protocol)
		}
	}
	return completeSTPAssetView(view)
}

func (p *Manager) persistSTPCommitment(channel *Channel, commitment *ChannelCommitment, role string) error {
	return p.persistCommitmentWithView(channel, commitment, role, nil)
}

func (p *Manager) persistCommitmentWithView(channel *Channel, commitment *ChannelCommitment, role string, view stpAssetEvidenceView, info ...*RevocationInfo) error {
	var record stpCommitmentRecord
	opt := stpCommitWriteOption{record: &record}
	if len(info) != 0 && info[0] != nil && info[0].RGBRecoveryJournal {
		opt.rgbOwned = true
		if old := info[0].OldChannel; old != nil {
			opt.oldRGB = &old.ChannelInDB
		}
	}
	key, value, err := p.prepareCommitWrite(channel, commitment, role, view, nil, opt)
	if err != nil || len(key) == 0 {
		return err
	}
	if err := completeSTPAssetView(view); err != nil {
		return err
	}
	if err := p.archiveSTPAdmission(view); err != nil {
		return err
	}
	if !record.RGBRecovery {
		return putSTPChannelOwnedRecord(p.db, p.utxoLockerL1, key, value, collectSTPChannelInputClaims(&channel.ChannelInDB))
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Put(key, value); err != nil {
		return err
	}
	if err := stageRGBSTPRecovery(p.db, batch, &record); err != nil {
		return err
	}
	return p.flushChannelInputClaims(batch, string(key), &channel.ChannelInDB)
}

// Prepare a journal value without publishing it. Callers updating more than
// one recovery snapshot can preserve the same validation and revocation rules
// while committing all of their values in a single database transaction.
func (p *Manager) prepareSTPCommitmentWrite(channel *Channel, commitment *ChannelCommitment, role string) ([]byte, []byte, error) {
	return p.prepareCommitWriteWithView(channel, commitment, role, nil)
}

func (p *Manager) prepareCommitWriteWithView(channel *Channel, commitment *ChannelCommitment, role string, view stpAssetEvidenceView) ([]byte, []byte, error) {
	return p.prepareCommitWrite(channel, commitment, role, view, nil)
}

type stpCommitWriteOption struct {
	record   *stpCommitmentRecord
	rgbOwned bool
	oldRGB   *ChannelInDB
}

// verified, if present, was read and verified for this exact local candidate
// by the caller in the same operation. Preserve its revocation marker.
func (p *Manager) prepareCommitWrite(channel *Channel, commitment *ChannelCommitment, role string,
	view stpAssetEvidenceView, verified *stpCommitmentRecord, options ...stpCommitWriteOption) ([]byte, []byte, error) {
	if err := completeSTPAssetView(view); err != nil {
		return nil, nil, err
	}
	if role != "local" && !needsProofJournal(channel, commitment) {
		return nil, nil, nil
	}
	if p.db == nil || channel == nil || channel.CommitHeight < 0 || commitment == nil || commitment.CommitTx == nil ||
		commitment.DeAnchorTx == nil || (role != "local" && role != "remote") {
		return nil, nil, fmt.Errorf("channel commitment has no complete durable signing context")
	}
	frame, err := p.rgbFundingFrame(channel, view)
	if err != nil {
		return nil, nil, err
	}
	if len(options) != 0 && options[0].oldRGB != nil {
		frame, err = rgbBorrowOldBranch(frame, options[0].oldRGB, role)
		if err != nil {
			return nil, nil, err
		}
	}
	context := channel
	if frame != &channel.ChannelInDB {
		context = &Channel{ChannelInDB: *frame, manager: p, localWallet: channel.LocalWallet(), PeerRPC: channel.PeerRPC}
	}
	if err := p.verifyJournalContextWithView(context, commitment, view); err != nil {
		return nil, nil, err
	}
	record := stpCommitmentRecord{Version: 1, ChannelID: channel.ChannelId,
		Height: uint64(channel.CommitHeight) + 1, Role: role, AssetFunding: cloneSTPAssetProofs(frame.AssetFunding),
		AssetEntropy: channel.AssetEntropy, Commitment: commitment, Channel: frame}
	if verified != nil {
		record.RevokedPrevious = verified.RevokedPrevious
		record.RGBRecovery = verified.RGBRecovery
	} else {
		previous, err := p.db.Read(stpCommitmentKey(channel, role))
		if err == nil {
			var stored stpCommitmentRecord
			if err := decodeSTPJournal(p.db, previous, &stored); err != nil {
				return nil, nil, err
			}
			record.RGBRecovery = stored.RGBRecovery && stored.Commitment != nil && stored.Commitment.CommitTx != nil &&
				stored.Commitment.CommitTx.TxID() == commitment.CommitTx.TxID()
			if stored.RevokedPrevious {
				if role != "local" {
					return nil, nil, fmt.Errorf("invalid channel revocation journal role")
				}
				if err := verifyCommitmentRecord(channel, commitment, &stored); err != nil {
					return nil, nil, fmt.Errorf("cannot replace a channel commitment after revocation: %w", err)
				}
				record.RevokedPrevious = true
			}
		} else if !errors.Is(err, indexer.ErrKeyNotFound) {
			return nil, nil, err
		}
	}
	if err := completeSTPAssetView(view); err != nil {
		return nil, nil, err
	}
	if len(options) != 0 && options[0].rgbOwned && len(record.AssetFunding[rgb11wallet.Protocol]) != 0 && channel.IsPrivateChannel() {
		record.RGBRecovery = true
	}
	if record.RGBRecovery {
		if len(options) == 0 || options[0].record == nil {
			return nil, nil, fmt.Errorf("RGB commitment requires atomic proof storage")
		}
		if err := freezeRGBSTPRecovery(&record); err != nil {
			return nil, nil, err
		}
	}
	raw, err := encodeSTPJournal(&record)
	if len(options) != 0 && options[0].record != nil {
		*options[0].record = record
	}
	if err != nil {
		return nil, nil, err
	}
	return stpCommitmentKey(channel, role), raw, nil
}

func (p *Manager) verifyStoredCommitment(channel *Channel, commitment *ChannelCommitment) error {
	_, err := p.readVerifiedCommitment(channel, commitment)
	return err
}

func (p *Manager) readVerifiedCommitment(channel *Channel, commitment *ChannelCommitment) (*stpCommitmentRecord, error) {
	if p.db == nil || channel == nil || commitment == nil || commitment.CommitTx == nil || commitment.DeAnchorTx == nil {
		return nil, fmt.Errorf("channel commitment must be durable before revocation")
	}
	raw, err := p.db.Read(stpCommitmentKey(channel, "local"))
	if err != nil {
		return nil, fmt.Errorf("channel commitment journal is unavailable: %w", err)
	}
	var record stpCommitmentRecord
	if err := decodeSTPJournal(p.db, raw, &record); err != nil {
		return nil, err
	}
	if err := verifyCommitmentRecord(channel, commitment, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func verifyCommitmentRecord(channel *Channel, commitment *ChannelCommitment, record *stpCommitmentRecord) error {
	if err := verifyCommitmentMeta(channel, commitment, record); err != nil {
		return err
	}
	// Comparing only the main transaction would permit a changed or missing
	// signed sweep, next transaction, or proof chain after revocation.
	if !equalSTPCommitmentPackage(record.Commitment, commitment) {
		return fmt.Errorf("channel commitment recovery package is not durable")
	}
	return nil
}

// verifyCommitmentMeta checks what equalSTPCommitmentPackage does not:
// the journal's identity/funding snapshot and the main deanchor bytes.
func verifyCommitmentMeta(channel *Channel, commitment *ChannelCommitment, record *stpCommitmentRecord) error {
	if channel == nil || commitment == nil || commitment.CommitTx == nil || commitment.DeAnchorTx == nil {
		return fmt.Errorf("channel commitment must be durable before revocation")
	}
	if record.Version != 1 || record.ChannelID != channel.ChannelId || record.Height != uint64(channel.CommitHeight)+1 ||
		record.Role != "local" || record.AssetEntropy != channel.AssetEntropy ||
		!sameRuntimeSTPFunding(channel, record.AssetFunding) || record.Commitment == nil ||
		record.Channel == nil || !equalSTPBitcoinChain(record.Channel.FundingParents, channel.FundingParents) ||
		!reflect.DeepEqual(record.Channel.FundingPrevouts, channel.FundingPrevouts) ||
		record.Commitment.CommitTx == nil || record.Commitment.DeAnchorTx == nil {
		return fmt.Errorf("channel commitment journal differs from the verified candidate")
	}
	storedDeanchor, err := EncodeMsgTx_SatsNet(record.Commitment.DeAnchorTx)
	if err != nil {
		return err
	}
	currentDeanchor, err := EncodeMsgTx_SatsNet(commitment.DeAnchorTx)
	if err != nil || storedDeanchor != currentDeanchor {
		return fmt.Errorf("channel commitment deanchor signatures are not durable")
	}
	return nil
}

// The wire representation is chosen by the asset verifier. Full locally
// constructed proofs remain in the commitment and its durable journal.
func commitmentWireProofs(proofs map[string][]byte) map[string][]byte {
	result := cloneSTPAssetProofs(proofs)
	for protocol, proof := range result {
		codec, ok := stpAssetProtocols.byName[protocol].(interface{ commitmentWireProof([]byte) []byte })
		if ok {
			result[protocol] = codec.commitmentWireProof(proof)
		}
	}
	return result
}

// Ordinary private payments use the same funding already held by both
// sides. All other protocol evidence and shared/splicing fields are unchanged.
func paymentWireProofs(info *RevocationInfo, proofs map[string][]byte) map[string][]byte {
	if info != nil && info.RGBRecoveryJournal && info.Channel != nil && info.Channel.IsPrivateChannel() {
		// Skip the RGB entry before encoding so we neither copy nor hash
		// the full local package just to discard its wire representation.
		proofs = hideRGBProof(proofs)
	}
	return commitmentWireProofs(proofs)
}

func (p *Manager) markSTPRevocationReady(channel *Channel) error {
	record, err := p.readVerifiedCommitment(channel, channel.LocalCommitment)
	if err != nil {
		return err
	}
	record.RevokedPrevious = true
	raw, err := encodeSTPJournal(record)
	if err != nil {
		return err
	}
	return putSTPChannelOwnedRecord(p.db, p.utxoLockerL1, stpCommitmentKey(channel, "local"), raw, collectSTPChannelInputClaims(record.Channel))
}

// LoadSTPRevocationRecovery returns a fully authorized newer local candidate
// when this process may already have disclosed the previous commitment secret
// but the main channel record still has the old height. The caller must not
// resume signing with the old channel or mark this recovered snapshot READY;
// its pending reservation must reconcile, or this candidate can be force-closed.
// A normal fully persisted channel has no pending record at height + 1.
func (p *Manager) loadSTPRevocationRecovery(stored *ChannelInDB) (*ChannelInDB, error) {
	if stored == nil || p.db == nil || stored.CommitHeight < 0 {
		return nil, fmt.Errorf("missing channel revocation recovery context")
	}
	if preparedRecoveryTerminal(stored.Status) {
		return nil, nil
	}
	channel := &Channel{ChannelInDB: *stored}
	raw, err := p.db.Read(stpCommitmentKey(channel, "local"))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record stpCommitmentRecord
	if err := decodeSTPJournal(p.db, raw, &record); err != nil {
		return nil, err
	}
	if record.Version != 1 || record.ChannelID != stored.ChannelId || record.Height != uint64(stored.CommitHeight)+1 || record.Role != "local" {
		return nil, fmt.Errorf("channel revocation recovery journal has inconsistent context")
	}
	if !record.RevokedPrevious {
		return nil, nil
	}
	if record.Channel == nil || record.Channel.ChannelId != stored.ChannelId || record.Channel.FundingTime != stored.FundingTime || record.Channel.CommitHeight != stored.CommitHeight ||
		record.Commitment == nil || record.Commitment.CommitTx == nil || record.Commitment.DeAnchorTx == nil ||
		record.Channel.AssetEntropy != record.AssetEntropy ||
		!equalSTPAssetProofs(record.Channel.AssetFunding, record.AssetFunding) {
		return nil, fmt.Errorf("channel revocation recovery journal is incomplete")
	}
	candidate := &Channel{ChannelInDB: *record.Channel}
	candidate.LocalCommitment = record.Commitment
	if err := verifySTPParents(candidate); err != nil {
		return nil, err
	}
	if stored.AssetEntropy != ([32]byte{}) && stored.AssetEntropy != candidate.AssetEntropy {
		return nil, fmt.Errorf("channel recovery changed the channel entropy")
	}
	if err := p.verifySTPJournalContext(candidate, candidate.LocalCommitment); err != nil {
		return nil, err
	}
	if err := p.verifyStoredCommitment(candidate, candidate.LocalCommitment); err != nil {
		return nil, err
	}
	if err := p.verifySTPChannelProofs(candidate, candidate.LocalCommitment.CommitTx, candidate.LocalCommitment.AssetProofs, STPOpForceClose); err != nil {
		return nil, err
	}
	if err := verifyRecoveryAuth(candidate); err != nil {
		return nil, fmt.Errorf("channel recovery candidate Bitcoin authorization: %w", err)
	}
	candidate.CommitHeight++
	candidate.Status = CS_COMMIT_RECOVERY
	return &candidate.ChannelInDB, nil
}

// Normal channel storage keeps the local witness and peer signatures separate.
// Verify their complete authorization on a copy, after checking the immutable
// journal. Neither the persisted package nor the returned exportable instance
// is changed, and recovery never needs a wallet key or a newly made signature.
func verifyRecoveryAuth(channel *Channel) error {
	commitment := channel.LocalCommitment
	if commitment == nil || commitment.CommitTx == nil || channel.ChanPoint == nil {
		return fmt.Errorf("missing channel recovery signing context")
	}
	fetcher := channel.GetCommitmentPrefetchor()
	for _, previous := range commitment.PrevTxs {
		if previous == nil {
			return fmt.Errorf("missing channel commitment predecessor")
		}
		for _, input := range previous.TxIn {
			if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
				return fmt.Errorf("channel commitment predecessor is missing a verified prevout")
			}
		}
		if err := VerifySignedTx(previous, fetcher); err != nil {
			return fmt.Errorf("channel commitment predecessor authorization: %w", err)
		}
		AddTxOutputsToPrevFetcher(fetcher, previous)
	}
	for _, input := range commitment.CommitTx.TxIn {
		if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
			return fmt.Errorf("channel recovery is missing a verified prevout")
		}
	}
	tx := commitment.CommitTx.Copy()
	if len(commitment.CommitSig) != 0 {
		if len(commitment.CommitSig) != len(tx.TxIn) || channel.GetLocalPubKey() == nil || channel.GetRemotePubKey() == nil {
			return fmt.Errorf("channel recovery has incomplete persisted peer signatures")
		}
		local, peer := channel.GetLocalPubKey().SerializeCompressed(), channel.GetRemotePubKey().SerializeCompressed()
		_, script, err := GetP2WSHscript(local, peer)
		if err != nil {
			return err
		}
		for _, input := range tx.TxIn {
			previous := fetcher.FetchPrevOutput(input.PreviousOutPoint)
			if previous == nil {
				return fmt.Errorf("channel recovery is missing prevout %s", input.PreviousOutPoint)
			}
			if bytes.Equal(previous.PkScript, script) && len(input.Witness) != 0 && len(input.Witness) != 4 {
				return fmt.Errorf("channel recovery has a malformed local witness")
			}
		}
		if err := FinalTxWithPeerSig(channel.RedeemScript, local, peer, tx, fetcher, commitment.CommitSig); err != nil {
			return err
		}
	}
	return VerifySignedTx(tx, fetcher)
}

func cloneSTPAssetProofs(proofs map[string][]byte) map[string][]byte {
	if len(proofs) == 0 {
		return nil
	}
	copy := make(map[string][]byte, len(proofs))
	for protocol, proof := range proofs {
		copy[protocol] = append([]byte(nil), proof...)
	}
	return copy
}

func stpOutputIndex(tx *wire.MsgTx, output *wire.TxOut) (int, error) {
	for i, candidate := range tx.TxOut {
		if candidate == output {
			return i, nil
		}
	}
	return 0, fmt.Errorf("protocol removed an STP-owned output")
}

func equalSTPAssetProofs(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for protocol, proof := range a {
		if !bytes.Equal(proof, b[protocol]) {
			return false
		}
	}
	return true
}

func equalSTPBitcoinTx(a, b *wire.MsgTx) bool {
	if a == nil || b == nil {
		return a == b
	}
	var x, y bytes.Buffer
	if a.Serialize(&x) != nil || b.Serialize(&y) != nil {
		return false
	}
	return bytes.Equal(x.Bytes(), y.Bytes())
}

func equalSTPBitcoinChain(a, b []*wire.MsgTx) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equalSTPBitcoinTx(a[i], b[i]) {
			return false
		}
	}
	return true
}

func cloneSTPBitcoinChain(txs []*wire.MsgTx) []*wire.MsgTx {
	if len(txs) == 0 {
		return nil
	}
	result := make([]*wire.MsgTx, len(txs))
	for i, tx := range txs {
		if tx != nil {
			result[i] = tx.Copy()
		}
	}
	return result
}

func cloneSTPPrevouts(outputs map[string]*wire.TxOut) map[string]*wire.TxOut {
	if len(outputs) == 0 {
		return nil
	}
	result := make(map[string]*wire.TxOut, len(outputs))
	for key, output := range outputs {
		if output != nil {
			result[key] = wire.NewTxOut(output.Value, append([]byte(nil), output.PkScript...))
		}
	}
	return result
}

func retainSTPParent(channel *Channel, tx *wire.MsgTx, fetcher txscript.PrevOutputFetcher, required bool) error {
	if !required && !indexedChannel(channel) && len(channel.AssetFunding) == 0 && !hasRGBOwnerMaterial(channel) {
		return nil
	}
	if channel.FundingPrevouts == nil {
		channel.FundingPrevouts = make(map[string]*wire.TxOut)
	}
	for _, input := range tx.TxIn {
		output := fetcher.FetchPrevOutput(input.PreviousOutPoint)
		if output == nil {
			return fmt.Errorf("missing channel funding parent input %s", input.PreviousOutPoint)
		}
		channel.FundingPrevouts[input.PreviousOutPoint.String()] = wire.NewTxOut(output.Value, append([]byte(nil), output.PkScript...))
	}
	for _, parent := range channel.FundingParents {
		if parent.TxHash() == tx.TxHash() {
			return nil
		}
	}
	channel.FundingParents = append(channel.FundingParents, tx.Copy())
	return nil
}

func acceptSTPSignedParents(channel *Channel, signed []*wire.MsgTx) error {
	if channel == nil {
		return fmt.Errorf("missing channel for channel parents")
	}
	if len(channel.FundingParents) == 0 {
		return nil
	}
	for _, tx := range signed {
		// Legacy expansion includes a nil placeholder when no additional
		// inscription transaction is needed. Required channel parents are
		// checked independently below, including every input signature.
		if tx == nil {
			continue
		}
		for i, candidate := range channel.FundingParents {
			if candidate.TxHash() == tx.TxHash() {
				channel.FundingParents[i] = tx.Copy()
			}
		}
	}
	return verifySTPParents(channel)
}

func verifySTPParents(channel *Channel) error {
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	for _, tx := range channel.FundingParents {
		for _, input := range tx.TxIn {
			out := channel.FundingPrevouts[input.PreviousOutPoint.String()]
			if out == nil {
				return fmt.Errorf("channel parent missing previous output %s", input.PreviousOutPoint)
			}
			fetcher.AddPrevOut(input.PreviousOutPoint, out)
		}
		if err := VerifySignedTx(tx, fetcher); err != nil {
			return fmt.Errorf("channel funding parent signatures: %w", err)
		}
		for i := range tx.TxOut {
			output := indexer.GenerateTxOutput(tx, i)
			fetcher.AddPrevOut(*output.OutPoint(), output.TxOut())
		}
	}
	return nil
}

func equalSTPCommitmentPackage(a, b *ChannelCommitment) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !equalAuxiliaryRecovery(a.AuxiliaryRecovery, b.AuxiliaryRecovery) ||
		!equalSTPBitcoinTx(a.CommitTx, b.CommitTx) ||
		!equalSTPBitcoinChain(a.PrevTxs, b.PrevTxs) ||
		!equalSTPBitcoinChain(a.NextTxs, b.NextTxs) ||
		!equalSTPAssetProofs(a.AssetProofs, b.AssetProofs) ||
		!equalSTPAssetProofs(a.RecoveryProofs, b.RecoveryProofs) ||
		!reflect.DeepEqual(a.RecoveryFeeIndexes, b.RecoveryFeeIndexes) ||
		!reflect.DeepEqual(a.CommitSig, b.CommitSig) ||
		!reflect.DeepEqual(a.DeAnchorSig, b.DeAnchorSig) || len(a.Others) != len(b.Others) {
		return false
	}
	for i, x := range a.Others {
		y := b.Others[i]
		if x == nil || y == nil {
			if x != y {
				return false
			}
			continue
		}
		if !equalSTPBitcoinTx(x.CommitTx, y.CommitTx) ||
			!equalSTPBitcoinChain(x.PrevTxs, y.PrevTxs) ||
			!equalSTPBitcoinChain(x.NextTxs, y.NextTxs) ||
			!equalSTPAssetProofs(x.AssetProofs, y.AssetProofs) ||
			!equalSTPAssetProofs(x.RecoveryProofs, y.RecoveryProofs) ||
			!reflect.DeepEqual(x.CommitSig, y.CommitSig) ||
			!reflect.DeepEqual(x.DeAnchorSig, y.DeAnchorSig) {
			return false
		}
		if x.DeAnchorTx == nil || y.DeAnchorTx == nil {
			if x.DeAnchorTx != y.DeAnchorTx {
				return false
			}
		} else {
			xs, xe := EncodeMsgTx_SatsNet(x.DeAnchorTx)
			ys, ye := EncodeMsgTx_SatsNet(y.DeAnchorTx)
			if xe != nil || ye != nil || xs != ys {
				return false
			}
		}
	}
	return true
}

// PrepareSTPChannelFunding proves selected channel carriers before any signed
// request is sent. Inputs receive only the asset view established by that proof.
func (p *Manager) PrepareSTPChannelFunding(channel *Channel, asset *AssetName, inputs []*TxOutput) (map[string][]byte, error) {
	return p.prepareSTPChannelFundsWithView(channel, asset, inputs, nil)
}

func (p *Manager) prepareSTPChannelFundsWithView(channel *Channel, asset *AssetName, inputs []*TxOutput, view stpAssetEvidenceView) (map[string][]byte, error) {
	if channel == nil || asset == nil {
		return nil, fmt.Errorf("missing channel funding context")
	}
	if err := ValidateSTPAssetForChannel(channel, &asset.AssetName, STPOpSpliceIn); err != nil {
		return nil, err
	}
	protocol, err := STPAssetProtocolFor(&asset.AssetName, STPOpSpliceIn)
	if err != nil {
		return nil, err
	}
	protocol = stpProtocolWithAssetView(protocol, view)
	funder, proofAdapter := protocol.(STPAssetFundingProtocol)
	if !proofAdapter {
		return nil, nil
	}
	if err := p.requireSTPPersistence(); err != nil {
		return nil, err
	}
	candidate, candidateInputs, err := p.stpFundingValidationContext(channel, inputs, view)
	if err != nil {
		return nil, err
	}
	if candidate.AssetEntropy == ([32]byte{}) {
		if fixed, ok := view.(interface{ fixedFundingEntropy() [32]byte }); ok {
			candidate.AssetEntropy = fixed.fixedFundingEntropy()
		}
		if candidate.AssetEntropy == ([32]byte{}) {
			if _, err := rand.Read(candidate.AssetEntropy[:]); err != nil {
				return nil, err
			}
		}
	}
	if view != nil {
		if err := view.bindConstructedChannel(candidate); err != nil {
			return nil, err
		}
	}
	proof, err := funder.PrepareChannelFunding(p, candidate, asset, candidateInputs)
	if err != nil {
		return nil, err
	}
	if len(proof) == 0 {
		return nil, fmt.Errorf("missing %s funding proof", protocol.Protocol())
	}
	proof, err = funder.ValidateChannelFunding(p, candidate, asset, candidateInputs, proof)
	if err != nil {
		return nil, err
	}
	if len(proof) == 0 {
		return nil, fmt.Errorf("missing validated %s funding proof", protocol.Protocol())
	}
	if err := completeSTPAssetView(view); err != nil {
		return nil, err
	}
	if channel.AssetFunding == nil {
		channel.AssetFunding = make(map[string][]byte)
	}
	channel.AssetFunding[protocol.Protocol()] = append([]byte(nil), proof...)
	channel.AssetEntropy = candidate.AssetEntropy
	applySTPValidatedFundingInputs(inputs, candidateInputs)
	return cloneSTPAssetProofs(channel.AssetFunding), nil
}

// Validation may enrich the selected inputs with proven asset allocations.
// Keep those annotations and the new entropy private until every check succeeds.
// The remainder of the channel is read-only protocol context.
func (p *Manager) stpFundingValidationContext(channel *Channel, inputs []*TxOutput, view stpAssetEvidenceView) (*Channel, []*TxOutput, error) {
	rgb, err := p.runtimeRGBFunding(channel, view)
	if err != nil {
		return nil, nil, err
	}
	candidate := &Channel{
		ChannelInDB: channel.ChannelInDB,
		PeerRPC:     channel.PeerRPC,
		manager:     channel.manager,
		localWallet: channel.localWallet,
	}
	candidate.AssetFunding = cloneSTPAssetProofs(channel.AssetFunding)
	if len(rgb) != 0 && len(candidate.AssetFunding[rgb11wallet.Protocol]) == 0 {
		restoreRGBProof(&candidate.AssetFunding, rgb)
	}
	return candidate, cloneSTPSelectedFundingInputs(inputs), nil
}

func cloneSTPSelectedFundingInputs(inputs []*TxOutput) []*TxOutput {
	cloned := make([]*TxOutput, len(inputs))
	for i, input := range inputs {
		if input != nil {
			cloned[i] = input.Clone()
		}
	}
	return cloned
}

func applySTPValidatedFundingInputs(inputs, validated []*TxOutput) {
	for i, input := range inputs {
		if input != nil && validated[i] != nil {
			input.Assets = validated[i].Assets
			input.SatBindingMap = validated[i].SatBindingMap
		}
	}
}

// AcceptSTPChannelFunding checks the peer's evidence against independently read
// Bitcoin outputs. Peers cannot supply invented indexer balances in this path.
// This entry point owns the channel lock. Call it without holding channel.Mutex.
func (p *Manager) AcceptSTPChannelFunding(channel *Channel, asset *AssetName, inputs []*TxOutput, proofs map[string][]byte, entropy [32]byte) error {
	if channel == nil || asset == nil {
		return fmt.Errorf("missing channel funding context")
	}
	adapter, private := stpAssetProtocols.byName[asset.Protocol].(stpExternalChannelFundingAdapter)
	if !private {
		channel.Mutex.RLock()
		defer channel.Mutex.RUnlock()
		if err := ValidateSTPAssetForChannel(channel, &asset.AssetName, STPOpSpliceIn); err != nil {
			return err
		}
		if len(proofs) != 0 {
			return fmt.Errorf("unexpected channel funding evidence")
		}
		return nil
	}
	candidate, selected, err := p.snapshotExternalChannelFunding(channel, inputs)
	if err != nil {
		return err
	}
	baseEntropy, baseFunding := candidate.AssetEntropy, candidate.AssetFunding
	candidate.AssetFunding = cloneSTPAssetProofs(baseFunding)
	if err := p.acceptSTPChannelFundsWithView(candidate, asset, selected, proofs, entropy, nil); err != nil {
		return err
	}
	channel.Mutex.RLock()
	defer channel.Mutex.RUnlock()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.channelMap[candidate.ChannelId] != channel || channel.ChannelId != candidate.ChannelId ||
		channel.Status != CS_READY || channel.IsBusy() || channel.FundingTime != candidate.FundingTime ||
		channel.CommitHeight != candidate.CommitHeight || channel.UpdateTime != candidate.UpdateTime ||
		channel.ChannelType != candidate.ChannelType || channel.LocalWalletId != candidate.LocalWalletId ||
		channel.LocalChanCfg.WalletId != candidate.LocalChanCfg.WalletId || !bytes.Equal(channel.RedeemScript, candidate.RedeemScript) ||
		channel.AssetEntropy != baseEntropy || !sameRuntimeSTPFunding(channel, baseFunding) {
		return fmt.Errorf("channel changed during external funding admission")
	}
	if err := ValidateSTPAssetForChannel(channel, &asset.AssetName, STPOpSpliceIn); err != nil {
		return err
	}
	// Neither active AssetFunding nor FundingUtxos is published here. The
	// actual expansion adopts this independently validated material later. No
	// network access is allowed after this comparison of the active generation.
	return p.persistAcceptedFunding(channel, asset, selected, adapter, candidate.AssetFunding[asset.Protocol], entropy)
}

func (p *Manager) snapshotExternalChannelFunding(channel *Channel, inputs []*TxOutput) (*Channel, []*TxOutput, error) {
	channel.Mutex.RLock()
	defer channel.Mutex.RUnlock()
	if len(inputs) == 0 || p.GetChannel(channel.ChannelId) != channel || channel.Status != CS_READY || channel.IsBusy() {
		return nil, nil, fmt.Errorf("accepted funding requires an active channel and exact source inputs")
	}
	candidate, err := cloneSTPRecoveryChannel(channel)
	if err != nil {
		return nil, nil, err
	}
	return candidate, cloneSTPSelectedFundingInputs(inputs), nil
}

func (p *Manager) acceptSTPChannelFundsWithView(channel *Channel, asset *AssetName, inputs []*TxOutput, proofs map[string][]byte, entropy [32]byte, view stpAssetEvidenceView) error {
	if channel == nil || asset == nil {
		return fmt.Errorf("missing channel funding context")
	}
	if err := ValidateSTPAssetForChannel(channel, &asset.AssetName, STPOpSpliceIn); err != nil {
		return err
	}
	protocol, err := STPAssetProtocolFor(&asset.AssetName, STPOpSpliceIn)
	if err != nil {
		return err
	}
	protocol = stpProtocolWithAssetView(protocol, view)
	funder, proofAdapter := protocol.(STPAssetFundingProtocol)
	if !proofAdapter {
		if len(proofs) != 0 {
			return fmt.Errorf("unexpected channel funding evidence")
		}
		return nil
	}
	if err := p.requireSTPPersistence(); err != nil {
		return err
	}
	if entropy == ([32]byte{}) || (channel.AssetEntropy != ([32]byte{}) && channel.AssetEntropy != entropy) {
		return fmt.Errorf("invalid channel entropy")
	}
	for name, value := range proofs {
		if name != protocol.Protocol() && !bytes.Equal(channel.AssetFunding[name], value) {
			return fmt.Errorf("unexpected %s funding evidence", name)
		}
	}
	candidate, candidateInputs, err := p.stpFundingValidationContext(channel, inputs, view)
	if err != nil {
		return err
	}
	candidate.AssetEntropy = entropy
	if view != nil {
		if err := view.bindConstructedChannel(candidate); err != nil {
			return err
		}
	}
	proof, err := funder.ValidateChannelFunding(p, candidate, asset, candidateInputs, proofs[protocol.Protocol()])
	if err != nil {
		return err
	}
	if len(proof) == 0 {
		return fmt.Errorf("missing %s funding proof", protocol.Protocol())
	}
	if metadata, ok := protocol.(STPAssetFundingMetadata); ok {
		info, err := metadata.TickerFromFunding(p, &asset.AssetName, proof)
		if err != nil {
			return err
		}
		if info == nil || info.AssetName != asset.AssetName {
			return fmt.Errorf("channel funding metadata identity mismatch")
		}
		if err := completeSTPAssetView(view); err != nil {
			return err
		}
		if err := saveTickerInfo(p.db, info); err != nil {
			return err
		}
		p.mutex.Lock()
		if p.tickerInfoMap == nil {
			p.tickerInfoMap = make(map[string]*indexer.TickerInfo)
		}
		p.tickerInfoMap[info.AssetName.String()] = info
		p.mutex.Unlock()
	}
	if err := completeSTPAssetView(view); err != nil {
		return err
	}
	if channel.AssetFunding == nil {
		channel.AssetFunding = make(map[string][]byte)
	}
	channel.AssetFunding[protocol.Protocol()] = append([]byte(nil), proof...)
	channel.AssetEntropy = entropy
	applySTPValidatedFundingInputs(inputs, candidateInputs)
	return nil
}

func (p *Manager) verifySTPChannelProofs(channel *Channel, tx *wire.MsgTx, proofs map[string][]byte, operation STPAssetOperation) error {
	return p.verifySTPChannelProofsWithView(channel, tx, proofs, operation, nil)
}

func (p *Manager) verifySTPChannelProofsWithView(channel *Channel, tx *wire.MsgTx, proofs map[string][]byte, operation STPAssetOperation, view stpAssetEvidenceView) error {
	if channel == nil || tx == nil {
		return fmt.Errorf("missing channel proof context")
	}
	if err := p.verifyRegisteredCarrierProofs(tx, proofs); err != nil {
		return err
	}
	for _, registered := range stpAssetProtocols.ordered {
		protocol := stpProtocolWithAssetView(registered, view)
		proof := proofs[protocol.Protocol()]
		verifier, proofAdapter := protocol.(STPAssetChannelProtocol)
		if !proofAdapter {
			if len(proof) != 0 {
				return fmt.Errorf("unexpected %s channel proof", protocol.Protocol())
			}
			continue
		}
		if len(proof) != 0 {
			if _, err := verifier.VerifyChannelProof(p, channel, tx, proof, operation); err != nil {
				return err
			}
		} else if channel.HasProtocolAsset(protocol.Protocol()) {
			return fmt.Errorf("missing %s channel transaction proof", protocol.Protocol())
		} else if len(channel.AssetFunding[protocol.Protocol()]) != 0 ||
			protocol.Protocol() == rgb11wallet.Protocol && hasRGBOwnerMaterial(channel) {
			// A fully exited protocol may leave an empty inventory and its
			// final lifecycle proof. Verify that obligation before accepting
			// a Bitcoin-only successor commitment.
			journal, ok := protocol.(STPAssetJournalProtocol)
			if !ok {
				return fmt.Errorf("missing %s channel lifecycle verifier", protocol.Protocol())
			}
			if err := journal.VerifyChannelJournalContext(p, channel); err != nil {
				return err
			}
		}
	}
	for protocol := range proofs {
		if _, ok := stpAssetProtocols.byName[protocol]; !ok {
			return fmt.Errorf("unknown channel proof protocol %s", protocol)
		}
	}
	return completeSTPAssetView(view)
}

// VerifySTPChannelProofs is also used by the serving node before co-signing or
// broadcasting an externally requested channel transaction.
func (p *Manager) VerifySTPChannelProofs(channel *Channel, tx *wire.MsgTx, proofs map[string][]byte, operation STPAssetOperation) error {
	return p.verifySTPChannelProofs(channel, tx, proofs, operation)
}

func (p *Manager) ImportSTPChannelSettlement(tx *wire.MsgTx, proofs map[string][]byte) error {
	return p.importSTPSettlement(tx, proofs, nil)
}

type stpSpliceSettlementHistory interface {
	importSpliceSettlement(*Manager, *SplicingReservation, []byte) error
}

func (p *Manager) importSTPSettlement(tx *wire.MsgTx, proofs map[string][]byte, own *SplicingReservation) error {
	keys := make([]string, 0, len(proofs))
	for name := range proofs {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		importer, ok := stpAssetProtocols.byName[name].(STPAssetSettlementProtocol)
		if !ok {
			return fmt.Errorf("no %s channel settlement verifier", name)
		}
		if observer, ok := importer.(stpSpliceSettlementHistory); ok && own != nil &&
			own.IsInitiator && own.NeedSendSplicingTx && own.AssetName != nil && own.AssetName.Protocol == name {
			if err := observer.importSpliceSettlement(p, own, proofs[name]); err != nil {
				return err
			}
			continue
		}
		if err := importer.ImportChannelSettlement(p, tx, proofs[name]); err != nil {
			return err
		}
	}
	return nil
}

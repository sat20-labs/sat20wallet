package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// ErrRGB11ConflictNeedsReview leaves existing local records/reservations and
// the verified remote backup intact. It is never an instruction to retry a send.
var ErrRGB11ConflictNeedsReview = errors.New("RGB wallet changes need manual review; both records and existing locks were kept; do not resend")

// Compare decrypted payloads of the same account module. Distinct outer
// encodings may wrap the same canonical RGB recovery records.
func sameRGB11RecoveryPayload(left, right []byte) bool {
	if bytes.Equal(left, right) {
		return true
	}
	const tag = len("R11K")
	if len(left) <= tag || len(right) <= tag {
		return false
	}
	if left[tag] == 2 && right[tag] == 1 {
		left, right = right, left
	}
	if left[tag] != 1 || right[tag] != 2 {
		return false
	}
	a, err := rgb11wallet.DecodeRecoveryPackage(left)
	if err != nil {
		return false
	}
	b, err := rgb11wallet.DecodeRecoveryPackage(right)
	return err == nil && a.Version == b.Version && a.WalletID == b.WalletID &&
		a.AccountIndex == b.AccountIndex && a.EngineBuildID == b.EngineBuildID &&
		sameRGB11SnapshotRecords(a.ProjectionRecords, b.ProjectionRecords) &&
		sameRGB11SnapshotRecords(a.EngineRecords, b.EngineRecords)
}

func rgb11ManualConflict(localTx, remoteTx, point string) error {
	validTxID := func(text string) string {
		hash, err := chainhash.NewHashFromStr(text)
		if err != nil || hash.String() != text {
			return ""
		}
		return text
	}
	localTx, remoteTx = validTxID(localTx), validTxID(remoteTx)
	if point == "" {
		return errors.Join(dkvsindexer.ErrWriteConflict, ErrRGB11ConflictNeedsReview)
	}
	parsed, err := wire.NewOutPointFromString(point)
	if err != nil || parsed.String() != point {
		return errors.Join(dkvsindexer.ErrWriteConflict, ErrRGB11ConflictNeedsReview)
	}
	if localTx == "" {
		return fmt.Errorf("%w: input %s", errors.Join(dkvsindexer.ErrWriteConflict, ErrRGB11ConflictNeedsReview), point)
	}
	if remoteTx == "" {
		return fmt.Errorf("%w: input %s; local transaction %s", errors.Join(dkvsindexer.ErrWriteConflict, ErrRGB11ConflictNeedsReview), point, localTx)
	}
	return fmt.Errorf("%w: input %s; local transaction %s; other transaction %s", errors.Join(dkvsindexer.ErrWriteConflict, ErrRGB11ConflictNeedsReview), point, localTx, remoteTx)
}

// Only the exact proof/evidence phase uses this. Do not use it for DB
// publication, account identity, or an already committed recovery result.
func rgb11SettlementUncertainty(ctx context.Context, settlement *rgb11AccountSettlement, err error) error {
	if err == nil || settlement == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errAccountDBWrite) ||
		errors.Is(err, errAccountSnapshotChanged) || errors.Is(err, ErrRGB11OperationScopeChanged) ||
		errors.Is(err, ErrRGB11ConflictNeedsReview) {
		return err
	}
	return rgb11ManualConflict("", "", "")
}

// This hook is for conflicting versions of one RGB backup scope, not a
// generic merger. The existing account importer performs the actual
// proof/chain revalidation and its atomic reservation update.
func (p *rgb11AccountManagedDataProvider) mergeConfirmedWitness(catalog AccountManagedDataCatalog, scope string,
	localRaw, remoteRaw []byte) ([]byte, *rgb11AccountSettlement, error) {
	local, localErr := rgb11wallet.DecodeRecoveryPackage(localRaw)
	remote, remoteErr := rgb11wallet.DecodeRecoveryPackage(remoteRaw)
	if localErr != nil || remoteErr != nil {
		return nil, nil, rgb11ManualConflict("", "", "")
	}
	useRemote, pending, identical := rgb11wallet.SelectIdenticalWitnessRecovery(local, remote)
	if !identical {
		return nil, nil, describeRGB11BackupConflict(local, remote)
	}
	accounts, err := p.accountsByScope()
	if err != nil || len(catalog.Scopes) != 1 || catalog.Scopes[0].ID() != scope {
		return nil, nil, rgb11ManualConflict("", "", "")
	}
	account, found := accounts[scope]
	if !found {
		return nil, nil, rgb11ManualConflict("", "", "")
	}
	manager, err := p.owner.newScopedRGB11Manager(account)
	if err != nil {
		return nil, nil, rgb11ManualConflict("", "", "")
	}
	settlement := manager.observeRGB11BackupSettlement(scope, pending)
	if settlement == nil {
		return nil, nil, rgb11ManualConflict("", "", "")
	}
	if useRemote {
		return bytes.Clone(remoteRaw), settlement, nil
	}
	return bytes.Clone(localRaw), settlement, nil
}

// On disagreement, a claim of settlement from backup is not confirmation.
// Match the exact already-signed witness and its RGB input commitment on one
// fixed, current branch. No signing, broadcasting or temporary lock release.
func (p *rgb11Manager) observeRGB11BackupSettlement(scope string, pending *rgb11wallet.PendingTransfer) *rgb11AccountSettlement {
	if !p.accountManagementOwner().IsServerMode() || p.evidence == nil ||
		validateRGB11PendingTransaction(pending) != nil || p.requireRGB11CurrentL1Branch() != nil {
		return nil
	}
	packetReader := bytes.NewReader(pending.SignedPSBT)
	packet, err := psbt.NewFromRawBytes(packetReader, false)
	if err != nil || packetReader.Len() != 0 || packet.UnsignedTx.TxHash().String() != pending.State.WitnessTxID {
		return nil
	}
	bindings, err := readRGB11SpendBindings(packet)
	if err != nil {
		return nil
	}
	hasRGB := false
	for _, binding := range bindings {
		hasRGB = hasRGB || len(binding.opouts) != 0
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	rawReader := bytes.NewReader(pending.SignedTx)
	if !hasRGB || tx.Deserialize(rawReader) != nil || rawReader.Len() != 0 || !tx.HasWitness() {
		return nil
	}
	epoch := p.accountManagementOwner().l1CarrierReorgEpoch.Load()
	evidence := rgb11wallet.ScopedBitcoinEvidence(p.evidence)
	before, err := evidence.GetTip()
	if err != nil || before == nil {
		return nil
	}
	tip := l1CarrierPoint{Height: before.Height, Hash: before.BlockHash}
	if !tip.valid() {
		return nil
	}
	txid := pending.State.WitnessTxID
	observation, ok := readAccountWitnessEvidence(evidence, txid)
	required := max(1, int64(pending.State.MinConfirmations))
	if !ok || observation.confirmations < required || !bytes.Equal(observation.raw, pending.SignedTx) {
		return nil
	}
	settlement := &rgb11AccountSettlement{
		scope: scope, transferID: pending.State.TransferID, txid: txid, raw: bytes.Clone(pending.SignedTx),
		block: observation.block, tip: tip, epoch: epoch, required: required,
	}
	after, err := evidence.GetTip()
	if err != nil || after == nil || *after != *before {
		return nil
	}
	owner := p.accountManagementOwner()
	owner.l1CarrierFrontierMu.Lock()
	defer owner.l1CarrierFrontierMu.Unlock()
	if !p.accountSettlementAnchoredLocked(settlement) {
		return nil
	}
	return settlement
}

type rgb11AccountSettlementKey struct{}

type rgb11AccountSettlement struct {
	scope, transferID, txid string
	raw                     []byte
	block, tip              l1CarrierPoint
	epoch                   uint64
	required                int64
}

type rgb11AccountWitnessEvidence struct {
	raw           []byte
	block         l1CarrierPoint
	confirmations int64
}

type rgb11AccountWitnessSource interface {
	accountWitnessEvidence(string) (rgb11AccountWitnessEvidence, bool)
}

func readAccountWitnessEvidence(source rgb11wallet.BitcoinEvidenceProvider, txid string) (rgb11AccountWitnessEvidence, bool) {
	reader, ok := source.(rgb11AccountWitnessSource)
	if !ok {
		return rgb11AccountWitnessEvidence{}, false
	}
	return reader.accountWitnessEvidence(txid)
}

func (p *indexerBitcoinEvidenceProvider) accountWitnessEvidence(txid string) (rgb11AccountWitnessEvidence, bool) {
	// The pinned Indexer obtains raw and block status in a single Core
	// GetTx. Never fall back to separate reads during an automatic merge.
	reader, ok := p.client.(interface {
		GetBitcoinTxEvidence([]string) (map[string]*indexerwire.BitcoinTxEvidence, error)
	})
	if !ok {
		return rgb11AccountWitnessEvidence{}, false
	}
	items, err := reader.GetBitcoinTxEvidence([]string{txid})
	item := items[txid]
	if err != nil || item == nil || item.Error != "" || item.TxID != txid || !item.Exists ||
		!item.Confirmed || item.InMempool || item.Confirmations <= 0 {
		return rgb11AccountWitnessEvidence{}, false
	}
	block := l1CarrierPoint{Height: item.BlockHeight, Hash: item.BlockHash}
	raw, err := hex.DecodeString(item.RawTx)
	if err != nil || len(raw) == 0 || block.Height <= 0 || !block.valid() {
		return rgb11AccountWitnessEvidence{}, false
	}
	return rgb11AccountWitnessEvidence{raw: raw, block: block, confirmations: item.Confirmations}, true
}

// Caller supplies the fixed Bitcoin source. The result can only stand on the
// same locally linked inclusion and tip recorded by the original decision.
func (s *rgb11AccountSettlement) check(evidence rgb11wallet.BitcoinEvidenceProvider, tip rgb11wallet.BitcoinTip) bool {
	if s.tip != (l1CarrierPoint{Height: tip.Height, Hash: tip.BlockHash}) {
		return false
	}
	item, ok := readAccountWitnessEvidence(evidence, s.txid)
	return ok && item.block == s.block && item.confirmations >= s.required && bytes.Equal(item.raw, s.raw)
}

// The local monitor verified each persisted successor's PrevBlock and tx
// merkle root. Comparing two live height lookups would not prove the two
// blocks have that same relationship during a same-endpoint ABA switch.
func (p *rgb11Manager) accountSettlementAnchoredLocked(s *rgb11AccountSettlement) bool {
	owner := p.accountManagementOwner()
	if owner.l1CarrierReorgEpoch.Load() != s.epoch || owner.l1CarrierRewinds != 0 ||
		!s.block.valid() || !s.tip.valid() || s.block.Height <= 0 || s.block.Height > s.tip.Height ||
		s.tip.Height-s.block.Height+1 < s.required {
		return false
	}
	if owner.IsServerMode() {
		fork, tip := owner.coreL1BranchState()
		// Only the known current Core anchor, not a history map which
		// does not record this consumer's verified parent-link window.
		return fork == nil && tip == s.tip && s.block == tip
	}
	// Without a locally linked block history, Bitcoin status alone cannot
	// automatically settle a disagreement between two account backups.
	return false
}

// Identify just one real common input. Include no payload, recipient, account,
// proof or key in either the actionable error or the persisted backup notice.
func describeRGB11BackupConflict(local, remote *rgb11wallet.RecoveryPackage) error {
	if local.WalletID != remote.WalletID || local.AccountIndex != remote.AccountIndex {
		return rgb11ManualConflict("", "", "")
	}
	left, leftErr := rgb11wallet.PendingTransfersFromProjectionSnapshot(local.ProjectionRecords)
	right, rightErr := rgb11wallet.PendingTransfersFromProjectionSnapshot(remote.ProjectionRecords)
	if leftErr != nil || rightErr != nil {
		return rgb11ManualConflict("", "", "")
	}
	for _, a := range left {
		if !rgb11TransferKeepsInputsLocked(&a.State) || validateRGB11PendingTransaction(a) != nil {
			continue
		}
		for _, b := range right {
			if a.State.WitnessTxID == b.State.WitnessTxID || validateRGB11PendingTransaction(b) != nil {
				continue
			}
			for _, point := range a.State.InputOutPoints {
				if containsString(b.State.InputOutPoints, point) {
					return rgb11ManualConflict(a.State.WitnessTxID, b.State.WitnessTxID, point)
				}
			}
		}
	}
	return rgb11ManualConflict("", "", "")
}

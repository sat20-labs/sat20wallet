package wallet

import (
	"bytes"
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// Keep the evidence already fetched by the existing peer validation of an
// exact signed deposit. The generic result handler performs only the local
// check after its network acceptance call, before the real dispatch.
type rgb11DepositDispatch struct {
	owner     *Manager
	epoch     uint64
	block     l1CarrierPoint
	identity  string
	digest    [32]byte
	receipt   rgb11DepositHandoff
	anchorID  string
	anchorRaw []byte
}

func (d *rgb11DepositDispatch) observe(scope *rgb11Manager, contractURL, outpoint string,
	receipt []byte, deposit *RGB11ContractDeposit, anchor *swire.MsgTx) error {
	source := rgb11wallet.ScopedBitcoinEvidence(scope.evidence)
	if source == nil {
		return ErrRGB11Inconsistent
	}
	fixed, err := decodeRGB11BroadcastTx(deposit.SignedTx)
	if err != nil {
		return err
	}
	point, err := wire.NewOutPointFromString(outpoint)
	if err != nil || point.Hash != fixed.TxHash() {
		return ErrRGB11Inconsistent
	}
	status, err := source.GetTxStatus(fixed.TxID())
	if err != nil {
		return err
	}
	if status == nil || !status.Confirmed || status.InMempool || status.Confirmations < 1 {
		return errL1BranchRecoveryInProgress
	}
	block := l1CarrierPoint{Height: status.BlockHeight, Hash: status.BlockHash}
	if !block.valid() || block.Height <= 0 {
		return errL1BranchRecoveryInProgress
	}
	witness, err := validateRGB11DepositWitness(source, fixed, status, true)
	if err != nil {
		return err
	}
	var raw bytes.Buffer
	if err := anchor.Serialize(&raw); err != nil {
		return err
	}
	d.block = block
	d.identity = rgb11DepositHandoffIdentity(scope.rgb11ScopeKey(), contractURL, outpoint, receipt)
	d.digest = sha256.Sum256(witness)
	d.receipt = rgb11DepositHandoff{receiptKey: rgb11DepositKey("receive", outpoint),
		outpoint: outpoint, receipt: bytes.Clone(receipt)}
	d.anchorID, d.anchorRaw = anchor.TxID(), raw.Bytes()
	return nil
}

func (d *rgb11DepositDispatch) check() error {
	p := d.owner
	if p == nil || p.status == nil || p.utxoLockerL1 == nil || !d.block.valid() {
		return ErrRGB11Inconsistent
	}
	locker := p.utxoLockerL1
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	p.l1CarrierFrontierMu.Lock()
	defer p.l1CarrierFrontierMu.Unlock()
	p.status.RLock()
	defer p.status.RUnlock()
	if p.l1CarrierReorgEpoch.Load() != d.epoch || p.l1CarrierRewinds != 0 {
		return errL1BranchRecoveryInProgress
	}
	accepted := p.status
	if int(d.block.Height) <= accepted.SyncHeightL1 {
		// Previously acknowledged outputs may have aged out of the
		// short hash window. Their existing full chain/receipt check
		// remains the authority unless local reorg work is unresolved.
		if known := accepted.BlockHashMapL1[int(d.block.Height)]; known != "" && known != d.block.Hash {
			return errL1BranchRecoveryInProgress
		}
		if accepted.L1BranchRecovery != nil {
			return errL1BranchRecoveryInProgress
		}
		return nil
	}
	pending := accepted.L1PendingEffects
	if pending == nil || pending.Block != d.block || pending.ParentHash != accepted.BlockHashMapL1[accepted.SyncHeightL1] ||
		accepted.SyncHeightL1+1 != int(d.block.Height) || accepted.L1BranchRecovery != nil && !accepted.L1BranchRecovery.RolledBack {
		return errL1BranchRecoveryInProgress
	}
	if digest, allowed := pending.Proofs[d.identity]; !allowed || digest != d.digest {
		return errL1BranchRecoveryInProgress
	}
	return d.receipt.checkProtectionLocked(locker)
}

func (d *rgb11DepositDispatch) checkDispatch(height int, signed []*swire.MsgTx) error {
	if height != 0 && int64(height) != d.block.Height {
		return fmt.Errorf("%w: RGB11 deposit moved from its recorded invoke block", errL1BranchRecoveryInProgress)
	}
	var found bool
	for _, tx := range signed {
		if tx == nil || tx.TxID() != d.anchorID {
			continue
		}
		var raw bytes.Buffer
		if found || tx.Serialize(&raw) != nil || !bytes.Equal(raw.Bytes(), d.anchorRaw) {
			return ErrRGB11Inconsistent
		}
		found = true
	}
	if !found {
		return ErrRGB11Inconsistent
	}
	return d.check()
}

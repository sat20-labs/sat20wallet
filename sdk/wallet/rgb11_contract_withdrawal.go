package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
)

const rgbMailboxCommitted = "MAILBOX_COMMITTED"

var errRGBMailboxPending = errors.New("recipient Core has not confirmed the RGB proof in the mailbox")

func isRGBPublicPayout(item *rgb11wallet.PendingTransfer) bool {
	return item != nil && item.State.AddressMode && rgb11PublicPayoutContract(item.ChannelSend) != ""
}

func rgb11PublicPayoutContract(data *rgb11wallet.ChannelSendData) string {
	if data == nil || data.Reason != "contract" || data.ChannelID == "" {
		return ""
	}
	var more wwire.RemoteSignMoreData_Contract
	if json.Unmarshal(data.MoreData, &more) != nil || !rgbPairedDescend(&more) {
		return ""
	}
	channel, asset, template, err := ParseContractURL(more.ContractURL)
	if err != nil || channel != data.ChannelID || asset == "" || template == "" {
		return ""
	}
	kind, invoice, err := sindexer.ReadDataFromNullDataScript(more.MoreData)
	if err != nil || kind != sindexer.CONTENT_TYPE_INVOKERESULT {
		return ""
	}
	path, reason, _, err := ParseContractResultInvoice(invoice)
	if err != nil || reason != INVOKE_RESULT_WITHDRAW || path != ExtractRelativePath(more.ContractURL) {
		return ""
	}
	return more.ContractURL
}

type rgb11ContractWithdrawPlan struct {
	RecipientMail          [][]byte            `json:"recipientMail"`
	RecipientMailSignature []byte              `json:"recipientMailSignature"`
	Version                uint32              `json:"version"`
	ContractURL            string              `json:"contract_url"`
	BitcoinTxID            string              `json:"bitcoin_txid"`
	Descend                []byte              `json:"descend"`
	PrevOutputs            []*TxOutput_SatsNet `json:"prev_outputs"`
}

type rgb11ContractBroadcastPair struct {
	Version     uint32             `json:"version"`
	ContractURL string             `json:"contract_url"`
	Bitcoin     []byte             `json:"bitcoin"`
	Descend     []byte             `json:"descend"`
	Proof       *RGB11SigningProof `json:"proof"`
}

func rgb11ContractWithdrawKey(kind, txid string) []byte {
	return []byte(GetDBKeyPrefix() + "rgb11-contract-withdraw/" + _chain + "/" + kind + "/" + txid)
}

func rgb11ContractDealID(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func rgb11WithdrawalRequestIdentity(raw []byte) (string, error) {
	var request wwire.RemoteSignMoreData_Contract
	if json.Unmarshal(raw, &request) != nil || !rgbPairedDescend(&request) || request.ContractURL == "" || len(request.MoreData) == 0 {
		return "", fmt.Errorf("invalid RGB11 withdrawal request")
	}
	identity := append(append([]byte(request.ContractURL), 0), request.MoreData...)
	return rgb11ContractDealID(identity), nil
}

func (p *Manager) resumeRGB11ContractWithdrawal(ctx context.Context, more []byte) (string, int64, bool, error) {
	rgb, err := p.captureRGB11NetworkScope(true)
	if err != nil {
		return "", 0, false, err
	}
	wanted, err := rgb11WithdrawalRequestIdentity(more)
	if err != nil {
		return "", 0, false, err
	}
	states, err := rgb.rgbIndexedTransfers("externalKey", wanted)
	if err != nil {
		return "", 0, false, err
	}
	for _, state := range states {
		if state.Direction != "send" {
			continue
		}
		pending, err := rgb.projectionStore.LoadPendingTransfer(state.TransferID)
		if err != nil {
			return "", 0, false, err
		}
		if pending.ChannelSend == nil {
			continue
		}
		identity, err := rgb11WithdrawalRequestIdentity(pending.ChannelSend.MoreData)
		if err != nil || identity != wanted {
			continue
		}
		txid, fee, err := p.ResumeRGB11Send(ctx, state.TransferID)
		return txid, fee, true, err
	}
	return "", 0, false, nil
}

func (p *rgb11Manager) rgb11ContractDescendPlan(first *rgb11wallet.PendingTransfer, batch []*rgb11wallet.PendingTransfer, proof *RGB11SigningProof) (*swire.MsgTx, *stxscript.MultiPrevOutFetcher, error) {
	var more wwire.RemoteSignMoreData_Contract
	if first.ChannelSend == nil || json.Unmarshal(first.ChannelSend.MoreData, &more) != nil || !rgbPairedDescend(&more) {
		return nil, nil, nil
	}
	if more.ContractURL == "" || first.State.Asset.Name.Protocol != rgb11wallet.Protocol {
		return nil, nil, fmt.Errorf("invalid RGB11 contract withdrawal")
	}
	owner := p.accountManagementOwner()
	key := rgb11ContractWithdrawKey("plan", first.State.WitnessTxID)
	raw, err := owner.GetDB().Read(key)
	var plan rgb11ContractWithdrawPlan
	if err == nil {
		if json.Unmarshal(raw, &plan) != nil || plan.Version != 1 || plan.ContractURL != more.ContractURL || plan.BitcoinTxID != first.State.WitnessTxID {
			return nil, nil, fmt.Errorf("invalid RGB11 withdrawal plan")
		}
	} else if errors.Is(err, indexer.ErrKeyNotFound) {
		_, asset, _, err := ParseContractURL(more.ContractURL)
		if err != nil {
			return nil, nil, err
		}
		name := ParseAssetString(asset)
		local, err := owner.RGB11LocalAsset(name)
		if err != nil || *local != first.State.Asset.Name {
			return nil, nil, ErrRGB11PublicIdentityMismatch
		}
		var amount *Decimal
		for _, item := range batch {
			amount = amount.Add(&item.State.Asset.Amount)
		}
		tx, fetcher, err := owner.CreateDeAnchorTx(first.ChannelSend.ChannelID, first.State.WitnessTxID,
			&AssetName{AssetName: *name}, amount, 0, nil)
		if err != nil {
			return nil, nil, err
		}
		var encoded bytes.Buffer
		if err := tx.Serialize(&encoded); err != nil {
			return nil, nil, err
		}
		plan = rgb11ContractWithdrawPlan{Version: 1, ContractURL: more.ContractURL,
			BitcoinTxID: first.State.WitnessTxID, Descend: encoded.Bytes()}
		for i, item := range batch {
			state := &item.State
			outbox, err := owner.loadWalletMessageOutbox(state.SenderAccountID, state.AddressMessageID)
			if err != nil {
				return nil, nil, err
			}
			if outbox == nil || outbox.Kind != AccountMessageKindRGB11Consignment ||
				outbox.Direct.RecipientAccount != state.ReceiverAccountID || state.WitnessTxID != plan.BitcoinTxID ||
				state.RecipientVout != uint32(i+1) {
				return nil, nil, fmt.Errorf("missing RGB withdrawal envelope for output %d", i+1)
			}
			mail, err := swire.SerializeDirectMessage(&outbox.Direct, true)
			if err != nil || rgb11ObjectHash(mail) != state.DeliveryRecordHash {
				return nil, nil, fmt.Errorf("RGB withdrawal envelope differs from committed receipt")
			}
			plan.RecipientMail = append(plan.RecipientMail, mail)
		}
		plan.RecipientMailSignature, err = signRGB11WithdrawalMail(p.scopeAccount().Wallet, plan.ContractURL, plan.BitcoinTxID, plan.RecipientMail)
		if err != nil {
			return nil, nil, err
		}
		for _, input := range tx.TxIn {
			out := fetcher.FetchPrevOutput(input.PreviousOutPoint)
			if out == nil {
				return nil, nil, fmt.Errorf("RGB11 descend prevout unavailable")
			}
			plan.PrevOutputs = append(plan.PrevOutputs, &TxOutput_SatsNet{OutPointStr: input.PreviousOutPoint.String(), OutValue: *out})
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			return nil, nil, err
		}
		if err := owner.GetDB().Write(key, raw); err != nil {
			return nil, nil, err
		}
	} else {
		return nil, nil, err
	}
	if len(plan.RecipientMail) != len(batch) || len(plan.RecipientMailSignature) == 0 {
		return nil, nil, fmt.Errorf("incomplete RGB withdrawal envelope archive")
	}
	for i, item := range batch {
		if rgb11ObjectHash(plan.RecipientMail[i]) != item.State.DeliveryRecordHash {
			return nil, nil, fmt.Errorf("RGB withdrawal plan differs from committed receipt")
		}
		if err := owner.forgetAccountMessage(p.scopeAccount().Wallet, item.State.AddressMessageID); err != nil {
			Log.Warnf("delete archived RGB withdrawal outbox: %v", err)
		}
	}
	proof.RecipientMail = plan.RecipientMail
	proof.RecipientMailSignature = plan.RecipientMailSignature
	tx := new(swire.MsgTx)
	if err := tx.Deserialize(bytes.NewReader(plan.Descend)); err != nil {
		return nil, nil, err
	}
	fetcher := stxscript.NewMultiPrevOutFetcher(nil)
	points := make([]string, 0, len(plan.PrevOutputs))
	for _, out := range plan.PrevOutputs {
		if out == nil || out.OutPoint() == nil {
			return nil, nil, fmt.Errorf("invalid RGB11 descend prevout")
		}
		fetcher.AddPrevOut(*out.OutPoint(), &out.OutValue)
		points = append(points, out.OutPointStr)
	}
	if err := owner.utxoLockerL2.TryReserve(points, common.UtxoLockRGBWithdrawal, "rgb11-contract/"+first.State.WitnessTxID); err != nil {
		return nil, nil, err
	}
	return tx, fetcher, nil
}

// RecordRGB11ContractBroadcast persists a complete signed pair before either
// chain can see it. The same function is used by both pool owners. Retries may
// only replay the identical bytes; a fresh fee/input selection is forbidden.
func (p *Manager) RecordRGB11ContractBroadcast(contractURL string, bitcoin []*wire.MsgTx, descend []*swire.MsgTx, proof *RGB11SigningProof, core *btcec.PublicKey) error {
	return p.recordRGB11ContractBroadcast(p.GetWallet(), contractURL, bitcoin, descend, proof, core)
}

func (p *Manager) recordRGB11ContractBroadcast(local common.Wallet, contractURL string, bitcoin []*wire.MsgTx, descend []*swire.MsgTx, proof *RGB11SigningProof, core *btcec.PublicKey) error {
	if len(bitcoin) != 1 || len(descend) != 1 || bitcoin[0] == nil || descend[0] == nil {
		return fmt.Errorf("RGB11 withdrawal requires exactly one Bitcoin transaction and one descend")
	}
	if proof == nil || len(proof.Consignment) == 0 {
		return fmt.Errorf("RGB11 withdrawal requires recoverable RGB11 change proof")
	}
	if _, err := checkRGB11WithdrawalMail(contractURL, bitcoin[0], proof, core); err != nil {
		return err
	}
	matched := 0
	for _, output := range descend[0].TxOut {
		kind, data, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err == nil && kind == sindexer.CONTENT_TYPE_DESCENDING {
			if string(data) != bitcoin[0].TxID() {
				return fmt.Errorf("RGB11 descend does not commit its Bitcoin transaction")
			}
			matched++
		}
	}
	if matched != 1 {
		return fmt.Errorf("RGB11 withdrawal requires one descend commitment")
	}
	batch, err := NewAtomicWriteBatch(p.GetDB())
	if err != nil {
		return err
	}
	defer batch.Close()
	var btc, l2 bytes.Buffer
	if err := bitcoin[0].Serialize(&btc); err != nil {
		return err
	}
	if err := descend[0].Serialize(&l2); err != nil {
		return err
	}
	pair := rgb11ContractBroadcastPair{Version: 1, ContractURL: contractURL, Bitcoin: btc.Bytes(), Descend: l2.Bytes(), Proof: proof}
	raw, err := json.Marshal(pair)
	if err != nil {
		return err
	}
	var refs map[string][]byte
	if p.IsServerMode() {
		refs, err = p.rgbPoolSpendRefs(local, &pair, bitcoin[0])
		if err != nil {
			return fmt.Errorf("index RGB11 signed inputs: %w", err)
		}
	}
	key := rgb11ContractWithdrawKey("signed", bitcoin[0].TxID())
	rgb11ChannelInventoryMu.Lock()
	defer rgb11ChannelInventoryMu.Unlock()
	old, err := p.GetDB().Read(key)
	if err == nil && !bytes.Equal(old, raw) {
		return fmt.Errorf("RGB11 broadcast pair is immutable")
	}
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	invalidate := errors.Is(err, indexer.ErrKeyNotFound)
	for k, ref := range refs {
		stored, readErr := p.GetDB().Read([]byte(k))
		if readErr == nil {
			if !bytes.Equal(stored, ref) {
				return fmt.Errorf("RGB11 input already committed to a different withdrawal or allocation")
			}
			continue
		}
		if !errors.Is(readErr, indexer.ErrKeyNotFound) {
			return readErr
		}
		invalidate = true
		if putErr := batch.Put([]byte(k), ref); putErr != nil {
			return putErr
		}
	}
	if err := batch.Put(key, raw); err != nil {
		return err
	}
	if flushErr := batch.Flush(); flushErr != nil {
		return flushErr
	}
	if invalidate {
		for _, input := range bitcoin[0].TxIn {
			p.invalidatePoolPoint(input.PreviousOutPoint.String())
		}
	}
	return nil
}

func (p *Manager) SendRGB11ContractWithdrawal(local common.Wallet, dest []*SendAssetInfo, asset string,
	feeRate int64, channelID, reason string, more []byte, excludeRecent bool, maxHeight int) (string, int64, error) {
	if len(dest) == 0 || len(dest) > 9 {
		return "", 0, fmt.Errorf("RGB11 contract withdrawal requires one to nine recipients")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if txid, fee, found, err := p.resumeRGB11ContractWithdrawal(ctx, more); found || err != nil {
		return txid, fee, err
	}
	return p.sendRGB11FromChannelAtHeight(local, dest, asset, feeRate, channelID, reason, more, true, excludeRecent, maxHeight)
}

func (p *rgb11Manager) rgb11PairedDescendRequest(first *rgb11wallet.PendingTransfer) (*wwire.RemoteSignMoreData_Contract, error) {
	if first.ChannelSend != nil {
		raw := first.ChannelSend.MoreData
		var more wwire.RemoteSignMoreData_Contract
		if _, err := canonicalSignRequestFields(raw); err != nil || json.Unmarshal(raw, &more) != nil {
			return nil, fmt.Errorf("%w: invalid channel signing dependency", ErrRGB11Inconsistent)
		}
		material, err := rgbSignFromWire(&more)
		if err != nil {
			return nil, err
		}
		if material.PairedDescend {
			if first.ChannelSend.Reason != "contract" || more.ContractURL == "" {
				return nil, fmt.Errorf("%w: invalid paired contract withdrawal", ErrRGB11Inconsistent)
			}
			return &more, nil
		}
	} else if !rgb11PendingHasWitness(first) {
		return nil, nil
	}

	// The immutable paired record cannot silently become an unpaired send
	// if a signed journal has lost its declaration. This is a local exact
	// txid key, not an inventory scan or chain request.
	_, err := p.accountManagementOwner().GetDB().Read(rgb11ContractWithdrawKey("signed", first.State.WitnessTxID))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: durable paired withdrawal lost its dependency", ErrRGB11Inconsistent)
}

// With unobserved Bitcoin, the caller holds the exact-input permit through
// both network submissions. Already-observed Bitcoin can only advance the
// fixed pair after byte-for-byte verification of its actual witness.
func (p *rgb11Manager) broadcastRGB11ContractDescend(first *rgb11wallet.PendingTransfer, more *wwire.RemoteSignMoreData_Contract, bitcoinObserved bool) error {
	raw, err := p.accountManagementOwner().GetDB().Read(rgb11ContractWithdrawKey("signed", first.State.WitnessTxID))
	if err != nil {
		return err
	}
	var pair rgb11ContractBroadcastPair
	if json.Unmarshal(raw, &pair) != nil || pair.Version != 1 || pair.ContractURL != more.ContractURL ||
		pair.Proof == nil || len(pair.Proof.RecipientMail) == 0 || !bytes.Equal(pair.Bitcoin, first.SignedTx) {
		return fmt.Errorf("invalid RGB11 broadcast pair")
	}
	btc, l2 := new(wire.MsgTx), new(swire.MsgTx)
	if err := btc.Deserialize(bytes.NewReader(pair.Bitcoin)); err != nil {
		return err
	}
	if err := l2.Deserialize(bytes.NewReader(pair.Descend)); err != nil {
		return err
	}
	if btc.TxID() != first.State.WitnessTxID {
		return fmt.Errorf("RGB11 broadcast pair changed Bitcoin identity")
	}
	if _, err := checkRGB11WithdrawalMail(more.ContractURL, btc, pair.Proof, p.scopeAccount().Wallet.GetPaymentPubKey()); err != nil {
		return err
	}
	manager := p.accountManagementOwner()
	if bitcoinObserved {
		raw, err := p.evidence.GetRawTx(btc.TxID())
		if err != nil || !bytes.Equal(raw, pair.Bitcoin) {
			return fmt.Errorf("observed RGB11 withdrawal differs from fixed bytes: %w", err)
		}
	} else if err := manager.TestAcceptance([]*wire.MsgTx{btc}); err != nil {
		return err
	}
	// Reconcile the known pair by exact bytes before submitting it again. A
	// lost L2 response cannot authorize BTC until this succeeds or L2 accepts
	// the same pair on retry.
	if raw, err := manager.l2IndexerClient.GetRawTx(l2.TxID()); err == nil && raw != "" {
		decoded, err := hex.DecodeString(raw)
		if err != nil || !bytes.Equal(decoded, pair.Descend) {
			return fmt.Errorf("observed RGB11 descend differs from fixed signed pair")
		}
		return nil
	}
	if err := p.requireUnquarantinedRGB11Witness(btc); err != nil {
		return err
	}
	if err := p.requireRGB11DurableDispatch(first); err != nil {
		return err
	}
	if err := p.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	txID, err := manager.BroadcastTx_SatsNet(l2)
	if err != nil {
		return err
	}
	if txID != l2.TxID() {
		return fmt.Errorf("RGB11 descend broadcast returned a different transaction ID")
	}
	return nil
}

// A peer can finish both broadcasts and lose the signing response. Recover the
// signed descend using the already durable plan's transaction ID, then persist
// the same complete pair before marking the local RGB transfer signed. Never
// synthesize a new descend or infer settlement from the Bitcoin witness alone.
func (p *rgb11Manager) recoverRGB11ContractBroadcast(first *rgb11wallet.PendingTransfer, bitcoin *wire.MsgTx) error {
	var more wwire.RemoteSignMoreData_Contract
	if first.ChannelSend == nil || json.Unmarshal(first.ChannelSend.MoreData, &more) != nil || !rgbPairedDescend(&more) {
		return nil
	}
	owner := p.accountManagementOwner()
	raw, err := owner.GetDB().Read(rgb11ContractWithdrawKey("plan", first.State.WitnessTxID))
	if err != nil {
		return err
	}
	var plan rgb11ContractWithdrawPlan
	if json.Unmarshal(raw, &plan) != nil || plan.Version != 1 || plan.ContractURL != more.ContractURL || plan.BitcoinTxID != bitcoin.TxID() {
		return fmt.Errorf("RGB11 response recovery has no matching durable plan")
	}
	declared := new(swire.MsgTx)
	reader := bytes.NewReader(plan.Descend)
	if declared.Deserialize(reader) != nil || reader.Len() != 0 {
		return fmt.Errorf("invalid durable RGB11 response-recovery plan")
	}
	encoded, err := owner.l2IndexerClient.GetRawTx(declared.TxID())
	if err != nil {
		return err
	}
	observed, err := DecodeMsgTx_SatsNet(encoded)
	if err != nil || observed.TxID() != declared.TxID() {
		return fmt.Errorf("RGB11 response recovery cannot locate the fixed descend")
	}
	previous := stxscript.NewMultiPrevOutFetcher(nil)
	for _, output := range plan.PrevOutputs {
		if output == nil || output.OutPoint() == nil {
			return fmt.Errorf("RGB11 recovery plan has an invalid previous output")
		}
		point := *output.OutPoint()
		if previous.FetchPrevOutput(point) != nil {
			return fmt.Errorf("RGB11 recovery plan repeats a previous output")
		}
		previous.AddPrevOut(point, &output.OutValue)
	}
	if len(plan.PrevOutputs) != len(observed.TxIn) {
		return fmt.Errorf("RGB11 response recovery has an incomplete input snapshot")
	}
	for _, input := range observed.TxIn {
		if previous.FetchPrevOutput(input.PreviousOutPoint) == nil {
			return fmt.Errorf("RGB11 response recovery changed a planned input")
		}
	}
	if err := VerifySignedTx_SatsNet(observed, previous); err != nil {
		return err
	}
	proof := &RGB11SigningProof{Consignment: append([]byte(nil), first.LocalConsignment...),
		RecipientMail: plan.RecipientMail, RecipientMailSignature: plan.RecipientMailSignature}
	if _, err := checkRGB11WithdrawalMail(more.ContractURL, bitcoin, proof, p.scopeAccount().Wallet.GetPaymentPubKey()); err != nil {
		return err
	}
	for _, seal := range first.ChangeSeals {
		raw, err := seal.StrictBytes()
		if err != nil {
			return err
		}
		proof.ChangeSeals = append(proof.ChangeSeals, raw)
	}
	return owner.recordRGB11ContractBroadcast(p.scopeAccount().Wallet, more.ContractURL, []*wire.MsgTx{bitcoin}, []*swire.MsgTx{observed}, proof, p.scopeAccount().Wallet.GetPaymentPubKey())
}

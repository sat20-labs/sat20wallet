package wallet

import (
	"bytes"
	"errors"
	"fmt"
	"sort"

	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// 未完成当前块时，由 STP 在释放合约锁后重试，让 L1 监控可以先补齐来源。
var ErrDepositRetry = errors.New("deposit block incomplete")

type depositRuntime interface {
	prepareDeposits(*InvokeDataInBlock_SatsNet) error
	acceptDeposit(*InvokeTx_SatsNet, int)
}

// 待处理充值仅按原始 outpoint 定位，不能参与正式订单编号。
func (p *SwapContractRuntime) genDepositInfo(height int) *DealInfo {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	asset := p.GetAssetName()
	policy := publicDepositPolicy(p.runtime)
	deal := &DealInfo{Reason: INVOKE_RESULT_DEPOSIT, AssetName: asset, SendInfo: make(map[string]*SendAssetInfo)}
	for point, item := range p.PendingDeposits {
		if item.UtxoId == REORG_UTXOID || item.GetHeight() > height || item.Finished() || item.Reason != INVOKE_REASON_NORMAL {
			continue
		}
		value := item.RemainingValue
		if policy != nil {
			value = policy.l1DepositPlannedValue(value)
		}
		deal.SendInfo[point] = &SendAssetInfo{Address: item.Address, AssetName: asset, Value: value, AssetAmt: item.RemainingAmt.Clone()}
		deal.TotalAmt = deal.TotalAmt.Add(item.RemainingAmt)
		deal.TotalValue += value
		deal.Height = max(deal.Height, item.GetHeight())
	}
	return deal
}

func (p *SwapContractRuntime) noteDepositBroadcast(txids map[string]string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	for point, txid := range txids {
		if item := p.PendingDeposits[point]; item != nil {
			item.OutTxId = txid
		}
	}
}

func (p *SwapContractRuntime) deposit(l1 ...*InvokeDataInBlock) error {
	if !p.resv.LocalIsInitiator() {
		return nil
	}
	p.mutex.RLock()
	height := p.CurrBlockL1
	p.mutex.RUnlock()
	deal := p.genDepositInfo(height)
	if len(deal.SendInfo) == 0 {
		return nil
	}
	points := make([]string, 0, len(deal.SendInfo))
	for point := range deal.SendInfo {
		points = append(points, point)
	}
	sort.Strings(points)
	client := p.stp.GetIndexerClient_SatsNet()
	var anchors []*swire.MsgTx
	txids := make(map[string]string)
	for _, point := range points {
		p.mutex.RLock()
		item := cloneSwapHistoryItem(p.PendingDeposits[point])
		p.mutex.RUnlock()
		if item == nil {
			continue
		}
		// 广播后等待扫块。已确认或仍在交易池中的交易无需重新创建。
		locator, err := client.GetAscendData(point)
		if err == nil {
			if locator == nil || locator.AnchorTxId == "" {
				return fmt.Errorf("missing deposit anchor for %s", point)
			}
			continue
		}
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			return fmt.Errorf("deposit mapping %s: %w", point, err)
		}
		if item.OutTxId != "" {
			if _, err := client.GetRawTx(item.OutTxId); err == nil {
				continue
			} else if !rollbackTxNotFound(err) {
				return err
			}
		}
		output := p.GetInvokeOutput(item)
		if output == nil {
			return fmt.Errorf("contract deposit source %s is unavailable", point)
		}
		tx, err := p.buildDepositAnchorTx(output, item.Address, item.GetHeight(), INVOKE_RESULT_DEPOSIT, takeDepositAnchor(p.URL(), point, l1))
		if err != nil {
			return err
		}
		anchors = append(anchors, tx)
		txids[point] = tx.TxID()
	}
	if len(anchors) == 0 {
		return nil
	}
	if err := p.notifyAndSendDepositAnchorTxs(anchors); err != nil {
		return err
	}
	p.noteDepositBroadcast(txids)
	return p.stp.SaveReservationWithLock(p.resv)
}

var errOtherChannel = errors.New("deposit anchor belongs to another channel")

// 发送前和扫块时共用同一套来源、收款人和输出校验。不能仅凭结果 memo 入账。
func (p *SwapContractRuntime) checkDepositAnchor(tx *swire.MsgTx, bind, confirmed bool) (*InvokeItem, error) {
	if tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0] == nil || tx.TxIn[0].PreviousOutPoint.Index != swire.AnchorTxOutIndex ||
		len(tx.TxOut) == 0 || tx.TxOut[0] == nil {
		return nil, fmt.Errorf("invalid deposit anchor")
	}
	data, _, err := CheckAnchorTxSig(tx, bind)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data.WitnessScript, p.GetRedeemScript()) {
		return nil, errOtherChannel
	}
	item := p.PendingDeposits[data.Utxo]
	if item == nil || item.UtxoId == REORG_UTXOID || item.Finished() || item.Reason != INVOKE_REASON_NORMAL ||
		!item.FromL1 || item.OrderType != ORDERTYPE_DEPOSIT || item.InUtxo != data.Utxo || item.AssetName != p.GetAssetName().String() {
		return nil, fmt.Errorf("missing pending deposit %s", data.Utxo)
	}
	out := tx.TxOut[0]
	dest, err := AddrFromPkScript_SatsNet(out.PkScript)
	if err != nil || dest != item.Address || !data.Assets.Equal(out.Assets) || out.Value != data.Value {
		return nil, fmt.Errorf("deposit recipient or output mismatch for %s", data.Utxo)
	}
	if indexer.IsPlainAsset(p.GetAssetName()) {
		if len(data.Assets) != 0 || data.Value != item.RemainingValue {
			return nil, fmt.Errorf("invalid deposit sats for %s", data.Utxo)
		}
	} else if len(data.Assets) != 1 || data.Assets[0].Name.String() != item.AssetName ||
		data.Assets[0].Amount.Cmp(item.RemainingAmt) != 0 ||
		data.Value != indexer.GetBindingSatNum(item.RemainingAmt, STPAssetBindingSat(p.GetAssetNameV2())) {
		return nil, fmt.Errorf("invalid deposit asset for %s", data.Utxo)
	}
	found := false
	for _, marker := range tx.TxOut[1:] {
		if marker == nil || !sindexer.IsOpReturn(marker.PkScript) || marker.Value != 0 || len(marker.Assets) != 0 {
			return nil, fmt.Errorf("unexpected deposit output")
		}
		typ, buf, err := sindexer.ReadDataFromNullDataScript(marker.PkScript)
		if err != nil || typ != sindexer.CONTENT_TYPE_INVOKERESULT {
			continue
		}
		url, action, more, err := ParseContractResultInvoice(buf)
		if err != nil || found || url != p.URL() || action != INVOKE_RESULT_DEPOSIT {
			return nil, fmt.Errorf("invalid deposit invoice")
		}
		// 联签时核实来源高度。已确认的 Anchor 以原 outpoint 为准，允许 L1 重组重新打包。
		details, err := ParseInvokeResultMore(more)
		if err != nil || details.Height <= 0 || (!confirmed && details.Height != item.GetHeight()) || len(details.ItemIDs) != 0 {
			return nil, fmt.Errorf("invalid deposit source height or premature order ID")
		}
		found = true
	}
	if !found {
		return nil, fmt.Errorf("missing deposit invoice")
	}
	return item, nil
}

func (p *SwapContractRuntime) genDepositInfoFromAnchorTxs(req *wwire.RemoteSignMoreData_Contract) (*DealInfo, error) {
	if len(req.Tx) == 0 {
		return nil, fmt.Errorf("missing deposit anchors")
	}
	bind, err := p.stp.GetWalletMgr().AnchorOutputsActive()
	if err != nil {
		return nil, err
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	deal := &DealInfo{Reason: INVOKE_RESULT_DEPOSIT, AssetName: p.GetAssetName(), InvokeCount: req.InvokeCount,
		StaticMerkleRoot: req.StaticMerkleRoot, RuntimeMerkleRoot: req.RuntimeMerkleRoot,
		SendTxIdMap: make(map[string]string), SendInfo: make(map[string]*SendAssetInfo)}
	for _, info := range req.Tx {
		if info == nil || info.L1Tx || !info.NotSign {
			return nil, fmt.Errorf("expected deposit anchor")
		}
		tx, err := DecodeMsgTx_SatsNet(info.Tx)
		if err != nil {
			return nil, err
		}
		if len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint.Index != swire.AnchorTxOutIndex {
			return nil, fmt.Errorf("expected deposit anchor")
		}
		var dispatch stpDepositDispatch
		if adapter := proofBackedPublicSettlement(p.runtime); adapter != nil {
			dispatch, err = adapter.prepareContractDepositDispatch(&p.ContractRuntimeBase, tx)
			if err != nil {
				return nil, err
			}
		}
		if info.Reason != "ascend" {
			return nil, fmt.Errorf("expected deposit anchor")
		}
		item, err := p.checkDepositAnchor(tx, bind, false)
		if err != nil {
			return nil, err
		}
		if _, duplicate := deal.SendTxIdMap[item.InUtxo]; duplicate {
			return nil, fmt.Errorf("duplicate deposit source %s", item.InUtxo)
		}
		h := item.GetHeight()
		if dispatch != nil {
			if err := dispatch(h, []*swire.MsgTx{tx}); err != nil {
				return nil, err
			}
			deal.assetDepositDispatch = append(deal.assetDepositDispatch, func(signed []*swire.MsgTx) error {
				return dispatch(h, signed)
			})
		}
		value := item.RemainingValue
		if policy := publicDepositPolicy(p.runtime); policy != nil {
			value = policy.l1DepositAnchoredValue(value, tx.TxOut[0].Value)
		}
		deal.Height = max(deal.Height, h)
		deal.SendInfo[item.InUtxo] = &SendAssetInfo{Address: item.Address, AssetName: deal.AssetName, Value: value, AssetAmt: item.RemainingAmt.Clone()}
		deal.SendTxIdMap[item.InUtxo] = tx.TxID()
		deal.TotalAmt = deal.TotalAmt.Add(item.RemainingAmt)
		deal.TotalValue += value
	}
	return deal, nil
}

// 先检查整个区块，L1 滞后时不得跳过充值或先给后面的订单编号。
func (p *SwapContractRuntime) prepareDeposits(data *InvokeDataInBlock_SatsNet) error {
	seen := make(map[string]bool)
	for _, invoke := range data.InvokeTxVect {
		if invoke.DepositURL == "" {
			if !invoke.Handled && invoke.InvokeVout >= 0 && p.IsMyInvoke_SatsNet(invoke) {
				if err := p.checkOrderSource(invoke, data.Height); err != nil {
					return err
				}
			}
			continue
		}
		if invoke.DepositURL != p.URL() {
			continue
		}
		invoke.deposit = nil
		tx := invoke.Tx
		result, err := p.db.Read([]byte(GetContractInvokeResultKey(p.URL(), tx.TxID())))
		if err == nil {
			if string(result) != INVOKE_RESULT_DEPOSIT {
				return fmt.Errorf("unexpected deposit receipt for %s", tx.TxID())
			}
			continue
		}
		if !errors.Is(err, indexer.ErrKeyNotFound) {
			return err
		}
		item, err := p.checkDepositAnchor(tx, GetChainParam_SatsNet().POSV2Active(int32(data.Height)), true)
		if errors.Is(err, errOtherChannel) {
			continue // 其他通道的结果不能仅凭 memo 阻塞本合约
		}
		if err != nil {
			return err
		}
		if seen[item.InUtxo] {
			return fmt.Errorf("duplicate deposit anchor for %s", item.InUtxo)
		}
		seen[item.InUtxo] = true
		invoke.deposit = item
	}
	return nil
}

// 按 InvokeTxVect 的原始顺序分配 ID，一笔 Anchor 对应一笔已完成充值。
func (p *SwapContractRuntime) acceptDeposit(invoke *InvokeTx_SatsNet, height int) {
	item := invoke.deposit
	item.Id = p.InvokeCount
	item.AnchorPos = indexer.ToUtxoId(height, invoke.TxIndex, 0)
	item.OutTxId = invoke.Tx.TxID()
	item.OutAmt = item.RemainingAmt
	item.OutValue = item.RemainingValue
	if policy := publicDepositPolicy(p.runtime); policy != nil {
		item.OutValue = policy.l1DepositAnchoredValue(item.OutValue, invoke.Tx.TxOut[0].Value)
	}
	item.RemainingAmt, item.RemainingValue, item.Done = nil, 0, ITEM_STATUS_DEALT
	delete(p.PendingDeposits, item.InUtxo)
	p.history[item.InUtxo] = item
	p.insertBuck(item)
	trader := p.loadTraderInfo(item.Address)
	insertItemToTraderHistroy(&trader.InvokerStatusBase, item)
	trader.DepositAmt = trader.DepositAmt.Add(item.OutAmt)
	trader.DepositValue += item.OutValue
	p.InvokeCount++
	p.TotalInputAssets = p.TotalInputAssets.Add(item.InAmt)
	p.TotalInputSats += item.InValue
	p.TotalDepositAssets = p.TotalDepositAssets.Add(item.OutAmt)
	p.TotalDepositSats += item.OutValue
	p.TotalDepositTx++
	p.TotalOutputAssets = p.TotalOutputAssets.Add(item.OutAmt)
	p.TotalOutputSats += item.OutValue
	p.CheckPointBlockL1 = max(p.CheckPointBlockL1, item.GetHeight())
	p.writeOrder(item)
	p.writeTrader(trader)
	p.writes.raw[GetContractInvokeResultKey(p.URL(), item.OutTxId)] = []byte(INVOKE_RESULT_DEPOSIT)
	p.writes.deposits = append(p.writes.deposits, item)
}

func (p *ContractRuntimeBase) usesL2Deposits() bool {
	switch p.runtime.GetTemplateName() {
	case TEMPLATE_CONTRACT_AMM, TEMPLATE_CONTRACT_TRANSCEND:
		return true
	}
	return false
}

func depositAfter(h InvokeHistoryItem, height int) bool {
	item, ok := h.(*InvokeItem)
	if !ok || !item.FromL1 || item.OrderType != ORDERTYPE_DEPOSIT || item.AnchorPos == 0 {
		return false
	}
	block, _, _ := indexer.FromUtxoId(item.AnchorPos)
	return block > height
}

// 只撤销锚定结果。保留 L1 来源和上次广播的 txid，补扫时不能再次发放。
func (p *ContractRuntimeBase) restoreDeposit(item *InvokeItem) {
	pending := cloneSwapHistoryItem(item)
	pending.Id, pending.AnchorPos, pending.Done = -1, 0, ITEM_STATUS_INIT
	pending.RemainingAmt, pending.RemainingValue = pending.InAmt.Clone(), 0
	if indexer.IsPlainAsset(p.runtime.GetAssetName()) {
		pending.RemainingValue = pending.InValue
	}
	pending.OutAmt, pending.OutValue = indexer.NewDecimal(0, p.Divisibility), 0
	if p.PendingDeposits == nil {
		p.PendingDeposits = make(map[string]*InvokeItem)
	}
	p.PendingDeposits[pending.InUtxo] = pending
}

// 已付到 L1 的提款不能撤销。只有原区块中相同位置仍是原交易时，才能按原订单重放。
func (p *ContractRuntimeBase) checkPaidReplay(items []InvokeHistoryItem) error {
	for _, h := range items {
		item, ok := h.(*InvokeItem)
		if !ok || item.Done != ITEM_STATUS_DEALT {
			return fmt.Errorf("cannot replay mixed unsettled orders across paid withdrawals")
		}
		source := *item
		switch item.OrderType {
		case ORDERTYPE_DEPOSIT:
			source.InUtxo, source.UtxoId = item.OutTxId+":0", item.AnchorPos
		case ORDERTYPE_WITHDRAW:
		default:
			return fmt.Errorf("cannot rewind order %d across paid withdrawals", item.Id)
		}
		pos, found, err := p.resolveCanonicalInvokeUtxoID_SatsNet(&source)
		if err != nil {
			return fmt.Errorf("verify order %d before replay: %w", item.Id, err)
		}
		if !found || pos != source.UtxoId || pos == REORG_UTXOID {
			return fmt.Errorf("L2 source changed for order %d across paid withdrawals", item.Id)
		}
	}
	return nil
}

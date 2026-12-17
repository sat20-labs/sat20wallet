package wallet

import (
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// 每个合约串行提款。发起端保留原联签请求，签名端保留完整的广播交易组。
// 两端都以原订单来源校验恢复，交易结果不明时不能重新选币。
type pendingPayment struct {
	IDs              []int64
	Sources          []string
	Count            int64
	Height           int
	Root             []byte
	Fee              int64
	TxID, Descend    string
	Request, Peer    []byte
	Bitcoin, Satsnet []string
}

func paymentKey(url string) string { return GetDBKeyPrefix() + "tc-payment-" + url }

func readPayment(db indexer.KVDB, url string) (*pendingPayment, error) {
	raw, err := db.Read([]byte(paymentKey(url)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pay pendingPayment
	if err := DecodeFromBytes(raw, &pay); err != nil {
		return nil, err
	}
	if len(pay.IDs) == 0 || len(pay.Sources) != len(pay.IDs) || pay.TxID == "" || pay.Descend == "" ||
		(len(pay.Request) == 0 && (len(pay.Bitcoin) == 0 || len(pay.Satsnet) != 1)) {
		return nil, fmt.Errorf("invalid pending withdrawal for %s", url)
	}
	return &pay, nil
}

func (pay *pendingPayment) save(db indexer.KVDB, url string) error {
	if old, err := readPayment(db, url); err != nil {
		return err
	} else if old != nil {
		return fmt.Errorf("withdrawal %s already in progress", old.TxID)
	}
	if len(pay.IDs) == 0 || pay.TxID == "" || pay.Descend == "" {
		return fmt.Errorf("incomplete withdrawal")
	}
	for _, id := range pay.IDs {
		row, err := loadContractInvokeHistoryItem(db, url, GetKeyFromId(id))
		if err != nil {
			return err
		}
		item, ok := row.(*InvokeItem)
		if !ok || item.Id != id || item.OrderType != ORDERTYPE_WITHDRAW || !item.ToL1 || item.Finished() || item.OutTxId != "" {
			return fmt.Errorf("order %d unavailable for withdrawal", id)
		}
		pay.Sources = append(pay.Sources, item.InUtxo)
	}
	raw, err := EncodeToBytes(pay)
	if err != nil {
		return err
	}
	return db.Write([]byte(paymentKey(url)), raw)
}

func (p *Manager) pinWithdrawal(req *wwire.RemoteSignMoreData_Contract, md, peer []byte, tx *wire.MsgTx, l2 []*swire.MsgTx, data []*RemoteSignData) error {
	typ, buf, err := sindexer.ReadDataFromNullDataScript(req.MoreData)
	if err != nil {
		return err
	}
	if typ != sindexer.CONTENT_TYPE_INVOKERESULT {
		return nil
	}
	_, action, more, err := ParseContractResultInvoice(buf)
	if err != nil || action != INVOKE_RESULT_WITHDRAW {
		return err
	}
	details, err := ParseInvokeResultMore(more)
	if err != nil {
		return err
	}
	if len(l2) != 1 {
		return fmt.Errorf("withdrawal requires one deanchor")
	}
	pay := pendingPayment{IDs: details.ItemIDs, Count: req.InvokeCount, Height: details.Height, Root: req.RuntimeMerkleRoot,
		TxID: tx.TxID(), Descend: l2[0].TxID(), Request: md, Peer: peer}
	for _, part := range data {
		if !part.NotSign {
			pay.Fee += part.Fee
		}
	}
	return pay.save(p.db, req.ContractURL)
}

// StageWithdrawal runs after verification and before either network broadcast.
// Proof-backed assets own a separate broadcast journal.
func StageWithdrawal(contract ContractRuntime, deal *DealInfo, l1 []*wire.MsgTx, l2 []*swire.MsgTx) (bool, error) {
	p, ok := contract.(interface {
		stagePayment(*DealInfo, []*wire.MsgTx, []*swire.MsgTx) error
	})
	if !ok || deal.Reason != INVOKE_RESULT_WITHDRAW || proofBackedPublicSettlement(contract) != nil {
		return false, nil
	}
	return true, p.stagePayment(deal, l1, l2)
}

func (p *SwapContractRuntime) stagePayment(deal *DealInfo, l1 []*wire.MsgTx, l2 []*swire.MsgTx) error {
	if len(l1) == 0 || len(l2) != 1 || l1[len(l1)-1].TxID() != deal.TxId {
		return fmt.Errorf("invalid withdrawal transactions")
	}
	pay := pendingPayment{IDs: deal.ItemIDs, Count: deal.InvokeCount, Height: deal.Height, Root: deal.RuntimeMerkleRoot,
		TxID: deal.TxId, Descend: l2[0].TxID(), Fee: deal.Fee}
	for _, tx := range l1 {
		raw, err := EncodeMsgTx(tx)
		if err != nil {
			return err
		}
		pay.Bitcoin = append(pay.Bitcoin, raw)
	}
	raw, err := EncodeMsgTx_SatsNet(l2[0])
	if err != nil {
		return err
	}
	pay.Satsnet = []string{raw}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.writes != nil {
		return fmt.Errorf("contract has uncommitted orders")
	}
	if _, _, err := p.withdrawalByIDsLocked(deal); err != nil {
		return err
	}
	pay.Fee += p.stubFeeMap[deal.InvokeCount]
	if err := pay.save(p.db, p.URL()); err != nil {
		return err
	}
	delete(p.stubFeeMap, deal.InvokeCount)
	return nil
}

func FinishWithdrawal(c ContractRuntime, txid string) error {
	p, ok := c.(interface{ finishPayment(string, int64) error })
	if !ok {
		return fmt.Errorf("unsupported withdrawal contract")
	}
	return p.finishPayment(txid, 0)
}

func (p *SwapContractRuntime) finishPayment(txid string, stubFee int64) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.writes != nil {
		return fmt.Errorf("uncommitted orders before withdrawal")
	}
	pay, err := readPayment(p.db, p.URL())
	if err != nil {
		return err
	}
	if pay == nil {
		if action, ok := loadContractInvokeResult(p.db, p.URL(), txid); ok && action == INVOKE_RESULT_WITHDRAW {
			return nil
		}
		return fmt.Errorf("missing payment %s", txid)
	}
	if pay.TxID != txid {
		return fmt.Errorf("pending withdrawal transaction changed")
	}
	expected, items, err := p.paymentOrders(pay)
	if err != nil {
		return err
	}
	expected.TxId, expected.Fee, expected.InvokeCount, expected.RuntimeMerkleRoot = pay.TxID, pay.Fee+stubFee, pay.Count, pay.Root
	p.beginOrders()
	p.writes.raw[paymentKey(p.URL())] = nil
	p.writes.raw[GetContractInvokeResultKey(p.URL(), txid)] = []byte(INVOKE_RESULT_WITHDRAW)
	p.applyWithdrawal(expected, items)
	return p.flushOrders()
}

func (p *SwapContractRuntime) resumePayment() error {
	pay, err := readPayment(p.db, p.URL())
	if err != nil || pay == nil {
		return err
	}
	p.mutex.Lock()
	_, _, err = p.paymentOrders(pay)
	p.mutex.Unlock()
	if err != nil {
		return err
	}
	mgr := p.stp.GetWalletMgr()
	known := func() bool {
		raw, err := p.stp.GetIndexerClient().GetRawTx(pay.TxID)
		if err != nil {
			return false
		}
		tx, err := DecodeMsgTx(raw)
		if err != nil || tx.TxID() != pay.TxID {
			return false
		}
		raw, err = p.stp.GetIndexerClient_SatsNet().GetRawTx(pay.Descend)
		if err != nil {
			return false
		}
		tx2, err := DecodeMsgTx_SatsNet(raw)
		return err == nil && tx2.TxID() == pay.Descend
	}
	if known() {
		return p.finishPayment(pay.TxID, 0)
	}
	if len(pay.Request) != 0 {
		if !p.resv.LocalIsInitiator() || !slices.Equal(pay.Peer, p.RemotePubKey) {
			return fmt.Errorf("withdrawal peer changed")
		}
		_, err = mgr.requestPaymentSign(p.localWallet, pay.Peer, "contract", p.ChannelAddr, pay.Request)
		if !known() {
			if err != nil {
				return err
			}
			return fmt.Errorf("waiting for withdrawal %s", pay.TxID)
		}
	} else {
		main, err := DecodeMsgTx(pay.Bitcoin[len(pay.Bitcoin)-1])
		if err != nil || main.TxID() != pay.TxID {
			return fmt.Errorf("invalid saved withdrawal")
		}
		tx2, err := DecodeMsgTx_SatsNet(pay.Satsnet[0])
		if err != nil || tx2.TxID() != pay.Descend {
			return fmt.Errorf("invalid saved deanchor")
		}
		if _, err = p.stp.GetIndexerClient_SatsNet().GetRawTx(pay.Descend); err != nil {
			if _, err = p.stp.BroadcastTx_SatsNet(tx2); err != nil {
				return err
			}
		}
		var txs []*wire.MsgTx
		for _, raw := range pay.Bitcoin {
			tx, err := DecodeMsgTx(raw)
			if err != nil {
				return err
			}
			if _, err = p.stp.GetIndexerClient().GetRawTx(tx.TxID()); err != nil {
				txs = append(txs, tx)
			}
		}
		if len(txs) > 0 {
			if err = mgr.BroadcastTxs(txs); err != nil {
				return err
			}
		}
	}
	return p.finishPayment(pay.TxID, 0)
}

func (p *SwapContractRuntime) paymentOrders(pay *pendingPayment) (*DealInfo, []*InvokeItem, error) {
	expected, items, err := p.withdrawalByIDsLocked(&DealInfo{ItemIDs: pay.IDs, Height: pay.Height, InvokeCount: pay.Count})
	if err != nil {
		return nil, nil, err
	}
	for i, item := range items {
		if pay.Sources[i] != item.InUtxo {
			return nil, nil, fmt.Errorf("withdrawal source changed for order %d", item.Id)
		}
	}
	return expected, items, nil
}

package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type rgb11PayoutKey struct{}

// These receipts let a second pool owner independently admit inventory that
// arrived through a private-channel exit. A source's public RGB11 history and
// exact canonical mapping/burn lineage are sufficient; private channel state
// and revocation material are never sent to the public-contract counterparty.
func (p *Manager) rgb11ContractSigningReceipts(ctx context.Context, local common.Wallet,
	channel string, bitcoin *wire.MsgTx, previous *txscript.MultiPrevOutFetcher) ([]*RGB11ChannelSettlementReceipt, error) {
	var receipts []*RGB11ChannelSettlementReceipt
	check, _ := ctx.Value(rgb11PayoutKey{}).(*rgb11PayoutCheck)
	if check != nil && check.txID != bitcoin.TxID() {
		return nil, ErrRGB11Inconsistent
	}
	script, err := GetPkScriptFromAddress(channel)
	if err != nil {
		return nil, err
	}
	for _, input := range bitcoin.TxIn {
		output := previous.FetchPrevOutput(input.PreviousOutPoint)
		if output == nil {
			return nil, fmt.Errorf("RGB11 signing input has no authenticated prevout")
		}
		if !bytes.Equal(output.PkScript, script) {
			continue
		}
		source, err := p.loadRGB11ChannelSource(channel, input.PreviousOutPoint.String())
		if errors.Is(err, indexer.ErrKeyNotFound) {
			continue // Plain pool fee inputs have no RGB11 inventory record.
		}
		if err != nil {
			return nil, err
		}
		if !poolHasReceipt(source) {
			continue // The original public deposit was delivered to both owners.
		}
		if check != nil {
			if err := check.consume(p, local, source, output.Value, output.PkScript); err != nil {
				return nil, err
			}
			receipts = append(receipts, rgb11SettlementReceipt(source))
			continue
		}
		receipt, err := p.ExportRGB11SettlementReceipt(ctx, local, channel, input.PreviousOutPoint.String())
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	if check != nil {
		if err := check.finish(); err != nil {
			return nil, err
		}
	}
	return receipts, nil
}

// The two existing callbacks run on a single request-local adapter. Neither
// the registered protocol nor the contract runtime keeps any payout state.
type rgb11SigningSettlement struct {
	rgb11STPProtocol
	check rgb11PayoutCheck
}

func signingSettlement(runtime ContractRuntime) stpProofBackedPublicSettlement {
	adapter := proofBackedPublicSettlement(runtime)
	if rgb, ok := adapter.(rgb11STPProtocol); ok {
		return &rgb11SigningSettlement{rgb11STPProtocol: rgb}
	}
	return adapter
}

func (s *rgb11SigningSettlement) registerSigningReceipts(p *ContractRuntimeBase, req *wwire.RemoteSignMoreData_Contract) error {
	return p.registerPayoutReceipts(req, &s.check)
}

func (s *rgb11SigningSettlement) verifyContractWithdrawal(p *ContractRuntimeBase,
	req *wwire.RemoteSignMoreData_Contract, descend *swire.MsgTx, deal *DealInfo) error {
	return p.verifyPayout(req, descend, deal, &s.check)
}

func (p *ContractRuntimeBase) registerRGB11SigningReceipts(req *wwire.RemoteSignMoreData_Contract) error {
	return p.registerPayoutReceipts(req, nil)
}

// Call after ordinary contract authorization and before reconstructing the
// transaction. Admission is limited to exact inputs of this signed request;
// an unrelated valid receipt cannot alter the contract's inventory here.
func (p *ContractRuntimeBase) registerPayoutReceipts(req *wwire.RemoteSignMoreData_Contract, check *rgb11PayoutCheck) error {
	material, err := rgbSignFromWire(req)
	if err != nil {
		return err
	}
	if len(material.Receipts) == 0 {
		return nil
	}
	if !p.rgb11PublicContract() || !material.PairedDescend || req.ContractURL != p.URL() || len(material.Receipts) > 64 {
		return fmt.Errorf("unexpected RGB11 contract settlement receipts")
	}
	var bitcoin *wire.MsgTx
	for _, item := range req.Tx {
		if item != nil && item.L1Tx && item.Reason == "" {
			if bitcoin != nil {
				return fmt.Errorf("RGB11 receipts require exactly one Bitcoin transaction")
			}
			var err error
			bitcoin, err = DecodeMsgTx(item.Tx)
			if err != nil {
				return err
			}
		}
	}
	if bitcoin == nil || len(material.Receipts) > len(bitcoin.TxIn) {
		return fmt.Errorf("RGB11 receipt has no corresponding Bitcoin input")
	}
	inputs := make(map[string]bool, len(bitcoin.TxIn))
	for _, input := range bitcoin.TxIn {
		inputs[input.PreviousOutPoint.String()] = true
	}
	ctx := context.Background()
	manager := p.stp.GetWalletMgr()
	if check != nil {
		check.channel = p.ChannelAddr
		check.epoch = manager.l1CarrierReorgEpoch.Load()
		check.branch = manager.poolReceiptBranch(check.channel)
		check.chains, err = manager.newSettlementChains(ctx, p.localWallet)
		if err != nil {
			return err
		}
	}
	for _, receipt := range material.Receipts {
		if receipt == nil || !inputs[receipt.SourceOutpoint] {
			return fmt.Errorf("unrelated or repeated RGB11 settlement receipt")
		}
		delete(inputs, receipt.SourceOutpoint)
		if check == nil {
			if err := manager.RegisterRGB11SettlementReceipt(ctx, p.localWallet, p.ChannelAddr, receipt); err != nil {
				return err
			}
			continue
		}
		source, err := manager.rgb11ChannelSourceFromReceipt(ctx, p.localWallet, check.channel, receipt)
		if err != nil {
			return err
		}
		validated, err := check.verifyReceipt(ctx, p.localWallet, source)
		if err != nil {
			return err
		}
		if err := check.chains.stable(); err != nil {
			return err
		}
		if err := check.currentBranch(manager); err != nil {
			return err
		}
		if err := manager.admitRGB11Source(ctx, p.localWallet, source, validated, false, check.epoch, check.branch); err != nil {
			return err
		}
	}
	if check != nil {
		check.bind(bitcoin.TxID())
	}
	return nil
}

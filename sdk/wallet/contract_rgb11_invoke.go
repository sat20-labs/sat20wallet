package wallet

import (
	"context"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

// ErrRGB11ContractRetry prevents a temporary proof or persistence failure
// from advancing the public contract's block cursor past an authenticated input.
var ErrRGB11ContractRetry = ErrL1InvokeRetry

var (
	_ stpProofBackedPublicSettlement = rgb11STPProtocol{}
	_ stpPublicAssetMetadata         = rgb11STPProtocol{}
	_ stpPublicTickerLookup          = rgb11STPProtocol{}
	_ stpPublicDepositLedger         = rgb11STPProtocol{}
)

// Materialization precedes the ledger cursor update and runtime mutex. RPC or
// proof failures remain retryable and cannot silently skip a deposit block.
func (protocol rgb11STPProtocol) preparePublicL1Invokes(p *ContractRuntimeBase, data *InvokeDataInBlock) error {
	if data == nil || !p.rgb11PublicContract() || p.stp == nil || p.stp.GetWalletMgr() == nil {
		return nil
	}
	p.mutex.RLock()
	process := p.EnableBlockL1 != INIT_ENABLE_BLOCK && data.Height >= p.EnableBlockL1 && data.Height > p.CurrBlockL1
	p.mutex.RUnlock()
	if !process {
		return nil
	}
	for _, invoke := range data.InvokeTxVect {
		if invoke == nil || invoke.Tx == nil || invoke.Address != p.ChannelAddr || invoke.Handled {
			continue
		}
		outpoint := fmt.Sprintf("%s:%d", invoke.Tx.TxID(), invoke.InvokeVout)
		var anchor *rgb11DepositHandoff
		receipt, err := p.stp.GetWalletMgr().materializeRGB11ContractInput(context.Background(), p.runtime, outpoint, data, invoke, &anchor)
		if errors.Is(err, ErrRGB11ContractInputNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: %s: %v", ErrRGB11ContractRetry, outpoint, err)
		}
		encoded, err := (&InvokeParam{Action: INVOKE_API_DEPOSIT}).Encode()
		if err != nil {
			return err
		}
		receipt.Output.UtxoId = indexer.ToUtxoId(data.Height, invoke.TxIndex, invoke.InvokeVout)
		invoke.authenticatedAssetInput = &authenticatedContractInput{
			protocol: protocol.Protocol(), contractURL: p.URL(), outpoint: outpoint,
			recipient: receipt.Recipient, invokeParam: string(encoded), output: receipt.Output, depositAnchor: anchor,
		}
		invoke.TxOutput, invoke.Invoker = receipt.Output, receipt.Recipient
		invoke.InvokeParam = &sindexer.ContractInvokeData{ContractPath: p.URL(), InvokeParam: encoded}
	}
	return nil
}

func (rgb11STPProtocol) reconcilePublicSettlements(p *ContractRuntimeBase) {
	p.reconcileRGB11ContractBlock()
}

func (rgb11STPProtocol) loadPublicInvokeOutput(p *ContractRuntimeBase, item *SwapHistoryItem) *TxOutput {
	source, err := p.stp.GetWalletMgr().loadRGB11ChannelSource(p.ChannelAddr, item.InUtxo)
	if err != nil || source == nil || source.Output == nil {
		return nil
	}
	output := source.Output.Clone()
	output.UtxoId = item.UtxoId
	return output
}

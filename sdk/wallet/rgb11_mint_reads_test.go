package wallet

import (
	"context"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

type mintReadEvidenceProbe struct {
	*coreE2EChain
	utxos map[string]int
}

func (p *mintReadEvidenceProbe) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	p.utxos[point]++
	return p.coreE2EChain.GetUTXO(point)
}

type mintReadIndexerProbe struct {
	*coreE2EL1Indexer
	lists  int
	txouts map[string]int
}

func (p *mintReadIndexerProbe) GetTxOutput(point string) (*TxOutput, error) {
	p.txouts[point]++
	return p.coreE2EL1Indexer.GetTxOutput(point)
}

func (p *mintReadIndexerProbe) GetUtxoListWithTicker(address string, name *indexer.AssetName) []*indexerwire.TxOutputInfo {
	p.lists++
	return p.coreE2EL1Indexer.GetUtxoListWithTicker(address, name)
}

func TestRGB11MintReusesReadsAndLoadsFeesOnlyWhenNeeded(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	for _, tc := range []struct {
		name              string
		rate              int64
		wantLists         int
		minConfs          uint8
		wantStatus        int
		mempool, wantFail bool
	}{
		{name: "self-funded", rate: 2, minConfs: 1},
		{name: "separate-fee-input", rate: 1000, minConfs: 1, wantLists: 1},
		{name: "higher-depth-needs-status", rate: 2, minConfs: 6, wantStatus: 1},
		{name: "higher-depth-insufficient", rate: 2, minConfs: 7, wantStatus: 1, wantFail: true},
		{name: "mempool-carrier-ineligible", rate: 2, minConfs: 1, mempool: true, wantFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			chain := newCoreE2EChain()
			rpc := &mintReadIndexerProbe{coreE2EL1Indexer: &coreE2EL1Indexer{chain: chain}, txouts: map[string]int{}}
			evidence := &mintReadEvidenceProbe{coreE2EChain: chain, utxos: map[string]int{}}
			issuerWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", GetChainParam())
			recipientWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", GetChainParam())
			chain.fund(t, issuerWallet.GetAddress(), 6)
			chain.fund(t, recipientWallet.GetAddress(), 2)
			issuer := newRGB11FlowManager(t, issuerWallet, rpc, evidence, 950)
			recipient := newRGB11FlowManager(t, recipientWallet, rpc, evidence, 951)
			issued, err := issuer.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "IFA", Ticker: "MINT", Name: "Mint test", Amounts: []uint64{100}, InflationAmounts: []uint64{900}})
			require.NoError(t, err)
			invoice, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID, AmountRaw: "30", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
			require.NoError(t, err)
			rpc.lists = 0
			clear(rpc.txouts)
			clear(evidence.utxos)
			control := issued.OutPoints[1]
			if tc.mempool {
				chain.outputs[control].UtxoId = indexer.INVALID_ID
			}
			prepared, err := issuer.rgbManager.PrepareRGB11Inflation(ctx, RGB11InflationRequest{Invoice: invoice.Invoice, FeeRate: tc.rate, MinConfirmations: tc.minConfs})
			require.Equal(t, tc.wantStatus, evidence.utxos[control])
			require.Equal(t, 1, rpc.txouts[control])
			if tc.wantFail {
				require.ErrorIs(t, err, ErrRGB11InsufficientBalance)
				require.Nil(t, prepared)
				require.Zero(t, rpc.lists)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, prepared)
			require.Equal(t, tc.wantLists, rpc.lists)
			if tc.wantLists == 0 {
				if tc.wantStatus == 0 {
					require.Empty(t, evidence.utxos)
				} else {
					require.Equal(t, map[string]int{control: tc.wantStatus}, evidence.utxos)
				}
				require.Equal(t, map[string]int{control: 1}, rpc.txouts)
			} else {
				require.Greater(t, len(rpc.txouts), 1)
			}
			require.Zero(t, chain.broadcastCount())
		})
	}
}

func TestRGB11SendReusesCarrierReadAndSkipsFeeLookup(t *testing.T) {
	old := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = old })
	ctx := context.Background()
	chain := newCoreE2EChain()
	rpc := &mintReadIndexerProbe{coreE2EL1Indexer: &coreE2EL1Indexer{chain: chain}, txouts: map[string]int{}}
	evidence := &mintReadEvidenceProbe{coreE2EChain: chain, utxos: map[string]int{}}
	senderWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", GetChainParam())
	recipientWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", GetChainParam())
	chain.fund(t, senderWallet.GetAddress(), 2)
	sender := newRGB11FlowManager(t, senderWallet, rpc, evidence, 950)
	recipient := newRGB11FlowManager(t, recipientWallet, rpc, evidence, 951)
	issued, err := sender.rgbManager.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "SND", Name: "Send reads test", Amounts: []uint64{100}})
	require.NoError(t, err)
	invoice, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID, AmountRaw: "30", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	rpc.lists = 0
	clear(rpc.txouts)
	clear(evidence.utxos)

	prepared, err := sender.rgbManager.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Equal(t, map[string]int{issued.OutPoints[0]: 1}, evidence.utxos)
	require.Equal(t, map[string]int{issued.OutPoints[0]: 1}, rpc.txouts)
	require.Zero(t, rpc.lists)
	require.Zero(t, chain.broadcastCount())
}

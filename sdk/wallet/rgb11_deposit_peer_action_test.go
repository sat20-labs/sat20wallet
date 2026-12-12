package wallet

import (
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

func TestRGB11DepositAnchorCannotFallBackThroughPeerAction(t *testing.T) {
	f := newRGB11RawFixture(t, false)
	manager := f.manager
	manager.l2IndexerClient = &IndexerRPCClientMgr{active: &anchorHeightClient{height: int64(GetChainParam_SatsNet().POSV2Height)}}
	core, _ := btcec.PrivKeyFromBytes([]byte{81})
	peer, _ := btcec.PrivKeyFromBytes([]byte{83})
	redeem, channel, err := GetP2WSHscript(core.PubKey().SerializeCompressed(), peer.PubKey().SerializeCompressed())
	require.NoError(t, err)
	dest, err := GetP2TRpkScript(peer.PubKey())
	require.NoError(t, err)
	contract := NewSwapContractRuntime(manager)
	contract.Contract.GetContractBase().AssetName = f.asset.AssetName
	contract.redeemScript = redeem
	contract.ChannelAddr, err = AddrFromPkScript_SatsNet(channel)
	require.NoError(t, err)
	asset := indexer.AssetInfo{Name: f.asset.AssetName, Amount: *indexer.NewDefaultDecimal(10)}
	more, err := EncodeInvokeResultMore(80, []int64{1})
	require.NoError(t, err)
	invoice, err := UnsignedContractResultInvoice(contract.URL(), INVOKE_RESULT_DEPOSIT, more)
	require.NoError(t, err)
	memo, err := sindexer.NullDataScript(sindexer.CONTENT_TYPE_INVOKERESULT, invoice)
	require.NoError(t, err)

	// The anchor has a real signature and native envelope from the issued
	// RGB fixture, but no authenticated received source for this contract.
	// Its invoice and outputs are otherwise suitable for the generic path;
	// the outer Reason is deliberately empty, not "ascend".
	anchor := swire.NewMsgTx(swire.TxVersion)
	assets := swire.TxAssets{asset}
	script, err := sindexer.StandardAnchorScriptWithSig(f.source, redeem, 0, assets, nil)
	require.NoError(t, err)
	anchor.AddTxIn(&swire.TxIn{PreviousOutPoint: *swire.NewOutPoint(&chainhash.Hash{}, swire.AnchorTxOutIndex),
		Sequence: swire.AnchorTxOutIndex, SignatureScript: script})
	anchor.AddTxOut(swire.NewTxOut(0, assets, dest))
	anchor.AddTxOut(swire.NewTxOut(0, nil, memo))
	require.NotNil(t, f.asset.Receipt)
	issued, err := manager.rgbManager.projectionStore.LoadObject(f.asset.Receipt.ConsignmentHash)
	require.NoError(t, err)
	proof, err := nativeproof.BuildRGB11(issued, nil)
	require.NoError(t, err)
	require.NoError(t, sindexer.SetNativeAssetProof(anchor, proof))
	_, err = signAnchorTx(anchor, true, func(message []byte) ([]byte, error) {
		return ecdsa.Sign(core, chainhash.HashB(message)).Serialize(), nil
	})
	require.NoError(t, err)
	_, _, err = CheckAnchorTxSig(anchor, true)
	require.NoError(t, err)
	ordinaryDeal, err := contract.genSendInfoFromTx_SatsNet(anchor, false)
	require.NoError(t, err, "the generic parser would accept the anchor's ordinary-looking outputs and memo")
	require.Equal(t, INVOKE_RESULT_DEPOSIT, ordinaryDeal.Reason)
	require.NotEmpty(t, ordinaryDeal.SendInfo)

	send := func(action string, tx *swire.MsgTx) (any, error) {
		raw, err := EncodeMsgTx_SatsNet(tx)
		require.NoError(t, err)
		return contract.AllowPeerAction(wwire.STP_ACTION_SIGN, &wwire.RemoteSignMoreData_Contract{
			Action: action, ContractURL: contract.URL(), Tx: []*wwire.TxSignInfo{{Tx: raw, NotSign: true}},
		})
	}
	result, err := send(INVOKE_API_DEPOSIT, anchor)
	require.ErrorIs(t, err, indexer.ErrKeyNotFound, "preserve the strict received-source failure rather than crediting an ordinary transfer")
	require.Nil(t, result)
	result, err = send(INVOKE_API_WITHDRAW, anchor)
	require.ErrorContains(t, err, "matching deposit action", "an untrusted action cannot force the ordinary parser")
	require.Nil(t, result)
	// The digest output still identifies the strict route if the
	// transported proof witness and the claimed RGB output were stripped.
	damaged := anchor.Copy()
	damaged.TxIn[0].Witness = nil
	damaged.TxOut[0].Assets = nil
	result, err = send(INVOKE_API_DEPOSIT, damaged)
	require.ErrorContains(t, err, "native proof requires one committed witness")
	require.Nil(t, result)

	pool := NewLaunchPoolContractRuntime(manager)
	pool.AssetName, pool.ChannelAddr = f.asset.AssetName, contract.ChannelAddr
	raw, err := EncodeMsgTx_SatsNet(anchor)
	require.NoError(t, err)
	launch := func(action string) (any, error) {
		return pool.AllowPeerAction(wwire.STP_ACTION_SIGN, &wwire.RemoteSignMoreData_Contract{
			Action: action, ContractURL: pool.URL(), Tx: []*wwire.TxSignInfo{{Tx: raw, NotSign: true}},
		})
	}
	result, err = launch(INVOKE_API_WITHDRAW)
	require.ErrorContains(t, err, "matching installation action")
	require.Nil(t, result)
	pool.HasRun = 1
	result, err = launch(INVOKE_API_DEPOSIT)
	require.ErrorContains(t, err, "matching installation action", "an already installed pool must not use ordinary fallback for a new native anchor")
	require.Nil(t, result)

	ordinary := swire.NewMsgTx(swire.TxVersion)
	ordinary.AddTxIn(swire.NewTxIn(swire.NewOutPoint(&chainhash.Hash{}, 1), nil, nil))
	ordinary.AddTxOut(swire.NewTxOut(0, assets, dest))
	ordinary.AddTxOut(swire.NewTxOut(0, nil, memo))
	result, err = send(INVOKE_API_DEPOSIT, ordinary)
	require.NoError(t, err, "a genuine non-anchor transfer preserves the prior ordinary result path")
	deal, ok := result.(*DealInfo)
	require.True(t, ok)
	require.Equal(t, INVOKE_RESULT_DEPOSIT, deal.Reason)
	require.Empty(t, deal.assetDepositDispatch)
}

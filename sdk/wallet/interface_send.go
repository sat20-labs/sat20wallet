package wallet

import (
	"fmt"
	"math"
	"math/big"
	"sort"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"

	sbtcutil "github.com/sat20-labs/satoshinet/btcutil"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"

	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"

	"github.com/sat20-labs/indexer/indexer/runes/runestone"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

const (
	ERR_NO_ASSETS        string = "no assets"
	ERR_NO_ENOUGH_ASSETS string = "no enough assets"

	ERR_NO_SATS        string = "no plain sats"
	ERR_NO_ENOUGH_SATS string = "no enough plain sats"
)

func (p *Manager) confirmedUtxoAfterHeight(utxoId uint64, maxConfirmedInputHeight int) bool {
	if maxConfirmedInputHeight <= 0 || utxoId == 0 {
		return false
	}
	height, _, _ := indexer.FromUtxoId(utxoId)
	return height > maxConfirmedInputHeight
}

// 发送给多个地址不同数量资产
func (p *Manager) BatchSendAssetsV2_SatsNet(destAddr []string,
	assetName string, amtVect []string, memo []byte) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("transfer", "batch_send_l2", "Batch send L2 asset")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}

	name := ParseAssetString(assetName)
	if name == nil {
		return "", fmt.Errorf("invalid asset name %s", assetName)
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(name)
	if tickerInfo == nil {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}

	var totalAmt *Decimal
	var destAmt []*Decimal
	for _, amt := range amtVect {
		dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
		if err != nil {
			return "", err
		}
		if dAmt.Sign() <= 0 {
			return "", fmt.Errorf("invalid amount %s", amt)
		}
		destAmt = append(destAmt, dAmt)
		if totalAmt == nil {
			totalAmt = dAmt
		} else {
			totalAmt = totalAmt.Add(dAmt)
		}
	}

	utxos, fees, err := p.GetUtxosWithAssetV2_SatsNet("", DEFAULT_FEE_SATSNET, totalAmt, name, nil)
	if err != nil {
		return "", err
	}

	tx, prevFetcher, err := p.BuildBatchSendTx_SatsNet("", destAddr, name, destAmt, utxos, fees, memo)
	if err != nil {
		return "", err
	}

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}

	PrintJsonTx_SatsNet(tx, "batchSendAssetsV2_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("batchSendAssetsV2_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

// 构建tx，发送给多个地址不同数量的资产，只发送资产（可以是白聪）
func (p *Manager) BuildBatchSendTx_SatsNet(localAddress string, destAddr []string,
	assetName *swire.AssetName, destAmt []*Decimal, utxos, fees []string, memo []byte) (*swire.MsgTx, *stxscript.MultiPrevOutFetcher, error) {
	if localAddress == "" {
		localAddress = p.wallet.GetAddress()
	}

	if len(destAddr) != len(destAmt) {
		return nil, nil, fmt.Errorf("the length of address and amount should be equal")
	}
	if len(destAddr) == 0 {
		return nil, nil, fmt.Errorf("the lenght of address is 0")
	}
	if len(utxos) == 0 {
		return nil, nil, fmt.Errorf("the lenght of utxos is 0")
	}

	tickerInfo := p.getSendTickerInfo_SatsNet(assetName)
	if tickerInfo == nil {
		return nil, nil, fmt.Errorf("can't get ticker %s info", assetName)
	}

	var destPkScript [][]byte
	for _, str := range destAddr {
		pkScript, err := GetPkScriptFromAddress(str)
		if err != nil {
			return nil, nil, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", str, err)
		}

		destPkScript = append(destPkScript, pkScript)
	}

	tx := swire.NewMsgTx(swire.TxVersion)

	fee := indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET)

	p.utxoLockerL2.Reload(localAddress)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	value := int64(0)
	var assetAmt *Decimal
	var changePkScript []byte
	allUtxos := append(utxos, fees...)
	for i, utxo := range allUtxos {
		if p.utxoLockerL2.IsLocked(utxo) {
			return nil, nil, fmt.Errorf("utxo %s is locked", utxo)
		}
		txOut, err := p.l2IndexerClient.GetTxOutput(utxo)
		if err != nil {
			return nil, nil, fmt.Errorf("GetTxOutput %s failed, %v", utxo, err)
		}
		output := OutputToSatsNet(txOut)
		outpoint := output.OutPoint()

		value += output.Value()
		assetAmt = assetAmt.Add(output.GetAsset(assetName))
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &output.OutValue)
		input.Merge(output)
		if i+1 == len(allUtxos) {
			changePkScript = txOut.OutValue.PkScript
		}
	}

	for i, pkScript := range destPkScript {
		var sendAsset *swire.AssetInfo
		if !destAmt[i].IsZero() {
			sendAsset = &swire.AssetInfo{
				Name:       *assetName,
				Amount:     *destAmt[i],
				BindingSat: uint32(tickerInfo.N),
			}
		}

		outValue := GetBindingSatNum(destAmt[i], tickerInfo.N)
		txOut := swire.NewTxOut(outValue, GenTxAssetsFromAssetInfo(sendAsset), pkScript)
		tx.AddTxOut(txOut)
		err := input.SubAsset(sendAsset)
		if err != nil {
			return nil, nil, err
		}
	}

	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *fee,
		BindingSat: 1,
	}
	err := input.SubAsset(&feeAsset)
	if err != nil {
		return nil, nil, err
	}

	SplitChangeAsset(&input, changePkScript, tx)
	if len(memo) > 0 {
		txOut2 := swire.NewTxOut(0, nil, memo)
		tx.AddTxOut(txOut2)
	}

	return tx, prevFetcher, nil
}

// 发送给不同地址不同数量的资产和白聪，资产只能同一种
func (p *Manager) BatchSendAssetsV3_SatsNet(dest []*SendAssetInfo,
	assetName string, memo []byte) (string, error) {
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}

	name := ParseAssetString(assetName)
	if name == nil {
		return "", fmt.Errorf("invalid asset name %s", assetName)
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(name)
	if tickerInfo == nil {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}

	var totalValue int64
	var totalAmt *Decimal
	for _, item := range dest {
		totalAmt = totalAmt.Add(item.AssetAmt)
		totalValue += item.Value
	}

	var err error
	var utxos, fees []string
	utxos, fees, err = p.GetUtxosWithAssetV2_SatsNet("", totalValue, totalAmt, name, nil)
	if err != nil {
		return "", err
	}

	tx, prevFetcher, err := p.BuildBatchSendTxV2_SatsNet("", dest, name, utxos, fees, memo)
	if err != nil {
		Log.Errorf("buildBatchSendTxV2_SatsNet failed. %v", err)
		return "", err
	}

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}
	PrintJsonTx_SatsNet(tx, "batchSendAssetsV2_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("batchSendAssetsV2_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

// 构建tx，从本地地址或者通道地址，发送资产到指定的地址列表，包括白聪和资产。资产只能一种。
func (p *Manager) BuildBatchSendTxV2_SatsNet(localAddress string, dest []*SendAssetInfo,
	assetName *swire.AssetName, utxos, fees []string, memo []byte) (*swire.MsgTx, *stxscript.MultiPrevOutFetcher, error) {
	if localAddress == "" {
		localAddress = p.wallet.GetAddress()
	}
	if len(dest) == 0 {
		return nil, nil, fmt.Errorf("the lenght of address is 0")
	}
	var destPkScript [][]byte
	for _, d := range dest {
		if d.AssetName != nil {
			if d.AssetName.String() != assetName.String() {
				return nil, nil, fmt.Errorf("the asset name is not equal")
			}
		}
		pkScript, err := GetPkScriptFromAddress(d.Address)
		if err != nil {
			return nil, nil, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", d.Address, err)
		}

		destPkScript = append(destPkScript, pkScript)
	}

	tickerInfo := p.getSendTickerInfo_SatsNet(assetName)
	if tickerInfo == nil {
		return nil, nil, fmt.Errorf("can't get ticker %s info", assetName)
	}

	tx := swire.NewMsgTx(swire.TxVersion)

	fee := indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET)

	p.utxoLockerL2.Reload(localAddress)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet

	var assetAmt *Decimal
	var changePkScript []byte
	allUtxos := append(utxos, fees...)
	for i, utxo := range allUtxos {
		if p.utxoLockerL2.IsLocked(utxo) {
			return nil, nil, fmt.Errorf("utxo %s is locked", utxo)
		}
		txOut, err := p.l2IndexerClient.GetTxOutput(utxo)
		if err != nil {
			return nil, nil, fmt.Errorf("GetTxOutput %s failed, %v", utxo, err)
		}
		output := OutputToSatsNet(txOut)
		outpoint := output.OutPoint()

		assetAmt = assetAmt.Add(output.GetAsset(assetName))
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &output.OutValue)
		input.Merge(output)
		if i+1 == len(allUtxos) {
			changePkScript = txOut.OutValue.PkScript
		}
	}

	for i, pkScript := range destPkScript {
		var sendAsset *swire.AssetInfo
		if !dest[i].AssetAmt.IsZero() {
			sendAsset = &swire.AssetInfo{
				Name:       *assetName,
				Amount:     *dest[i].AssetAmt,
				BindingSat: uint32(tickerInfo.N),
			}
		}

		outValue := dest[i].Value + indexer.GetBindingSatNum(dest[i].AssetAmt, uint32(tickerInfo.N))
		txOut := swire.NewTxOut(outValue, GenTxAssetsFromAssetInfo(sendAsset), pkScript)
		tx.AddTxOut(txOut)
		output := sindexer.GenerateTxOutput(tx, len(tx.TxOut)-1)
		err := input.Subtract(output)
		if err != nil {
			return nil, nil, err
		}
	}

	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *fee,
		BindingSat: 1,
	}
	err := input.SubAsset(&feeAsset)
	if err != nil {
		return nil, nil, err
	}

	SplitChangeAsset(&input, changePkScript, tx)
	if len(memo) > 0 {
		txOut2 := swire.NewTxOut(0, nil, memo)
		tx.AddTxOut(txOut2)
	}

	return tx, prevFetcher, nil
	//return nil, nil, fmt.Errorf("not implemented")
}

func SplitChangeAsset(input *TxOutput_SatsNet, changePkScript []byte, tx *swire.MsgTx) {
	if !input.Zero() {
		// 分离所有资产
		bindingSat := int64(0)
		txouts := make([]*swire.TxOut, 0)
		for _, asset := range input.OutValue.Assets {
			if asset.Amount.Sign() > 0 {
				value := indexer.GetBindingSatNum(&asset.Amount, asset.BindingSat)
				bindingSat += value
				txOut := swire.NewTxOut(value, swire.TxAssets{asset}, changePkScript)
				txouts = append(txouts, txOut)
			}
		}
		if bindingSat > input.OutValue.Value {
			// 可能因为历史的原因，有一些utxo聪不足，需要为这些utxo补充聪，所以这里不做任何事
			txOut1 := swire.NewTxOut(input.Value(), input.OutValue.Assets, changePkScript)
			tx.AddTxOut(txOut1)
		} else {
			for _, txOut := range txouts {
				tx.AddTxOut(txOut)
			}
			if input.OutValue.Value-bindingSat > 0 {
				txOut := swire.NewTxOut(input.OutValue.Value-bindingSat, nil, changePkScript)
				tx.AddTxOut(txOut)
			}
		}
	}
}

// 发送资产到一个地址上，拆分n个输出
func (p *Manager) BatchSendAssets_SatsNet(destAddr string,
	assetName string, amt string, n int) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("transfer", "split_send_l2", "Split L2 asset")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if n <= 0 {
		return "", fmt.Errorf("batch output count must be positive")
	}

	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	name := ParseAssetString(assetName)
	if name == nil {
		return "", fmt.Errorf("invalid asset name %s", assetName)
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(name)
	if tickerInfo == nil {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", err
	}
	if dAmt.Sign() <= 0 {
		return "", fmt.Errorf("invalid amt")
	}
	totalAmt := dAmt.Clone()
	totalAmt = totalAmt.MulBigInt(big.NewInt(int64(n)))

	address := p.wallet.GetAddress()
	outputs := p.l2IndexerClient.GetUtxoListWithTicker(address, name)
	if len(outputs) == 0 {
		Log.Errorf("no asset %s", assetName)
		return "", fmt.Errorf("no asset %s", assetName)
	}

	Log.Infof("SendAssets_SatsNet %s %s", assetName, amt)
	tx := swire.NewMsgTx(swire.TxVersion)

	addr, err := sbtcutil.DecodeAddress(destAddr, GetChainParam_SatsNet())
	if err != nil {
		return "", err
	}
	pkScript, err := stxscript.PayToAddrScript(addr)
	if err != nil {
		return "", err
	}

	fee := indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET)
	expectedAmt := totalAmt.Clone()
	if indexer.IsPlainAsset(name) {
		expectedAmt = expectedAmt.Add(fee)
	}

	usedUtxos := make(map[string]bool)
	p.utxoLockerL2.Reload(address)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	value := int64(0)
	var assetAmt *Decimal
	for _, out := range outputs {
		if p.utxoLockerL2.IsLocked(out.OutPoint) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(out)
		outpoint := output.OutPoint()
		txOut := output.OutValue

		value += out.Value
		assetAmt = assetAmt.Add(output.GetAsset(name))
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &txOut)
		input.Merge(output)
		usedUtxos[out.OutPoint] = true

		if assetAmt.Cmp(expectedAmt) >= 0 {
			break
		}
	}
	if assetAmt.Cmp(expectedAmt) < 0 {
		return "", fmt.Errorf("not enough asset %s", assetName)
	}

	var feeOutputs []*indexerwire.TxOutputInfo
	if !indexer.IsPlainAsset(name) {
		feeValue := input.GetPlainSat()
		if feeValue < DEFAULT_FEE_SATSNET {
			feeOutputs = p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
			if len(feeOutputs) == 0 {
				Log.Errorf("no plain sats")
				return "", fmt.Errorf("no plain sats")
			}

			for _, out := range feeOutputs {
				if p.utxoLockerL2.IsLocked(out.OutPoint) {
					continue
				}
				_, ok := usedUtxos[out.OutPoint]
				if ok {
					continue
				}
				output := OutputInfoToOutput_SatsNet(out)
				outpoint := output.OutPoint()
				txOut := output.OutValue

				feeValue += out.Value
				txIn := swire.NewTxIn(outpoint, nil, nil)
				tx.AddTxIn(txIn)
				prevFetcher.AddPrevOut(*outpoint, &txOut)
				input.Merge(output)

				if feeValue >= DEFAULT_FEE_SATSNET {
					break
				}
			}

			if feeValue < DEFAULT_FEE_SATSNET {
				return "", fmt.Errorf("no enough fee")
			}
		}
	}

	sendAsset := swire.AssetInfo{
		Name:       *name,
		Amount:     *dAmt,
		BindingSat: uint32(p.getBindingSat(name)),
	}
	outValue := GetBindingSatNum(dAmt, tickerInfo.N)
	txOut := swire.NewTxOut(outValue, GenTxAssetsFromAssetInfo(&sendAsset), pkScript)
	for i := 0; i < n; i++ {
		tx.AddTxOut(txOut)
		err = input.SubAsset(&sendAsset)
		if err != nil {
			return "", err
		}
	}

	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *fee,
		BindingSat: 1,
	}
	err = input.SubAsset(&feeAsset)
	if err != nil {
		return "", err
	}

	changePkScript, err := GetP2TRpkScript(p.wallet.GetPaymentPubKey())
	if err != nil {
		return "", err
	}
	SplitChangeAsset(&input, changePkScript, tx)

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}

	PrintJsonTx_SatsNet(tx, "BatchSendAssets_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

// 发送资产到一个地址上
func (p *Manager) SendAssets_SatsNet(destAddr string,
	assetName string, amt string, memo []byte) (opValue0 *swire.MsgTx, opErr error) {
	opLogID := p.beginWalletLog("transfer", "send_asset_l2", "Send L2 asset", map[string]string{"destination": destAddr, "asset": assetName, "amount": amt})
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	return p.sendAssets_SatsNet(destAddr, assetName, amt, memo, true)
}

// 发送资产到一个地址上
func (p *Manager) sendAssets_SatsNet(destAddr string,
	assetName string, amt string, memo []byte, autoAdjust bool) (*swire.MsgTx, error) {
	w := p.GetWallet()
	if w == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}
	name := ParseAssetString(assetName)
	if name == nil {
		return nil, fmt.Errorf("invalid asset name %s", assetName)
	}
	tickerInfo := p.getSendTickerInfo_SatsNet(name)
	if tickerInfo == nil {
		return nil, fmt.Errorf("can't get ticker %s info", assetName)
	}
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return nil, err
	}
	if dAmt.Sign() <= 0 {
		return nil, fmt.Errorf("invalid amt")
	}
	if !IsValidNullData_SatsNet(memo) {
		return nil, fmt.Errorf("invalid length of null data %d", len(memo))
	}

	address := w.GetAddress()
	outputs := p.l2IndexerClient.GetUtxoListWithTicker(address, name)
	if len(outputs) == 0 {
		Log.Errorf("no asset %s", assetName)
		return nil, fmt.Errorf("no asset %s", assetName)
	}

	Log.Infof("SendAssets_SatsNet %s %s", assetName, amt)
	tx := swire.NewMsgTx(swire.TxVersion)

	addr, err := sbtcutil.DecodeAddress(destAddr, GetChainParam_SatsNet())
	if err != nil {
		return nil, err
	}
	pkScript, err := stxscript.PayToAddrScript(addr)
	if err != nil {
		return nil, err
	}

	fee := indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET)
	expectedAmt := dAmt.Clone()
	if indexer.IsPlainAsset(name) {
		expectedAmt = expectedAmt.Add(fee)
	}

	p.utxoLockerL2.Reload(address)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	var assetAmt *Decimal
	usedUtxos := make(map[string]bool)
	for _, out := range outputs {
		if p.utxoLockerL2.IsLocked(out.OutPoint) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(out)
		outpoint := output.OutPoint()
		txOut := output.OutValue

		assetAmt = assetAmt.Add(output.GetAsset(name))
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &txOut)
		input.Merge(output)
		usedUtxos[out.OutPoint] = true

		if assetAmt.Cmp(expectedAmt) >= 0 {
			break
		}
	}
	if assetAmt.Cmp(expectedAmt) < 0 {
		if autoAdjust && indexer.IsPlainAsset(name) && assetAmt.Cmp(dAmt) == 0 {
			// 调整输出 转移全部，微调下dAmt
			dAmt = dAmt.Sub(fee)
		} else {
			return nil, fmt.Errorf("not enough asset %s", assetName)
		}
	}

	var feeOutputs []*indexerwire.TxOutputInfo
	if !indexer.IsPlainAsset(name) {
		feeValue := input.GetPlainSat()
		if feeValue < DEFAULT_FEE_SATSNET {
			feeOutputs = p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
			if len(feeOutputs) == 0 {
				Log.Errorf("no plain sats")
				return nil, fmt.Errorf("no plain sats")
			}

			for _, out := range feeOutputs {
				if p.utxoLockerL2.IsLocked(out.OutPoint) {
					continue
				}
				_, ok := usedUtxos[out.OutPoint]
				if ok {
					continue
				}
				output := OutputInfoToOutput_SatsNet(out)
				outpoint := output.OutPoint()
				txOut := output.OutValue

				feeValue += out.Value
				txIn := swire.NewTxIn(outpoint, nil, nil)
				tx.AddTxIn(txIn)
				prevFetcher.AddPrevOut(*outpoint, &txOut)
				input.Merge(output)

				if feeValue >= DEFAULT_FEE_SATSNET {
					break
				}
			}

			if feeValue < DEFAULT_FEE_SATSNET {
				return nil, fmt.Errorf("no enough fee")
			}
		}
	}

	sendAsset := swire.AssetInfo{
		Name:       *name,
		Amount:     *dAmt,
		BindingSat: uint32(p.getBindingSat(name)),
	}
	outValue := GetBindingSatNum(dAmt, tickerInfo.N)
	txOut := swire.NewTxOut(outValue, GenTxAssetsFromAssetInfo(&sendAsset), pkScript)
	tx.AddTxOut(txOut)

	err = input.SubAsset(&sendAsset)
	if err != nil {
		return nil, err
	}
	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *fee,
		BindingSat: 1,
	}
	err = input.SubAsset(&feeAsset)
	if err != nil {
		return nil, err
	}

	changePkScript, err := GetP2TRpkScript(w.GetPaymentPubKey())
	if err != nil {
		return nil, err
	}
	SplitChangeAsset(&input, changePkScript, tx)

	// attached data
	if memo != nil {
		if len(memo) > stxscript.MaxDataCarrierSize {
			return nil, fmt.Errorf("attached data too large")
		}
		txOut3 := swire.NewTxOut(0, nil, memo)
		tx.AddTxOut(txOut3)
	}

	// sign
	tx, err = SignTxWithWallet_SatsNet(w, tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return nil, err
	}

	PrintJsonTx_SatsNet(tx, "SendAssets_SatsNet")

	_, err = p.broadcastTxSatsNetWithScopes(tx, p.satsNetWalletBroadcastScopes(w, tx, prevFetcher))
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet failed. %v", err)
		return nil, err
	}

	return tx, nil
}

// 发送一个op_return，只支付网络费
func (p *Manager) SendNullData_SatsNet(memo []byte) (string, error) {

	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}

	if len(memo) == 0 {
		return "", fmt.Errorf("empty data")
	}

	if !IsValidNullData_SatsNet(memo) {
		return "", fmt.Errorf("invalid length of null data %d", len(memo))
	}

	address := p.wallet.GetAddress()
	tx := swire.NewMsgTx(swire.TxVersion)
	fee := indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET)
	p.utxoLockerL2.Reload(address)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	feeValue := int64(0)
	feeOutputs := p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	for _, out := range feeOutputs {
		if p.utxoLockerL2.IsLocked(out.OutPoint) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(out)
		outpoint := output.OutPoint()
		txOut := output.OutValue

		feeValue += output.GetPlainSat()
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &txOut)
		input.Merge(output)

		if feeValue >= DEFAULT_FEE_SATSNET {
			break
		}
	}

	if feeValue < DEFAULT_FEE_SATSNET {
		return "", fmt.Errorf("no enough fee")
	}

	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *fee,
		BindingSat: 1,
	}
	err := input.SubAsset(&feeAsset)
	if err != nil {
		return "", err
	}

	if !input.Zero() {
		changePkScript, err := GetP2TRpkScript(p.wallet.GetPaymentPubKey())
		if err != nil {
			return "", err
		}
		txOut0 := swire.NewTxOut(input.Value(), input.OutValue.Assets, changePkScript)
		tx.AddTxOut(txOut0)
	}

	txOut1 := swire.NewTxOut(0, nil, memo)
	tx.AddTxOut(txOut1)

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}

	PrintJsonTx_SatsNet(tx, "SendNulData_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

// 发送utxo
func (p *Manager) SendUtxos_SatsNet(destAddr string,
	utxos []string, memo []byte) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("transfer", "send_utxos_l2", "Send L2 UTXOs", map[string]string{"destination": destAddr})
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	if !IsValidNullData_SatsNet(memo) {
		return "", fmt.Errorf("invalid length of null data %d", len(memo))
	}

	var pkScript []byte
	addr, err := sbtcutil.DecodeAddress(destAddr, GetChainParam_SatsNet())
	if err != nil {
		return "", err
	}
	pkScript, err = stxscript.PayToAddrScript(addr)
	if err != nil {
		return "", err
	}

	tx := swire.NewMsgTx(swire.TxVersion)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	plainSats := int64(0)
	for _, utxo := range utxos {
		txOut, err := p.l2IndexerClient.GetTxOutput(utxo)
		if err != nil {
			return "", fmt.Errorf("GetTxOutput %s failed, %v", utxo, err)
		}
		txOut_SatsNet := OutputToSatsNet(txOut)
		outpoint := txOut_SatsNet.OutPoint()

		plainSats += txOut_SatsNet.GetPlainSat()

		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &txOut_SatsNet.OutValue)
		input.Merge(txOut_SatsNet)
	}
	if plainSats < DEFAULT_FEE_SATSNET {
		return "", fmt.Errorf("not enough plain sats for fee %d", plainSats)
	}

	_, feeChange, err := input.Split(&ASSET_PLAIN_SAT, DEFAULT_FEE_SATSNET, nil)
	if err != nil {
		return "", err
	}

	txOut0 := swire.NewTxOut(feeChange.Value(), feeChange.OutValue.Assets, pkScript)
	tx.AddTxOut(txOut0)

	// attached data
	if memo != nil {
		if len(memo) > stxscript.MaxDataCarrierSize {
			return "", fmt.Errorf("attached data too large")
		}
		txOut1 := swire.NewTxOut(0, nil, memo)
		tx.AddTxOut(txOut1)
	}

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}

	PrintJsonTx_SatsNet(tx, "SendUtxos_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

// 同时发送资产和聪，资产可以是聪
func (p *Manager) SendAssetsV3_SatsNet(destAddr string,
	assetName string, amt string, value int64, memo []byte) (string, error) {
	return p.sendAssetsV3WithTicker_SatsNet(destAddr, assetName, amt, value, memo, nil)
}

// Reuse a ticker already verified by the calling asset policy. Other callers
// still look it up through the original send path.
func (p *Manager) sendAssetsV3WithTicker_SatsNet(destAddr string,
	assetName string, amt string, value int64, memo []byte, tickerInfo *indexer.TickerInfo) (string, error) {
	if p.wallet == nil {
		return "", fmt.Errorf("wallet is not created/unlocked")
	}
	name := ParseAssetString(assetName)
	if name == nil {
		return "", fmt.Errorf("invalid asset name %s", assetName)
	}
	if tickerInfo == nil {
		tickerInfo = p.getSendTickerInfo_SatsNet(name)
	} else if tickerInfo.AssetName != *name || int(STPAssetBindingSat(GetAssetName(tickerInfo))) != tickerInfo.N {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}
	if tickerInfo == nil {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", err
	}
	if dAmt.Sign() <= 0 {
		return "", fmt.Errorf("invalid amt")
	}
	if !IsValidNullData_SatsNet(memo) {
		return "", fmt.Errorf("invalid length of null data %d", len(memo))
	}

	address := p.wallet.GetAddress()
	outputs := p.l2IndexerClient.GetUtxoListWithTicker(address, name)
	if len(outputs) == 0 {
		Log.Errorf("no asset %s", assetName)
		return "", fmt.Errorf("no asset %s", assetName)
	}

	Log.Infof("SendAssetsV3_SatsNet %s %s", assetName, amt)
	tx := swire.NewMsgTx(swire.TxVersion)

	addr, err := sbtcutil.DecodeAddress(destAddr, GetChainParam_SatsNet())
	if err != nil {
		return "", err
	}
	assetPkScript, err := stxscript.PayToAddrScript(addr)
	if err != nil {
		return "", err
	}

	satsNum := value + DEFAULT_FEE_SATSNET
	fee := indexer.NewDefaultDecimal(satsNum)
	expectedAmt := dAmt.Clone()
	if indexer.IsPlainAsset(name) {
		expectedAmt = expectedAmt.Add(fee)
	}

	p.utxoLockerL2.Reload(address)
	prevFetcher := stxscript.NewMultiPrevOutFetcher(nil)
	var input TxOutput_SatsNet
	var assetAmt *Decimal
	usedUtxos := make(map[string]bool)
	for _, out := range outputs {
		if p.utxoLockerL2.IsLocked(out.OutPoint) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(out)
		outpoint := output.OutPoint()
		txOut := output.OutValue

		// 如果该utxo夹杂其他资产，并且其n>1，可能会导致两个原来没有携带聪的资产，这里合并后要求至少一个聪
		// 合并方需要为这些资产提供足够的聪，这反过来会导致白聪数量降低
		assetAmt = assetAmt.Add(output.GetAsset(name))
		txIn := swire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &txOut)
		input.Merge(output)
		usedUtxos[out.OutPoint] = true

		if assetAmt.Cmp(expectedAmt) >= 0 {
			break
		}
	}
	if assetAmt.Cmp(expectedAmt) < 0 {
		return "", fmt.Errorf("not enough asset %s", assetName)
	}

	var feeOutputs []*indexerwire.TxOutputInfo
	if !indexer.IsPlainAsset(name) {
		feeValue := input.GetPlainSat()
		if feeValue < satsNum {
			feeOutputs = p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
			if len(feeOutputs) == 0 {
				Log.Errorf("no plain sats")
				return "", fmt.Errorf("no plain sats")
			}

			for _, out := range feeOutputs {
				if p.utxoLockerL2.IsLocked(out.OutPoint) {
					continue
				}
				_, ok := usedUtxos[out.OutPoint]
				if ok {
					continue
				}
				output := OutputInfoToOutput_SatsNet(out)
				outpoint := output.OutPoint()
				txOut := output.OutValue

				feeValue += out.Value
				txIn := swire.NewTxIn(outpoint, nil, nil)
				tx.AddTxIn(txIn)
				prevFetcher.AddPrevOut(*outpoint, &txOut)
				input.Merge(output)

				if feeValue >= satsNum {
					break
				}
			}

			if feeValue < satsNum {
				return "", fmt.Errorf("no enough fee")
			}
		}
	}

	sendAsset := swire.AssetInfo{
		Name:       *name,
		Amount:     *dAmt,
		BindingSat: uint32(p.getBindingSat(name)),
	}
	outValue := value + GetBindingSatNum(dAmt, tickerInfo.N)
	txOut0 := swire.NewTxOut(outValue, GenTxAssetsFromAssetInfo(&sendAsset), assetPkScript)
	tx.AddTxOut(txOut0)
	err = input.Subtract(TxOutToOutput(txOut0))
	if err != nil {
		return "", err
	}

	feeAsset := swire.AssetInfo{
		Name:       ASSET_PLAIN_SAT,
		Amount:     *indexer.NewDefaultDecimal(DEFAULT_FEE_SATSNET),
		BindingSat: 1,
	}
	err = input.SubAsset(&feeAsset)
	if err != nil {
		return "", err
	}

	changePkScript, err := GetP2TRpkScript(p.wallet.GetPaymentPubKey())
	if err != nil {
		return "", err
	}
	SplitChangeAsset(&input, changePkScript, tx)

	// attached data
	if memo != nil {
		if len(memo) > stxscript.MaxDataCarrierSize {
			return "", fmt.Errorf("attached data too large")
		}
		txOut3 := swire.NewTxOut(0, nil, memo)
		tx.AddTxOut(txOut3)
	}

	// sign
	tx, err = p.SignTx_SatsNet(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", err
	}

	PrintJsonTx_SatsNet(tx, "SendAssetsV2_SatsNet")

	txid, err := p.BroadcastTx_SatsNet(tx)
	if err != nil {
		Log.Errorf("BroadCastTx_SatsNet failed. %v", err)
		return "", err
	}

	return txid, nil
}

func (p *Manager) GenerateStubUtxos(localWallet common.Wallet,
	n int, feeRate int64) (string, int64, error) {
	//
	tx, fee, err := p.BatchSendAssetsWithWallet(localWallet,
		localWallet.GetAddress(), indexer.ASSET_PLAIN_SAT.String(),
		"330", n, feeRate, nil)
	if err != nil {
		return "", fee, err
	}
	return tx.TxID(), fee, nil
}

// generateStubUtxosLocked is a prerequisite of an already serialized wallet
// send. The caller must hold l1SendMu until the final asset transaction has also
// been broadcast; entering BatchSendAssetsWithWallet here would lock it twice.
func (p *Manager) generateStubUtxosLocked(localWallet common.Wallet,
	n int, feeRate int64) (string, int64, error) {
	address := localWallet.GetAddress()
	tx, fetcher, fee, err := p.BuildBatchSendTx_btc(address, address, 330, n, nil, feeRate, nil, true)
	if err != nil {
		return "", fee, err
	}
	tx, err = SignTxWithWallet(localWallet, tx, fetcher)
	if err != nil {
		return "", fee, err
	}
	if err := p.BroadcastTxs([]*wire.MsgTx{tx}); err != nil {
		return "", fee, err
	}
	return tx.TxID(), fee, nil
}

func (p *Manager) GenerateStubUtxosV2(n int, excludedUtxoMap map[string]bool,
	feeRate int64) (*wire.MsgTx, int64, error) {

	if p.wallet == nil {
		return nil, 0, fmt.Errorf("wallet is not created/unlocked")
	}
	destAddr := p.wallet.GetAddress()

	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	tx, prevFetcher, fee, err := p.BuildBatchSendTx_btc(destAddr, destAddr,
		330, n, excludedUtxoMap, feeRate, nil, false)
	if err != nil {
		Log.Errorf("buildBatchSendTx failed. %v", err)
		return nil, 0, err
	}

	// sign
	tx, err = p.SignTx(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx failed. %v", err)
		return nil, 0, err
	}

	_, err = p.BroadcastTx(tx)
	if err != nil {
		Log.Errorf("BroadCastTx failed. %v", err)
		return nil, 0, err
	}

	return tx, fee, nil
}

func (p *Manager) BatchSendPlainSats(destAddr string, value int64, n int,
	feeRate int64, memo []byte) (string, int64, error) {
	//
	tx, fee, err := p.BatchSendAssets(destAddr, indexer.ASSET_PLAIN_SAT.String(),
		fmt.Sprintf("%d", value), n, feeRate, memo)
	if err != nil {
		return "", fee, err
	}
	return tx.TxID(), fee, nil
}

// 发送资产到一个地址上，拆分n个输出
func (p *Manager) BatchSendAssets(destAddr string, assetName string,
	amt string, n int, feeRate int64, memo []byte) (opValue0 *wire.MsgTx, opValue1 int64, opErr error) {
	opLogID := p.beginWalletLog("transfer", "split_send_l1", "Split L1 asset")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	return p.BatchSendAssetsWithWallet(p.wallet, destAddr, assetName, amt, n, feeRate, memo)
}

// 发送资产到一个地址上，拆分n个输出
func (p *Manager) BatchSendAssetsWithWallet(localWallet common.Wallet, destAddr string, assetName string,
	amt string, n int, feeRate int64, memo []byte) (*wire.MsgTx, int64, error) {
	if n <= 0 {
		return nil, 0, fmt.Errorf("batch output count must be positive")
	}

	if localWallet == nil {
		localWallet = p.wallet
	}
	name := ParseAssetString(assetName)
	if name == nil {
		return nil, 0, fmt.Errorf("invalid asset name %s", assetName)
	}
	if name.Protocol == "rgb11" {
		local, err := p.rgb11WalletAsset(name)
		if err != nil {
			return nil, 0, err
		}
		name = local
	}
	tickerInfo := p.GetTickerInfo(name)
	if tickerInfo == nil {
		return nil, 0, fmt.Errorf("can't get ticker %s info", assetName)
	}
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return nil, 0, err
	}
	if name.Protocol == "" && dAmt.IsOverflowInt64() {
		return nil, 0, fmt.Errorf("BTC amount exceeds int64 range")
	}
	if dAmt.Sign() <= 0 {
		return nil, 0, fmt.Errorf("invalid amt")
	}
	if !IsValidNullData(memo) {
		return nil, 0, fmt.Errorf("invalid length of null data %d", len(memo))
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	var tx *wire.MsgTx
	var prevFetcher *txscript.MultiPrevOutFetcher
	var fee int64

	if name.Protocol == "rgb11" {
		if n <= 0 || n > 32 {
			return nil, 0, fmt.Errorf("RGB11 send requires 1 to 32 outputs")
		}
		dest := make([]*SendAssetInfo, n)
		for i := range dest {
			dest[i] = &SendAssetInfo{Address: destAddr, AssetName: name, AssetAmt: dAmt.Clone()}
		}
		return p.sendRGB11Assets(localWallet, dest, name, feeRate, memo)
	}

	release, restoreErr := p.beginL1Send(localWallet)
	if restoreErr != nil {
		return nil, 0, restoreErr
	}
	defer release()

	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()

	var inscribes []*InscribeResv
	defer func() { p.unlockOpenInscribes(inscribes) }()
	newName := GetAssetName(tickerInfo)
	localAddress := localWallet.GetAddress()
	switch name.Protocol {
	case "": // btc
		tx, prevFetcher, fee, err = p.BuildBatchSendTx_btc(localAddress, destAddr, dAmt.Int64(), n, nil, feeRate, memo, true)
	case indexer.PROTOCOL_NAME_ORDX:
		tx, prevFetcher, fee, err = p.BuildBatchSendTx_ordx(localAddress, destAddr, newName, dAmt, n, feeRate, memo)
	case indexer.PROTOCOL_NAME_RUNES:
		tx, prevFetcher, fee, err = p.BuildBatchSendTx_runes(localAddress, destAddr, newName, dAmt, n, feeRate, memo)
	case indexer.PROTOCOL_NAME_BRC20:
		var inscribe *InscribeResv
		tx, prevFetcher, fee, inscribe, err = p.BuildBatchSendTx_brc20(localAddress, destAddr, newName, dAmt, n, feeRate, memo)
		if inscribe != nil {
			inscribes = append(inscribes, inscribe)
		}
	default:
		protocol, resolveErr := STPAssetProtocolFor(name, STPOpTransfer)
		if resolveErr != nil {
			return nil, 0, resolveErr
		}
		destinations := make([]*SendAssetInfo, n)
		for i := range destinations {
			destinations[i] = &SendAssetInfo{Address: destAddr, AssetName: name, AssetAmt: dAmt.Clone()}
		}
		plan, planErr := protocol.BuildTransfer(p, STPAssetTransferRequest{
			Wallet: localWallet, Address: localAddress, Destinations: destinations, Asset: newName, FeeRate: feeRate, Memo: memo,
		})
		if plan != nil {
			inscribes = plan.PrevTxs
		}
		if planErr != nil {
			return nil, 0, planErr
		}
		if plan == nil || plan.Tx == nil || plan.PrevFetcher == nil {
			return nil, 0, fmt.Errorf("asset protocol returned an incomplete transfer plan")
		}
		snapshotSTPAssetLayout(plan.Tx, nil, nil, true, plan)
		if err := protocol.Verify(STPAssetVerification{Operation: STPOpTransfer, Tx: plan.Tx, Plan: plan}); err != nil {
			return nil, 0, err
		}
		tx, prevFetcher, fee, inscribes = plan.Tx, plan.PrevFetcher, plan.Fee, plan.PrevTxs
	}
	if err != nil {
		Log.Errorf("buildBatchSendTx failed. %v", err)
		return nil, 0, err
	}
	// sign
	tx, err = SignTxWithWallet(localWallet, tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx failed. %v", err)
		return nil, 0, err
	}

	var txs []*wire.MsgTx
	if len(inscribes) != 0 {
		for _, inscribe := range inscribes {
			txs = append(txs, inscribe.CommitTx, inscribe.RevealTx)
		}
		txs = append(txs, tx)
		err = p.TestAcceptance(txs)
		if err != nil {
			Log.Errorf("TestAcceptance failed. %v", err)
			return nil, 0, err
		}
	} else {
		txs = []*wire.MsgTx{tx}
	}

	err = p.BroadcastTxs(txs)
	if err != nil {
		Log.Errorf("BroadcastTxs failed. %v", err)
		return nil, 0, err
	}
	for _, inscribe := range inscribes {
		inscribe.Status = RS_CLOSED
	}

	return tx, fee, nil
}

// 从p2tr地址发出
func (p *Manager) BuildBatchSendTx_btc(localAddress string, destAddr string, amt int64, n int,
	excludedUtxoMap map[string]bool,
	feeRate int64, memo []byte, autoAdjust bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	if amt < 330 {
		return nil, nil, 0, fmt.Errorf("amount too small")
	}

	tx := wire.NewMsgTx(wire.TxVersion)

	addr, err := btcutil.DecodeAddress(destAddr, GetChainParam())
	if err != nil {
		return nil, nil, 0, err
	}
	destPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, nil, 0, err
	}

	var weightEstimate utils.TxWeightEstimator
	for range n {
		weightEstimate.AddP2TROutput() // output
		txOut := &wire.TxOut{
			PkScript: destPkScript,
			Value:    int64(amt),
		}
		tx.AddTxOut(txOut)
	}
	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	required := amt * int64(n)
	prevFetcher, changePkScript, outputValue, changeOutput, fee0, err := p.SelectUtxosForPlainSats(
		localAddress, excludedUtxoMap,
		required, feeRate, tx, &weightEstimate, false, false, autoAdjust)
	if err != nil {
		return nil, nil, 0, err
	}
	if outputValue != required {
		// 调整输出
		if autoAdjust {
			amt = outputValue / int64(n)
			for _, txOut := range tx.TxOut {
				txOut.Value = amt
			}
			tx.TxOut[0].Value += outputValue % int64(n)
		} else {
			return nil, nil, 0, fmt.Errorf("not enough sats, required %d but only %d", required, outputValue)
		}
	}

	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)
	changeOutput += fee0 - fee1
	fee := fee0
	if changeOutput >= 330 {
		fee = fee1
		txOut2 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(changeOutput),
		}
		tx.AddTxOut(txOut2)
	} else {
		fee = fee1 + changeOutput
	}

	if len(memo) > 0 {
		txOut3 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut3)
	}

	return tx, prevFetcher, fee, nil
}

// 从p2tr地址发出
func (p *Manager) BuildSendTx_garbage(destAddr string, inputs []string, required int64,
	excludedUtxoMap map[string]bool,
	feeRate int64, memo []byte) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	if len(inputs) == 0 {
		if required < 330 {
			return nil, nil, 0, fmt.Errorf("amount too small")
		}
	}

	tx := wire.NewMsgTx(wire.TxVersion)

	addr, err := btcutil.DecodeAddress(destAddr, GetChainParam())
	if err != nil {
		return nil, nil, 0, err
	}
	destPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, nil, 0, err
	}

	var weightEstimate utils.TxWeightEstimator

	weightEstimate.AddP2TROutput() // output
	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	prevFetcher, changePkScript, outputValue, changeOutput, fee0, err := p.SelectUtxosForGarbage(
		p.wallet.GetAddress(), excludedUtxoMap, inputs, required, feeRate,
		tx, &weightEstimate, false, false)
	if err != nil {
		return nil, nil, 0, err
	}

	txOut := &wire.TxOut{
		PkScript: destPkScript,
		Value:    int64(outputValue),
	}
	tx.AddTxOut(txOut)

	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)
	changeOutput += fee0 - fee1
	fee := fee0
	if changeOutput >= 330 {
		fee = fee1
		txOut2 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(changeOutput),
		}
		tx.AddTxOut(txOut2)
	} else {
		fee = fee1 + changeOutput
	}

	if len(memo) > 0 {
		txOut3 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut3)
	}

	return tx, prevFetcher, fee, nil
}

func AdjustInputsForSplicingIn(inputs []*TxOutput, name *AssetName) ([]*TxOutput, int64, int64) {
	hasPrefix := -1
	prefixOffset := int64(0)
	hasSuffix := -1
	suffixOffset := int64(0)
	value := int64(0)
	for i, u := range inputs {
		value += u.OutValue.Value

		prefix, suffix, _ := GetPlainOffset(u, name)

		if prefix != 0 {
			if prefix > prefixOffset {
				hasPrefix = i
				prefixOffset = prefix
			}
		}

		if suffix != 0 {
			if suffix > suffixOffset {
				hasSuffix = i
				suffixOffset = suffix
			}
		}
	}

	if hasPrefix == -1 && hasSuffix == -1 {
		return inputs, 0, 0
	}

	// 调整成前后有最大的白聪的列表

	// adjust
	if len(inputs) == 1 {
		return inputs, prefixOffset, suffixOffset
	}

	var pre, suf *TxOutput
	var others []*TxOutput
	for i, u := range inputs {
		if i == hasPrefix {
			pre = u
		} else if i == hasSuffix {
			suf = u
		} else {
			others = append(others, u)
		}
	}
	var result []*TxOutput
	if pre != nil {
		result = append(result, pre)
	}
	result = append(result, others...)
	if suf != nil {
		result = append(result, suf)
	}

	return result, prefixOffset, suffixOffset
}

// 给同一个地址发送n等分资产
func (p *Manager) BuildBatchSendTx_ordx(localAddr, destAddr string,
	name *AssetName, amt *Decimal, n int, feeRate int64,
	memo []byte) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	addr, err := btcutil.DecodeAddress(destAddr, GetChainParam())
	if err != nil {
		return nil, nil, 0, err
	}
	destPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, nil, 0, err
	}

	// TODO 选择合适的utxo
	requiredAmt := amt.Clone().MulBigInt(big.NewInt(int64(n)))
	var weightEstimate utils.TxWeightEstimator
	selected, totalAsset, total, err := p.SelectUtxosForAsset(
		localAddr, nil,
		&name.AssetName, requiredAmt, &weightEstimate, false, false)
	if err != nil {
		return nil, nil, 0, err
	}
	var prefix int64
	selected, prefix, _ = AdjustInputsForSplicingIn(selected, name)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	allInput := indexer.NewTxOutput(0)
	tx := wire.NewMsgTx(wire.TxVersion)
	for _, output := range selected {
		tx.AddTxIn(output.TxIn())
		prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		allInput.Append(output)
	}
	changePkScript := selected[0].OutValue.PkScript

	totalOutputSats := int64(0)
	remainingOutput := allInput
	if prefix >= 330 {
		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&ASSET_PLAIN_SAT, prefix, nil)
		if err != nil {
			return nil, nil, 0, err
		}

		txOut0 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    output.Value(),
		}
		tx.AddTxOut(txOut0)
		weightEstimate.AddTxOutput(txOut0)
		totalOutputSats += output.Value()
	}

	for range n {
		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&name.AssetName, 0, amt)
		if err != nil {
			return nil, nil, 0, err
		}
		if output.Value() >= 330 {
			txOut1 := &wire.TxOut{
				PkScript: destPkScript,
				Value:    output.Value(),
			}
			tx.AddTxOut(txOut1)
			weightEstimate.AddTxOutput(txOut1)
			totalOutputSats += output.Value()
		} else {
			return nil, nil, 0, fmt.Errorf("output is less than 330 sats")
		}
	}
	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	if totalAsset.Cmp(requiredAmt) > 0 {
		assetChange := indexer.DecimalSub(totalAsset, requiredAmt)

		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&name.AssetName, 0, assetChange)
		if err != nil {
			return nil, nil, 0, err
		}
		if output.Value() >= 330 {
			txOut2 := &wire.TxOut{
				PkScript: changePkScript,
				Value:    output.Value(),
			}
			tx.AddTxOut(txOut2)
			weightEstimate.AddTxOutput(txOut2)
			totalOutputSats += output.Value()
		} else {
			return nil, nil, 0, fmt.Errorf("output is less than 330 sats")
		}
	}

	// Split may include trailing plain sats in the 330-sat asset change.
	// Only the actual remaining output can fund fees; it must carry no assets.
	var remainingPlain int64
	if remainingOutput != nil {
		if len(remainingOutput.Assets) != 0 {
			return nil, nil, 0, fmt.Errorf("asset remains in batch fee output")
		}
		remainingPlain = remainingOutput.Value()
	}
	feeValue := total - totalOutputSats
	if feeValue < 0 || feeValue != remainingPlain {
		return nil, nil, 0, fmt.Errorf("batch fee remainder mismatch: %d != %d", feeValue, remainingPlain)
	}

	// TODO 选择合适的白聪utxo
	fee0 := weightEstimate.Fee(feeRate)
	if feeValue < fee0 {
		// 增加fee
		var selected []*TxOutput
		selected, feeValue, err = p.SelectUtxosForFee(localAddr, nil,
			feeValue, feeRate, &weightEstimate, false, false)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)

	if feeValue < fee0 {
		return nil, nil, 0, fmt.Errorf("no enough fee")
	}

	feeChange := feeValue - fee1
	if feeChange >= 330 {
		txOut3 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(feeChange),
		}
		tx.AddTxOut(txOut3)
	} else {
		feeChange = 0
	}
	if len(memo) > 0 {
		txOut4 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut4)
	}

	return tx, prevFetcher, feeValue - feeChange, nil
}

// 给同一个地址发送n等分资产
func (p *Manager) BuildBatchSendTx_runes(localAddr, destAddr string,
	name *AssetName, amt *Decimal, n int, feeRate int64,
	memo []byte) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	addr, err := btcutil.DecodeAddress(destAddr, GetChainParam())
	if err != nil {
		return nil, nil, 0, err
	}
	destPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, nil, 0, err
	}

	// TODO 选择合适的utxo
	requiredAmt := amt.Clone().MulBigInt(big.NewInt(int64(n)))
	var weightEstimate utils.TxWeightEstimator
	selected, totalAsset, total, err := p.SelectUtxosForAsset(
		localAddr, nil,
		&name.AssetName, requiredAmt, &weightEstimate, false, false)
	if err != nil {
		return nil, nil, 0, err
	}
	changePkScript := selected[0].OutValue.PkScript

	tx := wire.NewMsgTx(wire.TxVersion)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	for _, output := range selected {
		tx.AddTxIn(output.TxIn())
		prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
	}

	transferEdicts := make([]runestone.Edict, 0)
	runeId, err := p.getRuneIdFromName(&name.AssetName)
	if err != nil {
		return nil, nil, 0, err
	}
	totalOutputSats := int64(0)

	for range n {
		txOut1 := &wire.TxOut{
			PkScript: destPkScript,
			Value:    330,
		}
		tx.AddTxOut(txOut1)
		weightEstimate.AddTxOutput(txOut1)
		totalOutputSats += 330
		transferEdicts = append(transferEdicts, runestone.Edict{
			ID:     *runeId,
			Output: uint32(len(tx.TxOut) - 1),
			Amount: amt.ToUint128(),
		})
	}

	var runePointer *uint32
	if totalAsset.Cmp(requiredAmt) > 0 {
		txOut0 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    330,
		}
		tx.AddTxOut(txOut0)
		weightEstimate.AddTxOutput(txOut0)
		totalOutputSats += 330
		pointer := uint32(len(tx.TxOut) - 1)
		runePointer = &pointer
	}

	var nullDataScript []byte
	if len(transferEdicts) > 0 {
		nullDataScript, err = EncipherRunePayloadWithPointer(transferEdicts, runePointer)
		if err != nil {
			Log.Errorf("too many edicts, %d, %v", len(transferEdicts), err)
			return nil, nil, 0, err
		}
		weightEstimate.AddOutput(nullDataScript)
	}

	feeValue := total - totalOutputSats
	fee0 := weightEstimate.Fee(feeRate)
	if feeValue < fee0 {
		// 增加fee
		var selected []*TxOutput
		selected, feeValue, err = p.SelectUtxosForFee(
			localAddr, nil, feeValue,
			feeRate, &weightEstimate, false, false)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)

	if feeValue < fee0 {
		return nil, nil, 0, fmt.Errorf("no enough fee")
	}

	feeChange := feeValue - fee1
	if feeChange >= 330 {
		txOut3 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(feeChange),
		}
		tx.AddTxOut(txOut3)
	} else {
		feeChange = 0
	}
	if len(nullDataScript) > 0 {
		txOut2 := &wire.TxOut{
			PkScript: nullDataScript,
			Value:    int64(0),
		}
		tx.AddTxOut(txOut2)
	}
	if len(memo) > 0 {
		txOut4 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut4)
	}

	return tx, prevFetcher, feeValue - feeChange, nil
}

// FindClosestSubset 寻找总和最接近 target 的子集
func FindClosestSubset(outputs []*TxOutput, assetName *indexer.AssetName, target *Decimal) ([]*TxOutput, *Decimal) {
	n := len(outputs)
	bestDiff := indexer.NewDecimal(math.MaxInt64, target.Precision)
	var bestSum *Decimal
	var bestSubset []*TxOutput

	var dfs func(index int, currentSum *Decimal, subset []*TxOutput)
	dfs = func(index int, currentSum *Decimal, subset []*TxOutput) {
		if index == n || currentSum.Cmp(target) == 0 {
			diff := target.Sub(currentSum)
			if diff.Cmp(bestDiff) < 0 {
				bestDiff = diff
				bestSum = currentSum
				bestSubset = append([]*TxOutput{}, subset...)
			}
			return
		}

		// 剪枝：若当前和已经远大于目标且为正数，可以提前返回
		if currentSum.Cmp(target.Add(bestDiff)) > 0 {
			return
		}

		// 不选当前元素
		dfs(index+1, currentSum, subset)

		// 选当前元素
		curr := outputs[index]
		amt := curr.GetAsset(assetName)
		dfs(index+1, currentSum.Add(amt), append(subset, outputs[index]))
	}

	// 为了让剪枝更有效，可以先排序（小到大）
	sort.Slice(outputs, func(i, j int) bool {
		return outputs[i].GetAsset(assetName).Cmp(outputs[j].GetAsset(assetName)) < 0
	})

	dfs(0, nil, nil)
	return bestSubset, bestSum
}

// 需要提前确定地址上有足够的brc20
// 1. 需要在可选的transfer铭文上凑齐刚好等于所需数量的utxo，
// 2. 如果没有，也需要检查是否有足够untransferable数量用于铸造
// 3. 最好的方式，是钱包不要有提前铸造的transfer铭文
func (p *Manager) SelectUtxosForBRC20(utxomgr *UtxoMgr, excludedUtxoMap map[string]bool,
	feeutxomgr *UtxoMgr, feeexcludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, totalAmt, amt *Decimal,
	feeRate int64, weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool) ([]*TxOutput, *InscribeResv, int64, error) {

	return p.selectUtxosForBRC20WithHeight(utxomgr, excludedUtxoMap,
		feeutxomgr, feeexcludedUtxoMap, assetName, totalAmt, amt, feeRate,
		weightEstimate, excludeRecentBlock, inChannel, 0)
}

func (p *Manager) selectUtxosForBRC20WithHeight(utxomgr *UtxoMgr, excludedUtxoMap map[string]bool,
	feeutxomgr *UtxoMgr, feeexcludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, totalAmt, amt *Decimal,
	feeRate int64, weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool, maxConfirmedInputHeight int) ([]*TxOutput, *InscribeResv, int64, error) {

	if err := p.utxoLockerL1.Reload(utxomgr.GetAddress()); err != nil {
		return nil, nil, 0, err
	}
	utxos := utxomgr.GetUtxoListWithTicker(assetName)
	// 是否有恰好相同的transfer铭文
	var selected []*TxOutput
	var selectedAmt *Decimal
	var totalTransfer *Decimal
	var total int64
	for _, u := range utxos {
		output := u.ToTxOutput()
		assetAmt := output.GetAsset(assetName)
		totalTransfer = totalTransfer.Add(assetAmt)

		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		if HasMultiAsset(output, assetName) {
			continue
		}

		if selectedAmt.Add(assetAmt).Cmp(amt) <= 0 {
			AlignAsset(output, assetName)
			if inChannel {
				weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
			} else {
				weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
			}
			total += output.OutValue.Value
			selectedAmt = selectedAmt.Add(assetAmt)
			selected = append(selected, output)
		}
	}

	if selectedAmt.Cmp(amt) == 0 {
		utxomgr.RemoveOutputs(selected)
		return selected, nil, total, nil
	}

	// 没有找到合适的，铸造一个合适的
	mintable := indexer.DecimalSub(totalAmt, totalTransfer)
	wantToMint := indexer.DecimalSub(amt, selectedAmt)
	if mintable.Cmp(wantToMint) < 0 {
		return nil, nil, 0, fmt.Errorf("can't mint %s for asset %s, want to mint %s, but only %s",
			amt.String(), assetName.String(), wantToMint.String(), mintable.String())
	}

	// 再铸造一个，加入selected中，还没有广播，但锁定输入
	var scriptType int
	if inChannel {
		scriptType = SCRIPT_TYPE_CHANNEL
	} else {
		scriptType = SCRIPT_TYPE_TAPROOTKEYSPEND
	}
	var err error
	var inscribe *InscribeResv
	if feeutxomgr != nil {
		inscribe, err = p.MintTransferV3_brc20(feeutxomgr, utxomgr.GetAddress(),
			feeexcludedUtxoMap, assetName,
			wantToMint, feeRate, nil, false, nil, scriptType, nil, false, true)
	} else {
		inscribe, err = p.MintTransferV3_brc20(utxomgr, utxomgr.GetAddress(),
			excludedUtxoMap, assetName,
			wantToMint, feeRate, nil, false, nil, scriptType, nil, false, true)
	}
	if err != nil {
		Log.Errorf("MintTransferV3_brc20 failed, %v", err)
		return nil, nil, 0, err
	}
	PrintJsonTx(inscribe.CommitTx, "prev transfer commit")
	PrintJsonTx(inscribe.RevealTx, "prev transfer reveal")
	output := GenerateBRC20TransferOutput(inscribe.RevealTx, assetName, wantToMint)
	selected = append(selected, output)
	total += output.Value()
	if inChannel {
		weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
	} else {
		weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
	}
	if len(inscribe.CommitTx.TxOut) == 2 {
		output := indexer.GenerateTxOutput(inscribe.CommitTx, 1)
		utxomgr.AddOutput(&indexer.ASSET_PLAIN_SAT, output.ToAssetsInUtxo())
	}

	return selected, inscribe, total, nil
}

// 给同一个地址发送n等分资产. brc20只支持n==1的情况
func (p *Manager) BuildBatchSendTx_brc20(localAddr, destAddr string,
	name *AssetName, amt *Decimal, n int, feeRate int64,
	memo []byte) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, *InscribeResv, error) {

	if n != 1 {
		return nil, nil, 0, nil, fmt.Errorf("not support")
	}

	// 如果刚好有指定的transfer nft（可以多个），那么直接转移这些nft
	// 如果没有，就铸造，并且转移

	addr, err := btcutil.DecodeAddress(destAddr, GetChainParam())
	if err != nil {
		return nil, nil, 0, nil, err
	}
	destPkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	// 先确定总数够不够
	utxomgr := NewUtxoMgr(localAddr, p.l1IndexerClient)
	totalAmt := p.GetAssetBalance(localAddr, &name.AssetName)
	if totalAmt.Cmp(amt) < 0 {
		return nil, nil, 0, nil, fmt.Errorf("no enough asset, required %s but only %s", amt.String(), totalAmt.String())
	}

	// 选择合适的utxo
	var weightEstimate utils.TxWeightEstimator
	selected, inscribe, total, err := p.SelectUtxosForBRC20(utxomgr, nil, nil, nil,
		&name.AssetName, totalAmt, amt, feeRate, &weightEstimate, false, false)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	defer func() {
		if inscribe != nil && inscribe.Status != RS_INSCRIBING_START {
			p.utxoLockerL1.UnlockUtxosWithTx(inscribe.CommitTx)
		}
	}()
	changePkScript := selected[0].OutValue.PkScript

	tx := wire.NewMsgTx(wire.TxVersion)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	totalOutputSats := int64(0)
	for _, output := range selected {
		tx.AddTxIn(output.TxIn())
		prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		totalOutputSats += output.Value()
	}
	// 所有brc20 transfer 输出到一个utxo
	txOut := &wire.TxOut{
		PkScript: destPkScript,
		Value:    total,
	}
	tx.AddTxOut(txOut)
	weightEstimate.AddTxOutput(txOut)

	feeValue := total - totalOutputSats
	fee0 := weightEstimate.Fee(feeRate)
	if feeValue < fee0 {
		// 增加fee
		var selected []*TxOutput
		selected, feeValue, err = p.SelectUtxosForFeeV3(
			utxomgr, nil, feeValue,
			feeRate, &weightEstimate, false, false)
		if err != nil {
			return nil, nil, 0, nil, err
		}
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)

	if feeValue < fee0 {
		return nil, nil, 0, nil, fmt.Errorf("no enough fee")
	}

	feeChange := feeValue - fee1
	if feeChange >= 330 {
		txOut3 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(feeChange),
		}
		tx.AddTxOut(txOut3)
	} else {
		feeChange = 0
	}
	if len(memo) > 0 {
		txOut4 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut4)
	}
	if inscribe != nil {
		inscribe.Status = RS_INSCRIBING_START
	}

	return tx, prevFetcher, feeValue - feeChange, inscribe, nil
}

// SendAssetsV3 delegates ORDX carrier/stub handling and RGB proof delivery
// to the established batch paths.
func (p *Manager) SendAssetsV3(destAddr string, assetName string,
	amt string, feeRate int64, memo []byte) (opValue0 string, opErr error) {
	opLogID := p.beginWalletLog("transfer", "send_asset_l1", "Send L1 asset", map[string]string{"destination": destAddr, "asset": assetName, "amount": amt})
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	name := ParseAssetString(assetName)
	if name == nil || (name.Protocol != indexer.PROTOCOL_NAME_ORDX && name.Protocol != "rgb11") {
		return "", fmt.Errorf("SendAssetsV3 only supports ORDX or RGB11 assets")
	}
	if name.Protocol == "rgb11" {
		local, err := p.rgb11WalletAsset(name)
		if err != nil {
			return "", err
		}
		name, assetName = local, local.String()
	}
	tickerInfo := p.GetTickerInfo(name)
	if tickerInfo == nil {
		return "", fmt.Errorf("can't get ticker %s info", assetName)
	}
	dAmt, err := indexer.NewDecimalFromString(amt, tickerInfo.Divisibility)
	if err != nil {
		return "", err
	}
	if dAmt.Sign() <= 0 {
		return "", fmt.Errorf("invalid amount %s", amt)
	}
	dest := &SendAssetInfo{
		Address: destAddr, AssetName: name, AssetAmt: dAmt,
	}
	txID, _, err := p.BatchSendAssetsV3([]*SendAssetInfo{dest}, assetName,
		feeRate, memo, "", false)
	return txID, err
}

// 发送指定资产
func (p *Manager) SendAssets(destAddr string, assetName string,
	amt string, feeRate int64, memo []byte) (opValue0 *wire.MsgTx, opErr error) {
	opLogID := p.beginWalletLog("transfer", "send_asset_l1", "Send L1 asset", map[string]string{"destination": destAddr, "asset": assetName, "amount": amt})
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}

	if !IsValidNullData(memo) {
		return nil, fmt.Errorf("invalid length of null data %d", len(memo))
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	tx, _, err := p.BatchSendAssetsWithWallet(p.wallet, destAddr, assetName, amt, 1, feeRate, memo)
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// 发送所谓的”垃圾“UTXO。 utxos和value，两个参数至少需要有一个有确定的值。
func (p *Manager) SendGarbage(destAddr string, utxos []string,
	value int64, feeRate int64) (*wire.MsgTx, error) {
	release, gateErr := p.beginL1Send(p.wallet)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()

	if p.wallet == nil {
		return nil, fmt.Errorf("wallet is not created/unlocked")
	}

	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	tx, prevFetcher, _, err := p.BuildSendTx_garbage(destAddr,
		utxos, value, map[string]bool{}, feeRate, nil)
	if err != nil {
		Log.Errorf("BuildSendTx_garbage failed. %v", err)
		return nil, err
	}

	// sign
	tx, err = p.SignTx(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx failed. %v", err)
		return nil, err
	}

	_, err = p.BroadcastTx(tx)
	if err != nil {
		Log.Errorf("BroadCastTx failed. %v", err)
		return nil, err
	}

	return tx, nil
}

// 仅仅是估算，并且尽可能多预估了输入和输出
func CalcFee_SendTx(inputLen, outputLen, feeLen int, assetName *AssetName,
	amt *Decimal, feeRate int64, bInChannel bool) int64 {

	var weightEstimate utils.TxWeightEstimator

	for range outputLen {
		weightEstimate.AddP2TROutput() // splicing out
	}

	// fee utxo
	for i := 0; i < feeLen; i++ {
		if bInChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
	}

	if NeedStubUtxoForInputAsset(assetName, amt) {
		// 需要一个用户的stub utxo作为输入，放在资产输入的上面
		if bInChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
	}

	// input utxos
	for i := 0; i < inputLen; i++ {
		if bInChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
	}

	if bInChannel {
		weightEstimate.AddP2WSHOutput() // asset change
		weightEstimate.AddP2WSHOutput() // fees change
	} else {
		weightEstimate.AddP2TROutput() // asset change
		weightEstimate.AddP2TROutput() // fees change
	}

	requiredFee := weightEstimate.Fee(feeRate)
	switch assetName.Protocol {
	case indexer.PROTOCOL_NAME_BRC20:
		body := fmt.Sprintf(CONTENT_MINT_BRC20_TRANSFER_BODY, assetName.Ticker, amt.String())
		estimatedFee := EstimatedInscribeFee(inputLen, len(body), feeRate, 330)
		requiredFee += estimatedFee
	case indexer.PROTOCOL_NAME_RUNES:
		var payload [txscript.MaxDataCarrierSize]byte
		weightEstimate.AddOutput(payload[:]) // op_return
		requiredFee = weightEstimate.Fee(feeRate)
		requiredFee += 330 // splicing-out utxo
	default:
	}

	return requiredFee
}

// 该Tx还没有广播或者广播了还没有确认，才有可能重建，索引器的限制，utxo被花费后就删除了
// 只支持一种资产
// 需要同步修改 (p *MiniMemPool) rebuildTxOutput
func (p *Manager) RebuildTxOutput(tx *wire.MsgTx, preFectcher map[string]*TxOutput) (
	[]*TxOutput, []*TxOutput, error) {
	if tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 {
		return nil, nil, fmt.Errorf("missing transaction for asset reconstruction")
	}
	// 尝试为tx的输出分配资产
	// 按ordx协议的规则
	// 按runes协议的规则
	// 增加brc20的规则：在transfer时，可以认为是直接绑定在一个聪上，容纳所有brc20的资产，由indexer.TxOutput执行相关规则
	var inputs []*TxOutput
	var input *TxOutput
	for _, txIn := range tx.TxIn {
		if txIn == nil {
			return nil, nil, fmt.Errorf("nil input for asset reconstruction")
		}
		if txIn.PreviousOutPoint.Index == swire.MaxPrevOutIndex {
			continue
		}
		utxo := txIn.PreviousOutPoint.String()

		info, ok := preFectcher[utxo]
		if !ok {
			var err error
			info, err = p.getL1TxOutput(utxo)
			if err != nil {
				return nil, nil, err
			}
		}

		if info == nil {
			return nil, nil, fmt.Errorf("missing previous output %s", utxo)
		}
		ordinal := info.Clone()
		filtered := ordinal.Assets[:0]
		for _, asset := range ordinal.Assets {
			if _, classified := stpAssetProtocols.byName[asset.Name.Protocol].(STPAssetOutputClassifier); classified {
				delete(ordinal.Offsets, asset.Name)
				continue
			}
			filtered = append(filtered, asset)
		}
		ordinal.Assets = filtered
		if input == nil {
			input = ordinal
		} else if err := input.Append(ordinal); err != nil {
			return nil, nil, err
		}
		inputs = append(inputs, info.Clone())
	}
	if input == nil {
		return nil, nil, fmt.Errorf("no previous outputs for asset reconstruction")
	}

	txId := tx.TxID()
	outputs := make([]*TxOutput, 0)
	defaultRuneOutput := -1
	firstRuneOutput := -1
	var runePointer *uint32
	var err error
	var edicts []runestone.Edict
	for i, txOut := range tx.TxOut {
		if txOut == nil || txOut.Value < 0 {
			return nil, nil, fmt.Errorf("invalid output %d for asset reconstruction", i)
		}
		var curr *indexer.TxOutput
		if indexer.IsOpReturn(txOut.PkScript) {
			stone := runestone.Runestone{}
			result, err := stone.DecipherFromPkScript(txOut.PkScript)
			if err == nil {
				if result.Runestone != nil {
					edicts = result.Runestone.Edicts
					runePointer = result.Runestone.Pointer
				}
			}
			if txOut.Value != 0 {
				curr, input, err = input.Cut(txOut.Value)
				if err != nil {
					Log.Errorf("Cut failed, %v", err)
					return nil, nil, err
				}
				curr.OutValue.PkScript = txOut.PkScript
			} else {
				curr = indexer.GenerateTxOutput(tx, i)
			}
		} else {
			curr, input, err = input.Cut(txOut.Value)
			if err != nil {
				Log.Errorf("Cut failed, %v", err)
				return nil, nil, err
			}
			curr.OutValue.PkScript = txOut.PkScript
			if defaultRuneOutput == -1 {
				defaultRuneOutput = i
			}
			if firstRuneOutput == -1 {
				for _, asset := range curr.Assets {
					if asset.Name.Protocol == indexer.PROTOCOL_NAME_RUNES {
						firstRuneOutput = i
						break
					}
				}
			}
		}
		curr.OutPointStr = fmt.Sprintf("%s:%d", txId, i)
		outputs = append(outputs, curr)
	}

	if runePointer != nil {
		if int(*runePointer) >= len(outputs) {
			return nil, nil, fmt.Errorf("invalid rune pointer %d", *runePointer)
		}
		if firstRuneOutput != -1 && firstRuneOutput != int(*runePointer) {
			src := outputs[firstRuneOutput]
			dst := outputs[int(*runePointer)]
			for i := 0; i < len(src.Assets); {
				asset := src.Assets[i]
				if asset.Name.Protocol != indexer.PROTOCOL_NAME_RUNES {
					i++
					continue
				}
				if err := dst.Assets.Add(&asset); err != nil {
					return nil, nil, err
				}
				if err := src.Assets.Subtract(&asset); err != nil {
					return nil, nil, err
				}
			}
		}
		defaultRuneOutput = int(*runePointer)
	}

	// 执行runes的转移规则
	for _, edict := range edicts {
		if int(edict.Output) >= len(tx.TxOut) {
			return nil, nil, fmt.Errorf("invalid edict %v", edict)
		}

		tickerInfo := p.GetTickerInfoFromRuneId(edict.ID.String())
		if tickerInfo == nil {
			return nil, nil, fmt.Errorf("can't find tick %s", edict.ID.String())
		}
		assetName := tickerInfo.AssetName
		amount := indexer.NewDecimalFromUint128(edict.Amount, tickerInfo.Divisibility)

		asset := indexer.AssetInfo{
			Name:       assetName,
			Amount:     *amount,
			BindingSat: 0,
		}

		output := outputs[edict.Output]
		if output.Assets != nil {
			output.Assets.Add(&asset)
		} else {
			output.Assets = indexer.TxAssets{asset}
		}

		output = outputs[defaultRuneOutput]
		err := output.Assets.Subtract(&asset)
		if err != nil {
			return nil, nil, err
		}
	}

	// 看看brc20的transfer铭文输出到哪个txOut，重建资产数据
	// brc20 在transfer时，可以认为是直接绑定在一个聪上，其bindingSat为maxInt64，容纳所有brc20的资产
	// brc20AssetsMap := make(map[string]*SendAssetInfo)
	// for _, output := range outputs {
	// 	i := 0
	// 	for i < len(output.Assets) {
	// 		asset := output.Assets[i]
	// 		if asset.Name.Protocol == indexer.PROTOCOL_NAME_BRC20 {
	// 			addr, err := AddrFromPkScript(output.OutValue.PkScript)
	// 			if err != nil {
	// 				return nil, nil, nil, err
	// 			}

	// 			info, ok := brc20AssetsMap[addr]
	// 			if ok {
	// 				if info.AssetName.String() != asset.Name.String() {
	// 					return nil, nil, nil, fmt.Errorf("has more than one asset %s, %s", asset.Name.String(), info.AssetName.String())
	// 				}
	// 				info.AssetAmt = info.AssetAmt.Add(&asset.Amount)
	// 			} else {
	// 				brc20AssetsMap[addr] = &SendAssetInfo{
	// 					Address: addr,
	// 					Value: 0,
	// 					AssetName: &asset.Name,
	// 					AssetAmt: &asset.Amount,
	// 				}
	// 			}
	// 			// 将brc20资产从output中去掉
	// 			output.Assets = utils.RemoveIndex(output.Assets, i)
	// 		} else {
	// 			i++
	// 		}
	// 	}
	// 	if len(output.Assets) == 0 {
	// 		output.Assets = nil
	// 		output.SatBindingMap = make(map[int64]*indexer.AssetInfo)
	// 	}
	// }

	for _, protocol := range stpAssetProtocols.ordered {
		if classifier, ok := protocol.(STPAssetOutputClassifier); ok {
			if err := classifier.ClassifyOutputs(p, tx, inputs, outputs); err != nil {
				return nil, nil, err
			}
		}
	}
	return inputs, outputs, nil
}

// 优先选择无用的铭文，再加上小额的utxo
func (p *Manager) SelectUtxosForGarbage(
	address string, excludedUtxoMap map[string]bool,
	inputs []string, requiredValue int64, feeRate int64,
	tx *wire.MsgTx, weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool,
) (*txscript.MultiPrevOutFetcher, []byte, int64, int64, int64, error) {

	var changePkScript []byte
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, nil, 0, 0, 0, err
	}

	selected := make(map[string]*TxOutput)
	localWeightEstimate := *weightEstimate
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	txIns := make([]*wire.TxIn, 0)
	total := int64(0)

	// 先选满足条件的主utxo
	if len(inputs) != 0 {
		for _, u := range inputs {
			if p.isL1SendInputProtected(u) {
				return nil, nil, 0, 0, 0, fmt.Errorf("send garbage input %s is protected", u)
			}
			output, err := p.getL1TxOutput(u)
			if err != nil {
				return nil, nil, 0, 0, 0, err
			}
			if output == nil {
				return nil, nil, 0, 0, 0, fmt.Errorf("send garbage input %s is unavailable", u)
			}
			selected[u] = output

			outpoint := output.OutPoint()
			out := output.OutValue
			txIn := wire.NewTxIn(outpoint, nil, nil)
			txIns = append(txIns, txIn)
			//tx.AddTxIn(txIn)
			prevFetcher.AddPrevOut(*outpoint, &out)
			if inChannel {
				localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
			} else {
				localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
			}
			total += output.OutValue.Value
			if changePkScript == nil {
				changePkScript = output.OutValue.PkScript
			}
		}
		requiredValue = total
	} else {
		utxos, err := p.l1IndexerClient.GetUnusableUtxosWithAddress(address)
		if err != nil || len(utxos) == 0 {
			return nil, nil, 0, 0, 0, fmt.Errorf("no garbage utxo")
		}
		changePkScript = utxos[0].OutValue.PkScript
		for _, u := range utxos {
			if _, ok := excludedUtxoMap[u.OutPointStr]; ok {
				continue
			}
			if p.isL1SendInputProtected(u.OutPointStr) {
				continue
			}
			if excludeRecentBlock {
				if p.IsRecentBlockUtxo(u.UtxoId) {
					continue
				}
			}

			if u.OutValue.Value >= requiredValue {
				continue
			}
			selected[u.OutPointStr] = u

			outpoint := u.OutPoint()
			out := u.OutValue
			txIn := wire.NewTxIn(outpoint, nil, nil)
			txIns = append(txIns, txIn)
			//tx.AddTxIn(txIn)
			prevFetcher.AddPrevOut(*outpoint, &out)
			if inChannel {
				localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
			} else {
				localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
			}
			total += u.OutValue.Value
			if total >= requiredValue {
				break
			}
		}
		if total < requiredValue {
			return nil, nil, 0, 0, 0, fmt.Errorf("no enough garbage utxo, required %d but only %d", requiredValue, total)
		}
	}

	feeUtxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if len(feeUtxos) == 0 {
		return nil, nil, 0, 0, 0, fmt.Errorf("no plain sats")
	}
	// 再选小的utxo作为fee
	for i := len(feeUtxos) - 1; i >= 0; i-- {
		u := feeUtxos[i]
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if _, ok := selected[u.OutPoint]; ok {
			continue
		}

		txOut := OutputInfoToOutput(feeUtxos[i])
		outpoint := txOut.OutPoint()
		out := txOut.OutValue

		txIn := wire.NewTxIn(outpoint, nil, nil)
		//tx.AddTxIn(txIn)
		txIns = append(txIns, txIn)
		prevFetcher.AddPrevOut(*outpoint, &out)
		if inChannel {
			localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += out.Value
		if requiredValue+localWeightEstimate.Fee(feeRate) <= total {
			break
		}
	}
	fee0 := localWeightEstimate.Fee(feeRate)
	changeOutput := total - requiredValue - fee0
	if changeOutput < 0 {
		return nil, nil, 0, 0, 0, fmt.Errorf("no enough plain sats")
	}

	*weightEstimate = localWeightEstimate
	for _, txIn := range txIns {
		tx.AddTxIn(txIn)
	}
	return prevFetcher, changePkScript, requiredValue, changeOutput, fee0, nil
}

// 只用于白聪输出，包括fee
func (p *Manager) SelectUtxosForPlainSats(
	address string, excludedUtxoMap map[string]bool,
	requiredValue int64, feeRate int64,
	tx *wire.MsgTx, weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel, autoAdjust bool,
) (*txscript.MultiPrevOutFetcher, []byte, int64, int64, int64, error) {

	return p.selectUtxosForPlainSatsWithHeight(address, excludedUtxoMap,
		requiredValue, feeRate, tx, weightEstimate, excludeRecentBlock, inChannel, autoAdjust, 0)
}

func (p *Manager) selectUtxosForPlainSatsWithHeight(
	address string, excludedUtxoMap map[string]bool,
	requiredValue int64, feeRate int64,
	tx *wire.MsgTx, weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel, autoAdjust bool,
	maxConfirmedInputHeight int,
) (*txscript.MultiPrevOutFetcher, []byte, int64, int64, int64, error) {
	/* 规则：
	1. 先根据目标输出的value，先选1个，或者最多5个utxo，其聪数量不大于value
	2. 再从其余的聪数量大于330聪的utxo中，凑齐足够的network fee，注意每增加一个输入，其交易的fee就会增加一些
	3. 如果上面的选择方式找不到足够的utxo，就按照老的流程，从最大的开始找。
	不选择330，是因为某些操作会主动切割330作为stub
	*/

	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if len(utxos) == 0 {
		return nil, nil, 0, 0, 0, fmt.Errorf("no plain sats")
	}
	changePkScript := utxos[0].PkScript
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, nil, 0, 0, 0, err
	}

	selected := make(map[string]*indexerwire.TxOutputInfo)
	localWeightEstimate := *weightEstimate
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	txIns := make([]*wire.TxIn, 0)

	// 先选满足条件的主utxo
	total := int64(0)
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		if u.Value == 330 {
			continue
		}
		if u.Value >= requiredValue {
			continue
		}
		selected[u.OutPoint] = u

		txOut := OutputInfoToOutput(u)
		outpoint := txOut.OutPoint()
		out := txOut.OutValue
		txIn := wire.NewTxIn(outpoint, nil, nil)
		txIns = append(txIns, txIn)
		//tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &out)
		if inChannel {
			localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += u.Value
		if total >= requiredValue {
			break
		}
	}

	// 再选小的utxo作为fee
	for i := len(utxos) - 1; i >= 0; i-- {
		u := utxos[i]
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		if u.Value == 330 {
			continue
		}
		if _, ok := selected[u.OutPoint]; ok {
			continue
		}

		txOut := OutputInfoToOutput(utxos[i])
		outpoint := txOut.OutPoint()
		out := txOut.OutValue

		txIn := wire.NewTxIn(outpoint, nil, nil)
		//tx.AddTxIn(txIn)
		txIns = append(txIns, txIn)
		prevFetcher.AddPrevOut(*outpoint, &out)
		if inChannel {
			localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += out.Value
		if requiredValue+localWeightEstimate.Fee(feeRate) <= total {
			break
		}
	}
	fee0 := localWeightEstimate.Fee(feeRate)
	changeOutput := total - requiredValue - fee0
	if changeOutput >= 0 {
		*weightEstimate = localWeightEstimate
		for _, txIn := range txIns {
			tx.AddTxIn(txIn)
		}
		return prevFetcher, changePkScript, requiredValue, changeOutput, fee0, nil
	}

	// 上面所选的utxo不够，换成老的方案：
	prevFetcher = txscript.NewMultiPrevOutFetcher(nil)
	total = 0
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		txOut := OutputInfoToOutput(u)

		outpoint := txOut.OutPoint()
		out := txOut.OutValue

		txIn := wire.NewTxIn(outpoint, nil, nil)
		tx.AddTxIn(txIn)
		prevFetcher.AddPrevOut(*outpoint, &out)
		if inChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += out.Value
		if requiredValue+weightEstimate.Fee(feeRate) <= total {
			break
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	changeOutput = total - requiredValue - fee0
	if changeOutput < 0 {
		if requiredValue == total && autoAdjust {
			// 用户选择了MAX，所以需要修改输出，需要调用者调整输出
			if total < fee0 {
				return nil, nil, 0, 0, 0, fmt.Errorf("no enough plain sats, required %d but only %d",
					requiredValue+fee0, total)
			}
			requiredValue -= fee0
			changeOutput = 0
		} else {
			return nil, nil, 0, 0, 0, fmt.Errorf("no enough plain sats, required %d but only %d",
				requiredValue+fee0, total)
		}
	}

	return prevFetcher, changePkScript, requiredValue, changeOutput, fee0, nil
}

// 对于brc20，返回transfer铭文
func (p *Manager) SelectUtxosForAsset(address string, excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, requiredAmt *Decimal,
	weightEstimate *utils.TxWeightEstimator, excludeRecentBlock, inChannel bool) (
	[]*TxOutput, *Decimal, int64, error) {

	return p.selectUtxosForAssetWithHeight(address, excludedUtxoMap,
		assetName, requiredAmt, weightEstimate, excludeRecentBlock, inChannel, 0)
}

func (p *Manager) selectUtxosForAssetWithHeight(address string, excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, requiredAmt *Decimal,
	weightEstimate *utils.TxWeightEstimator, excludeRecentBlock, inChannel bool,
	maxConfirmedInputHeight int) (
	[]*TxOutput, *Decimal, int64, error) {

	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, assetName)
	if len(utxos) == 0 {
		return nil, nil, 0, fmt.Errorf(ERR_NO_ASSETS)
	}
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, nil, 0, err
	}

	localWeightEstimate := *weightEstimate
	// 先选满足条件的utxo
	total := int64(0)
	var totalAsset *Decimal
	selected := make([]*TxOutput, 0)
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		txOut := OutputInfoToOutput(u)
		if HasMultiAsset(txOut, assetName) {
			continue
		}
		assetAmt := txOut.GetAsset(assetName)
		if assetAmt.Cmp(requiredAmt) > 0 {
			continue
		}
		AlignAsset(txOut, assetName)

		selected = append(selected, txOut)
		if inChannel {
			localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += txOut.OutValue.Value
		totalAsset = totalAsset.Add(assetAmt)
		if totalAsset.Cmp(requiredAmt) >= 0 {
			break
		}
	}
	if totalAsset.Cmp(requiredAmt) >= 0 {
		*weightEstimate = localWeightEstimate
		return selected, totalAsset, total, nil
	}

	// 上面所选的utxo不够，换成老的方案：
	total = int64(0)
	totalAsset = nil
	selected = make([]*TxOutput, 0)
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		txOut := OutputInfoToOutput(u)
		if HasMultiAsset(txOut, assetName) {
			continue
		}
		AlignAsset(txOut, assetName)

		selected = append(selected, txOut)
		if inChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		total += txOut.OutValue.Value
		assetAmt := txOut.GetAsset(assetName)
		totalAsset = totalAsset.Add(assetAmt)
		if totalAsset.Cmp(requiredAmt) >= 0 {
			break
		}
	}

	if totalAsset.Cmp(requiredAmt) < 0 {
		return selected, totalAsset, total, fmt.Errorf(ERR_NO_ENOUGH_ASSETS)
	}
	return selected, totalAsset, total, nil
}

// 根据tx的实际需求（weightEstimate） 选择utxo
// 选择合适大小的utxo，而不是从最大的utxo选择
func (p *Manager) SelectUtxosForFee(
	address string, excludedUtxoMap map[string]bool,
	feeValue int64, feeRate int64,
	weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool) ([]*TxOutput, int64, error) {

	return p.SelectUtxosForFeeV3(NewUtxoMgr(address, p.l1IndexerClient), excludedUtxoMap,
		feeValue, feeRate, weightEstimate, excludeRecentBlock, inChannel)
}

// 根据tx的实际需求（weightEstimate） 选择utxo
// 选择合适大小的utxo，而不是从最大的utxo选择
func (p *Manager) SelectUtxosForFeeV3(
	utxoMgr *UtxoMgr, excludedUtxoMap map[string]bool,
	feeValue int64, feeRate int64,
	weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool) ([]*TxOutput, int64, error) {

	return p.selectUtxosForFeeV3WithHeight(utxoMgr, excludedUtxoMap,
		feeValue, feeRate, weightEstimate, excludeRecentBlock, inChannel, 0)
}

func (p *Manager) selectUtxosForFeeV3WithHeight(
	utxoMgr *UtxoMgr, excludedUtxoMap map[string]bool,
	feeValue int64, feeRate int64,
	weightEstimate *utils.TxWeightEstimator,
	excludeRecentBlock, inChannel bool,
	maxConfirmedInputHeight int) ([]*TxOutput, int64, error) {

	fee0 := weightEstimate.Fee(feeRate)
	localFeeValue := feeValue
	requiredFee := fee0 - localFeeValue
	if requiredFee <= 0 {
		// 不需要新增加fee
		return nil, feeValue, nil
	}

	if err := p.utxoLockerL1.Reload(utxoMgr.GetAddress()); err != nil {
		return nil, 0, err
	}
	feeOutputs := utxoMgr.GetUtxoListWithTicker(&indexer.ASSET_PLAIN_SAT)
	if len(feeOutputs) == 0 {
		Log.Errorf("no plain sats")
		return nil, 0, fmt.Errorf("no plain sats")
	}

	localWeightEstimate := *weightEstimate
	selected := make([]*TxOutput, 0)
	for _, out := range feeOutputs {
		if _, ok := excludedUtxoMap[out.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(out.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(out.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(out.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		if out.Value == 330 {
			continue
		}
		if out.Value > requiredFee {
			continue
		}

		output := OutputInfoToOutput(out)
		localFeeValue += out.Value
		selected = append(selected, output)
		if inChannel {
			localWeightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			localWeightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		if localFeeValue >= localWeightEstimate.Fee(feeRate) {
			break
		}
	}
	if localFeeValue >= localWeightEstimate.Fee(feeRate) {
		*weightEstimate = localWeightEstimate
		utxoMgr.RemoveOutputs(selected)
		return selected, localFeeValue, nil
	}

	// 用老的方案，重新来一遍
	selected = make([]*TxOutput, 0)
	for _, out := range feeOutputs {
		if _, ok := excludedUtxoMap[out.OutPoint]; ok {
			continue
		}
		if p.isL1SendInputProtected(out.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(out.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(out.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		output := OutputInfoToOutput(out)
		feeValue += out.Value
		selected = append(selected, output)
		if inChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}
		if feeValue >= weightEstimate.Fee(feeRate) {
			break
		}
	}

	if feeValue < weightEstimate.Fee(feeRate) {
		return nil, 0, fmt.Errorf("no enough plain sats")
	}

	utxoMgr.RemoveOutputs(selected)
	return selected, feeValue, nil
}

func (p *Manager) SelectUtxosForAsset_SatsNet(address string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, requiredAmt *Decimal) (
	[]*TxOutput_SatsNet, *Decimal, int64, error) {

	utxos := p.l2IndexerClient.GetUtxoListWithTicker(address, assetName)
	if len(utxos) == 0 {
		return nil, nil, 0, fmt.Errorf("no assets")
	}
	p.utxoLockerL2.Reload(address)

	// 先选满足条件的utxo
	totalPlainSats := int64(0)
	var totalAsset *Decimal
	selected := make([]*TxOutput_SatsNet, 0)
	bigger := make([]*TxOutput_SatsNet, 0)
	for _, u := range utxos {
		if _, ok := excludedUtxoMap[u.OutPoint]; ok {
			continue
		}
		if p.utxoLockerL2.IsLocked(u.OutPoint) {
			continue
		}
		txOut := OutputInfoToOutput_SatsNet(u)
		assetAmt := txOut.GetAsset(assetName)
		if assetAmt.Cmp(requiredAmt) > 0 {
			bigger = append(bigger, txOut)
			continue
		}

		selected = append(selected, txOut)
		totalPlainSats += txOut.GetPlainSat()
		totalAsset = totalAsset.Add(assetAmt)
		if totalAsset.Cmp(requiredAmt) >= 0 {
			break
		}
	}
	if totalAsset.Cmp(requiredAmt) >= 0 {
		return selected, totalAsset, totalPlainSats, nil
	}

	// 上面所选的utxo不够，接着从bigger的尾部往前添加
	for i := len(bigger) - 1; i >= 0; i-- {
		txOut := bigger[i]
		selected = append(selected, txOut)
		totalPlainSats += txOut.GetPlainSat()
		assetAmt := txOut.GetAsset(assetName)
		totalAsset = totalAsset.Add(assetAmt)
		if totalAsset.Cmp(requiredAmt) >= 0 {
			break
		}
	}

	if totalAsset.Cmp(requiredAmt) < 0 {
		return nil, nil, 0, fmt.Errorf(ERR_NO_ENOUGH_ASSETS)
	}
	return selected, totalAsset, totalPlainSats, nil
}

// 选择合适大小的utxo，而不是从最大的utxo选择
func (p *Manager) SelectUtxosForFee_SatsNet(address string, excludedUtxoMap map[string]bool,
	feeValue int64) ([]*TxOutput_SatsNet, int64, error) {
	requiredFee := DEFAULT_FEE_SATSNET - feeValue
	if requiredFee <= 0 {
		// 不需要新增加fee
		return nil, feeValue, nil
	}

	feeOutputs := p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if len(feeOutputs) == 0 {
		Log.Errorf("no plain sats")
		return nil, 0, fmt.Errorf("no plain sats")
	}

	var totalPlainSats int64
	bigger := make([]*TxOutput_SatsNet, 0)
	selected := make([]*TxOutput_SatsNet, 0)
	for _, out := range feeOutputs {
		if _, ok := excludedUtxoMap[out.OutPoint]; ok {
			continue
		}
		if p.utxoLockerL2.IsLocked(out.OutPoint) {
			continue
		}
		txOut := OutputInfoToOutput_SatsNet(out)
		plainSats := txOut.GetPlainSat()
		if plainSats > requiredFee {
			bigger = append(bigger, txOut)
			continue
		}

		totalPlainSats += plainSats
		selected = append(selected, txOut)
		if totalPlainSats >= requiredFee {
			break
		}
	}
	if totalPlainSats >= requiredFee {
		return selected, totalPlainSats, nil
	}

	// 上面所选的utxo不够，接着从bigger的尾部往前添加
	for i := len(bigger) - 1; i >= 0; i-- {
		txOut := bigger[i]
		selected = append(selected, txOut)
		totalPlainSats += txOut.GetPlainSat()
		if totalPlainSats >= requiredFee {
			break
		}
	}

	if totalPlainSats < requiredFee {
		return nil, 0, fmt.Errorf("no enough plain sats")
	}

	return selected, totalPlainSats, nil
}

func (p *Manager) SelectUtxosForAssetV2(address string, excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, requiredAmt *Decimal, excludeRecentBlock bool) ([]string, error) {

	var weightEstimate utils.TxWeightEstimator
	selected, _, _, err := p.SelectUtxosForAsset(address, excludedUtxoMap, assetName,
		requiredAmt, &weightEstimate, excludeRecentBlock, false)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0)
	for _, txOut := range selected {
		result = append(result, txOut.OutPointStr)
	}
	return result, nil
}

// 根据输入的 requiredValue 选择utxo
// 选择合适大小的utxo，而不是从最大的utxo选择
func (p *Manager) SelectUtxosForFeeV2(
	address string, excludedUtxoMap map[string]bool,
	requiredValue int64,
	excludeRecentBlock, inChannel bool) ([]*TxOutput, error) {

	if address == "" {
		address = p.wallet.GetAddress()
	}

	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, err
	}
	if requiredValue == 0 {
		requiredValue = MAX_FEE
	}

	bigger := make([]*indexerwire.TxOutputInfo, 0)
	result := make([]*TxOutput, 0)
	total := int64(0)
	for _, u := range utxos {
		utxo := u.OutPoint
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if _, ok := excludedUtxoMap[utxo]; ok {
			continue
		}
		if p.isL1SendInputProtected(utxo) {
			continue
		}
		if u.Value > requiredValue {
			bigger = append(bigger, u)
			continue
		}

		total += u.Value
		result = append(result, u.ToTxOutput())
		if total >= requiredValue {
			break
		}
	}

	if total >= requiredValue {
		return result, nil
	}

	// 上面所选的utxo不够，接着从bigger的尾部往前添加
	for i := len(bigger) - 1; i >= 0; i-- {
		txOut := bigger[i]
		result = append(result, txOut.ToTxOutput())
		output := OutputInfoToOutput(txOut)
		total += output.GetPlainSat()
		if total >= requiredValue {
			break
		}
	}

	if total < requiredValue {
		return nil, fmt.Errorf("no enough utxo for fee, require %d but only %d", requiredValue, total)
	}

	return result, nil
}

func (p *Manager) SelectUtxosForFeeV2WithMgr(
	utxoMgr *UtxoMgr, excludedUtxoMap map[string]bool,
	requiredValue int64, excludeRecentBlock bool) ([]*TxOutput, error) {

	if utxoMgr == nil {
		return nil, fmt.Errorf("nil utxo manager")
	}
	address := utxoMgr.GetAddress()
	utxos := utxoMgr.GetUtxoListWithTicker(&indexer.ASSET_PLAIN_SAT)
	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, err
	}
	if requiredValue == 0 {
		requiredValue = MAX_FEE
	}

	bigger := make([]*indexer.AssetsInUtxo, 0)
	result := make([]*TxOutput, 0)
	total := int64(0)
	for _, u := range utxos {
		utxo := u.OutPoint
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if _, ok := excludedUtxoMap[utxo]; ok {
			continue
		}
		if p.isL1SendInputProtected(utxo) {
			continue
		}
		if u.Value > requiredValue {
			bigger = append(bigger, u)
			continue
		}

		total += u.Value
		result = append(result, u.ToTxOutput())
		if total >= requiredValue {
			break
		}
	}

	if total >= requiredValue {
		utxoMgr.RemoveOutputs(result)
		return result, nil
	}

	for i := len(bigger) - 1; i >= 0; i-- {
		output := bigger[i].ToTxOutput()
		result = append(result, output)
		total += output.GetPlainSat()
		if total >= requiredValue {
			break
		}
	}

	if total < requiredValue {
		return nil, fmt.Errorf("no enough utxo for fee, require %d but only %d", requiredValue, total)
	}

	utxoMgr.RemoveOutputs(result)
	return result, nil
}

func (p *Manager) SelectUtxosForAssetV2_SatsNet(address string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, requiredAmt *Decimal) ([]string, error) {

	selected, _, _, err := p.SelectUtxosForAsset_SatsNet(address, excludedUtxoMap, assetName,
		requiredAmt)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0)
	for _, txOut := range selected {
		result = append(result, txOut.OutPointStr)
	}
	return result, nil
}

// 选择合适大小的utxo，而不是从最大的utxo选择
func (p *Manager) SelectUtxosForFeeV2_SatsNet(address string, excludedUtxoMap map[string]bool,
	requiredValue int64) ([]string, error) {
	if address == "" {
		address = p.wallet.GetAddress()
	}

	utxos := p.l2IndexerClient.GetUtxoListWithTicker(address, &indexer.ASSET_PLAIN_SAT)
	p.utxoLockerL2.Reload(address)
	if requiredValue == 0 {
		requiredValue = DEFAULT_FEE_SATSNET
	}

	bigger := make([]*TxOutput_SatsNet, 0)
	result := make([]string, 0)
	total := int64(0)
	for _, u := range utxos {
		utxo := u.OutPoint
		if _, ok := excludedUtxoMap[utxo]; ok {
			continue
		}
		if p.utxoLockerL2.IsLocked(utxo) {
			continue
		}
		output := OutputInfoToOutput_SatsNet(u)
		plainSats := output.GetPlainSat()
		if plainSats > requiredValue {
			bigger = append(bigger, output)
			continue
		}

		total += plainSats
		result = append(result, utxo)
		if total >= requiredValue {
			break
		}
	}

	if total >= requiredValue {
		return result, nil
	}

	// 上面所选的utxo不够，接着从bigger的尾部往前添加
	for i := len(bigger) - 1; i >= 0; i-- {
		txOut := bigger[i]
		result = append(result, txOut.OutPointStr)
		total += txOut.GetPlainSat()
		if total >= requiredValue {
			break
		}
	}

	if total < requiredValue {
		return nil, fmt.Errorf("no enough utxo for fee, require %d but only %d", requiredValue, total)
	}

	return result, nil
}

// v3
// 构造发送1聪资产到指定地址的Tx，需要提前准备stub,返回值包括了stub的聪
func (p *Manager) BuildSendOrdxTxWithStub(srcAddress string, excluded map[string]bool, destAddr string, assetName *AssetName,
	amt int64, stub string, feeRate int64, memo []byte, excludeRecentBlock, inChannel bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	return p.buildSendOrdxTxWithStubWithHeight(srcAddress, excluded, destAddr, assetName,
		amt, stub, feeRate, memo, excludeRecentBlock, inChannel, 0)
}

func (p *Manager) buildSendOrdxTxWithStubWithHeight(srcAddress string, excluded map[string]bool, destAddr string, assetName *AssetName,
	amt int64, stub string, feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	destPkScript, err := GetPkScriptFromAddress(destAddr)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", destAddr, err)
	}

	address := srcAddress
	utxos := p.l1IndexerClient.GetUtxoListWithTicker(address, &assetName.AssetName)
	if len(utxos) == 0 {
		return nil, nil, 0, fmt.Errorf("no assets %s in %s", assetName.String(), address)
	}

	total := int64(0)
	var totalAsset *Decimal
	inputVect := make([]*TxOutput, 0)
	var weightEstimate utils.TxWeightEstimator
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)

	stubInfo, err := p.GetTxOutFromRawTx(stub)
	if err != nil {
		return nil, nil, 0, err
	}
	if inChannel {
		weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize) // stub input
	} else {
		weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
	}

	total += stubInfo.Value()
	inputVect = append(inputVect, stubInfo)
	outpoint := stubInfo.OutPoint()
	out := stubInfo.OutValue
	prevFetcher.AddPrevOut(*outpoint, &out)

	if err := p.utxoLockerL1.Reload(address); err != nil {
		return nil, nil, 0, err
	}
	var changePkScript []byte
	for _, u := range utxos {
		if p.isL1SendInputProtected(u.OutPoint) {
			continue
		}
		if excludeRecentBlock {
			if p.IsRecentBlockUtxo(u.UtxoId) {
				continue
			}
		}
		if p.confirmedUtxoAfterHeight(u.UtxoId, maxConfirmedInputHeight) {
			continue
		}
		if _, ok := excluded[u.OutPoint]; ok {
			continue
		}
		txOut := OutputInfoToOutput(u)

		if HasMultiAsset(txOut, &assetName.AssetName) {
			continue
		}
		AlignAsset(txOut, &assetName.AssetName) //  否则TxOutput.Split 会失败

		inputVect = append(inputVect, txOut)
		outpoint := txOut.OutPoint()
		out := txOut.OutValue

		prevFetcher.AddPrevOut(*outpoint, &out)
		if inChannel {
			weightEstimate.AddWitnessInput(utils.MultiSigWitnessSize)
		} else {
			weightEstimate.AddTaprootKeySpendInput(txscript.SigHashDefault)
		}

		total += out.Value
		assetAmt := txOut.GetAsset(&assetName.AssetName)
		totalAsset = totalAsset.Add(assetAmt)

		if changePkScript == nil && assetAmt.Sign() != 0 {
			changePkScript = out.PkScript
		}

		if totalAsset.Int64() >= amt {
			break
		}
	}
	if totalAsset.Int64() < amt {
		return nil, nil, 0, fmt.Errorf("no enough asset %s, required %d but only %d", assetName.String(), amt, totalAsset.Int64())
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	allInput := indexer.NewTxOutput(0)
	for _, output := range inputVect {
		tx.AddTxIn(output.TxIn())
		allInput.Append(output)
	}

	totalOutputSats := int64(0)
	remainingOutput := allInput

	// 插桩
	var output *TxOutput
	requiredAmt := indexer.NewDefaultDecimal(amt)
	output, remainingOutput, err = remainingOutput.Split(&assetName.AssetName, 0, requiredAmt)
	if err != nil {
		return nil, nil, 0, err
	}
	if output.Value() >= 330 { // 目标输出
		txOut0 := &wire.TxOut{
			PkScript: destPkScript,
			Value:    output.Value(),
		}
		tx.AddTxOut(txOut0)
		weightEstimate.AddTxOutput(txOut0)
		totalOutputSats += output.Value()
	} else {
		return nil, nil, 0, fmt.Errorf("output is less than 330 sats")
	}

	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	var feeValue int64
	// 资产余额
	if totalAsset.Cmp(requiredAmt) > 0 {
		assetChange := indexer.DecimalSub(totalAsset, requiredAmt)

		// 这里有可能remainingOutput不足330，需要提前补足
		if remainingOutput.Value() < 330 {
			// 接入feeValue
			feeValue -= 330
			remainingOutput.OutValue.Value += 330
		}

		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&assetName.AssetName, 0, assetChange)
		if err != nil {
			return nil, nil, 0, err
		}
		if output.Value() >= 330 { // change
			txOut1 := &wire.TxOut{
				PkScript: changePkScript,
				Value:    output.Value(),
			}
			tx.AddTxOut(txOut1)
			weightEstimate.AddTxOutput(txOut1)
			totalOutputSats += output.Value()
		} else {
			return nil, nil, 0, fmt.Errorf("output is less than 330 sats")
		}
	}

	fee0 := weightEstimate.Fee(feeRate)
	if remainingOutput != nil {
		feeValue += remainingOutput.Value()
	}

	if feeValue < fee0 {
		// 增加fee
		var selected []*TxOutput
		selected, feeValue, err = p.selectUtxosForFeeV3WithHeight(NewUtxoMgr(srcAddress, p.l1IndexerClient), excluded, feeValue,
			feeRate, &weightEstimate, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	weightEstimate.AddP2TROutput() // fee change
	fee1 := weightEstimate.Fee(feeRate)

	if feeValue < fee0 {
		return nil, nil, 0, fmt.Errorf("no enough fee")
	}

	feeChange := feeValue - fee1
	if feeChange >= 330 {
		txOut2 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(feeChange),
		}
		tx.AddTxOut(txOut2)
	} else {
		feeChange = 0
	}
	if len(memo) > 0 {
		txOut3 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut3)
	}

	return tx, prevFetcher, feeValue - feeChange + stubInfo.Value(), nil
}

func (p *Manager) BuildSendOrdxTxWithStubFromAddress(localWallet common.Wallet, srcAddress string, destAddr string, assetName *AssetName,
	amt int64, stub string, feeRate int64, memo []byte, inChannel, excludeRecentBlock bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	return p.buildSendOrdxTxWithStubFromAddressWithHeight(localWallet, srcAddress, destAddr, assetName,
		amt, stub, feeRate, memo, inChannel, excludeRecentBlock, 0)
}

func (p *Manager) buildSendOrdxTxWithStubFromAddressWithHeight(localWallet common.Wallet, srcAddress string, destAddr string, assetName *AssetName,
	amt int64, stub string, feeRate int64, memo []byte, inChannel, excludeRecentBlock bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	if localWallet == nil {
		localWallet = p.wallet
	}
	if srcAddress == "" && localWallet != nil {
		srcAddress = localWallet.GetAddress()
	}

	excluded := make(map[string]bool)
	if inChannel {
		if channel := p.GetChannel(srcAddress); channel != nil {
			channel.Mutex.RLock()
			excluded = channel.UtxosInControl()
			channel.Mutex.RUnlock()
		}
	}

	return p.buildSendOrdxTxWithStubWithHeight(srcAddress, excluded, destAddr, assetName, amt, stub, feeRate, memo, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
}

func (p *Manager) batchSendSourceContext(localWallet common.Wallet, srcAddress string, inChannel bool) (common.Wallet, map[string]bool) {
	if localWallet == nil {
		localWallet = p.wallet
	}
	if srcAddress == "" && localWallet != nil {
		srcAddress = localWallet.GetAddress()
	}

	excluded := make(map[string]bool)
	if inChannel {
		if channel := p.GetChannel(srcAddress); channel != nil {
			channel.Mutex.RLock()
			excluded = channel.UtxosInControl()
			channel.Mutex.RUnlock()
			if localWallet == p.wallet {
				localWallet = channel.LocalWallet()
			}
		}
	}

	return localWallet, excluded
}

func (p *Manager) BuildBatchSendTxV3BTCFromAddress(srcAddress string, dest []*SendAssetInfo,
	feeRate int64, memo []byte, inChannel, excludeRecentBlock bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	return p.buildBatchSendTxWithAddressHeight_btc(srcAddress, dest, feeRate, memo,
		inChannel, excludeRecentBlock, 0)
}

func (p *Manager) buildBatchSendTxWithAddressHeight_btc(srcAddress string, dest []*SendAssetInfo,
	feeRate int64, memo []byte, inChannel, excludeRecentBlock bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	_, excluded := p.batchSendSourceContext(nil, srcAddress, inChannel)
	if srcAddress == "" && p.wallet != nil {
		srcAddress = p.wallet.GetAddress()
	}
	return p.buildBatchSendTxWithHeight_btc(srcAddress, excluded, dest, feeRate, memo, excludeRecentBlock, inChannel, false, maxConfirmedInputHeight)
}

func (p *Manager) BuildBatchSendTxV3OrdxFromAddress(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, memo []byte, inChannel, excludeRecentBlock, payFeeByLocalAddress bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	return p.buildBatchSendTxWithAddressHeight_ordx(localWallet, srcAddress, dest, assetName,
		feeRate, memo, inChannel, excludeRecentBlock, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithAddressHeight_ordx(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, memo []byte, inChannel, excludeRecentBlock, payFeeByLocalAddress bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	localWallet, excluded := p.batchSendSourceContext(localWallet, srcAddress, inChannel)
	if srcAddress == "" && localWallet != nil {
		srcAddress = localWallet.GetAddress()
	}
	return p.buildBatchSendTxWithHeight_ordx(srcAddress, excluded, dest, assetName, feeRate, memo, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, maxConfirmedInputHeight)
}

func (p *Manager) BuildBatchSendTxV3RunesFromAddress(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, inChannel, excludeRecentBlock, payFeeByLocalAddress bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	return p.buildBatchSendTxWithAddressHeight_runes(localWallet, srcAddress, dest, assetName,
		feeRate, inChannel, excludeRecentBlock, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithAddressHeight_runes(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, inChannel, excludeRecentBlock, payFeeByLocalAddress bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {
	localWallet, excluded := p.batchSendSourceContext(localWallet, srcAddress, inChannel)
	if srcAddress == "" && localWallet != nil {
		srcAddress = localWallet.GetAddress()
	}
	return p.buildBatchSendTxWithHeight_runes(srcAddress, excluded, dest, assetName, feeRate, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, maxConfirmedInputHeight)
}

func (p *Manager) BuildBatchSendTxV3BRC20FromAddress(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, memo []byte, inChannel, excludeRecentBlock, payFeeByLocalAddress bool) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, []*InscribeResv, error) {
	return p.buildBatchSendTxWithAddressHeight_brc20(localWallet, srcAddress, dest, assetName,
		feeRate, memo, inChannel, excludeRecentBlock, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithAddressHeight_brc20(localWallet common.Wallet, srcAddress string, dest []*SendAssetInfo,
	assetName *AssetName, feeRate int64, memo []byte, inChannel, excludeRecentBlock, payFeeByLocalAddress bool,
	maxConfirmedInputHeight int) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, []*InscribeResv, error) {
	localWallet, excluded := p.batchSendSourceContext(localWallet, srcAddress, inChannel)
	if srcAddress == "" && localWallet != nil {
		srcAddress = localWallet.GetAddress()
	}
	return p.buildBatchSendTxWithHeight_brc20(srcAddress, excluded, dest, assetName, feeRate, memo, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, maxConfirmedInputHeight)
}

// 构建tx，发送给多个地址不同数量的资产。对于ordx资产，允许插桩，但这种情况下只允许一个地址
// 不需要提前预估手续费，能更好利用utxo资源。如果是发送白聪，支持全部发送（内部自动调整发送数量）。
func (p *Manager) BatchSendAssetsV3(dest []*SendAssetInfo,
	assetNameStr string, feeRate int64, memo []byte,
	reason string, autoAdjust bool) (string, int64, error) {

	if p.wallet == nil {
		return "", 0, fmt.Errorf("wallet is not created/unlocked")
	}
	if !IsValidNullData(memo) {
		return "", 0, fmt.Errorf("invalid length of null data %d", len(memo))
	}

	name := ParseAssetString(assetNameStr)
	if name == nil {
		return "", 0, fmt.Errorf("invalid asset name %s", assetNameStr)
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	if name.Protocol == "rgb11" {
		tx, fee, err := p.sendRGB11Assets(p.wallet, dest, name, feeRate, memo)
		if tx == nil {
			return "", fee, err
		}
		return tx.TxID(), fee, err
	}
	tickerInfo := p.getTickerInfo(name)
	if tickerInfo == nil {
		return "", 0, fmt.Errorf("can't get ticker %s info", assetNameStr)
	}
	assetName := GetAssetName(tickerInfo)

	release, restoreErr := p.beginL1Send(p.wallet)
	if restoreErr != nil {
		return "", 0, restoreErr
	}
	defer release()

	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()

	var tx *wire.MsgTx
	var prevFetcher *txscript.MultiPrevOutFetcher
	var fee int64
	var err error

	srcAddr := p.wallet.GetAddress()
	var inscribes []*InscribeResv
	defer func() { p.unlockOpenInscribes(inscribes) }()
	excluded := make(map[string]bool)
	switch name.Protocol {
	case "": // btc
		tx, prevFetcher, fee, err = p.BuildBatchSendTxV3_btc(srcAddr, excluded,
			dest, feeRate, memo, false, false, autoAdjust)
	case indexer.PROTOCOL_NAME_ORDX:
		tx, prevFetcher, fee, err = p.buildBatchSendTxWithStubGenerator_ordx(srcAddr, excluded,
			dest, assetName, feeRate, memo, false, false, p.wallet, false, 0, p.generateStubUtxosLocked)
	case indexer.PROTOCOL_NAME_RUNES:
		if len(memo) != 0 { // TODO 等主网支持多个op_return后再修改
			return "", 0, fmt.Errorf("do not attach memo when send runes asset")
		}
		tx, prevFetcher, fee, err = p.BuildBatchSendTxV3_runes(srcAddr, excluded,
			dest, assetName, feeRate, false, false, p.wallet, false)
	case indexer.PROTOCOL_NAME_BRC20:
		tx, prevFetcher, fee, inscribes, err = p.BuildBatchSendTxV3_brc20(srcAddr,
			excluded, dest, assetName, feeRate, memo, false, false, p.wallet, false)
	default:
		protocol, resolveErr := STPAssetProtocolFor(name, STPOpTransfer)
		if resolveErr != nil {
			return "", 0, resolveErr
		}
		plan, planErr := protocol.BuildTransfer(p, STPAssetTransferRequest{
			Wallet: p.wallet, Address: srcAddr, Destinations: dest, Asset: assetName, FeeRate: feeRate, Memo: memo,
		})
		if plan != nil {
			inscribes = plan.PrevTxs
		}
		if planErr != nil {
			return "", 0, planErr
		}
		if plan == nil || plan.Tx == nil || plan.PrevFetcher == nil {
			return "", 0, fmt.Errorf("asset protocol returned an incomplete transfer plan")
		}
		snapshotSTPAssetLayout(plan.Tx, nil, nil, true, plan)
		if err := protocol.Verify(STPAssetVerification{Operation: STPOpTransfer, Tx: plan.Tx, Plan: plan}); err != nil {
			return "", 0, err
		}
		tx, prevFetcher, fee, inscribes = plan.Tx, plan.PrevFetcher, plan.Fee, plan.PrevTxs
	}
	if err != nil {
		return "", 0, err
	}
	// sign
	tx, err = p.SignTx(tx, prevFetcher)
	if err != nil {
		Log.Errorf("SignTx_SatsNet failed. %v", err)
		return "", 0, err
	}

	var txs []*wire.MsgTx
	if len(inscribes) != 0 {
		for _, insc := range inscribes {
			txs = append(txs, insc.CommitTx)
			txs = append(txs, insc.RevealTx)
		}
		txs = append(txs, tx)
		err = p.TestAcceptance(txs)
		if err != nil {
			Log.Errorf("TestAcceptance failed. %v", err)
			return "", 0, err
		}
	} else {
		txs = []*wire.MsgTx{tx}
	}

	err = p.BroadcastTxs(txs)
	if err != nil {
		Log.Errorf("BroadcastTxs failed. %v", err)
		return "", 0, err
	}
	for _, insc := range inscribes {
		insc.Status = RS_CLOSED
	}

	Log.Infof("BatchSendAssetsV3 succeed. %s %d", tx.TxID(), fee)

	return tx.TxID(), fee, nil
}

// 给多个地址发送不同数量的白聪，支持全部发送
func (p *Manager) BuildBatchSendTxV3_btc(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel, autoAdjust bool,
) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	return p.buildBatchSendTxWithHeight_btc(srcAddress, excluded, dest, feeRate,
		memo, excludeRecentBlock, inChannel, autoAdjust, 0)
}

func (p *Manager) buildBatchSendTxWithHeight_btc(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel, autoAdjust bool,
	maxConfirmedInputHeight int,
) (*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	tx := wire.NewMsgTx(wire.TxVersion)
	var requiredValue int64
	var weightEstimate utils.TxWeightEstimator
	for _, d := range dest {
		if d.AssetName != nil {
			if d.AssetName.String() != indexer.ASSET_PLAIN_SAT.String() {
				return nil, nil, 0, fmt.Errorf("the asset name is not equal")
			}
		}
		value := d.Value + d.AssetAmt.Int64()
		if value < 330 {
			return nil, nil, 0, fmt.Errorf("value should be larger than 330")
		}
		pkScript, err := GetPkScriptFromAddress(d.Address)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", d.Address, err)
		}

		requiredValue += value
		weightEstimate.AddP2TROutput() // output
		txOut := &wire.TxOut{
			PkScript: pkScript,
			Value:    value,
		}
		tx.AddTxOut(txOut)
	}
	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	prevFetcher, changePkScript, outputValue, changeOutput, fee0, err :=
		p.selectUtxosForPlainSatsWithHeight(srcAddress, excluded, requiredValue, feeRate,
			tx, &weightEstimate, excludeRecentBlock, inChannel, autoAdjust, maxConfirmedInputHeight)
	if err != nil {
		return nil, nil, 0, err
	}
	if outputValue != requiredValue {
		// 刚好输出等于所有可用的白聪，才会调整输出的聪数量
		// 调整输出 TODO　由调用方决定要不要调整
		if autoAdjust {
			if len(dest) != 1 {
				return nil, nil, 0, fmt.Errorf("no enough plain sats")
			}
			tx.TxOut[0].Value = outputValue
		} else {
			return nil, nil, 0, fmt.Errorf("no enough plain sats")
		}
	}

	weightEstimate.AddP2TROutput() // fee
	fee1 := weightEstimate.Fee(feeRate)

	fee := fee0
	changeOutput += fee0 - fee1
	if changeOutput >= 330 {
		fee = fee1
		txOut2 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(changeOutput),
		}
		tx.AddTxOut(txOut2)
	} else {
		fee = fee1 + changeOutput
	}

	if len(memo) > 0 {
		txOut3 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut3)
	}

	return tx, prevFetcher, fee, nil
}

func (p *Manager) buildBatchSendTxV3_fee(
	utxoMgr *UtxoMgr, excluded map[string]bool,
	excludeRecentBlock, inChannel bool,
	tx *wire.MsgTx, weightEstimate *utils.TxWeightEstimator, prevFetcher *txscript.MultiPrevOutFetcher,
	feeValue, feeRate int64, changePkScript []byte) (int64, error) {

	return p.buildBatchSendTxV3FeeWithHeight(utxoMgr, excluded,
		excludeRecentBlock, inChannel, tx, weightEstimate, prevFetcher,
		feeValue, feeRate, changePkScript, 0)
}

func (p *Manager) buildBatchSendTxV3FeeWithHeight(
	utxoMgr *UtxoMgr, excluded map[string]bool,
	excludeRecentBlock, inChannel bool,
	tx *wire.MsgTx, weightEstimate *utils.TxWeightEstimator, prevFetcher *txscript.MultiPrevOutFetcher,
	feeValue, feeRate int64, changePkScript []byte, maxConfirmedInputHeight int) (int64, error) {

	fee0 := weightEstimate.Fee(feeRate)
	if feeValue < fee0 {
		// 增加fee
		var err error
		var selected []*TxOutput
		selected, feeValue, err = p.selectUtxosForFeeV3WithHeight(utxoMgr, excluded, feeValue,
			feeRate, weightEstimate, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
		if err != nil {
			return 0, err
		}
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		}
	}

	fee0 = weightEstimate.Fee(feeRate)
	if feeValue < fee0 {
		return 0, fmt.Errorf("no enough fee")
	}

	// fee change
	if inChannel {
		weightEstimate.AddP2WSHOutput()
	} else {
		weightEstimate.AddP2TROutput()
	}
	fee1 := weightEstimate.Fee(feeRate)
	fee := fee0

	if feeValue < fee0 {
		return 0, fmt.Errorf("no enough fee")
	}

	feeChange := feeValue - fee1
	if feeChange >= 330 {
		fee = fee1
		txOut4 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    int64(feeChange),
		}
		tx.AddTxOut(txOut4)
	} else {
		fee = fee1 + feeChange
	}

	return fee, nil
}

// 给不同地址发送不同数量的资产，只支持ordx协议，只支持一个桩
// 资产和聪分别放在两个utxo中
func (p *Manager) BuildBatchSendTxV3_ordx(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	return p.buildBatchSendTxWithHeight_ordx(srcAddress, excluded, dest, assetName,
		feeRate, memo, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithHeight_ordx(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool, maxConfirmedInputHeight int) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	return p.buildBatchSendTxWithStubGenerator_ordx(srcAddress, excluded, dest, assetName,
		feeRate, memo, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress,
		maxConfirmedInputHeight, p.GenerateStubUtxos)
}

func (p *Manager) buildBatchSendTxWithStubGenerator_ordx(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool, maxConfirmedInputHeight int,
	generateWalletStubs func(common.Wallet, int, int64) (string, int64, error)) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	if localWallet == nil {
		localWallet = p.wallet
	}

	tx := wire.NewMsgTx(wire.TxVersion)

	var requiredValue int64
	var requiredAmt *Decimal
	var destPkScript [][]byte
	var stubNum int
	for _, d := range dest {
		if d.AssetName != nil {
			if d.AssetName.String() != assetName.String() {
				return nil, nil, 0, fmt.Errorf("the asset name is not equal")
			}
		}
		if d.Value != 0 && d.Value < 330 {
			return nil, nil, 0, fmt.Errorf("value should be larger than 330")
		}
		pkScript, err := GetPkScriptFromAddress(d.Address)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", d.Address, err)
		}

		destPkScript = append(destPkScript, pkScript)
		requiredAmt = requiredAmt.Add(d.AssetAmt)
		if d.AssetAmt.Int64()%int64(assetName.N) != 0 {
			return nil, nil, 0, fmt.Errorf("the asset amt should be times of bindingsat")
		}
		if indexer.GetBindingSatNum(d.AssetAmt, uint32(assetName.N)) < 330 {
			stubNum++
		}
		requiredValue += d.Value
	}

	if stubNum > 1 {
		return nil, nil, 0, fmt.Errorf("only support to send a small asset to one address")
	}
	if stubNum == 1 {
		if len(dest) > 1 {
			return nil, nil, 0, fmt.Errorf("only support to send a small asset to one address")
		}
		if requiredValue > 0 {
			return nil, nil, 0, fmt.Errorf("only support to send a small asset to one address")
		}

		var err error
		var stubs []string
		var stubFee int64

		stubs, err = p.GetUtxosForStubs(srcAddress, stubNum, excluded)
		if err != nil {
			// 重新生成
			var stubTx string
			var fee int64
			if inChannel {
				stubTx, fee, err = p.CoGenerateStubUtxos(localWallet, stubNum+10, feeRate, "", 0, false)
			} else {
				stubTx, fee, err = generateWalletStubs(localWallet, 2, feeRate)
			}
			if err != nil {
				Log.Errorf("GenerateStubUtxos %d failed, %v", stubNum+10, err)
				return nil, nil, 0, err
			}
			Log.Infof("buildBatchSendTxV3_ordx GenerateStubUtxos %s %d", stubTx, fee)
			for i := range stubNum {
				stubs = append(stubs, fmt.Sprintf("%s:%d", stubTx, i))
			}
			stubFee = fee
		}

		tx, prevFetch, fee, err := p.buildSendOrdxTxWithStubWithHeight(srcAddress, excluded, dest[0].Address, assetName,
			dest[0].AssetAmt.Int64(), stubs[0], feeRate, memo, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
		if err != nil {
			return nil, nil, stubFee, err
		}
		return tx, prevFetch, fee + stubFee, nil
	}

	var weightEstimate utils.TxWeightEstimator
	selected, totalAsset, total, err := p.selectUtxosForAssetWithHeight(srcAddress, excluded,
		&assetName.AssetName, requiredAmt, &weightEstimate, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
	if err != nil {
		return nil, nil, 0, err
	}
	var prefix int64
	selected, prefix, _ = AdjustInputsForSplicingIn(selected, assetName)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	allInput := indexer.NewTxOutput(0)
	for _, output := range selected {
		tx.AddTxIn(output.TxIn())
		prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
		allInput.Append(output)
	}
	changePkScript := selected[0].OutValue.PkScript

	totalOutputSats := int64(0)
	remainingOutput := allInput
	if prefix >= 330 {
		// 前面切割一小部分白聪出来
		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&ASSET_PLAIN_SAT, prefix, nil)
		if err != nil {
			return nil, nil, 0, err
		}

		txOut0 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    output.Value(),
		}
		tx.AddTxOut(txOut0)
		weightEstimate.AddTxOutput(txOut0)
		totalOutputSats += output.Value()
	}

	for i, user := range dest {
		var output *TxOutput
		output, remainingOutput, err = remainingOutput.Split(&assetName.AssetName, 0, user.AssetAmt)
		if err != nil {
			return nil, nil, 0, err
		}
		if output.Value() >= 330 {
			txOut1 := &wire.TxOut{
				PkScript: destPkScript[i],
				Value:    output.Value(),
			}
			tx.AddTxOut(txOut1)
			weightEstimate.AddTxOutput(txOut1)
			totalOutputSats += output.Value()
		}
	}

	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	// 资产余额：资产可能不足330，余额也可能不足330
	var feeValue int64
	if totalAsset.Cmp(requiredAmt) > 0 {
		if remainingOutput.OutValue.Value < 330 {
			// 先补充：从后面补充
			feeValue = remainingOutput.OutValue.Value - 330
			remainingOutput.OutValue.Value = 330
		}
		txOut2 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    remainingOutput.Value(),
		}

		tx.AddTxOut(txOut2)
		weightEstimate.AddTxOutput(txOut2)
		totalOutputSats += txOut2.Value
	}

	// 输出白聪
	if requiredValue != 0 {
		for i, user := range dest {
			if user.Value >= 330 {
				txOut3 := &wire.TxOut{
					PkScript: destPkScript[i],
					Value:    user.Value,
				}
				tx.AddTxOut(txOut3)
				weightEstimate.AddTxOutput(txOut3)
				totalOutputSats += user.Value
			}
		}
	}

	var utxoMgr *UtxoMgr
	var feeChangePkScript []byte
	feeInChannel := inChannel
	if payFeeByLocalAddress {
		feeChangePkScript, err = GetP2TRpkScript(localWallet.GetPaymentPubKey())
		if err != nil {
			return nil, nil, 0, err
		}
		utxoMgr = NewUtxoMgr(localWallet.GetAddress(), p.l1IndexerClient)
		feeInChannel = false
	} else {
		feeChangePkScript = changePkScript
		utxoMgr = NewUtxoMgr(srcAddress, p.l1IndexerClient)
	}
	feeValue += total - totalOutputSats
	fee, err := p.buildBatchSendTxV3FeeWithHeight(utxoMgr, excluded,
		excludeRecentBlock, feeInChannel, tx, &weightEstimate, prevFetcher,
		feeValue, feeRate, feeChangePkScript, maxConfirmedInputHeight)
	if err != nil {
		return nil, nil, 0, err
	}

	if len(memo) > 0 {
		txOut5 := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut5)
	}

	return tx, prevFetcher, fee, nil
}

// 给不同地址发送不同数量的资产，只支持runes协议, 目标地址不能太多，会超出op_return的限制
func (p *Manager) BuildBatchSendTxV3_runes(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	return p.buildBatchSendTxWithHeight_runes(srcAddress, excluded, dest, assetName,
		feeRate, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithHeight_runes(srcAddress string, excluded map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool, maxConfirmedInputHeight int) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, error) {

	var requiredValue int64
	var requiredAmt *Decimal
	var destPkScript [][]byte
	for _, d := range dest {
		if d.AssetName != nil {
			if d.AssetName.String() != assetName.String() {
				return nil, nil, 0, fmt.Errorf("the asset name is not equal")
			}
		}
		if d.Value != 0 && d.Value < 330 {
			return nil, nil, 0, fmt.Errorf("value should be larger than 330")
		}
		pkScript, err := GetPkScriptFromAddress(d.Address)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("GetPkScriptFromAddress %s failed. %v", d.Address, err)
		}

		destPkScript = append(destPkScript, pkScript)
		requiredAmt = requiredAmt.Add(d.AssetAmt)
		requiredValue += d.Value
	}

	var weightEstimate utils.TxWeightEstimator
	selected, totalAsset, total, err := p.selectUtxosForAssetWithHeight(srcAddress, excluded,
		&assetName.AssetName, requiredAmt, &weightEstimate, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
	if err != nil {
		return nil, nil, 0, err
	}
	changePkScript := selected[0].OutValue.PkScript

	tx := wire.NewMsgTx(wire.TxVersion)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	for _, output := range selected {
		tx.AddTxIn(output.TxIn())
		prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
	}

	transferEdicts := make([]runestone.Edict, 0)
	runeId, err := p.getRuneIdFromName(&assetName.AssetName)
	if err != nil {
		return nil, nil, 0, err
	}
	totalOutputSats := int64(0)
	for i, user := range dest {
		txOut1 := &wire.TxOut{
			PkScript: destPkScript[i],
			Value:    330,
		}
		tx.AddTxOut(txOut1)
		weightEstimate.AddTxOutput(txOut1)
		totalOutputSats += 330
		transferEdicts = append(transferEdicts, runestone.Edict{
			ID:     *runeId,
			Output: uint32(len(tx.TxOut) - 1),
			Amount: user.AssetAmt.ToUint128(),
		})
	}

	var runePointer *uint32
	if totalAsset.Cmp(requiredAmt) > 0 {
		txOut0 := &wire.TxOut{
			PkScript: changePkScript,
			Value:    330,
		}
		tx.AddTxOut(txOut0)
		weightEstimate.AddTxOutput(txOut0)
		totalOutputSats += 330
		pointer := uint32(len(tx.TxOut) - 1)
		runePointer = &pointer
	}

	// 输出白聪
	if requiredValue != 0 {
		for i, user := range dest {
			if user.Value >= 330 {
				txOut3 := &wire.TxOut{
					PkScript: destPkScript[i],
					Value:    user.Value,
				}
				tx.AddTxOut(txOut3)
				weightEstimate.AddTxOutput(txOut3)
				totalOutputSats += user.Value
			}
		}
	}

	var nullDataScript []byte
	if len(transferEdicts) > 0 {
		nullDataScript, err = EncipherRunePayloadWithPointer(transferEdicts, runePointer)
		if err != nil {
			Log.Errorf("too many edicts, %d, %v", len(transferEdicts), err)
			return nil, nil, 0, err
		}
		weightEstimate.AddOutput(nullDataScript)
	}

	var utxoMgr *UtxoMgr
	var feeChangePkScript []byte
	feeInChannel := inChannel
	if payFeeByLocalAddress {
		feeChangePkScript, err = GetP2TRpkScript(localWallet.GetPaymentPubKey())
		if err != nil {
			return nil, nil, 0, err
		}
		utxoMgr = NewUtxoMgr(localWallet.GetAddress(), p.l1IndexerClient)
		feeInChannel = false
	} else {
		feeChangePkScript = changePkScript
		utxoMgr = NewUtxoMgr(srcAddress, p.l1IndexerClient)
	}
	feeValue := total - totalOutputSats
	fee, err := p.buildBatchSendTxV3FeeWithHeight(utxoMgr, excluded,
		excludeRecentBlock, feeInChannel, tx, &weightEstimate, prevFetcher,
		feeValue, feeRate, feeChangePkScript, maxConfirmedInputHeight)
	if err != nil {
		return nil, nil, 0, err
	}

	if len(nullDataScript) > 0 {
		txOut2 := &wire.TxOut{
			PkScript: nullDataScript,
			Value:    int64(0),
		}
		tx.AddTxOut(txOut2)
	}

	return tx, prevFetcher, fee, nil
}

// 给不同地址发送不同数量的资产
func (p *Manager) BuildBatchSendTxV3_brc20(srcAddress string, excludedUtxoMap map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, []*InscribeResv, error) {

	return p.buildBatchSendTxWithHeight_brc20(srcAddress, excludedUtxoMap, dest, assetName,
		feeRate, memo, excludeRecentBlock, inChannel, localWallet, payFeeByLocalAddress, 0)
}

func (p *Manager) buildBatchSendTxWithHeight_brc20(srcAddress string, excludedUtxoMap map[string]bool,
	dest []*SendAssetInfo, assetName *AssetName,
	feeRate int64, memo []byte, excludeRecentBlock, inChannel bool,
	localWallet common.Wallet, payFeeByLocalAddress bool, maxConfirmedInputHeight int) (
	*wire.MsgTx, *txscript.MultiPrevOutFetcher, int64, []*InscribeResv, error) {
	// 注意：
	// 1. 不要提前铸造任何brc20的transfer nft
	// 2. 这过程会临时锁定很多utxo，失败的话，需要解锁

	tx := wire.NewMsgTx(wire.TxVersion)
	prevFetcher := txscript.NewMultiPrevOutFetcher(nil)
	var weightEstimate utils.TxWeightEstimator
	inscribes := make([]*InscribeResv, 0)
	utxoMgr := NewUtxoMgr(srcAddress, p.l1IndexerClient)
	var destPkScript [][]byte
	totalOutputSats := int64(0)
	totalInputSats := int64(0)
	var err error
	var changePkScript []byte

	defer func() {
		for _, insc := range inscribes {
			if insc.Status != RS_INSCRIBING_START {
				p.utxoLockerL1.UnlockUtxosWithTx(insc.CommitTx)
			}
		}
	}()

	var feeutxoMgr *UtxoMgr
	var feeexcludedUtxoMap map[string]bool
	if payFeeByLocalAddress {
		feeutxoMgr = NewUtxoMgr(localWallet.GetAddress(), p.l1IndexerClient)
		feeexcludedUtxoMap = make(map[string]bool)
	}

	var requiredTotalAmt *Decimal
	for _, d := range dest {
		requiredTotalAmt = requiredTotalAmt.Add(d.AssetAmt)
	}

	// 先确定总数够不够
	totalAmt := p.GetAssetBalance(srcAddress, &assetName.AssetName)
	if totalAmt.Cmp(requiredTotalAmt) < 0 {
		return nil, nil, 0, nil, fmt.Errorf("no enough asset, required %s but only %s", requiredTotalAmt.String(), totalAmt.String())
	}

	for _, d := range dest {
		if d.AssetName != nil {
			if d.AssetName.String() != assetName.String() {
				err = fmt.Errorf("the asset name is not equal")
				break
			}
		}
		if d.Value != 0 && d.Value < 330 {
			err = fmt.Errorf("value should be larger than 330")
			break
		}
		pkScript, err := GetPkScriptFromAddress(d.Address)
		if err != nil {
			Log.Errorf("GetPkScriptFromAddress %s failed. %v", d.Address, err)
			break
		}
		destPkScript = append(destPkScript, pkScript)

		requiredAmt := d.AssetAmt

		selected, inscribe, total, err := p.selectUtxosForBRC20WithHeight(utxoMgr, excludedUtxoMap, feeutxoMgr, feeexcludedUtxoMap,
			&assetName.AssetName, totalAmt, requiredAmt, feeRate, &weightEstimate, excludeRecentBlock, inChannel, maxConfirmedInputHeight)
		if err != nil {
			return nil, nil, 0, nil, err
		}
		if inscribe != nil {
			inscribes = append(inscribes, inscribe)
		}

		totalInputSats += total
		for _, output := range selected {
			tx.AddTxIn(output.TxIn())
			prevFetcher.AddPrevOut(*output.OutPoint(), &output.OutValue)
			totalOutputSats += output.Value()
			excludedUtxoMap[output.OutPointStr] = true
		}
		// 所有brc20 transfer 输出到一个utxo
		txOut := &wire.TxOut{
			PkScript: pkScript,
			Value:    total,
		}
		tx.AddTxOut(txOut)
		weightEstimate.AddTxOutput(txOut)

		if changePkScript == nil {
			changePkScript = selected[0].OutValue.PkScript
		}
	}
	if err != nil {
		Log.Error(err.Error())
		return nil, nil, 0, nil, err
	}

	if len(memo) > 0 {
		weightEstimate.AddOutput(memo[:]) // op_return
	}

	// 输出白聪
	for i, user := range dest {
		if user.Value >= 330 {
			txOut3 := &wire.TxOut{
				PkScript: destPkScript[i],
				Value:    user.Value,
			}
			tx.AddTxOut(txOut3)
			weightEstimate.AddTxOutput(txOut3)
			totalOutputSats += user.Value
		}
	}

	feeValue := totalInputSats - totalOutputSats
	var fee int64
	if feeutxoMgr != nil {
		feeChangePkScript, err := GetP2TRpkScript(localWallet.GetPaymentPubKey())
		if err != nil {
			return nil, nil, 0, nil, err
		}
		fee, err = p.buildBatchSendTxV3FeeWithHeight(feeutxoMgr, feeexcludedUtxoMap,
			excludeRecentBlock, false, tx, &weightEstimate, prevFetcher,
			feeValue, feeRate, feeChangePkScript, maxConfirmedInputHeight)
	} else {
		fee, err = p.buildBatchSendTxV3FeeWithHeight(utxoMgr, excludedUtxoMap,
			excludeRecentBlock, inChannel, tx, &weightEstimate, prevFetcher,
			feeValue, feeRate, changePkScript, maxConfirmedInputHeight)
	}

	if err != nil {
		return nil, nil, 0, nil, err
	}

	if len(memo) > 0 {
		txOut := &wire.TxOut{
			PkScript: memo,
			Value:    0,
		}
		tx.AddTxOut(txOut)
	}

	for _, insc := range inscribes {
		insc.Status = RS_INSCRIBING_START
	}

	return tx, prevFetcher, fee, inscribes, nil
}

func (p *Manager) GetOrGenerateStubs(address string, c int,
	excludedUtxoMap map[string]bool, feeRate int64) ([]*TxOutput, error) {

	pkScript, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil, err
	}
	stubUtxos, err := p.GetUtxosForStubs(address, c, excludedUtxoMap)
	if err != nil {
		// try to generate new stub utxos
		tx, _, err := p.GenerateStubUtxosV2(c, excludedUtxoMap, feeRate)
		if err != nil {
			return nil, err
		}
		txId := tx.TxID()
		for i := range c {
			stubUtxos = append(stubUtxos, fmt.Sprintf("%s:%d", txId, i))
		}
	}

	stubs := make([]*TxOutput, 0, c)
	for _, utxo := range stubUtxos {
		info, err := p.getL1TxOutput(utxo)
		if err != nil {
			// 可能刚广播，直接构造
			info = indexer.NewTxOutput(330)
			info.OutPointStr = utxo
			info.OutValue.PkScript = pkScript
		}
		stubs = append(stubs, info)
	}
	return stubs, nil
}

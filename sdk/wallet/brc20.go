package wallet

import (
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	indexer "github.com/sat20-labs/indexer/common"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
)

const CONTENT_DEPLOY_BRC20_BODY_4 string = `{"p":"brc-20","op":"deploy","tick":"%s","max":"%d","lim":"%d","dec":"%d"}`
const CONTENT_DEPLOY_BRC20_BODY_5 string = `{"p":"brc-20","op":"deploy","tick":"%s","max":"%d","lim":"%d","self_mint":"true","dec":"%d"}`
const CONTENT_MINT_BRC20_BODY string = `{"p":"brc-20","op":"mint","tick":"%s","amt":"%s"}`
const CONTENT_MINT_BRC20_TRANSFER_BODY string = `{"p":"brc-20","op":"transfer","tick":"%s","amt":"%s"}`

// scriptType = SCRIPT_TYPE_PUNISH or SCRIPT_TYPE_SWEEP时，必须设置witnessScript
func (p *Manager) inscribeV2(srcUtxoMgr *UtxoMgr, destAddr string,
	excludedUtxoMap map[string]bool,
	body string, feeRate int64,
	defaultUtxos []*TxOutput, onlyUsingDefaultUtxos bool, revealPrivateKey []byte,
	signer Signer, scriptType int, witnessScript []byte, broadcast bool) (*InscribeResv, error) {
	srcAddr := srcUtxoMgr.GetAddress()
	if srcAddr == "" {
		srcAddr = p.wallet.GetAddress()
	}
	if destAddr == "" {
		destAddr = srcAddr
	}

	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}

	if err := p.utxoLockerL1.Reload(srcAddr); err != nil {
		return nil, err
	}
	commitTxPrevOutputList := make([]*PrevOutput, 0)
	total := int64(0)
	estimatedFee := EstimatedInscribeFee(1, len(body), feeRate, 330)

	if len(defaultUtxos) != 0 {
		for _, utxo := range defaultUtxos {
			if utxo == nil || p.isL1ManagedInputProtected(utxo.OutPointStr) {
				return nil, fmt.Errorf("inscription input is protected")
			}
			if utxo.HasAsset() {
				return nil, fmt.Errorf("inscription input contains asset")
			}
			total += utxo.OutValue.Value
			commitTxPrevOutputList = append(commitTxPrevOutputList, utxo)
			excludedUtxoMap[utxo.OutPointStr] = true
		}
		estimatedFee = EstimatedInscribeFee(len(commitTxPrevOutputList),
			len(body), feeRate, 330)
	}

	if total < estimatedFee {
		if onlyUsingDefaultUtxos {
			// 估算费用
		} else {
			// 补充
			utxos := srcUtxoMgr.GetUtxoListWithTicker(&indexer.ASSET_PLAIN_SAT)
			if len(utxos) == 0 {
				return nil, fmt.Errorf("no utxos for fee")
			}

			for _, u := range utxos {
				if p.isL1SendInputProtected(u.OutPoint) {
					continue
				}
				_, ok := excludedUtxoMap[u.OutPoint]
				if ok {
					continue
				}
				total += u.Value
				commitTxPrevOutputList = append(commitTxPrevOutputList, u.ToTxOutput())
				estimatedFee = EstimatedInscribeFee(len(commitTxPrevOutputList),
					len(body), feeRate, 330)
				if total >= estimatedFee {
					break
				}
			}
			if total < estimatedFee {
				return nil, fmt.Errorf("no enough utxos for fee")
			}
		}
	}

	req := &InscriptionRequest{
		CommitTxPrevOutputList: commitTxPrevOutputList,
		CommitFeeRate:          feeRate,
		RevealFeeRate:          feeRate,
		RevealOutValue:         330,
		RevealPrivateKey:       revealPrivateKey,
		InscriptionData: InscriptionData{
			ContentType: CONTENT_TYPE,
			Body:        []byte(body),
		},
		DestAddress:   destAddr,
		ChangeAddress: srcAddr,
		Broadcast:     broadcast,
		ScriptType:    scriptType,
		WitnessScript: witnessScript,
		Signer:        signer,
	}
	inscribe, err := p.inscribe(req)
	if err != nil {
		return inscribe, err
	}
	srcUtxoMgr.RemoveUtxosWithTx(inscribe.CommitTx)
	return inscribe, err
}

func (p *Manager) DeployTicker_brc20(ticker string, max, lim int64, decimal int64, feeRate int64) (opValue0 *InscribeResv, opErr error) {
	release, gateErr := p.beginL1Send(p.wallet)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()

	opLogID := p.beginWalletLog("asset", "deploy_brc20_asset", "Deploy BRC20 asset")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	if max%lim != 0 {
		return nil, fmt.Errorf("invalid max %d", max)
	}
	if decimal < 0 || decimal > 18 {
		return nil, fmt.Errorf("invalid decimal %d", decimal)
	}

	var body string
	switch len(ticker) {
	case 4:
		body = fmt.Sprintf(CONTENT_DEPLOY_BRC20_BODY_4, ticker, max, lim, decimal)
	case 5:
		body = fmt.Sprintf(CONTENT_DEPLOY_BRC20_BODY_5, ticker, max, lim, decimal)
	default:
		return nil, fmt.Errorf("invalid ticker length %s", ticker)
	}

	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()

	return p.inscribeV2(NewUtxoMgr(p.wallet.GetAddress(), p.l1IndexerClient), "",
		map[string]bool{},
		body, feeRate, nil, false, nil, p.SignTxV2, 0, nil, true)
}

// Explicit inscription funding accepts only ordinary BTC inputs. Reject
// protected points in the shared Locker before any output lookup; no local
// asset-protocol overlay is needed here. inscribeV2 checks again before use.
func (p *Manager) loadOrdinaryInscriptionInputs(points []string) ([]*TxOutput, error) {
	if len(points) == 0 {
		return nil, nil
	}
	if p.utxoLockerL1 == nil || p.l1IndexerClient == nil {
		return nil, fmt.Errorf("inscription funding is unavailable")
	}
	if err := p.utxoLockerL1.Reload(""); err != nil {
		return nil, err
	}
	for _, point := range points {
		if point == "" || p.isL1ManagedInputProtected(point) {
			return nil, fmt.Errorf("inscription input is protected")
		}
	}
	outputs := make([]*TxOutput, 0, len(points))
	for _, point := range points {
		output, err := p.l1IndexerClient.GetTxOutput(point)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, output)
	}
	return outputs, nil
}

// 需要调用方确保amt<=limit
func (p *Manager) MintAsset_brc20(destAddr string, assetName *indexer.AssetName,
	amt *Decimal, defaultUtxos []string, feeRate int64) (opValue0 *InscribeResv, opErr error) {
	opLogID := p.beginWalletLog("asset", "mint_brc20_asset", "Mint BRC20 asset")
	defer func() { p.finishWalletLog(opLogID, opErr, opValue0) }()

	outputs, err := p.loadOrdinaryInscriptionInputs(defaultUtxos)
	if err != nil {
		return nil, err
	}

	return p.MintAssetV2_brc20(destAddr, assetName, amt, outputs, feeRate)
}

// 需要调用方确保amt<=limit
func (p *Manager) MintAssetV2_brc20(destAddr string, assetName *indexer.AssetName,
	amt *Decimal, defaultUtxos []*TxOutput, feeRate int64) (*InscribeResv, error) {
	release, gateErr := p.beginL1Send(p.wallet)
	if gateErr != nil {
		return nil, gateErr
	}
	defer release()

	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()

	if assetName.Protocol != indexer.PROTOCOL_NAME_BRC20 {
		return nil, fmt.Errorf("not brc20")
	}
	tickInfo := p.GetTickerInfo(assetName)
	if tickInfo == nil {
		return nil, fmt.Errorf("can't find ticker info %s", assetName.String())
	}

	limit, err := indexer.NewDecimalFromString(tickInfo.Limit, tickInfo.Divisibility)
	if err != nil {
		return nil, err
	}
	if limit.Cmp(amt) < 0 {
		return nil, fmt.Errorf("amt %s biger than limit %s", amt.String(), limit.String())
	}
	if amt.Sign() == 0 {
		amt = limit
	}

	body := fmt.Sprintf(CONTENT_MINT_BRC20_BODY, tickInfo.AssetName.Ticker, amt.String())
	return p.inscribeV2(NewUtxoMgr(p.wallet.GetAddress(), p.l1IndexerClient), destAddr,
		map[string]bool{},
		body, feeRate, defaultUtxos, false, nil, p.SignTxV2, 0, nil, true)
}

// 需要调用方确保amt<=用户持有量, 注意如果是lockInputs，而且最后不广播，需要对输入的utxo解锁
// 注意输入的defaultUtxos必须确保indexer能返回数据
func (p *Manager) MintTransfer_brc20(srcAddr, destAddr string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName,
	amt *Decimal, feeRate int64, defaultUtxos []string, onlyUsingDefaultUtxos bool,
	revealPrivKey []byte, inChannel, broadcast, lockInputs bool) (*InscribeResv, error) {

	outputs, err := p.loadOrdinaryInscriptionInputs(defaultUtxos)
	if err != nil {
		return nil, err
	}

	return p.MintTransferV2_brc20(srcAddr, destAddr, excludedUtxoMap, assetName,
		amt, feeRate, outputs, onlyUsingDefaultUtxos, revealPrivKey, inChannel, broadcast, lockInputs)
}

// defaultUtxos 可以是前置的tx的输出
func (p *Manager) MintTransferV2_brc20(srcAddr, destAddr string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName,
	amt *Decimal, feeRate int64, defaultUtxos []*TxOutput, onlyUsingDefaultUtxos bool,
	revealPrivKey []byte, inChannel, broadcast, lockInputs bool) (*InscribeResv, error) {

	if srcAddr == "" {
		srcAddr = p.wallet.GetAddress()
	}
	if destAddr == "" {
		destAddr = srcAddr
	}

	var scriptType int
	if inChannel {
		scriptType = SCRIPT_TYPE_CHANNEL
	} else {
		scriptType = SCRIPT_TYPE_TAPROOTKEYSPEND
	}

	return p.MintTransferV3_brc20(NewUtxoMgr(srcAddr, p.l1IndexerClient), destAddr,
		excludedUtxoMap, assetName, amt, feeRate, defaultUtxos, onlyUsingDefaultUtxos,
		revealPrivKey, scriptType, nil, broadcast, lockInputs)
}

// defaultUtxos 可以是前置的tx的输出
func (p *Manager) MintTransferV3_brc20(srcUtxoMgr *UtxoMgr, destAddr string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, amt *Decimal, feeRate int64,
	defaultUtxos []*TxOutput, onlyUsingDefaultUtxos bool,
	revealPrivKey []byte, scriptType int, witnessScript []byte, broadcast, lockInputs bool) (*InscribeResv, error) {

	var signer Signer
	if scriptType == SCRIPT_TYPE_TAPROOTKEYSPEND && p.wallet.GetAddress() == srcUtxoMgr.GetAddress() {
		signer = p.SignTxV2
	}

	return p.mintTransfer(srcUtxoMgr, destAddr, excludedUtxoMap,
		assetName, amt, feeRate, defaultUtxos, onlyUsingDefaultUtxos,
		revealPrivKey, signer, scriptType, witnessScript, broadcast, lockInputs)
}

// defaultUtxos 可以是前置的tx的输出
func (p *Manager) mintTransfer(srcUtxoMgr *UtxoMgr, destAddr string,
	excludedUtxoMap map[string]bool,
	assetName *indexer.AssetName, amt *Decimal, feeRate int64,
	defaultUtxos []*TxOutput, onlyUsingDefaultUtxos bool,
	revealPrivKey []byte, signer Signer, scriptType int, witnessScript []byte, broadcast, lockInputs bool) (*InscribeResv, error) {

	if assetName.Protocol != indexer.PROTOCOL_NAME_BRC20 {
		return nil, fmt.Errorf("not brc20")
	}
	tickInfo := p.GetTickerInfo(assetName)
	if tickInfo == nil {
		return nil, fmt.Errorf("can't find ticker info %s", assetName.String())
	}

	if amt.Sign() <= 0 {
		return nil, fmt.Errorf("amt %s biger than zero", amt.String())
	}

	body := fmt.Sprintf(CONTENT_MINT_BRC20_TRANSFER_BODY, tickInfo.AssetName.Ticker, amt.String())
	insc, err := p.inscribeV2(srcUtxoMgr, destAddr, excludedUtxoMap, body, feeRate, defaultUtxos, onlyUsingDefaultUtxos,
		revealPrivKey, signer, scriptType, witnessScript, broadcast)
	if err != nil {
		return nil, err
	}
	if lockInputs {
		// 全局锁定输入
		p.utxoLockerL1.LockUtxosWithTx(insc.CommitTx)
	}
	return insc, nil
}

// 使用private key构造铭文的commit tx，适合构建punish tx
func (p *Manager) MintTransferWithCommitPriKey(destAddr string, assetName *indexer.AssetName,
	amt *Decimal, feeRate int64, defaultUtxos []*TxOutput,
	scriptType int, redeemScript []byte, revPrivKey *secp256k1.PrivateKey) (*InscribeResv, error) {

	if assetName.Protocol != indexer.PROTOCOL_NAME_BRC20 {
		return nil, fmt.Errorf("not brc20")
	}
	tickInfo := p.GetTickerInfo(assetName)
	if tickInfo == nil {
		return nil, fmt.Errorf("can't find ticker info %s", assetName.String())
	}
	srcAddr, err := PubKeyToAddr(revPrivKey.PubKey())
	if err != nil {
		return nil, err
	}

	if destAddr == "" {
		destAddr = p.wallet.GetAddress()
	}

	if amt.Sign() <= 0 {
		return nil, fmt.Errorf("amt %s biger than zero", amt.String())
	}

	signer := func(tx *wire.MsgTx, prevFetcher txscript.PrevOutputFetcher) error {
		sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)
		for i, txIn := range tx.TxIn {
			preOut := prevFetcher.FetchPrevOutput(txIn.PreviousOutPoint)
			scriptType := GetPkScriptType(preOut.PkScript)
			switch scriptType {
			case txscript.WitnessV1TaprootTy: // p2tr
				witness, err := txscript.TaprootWitnessSignature(tx, sigHashes, i,
					preOut.Value, preOut.PkScript,
					txscript.SigHashDefault, revPrivKey)
				if err != nil {
					Log.Errorf("TaprootWitnessSignature failed. %v", err)
					return err
				}
				txIn.Witness = witness

			case txscript.WitnessV0ScriptHashTy: //"P2WSH":
				sigScript, err := txscript.RawTxInWitnessSignature(tx, sigHashes, i,
					preOut.Value, redeemScript, txscript.SigHashAll, revPrivKey)
				if err != nil {
					return fmt.Errorf("failed to sign transaction: %v", err)
				}

				// 构造见证数据
				txIn.Witness = wire.TxWitness{sigScript,
					[]byte{1}, // OP_TRUE to choose the revocation path
					redeemScript}
			}
		}
		return nil
	}

	body := fmt.Sprintf(CONTENT_MINT_BRC20_TRANSFER_BODY, tickInfo.AssetName.Ticker, amt.String())
	insc, err := p.inscribeV2(NewUtxoMgr(srcAddr, p.l1IndexerClient), destAddr,
		map[string]bool{},
		body, feeRate, defaultUtxos, true, revPrivKey.Serialize(),
		signer, scriptType, redeemScript, false)
	if err != nil {
		return nil, err
	}
	return insc, nil
}

func CalcFeeForMintTransfer(inputLen int, srcAddr, destAddr string, scriptType int, witnessScript []byte,
	assetName *indexer.AssetName, amt *Decimal, feeRate int64) (int64, error) {

	srcPkScript, err := AddrToPkScript(srcAddr, GetChainParam())
	if err != nil {
		return 0, err
	}

	commitTxPrevOutputList := make([]*PrevOutput, 0)
	for i := 0; i < inputLen; i++ {
		commitTxPrevOutputList = append(commitTxPrevOutputList, &PrevOutput{
			OutPointStr: fmt.Sprintf("aa09fa48dda0e2b7de1843c3db8d3f2d7f2cbe0f83331a125b06516a348abd26:%d", i),
			OutValue: wire.TxOut{
				Value:    10000,
				PkScript: srcPkScript,
			},
		})
	}

	body := fmt.Sprintf(CONTENT_MINT_BRC20_TRANSFER_BODY, assetName.Ticker, amt.String())
	request := &InscriptionRequest{
		CommitTxPrevOutputList: commitTxPrevOutputList,
		CommitFeeRate:          feeRate,
		RevealFeeRate:          feeRate,
		RevealOutValue:         330,
		InscriptionData: InscriptionData{
			ContentType: CONTENT_TYPE,
			Body:        []byte(body),
		},
		DestAddress:   destAddr,
		ChangeAddress: srcAddr,
		ScriptType:    scriptType,
		WitnessScript: witnessScript,
		Signer:        nil,
	}

	insc, err := Inscribe(GetChainParam(), request, 0)
	if insc == nil {
		return 0, err
	}
	return insc.CommitTxFee + insc.RevealTxFee + 330, nil
}

func CalcFeeForDeployTicker_brc20(inputLen int, srcAddr, destAddr string,
	ticker string, max, lim int64, decimal int64, feeRate int64) (int64, error) {

	srcPkScript, err := AddrToPkScript(srcAddr, GetChainParam())
	if err != nil {
		return 0, err
	}

	commitTxPrevOutputList := make([]*PrevOutput, 0)
	for i := 0; i < inputLen; i++ {
		commitTxPrevOutputList = append(commitTxPrevOutputList, &PrevOutput{
			OutPointStr: fmt.Sprintf("aa09fa48dda0e2b7de1843c3db8d3f2d7f2cbe0f83331a125b06516a348abd26:%d", i),
			OutValue: wire.TxOut{
				Value:    10000,
				PkScript: srcPkScript,
			},
		})
	}

	var body string
	switch len(ticker) {
	case 4:
		body = fmt.Sprintf(CONTENT_DEPLOY_BRC20_BODY_4, ticker, max, lim, decimal)
	case 5:
		body = fmt.Sprintf(CONTENT_DEPLOY_BRC20_BODY_5, ticker, max, lim, decimal)
	default:
		return 0, fmt.Errorf("invalid ticker length %s", ticker)
	}
	request := &InscriptionRequest{
		CommitTxPrevOutputList: commitTxPrevOutputList,
		CommitFeeRate:          feeRate,
		RevealFeeRate:          feeRate,
		RevealOutValue:         330,
		InscriptionData: InscriptionData{
			ContentType: CONTENT_TYPE,
			Body:        []byte(body),
		},
		DestAddress:   destAddr,
		ChangeAddress: srcAddr,
		ScriptType:    SCRIPT_TYPE_TAPROOTKEYSPEND,
		Signer:        nil,
	}

	insc, err := Inscribe(GetChainParam(), request, 0)
	if insc == nil {
		return 0, err
	}
	return insc.CommitTxFee + insc.RevealTxFee + 330, nil
}

func CalcFeeForMintAsset_brc20(inputLen int, srcAddr, destAddr string,
	assetName *indexer.AssetName, amt *Decimal, feeRate int64) (int64, error) {

	srcPkScript, err := AddrToPkScript(srcAddr, GetChainParam())
	if err != nil {
		return 0, err
	}

	commitTxPrevOutputList := make([]*PrevOutput, 0)
	for i := 0; i < inputLen; i++ {
		commitTxPrevOutputList = append(commitTxPrevOutputList, &PrevOutput{
			OutPointStr: fmt.Sprintf("aa09fa48dda0e2b7de1843c3db8d3f2d7f2cbe0f83331a125b06516a348abd26:%d", i),
			OutValue: wire.TxOut{
				Value:    10000,
				PkScript: srcPkScript,
			},
		})
	}

	body := fmt.Sprintf(CONTENT_MINT_BRC20_BODY, assetName.Ticker, amt.String())
	request := &InscriptionRequest{
		CommitTxPrevOutputList: commitTxPrevOutputList,
		CommitFeeRate:          feeRate,
		RevealFeeRate:          feeRate,
		RevealOutValue:         330,
		InscriptionData: InscriptionData{
			ContentType: CONTENT_TYPE,
			Body:        []byte(body),
		},
		DestAddress:   destAddr,
		ChangeAddress: srcAddr,
		ScriptType:    SCRIPT_TYPE_TAPROOTKEYSPEND,
		Signer:        nil,
	}

	insc, err := Inscribe(GetChainParam(), request, 0)
	if insc == nil {
		return 0, err
	}
	return insc.CommitTxFee + insc.RevealTxFee + 330, nil
}

func GenerateBRC20TransferOutput(revealTx *wire.MsgTx, assetName *indexer.AssetName, amt *Decimal) *indexer.TxOutput {
	output := indexer.GenerateTxOutput(revealTx, 0)
	assetInfo := indexer.AssetInfo{
		Name:       *assetName,
		Amount:     *amt,
		BindingSat: 0,
	}
	output.Assets = indexer.TxAssets{assetInfo}
	output.Offsets = map[indexer.AssetName]indexer.AssetOffsets{
		*assetName: {{Start: 0, End: 1}},
	}
	output.SatBindingMap = map[int64]*indexer.AssetInfo{
		0: &assetInfo,
	}
	return output
}

func GenerateInscribeMoreData(destAddr string, assetName *indexer.AssetName,
	amt *Decimal, feeRate int64, revealKey []byte) ([]byte, error) {
	more, err := stxscript.NewScriptBuilder().
		AddData([]byte(destAddr)).
		AddData([]byte(assetName.String())).
		AddData([]byte(amt.ToFormatString())).
		AddInt64(feeRate).
		AddData((revealKey)).Script()
	if err != nil {
		return nil, err
	}
	return more, nil
}

func ParseInscribeMoreData(more []byte) (destAddr string, assetName *indexer.AssetName,
	amt *Decimal, feeRate int64, revealKey []byte, err error) {
	tokenizer := stxscript.MakeScriptTokenizer(0, more)
	if !tokenizer.Next() || tokenizer.Err() != nil {
		err = fmt.Errorf("missing address")
		return
	}
	destAddr = string(tokenizer.Data())

	if !tokenizer.Next() || tokenizer.Err() != nil {
		err = fmt.Errorf("missing asset name")
		return
	}
	name := string(tokenizer.Data())
	assetName = indexer.NewAssetNameFromString(name)

	if !tokenizer.Next() || tokenizer.Err() != nil {
		err = fmt.Errorf("missing asset amt")
		return
	}
	amt, err = indexer.NewDecimalFromFormatString(string(tokenizer.Data()))
	if err != nil {
		return
	}

	if !tokenizer.Next() || tokenizer.Err() != nil {
		err = fmt.Errorf("missing fee rate")
		return
	}
	if len(tokenizer.Data()) > 8 {
		err = fmt.Errorf("fee rate exceeds eight bytes")
		return
	}
	feeRate = tokenizer.ExtractInt64()

	if !tokenizer.Next() || tokenizer.Err() != nil {
		err = fmt.Errorf("missing reveal private key")
		return
	}
	revealKey = (tokenizer.Data())
	return
}

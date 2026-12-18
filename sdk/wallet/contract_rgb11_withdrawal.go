package wallet

import (
	"bytes"
	"context"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

func (p *ContractRuntimeBase) verifyRGB11ContractWithdrawal(req *wwire.RemoteSignMoreData_Contract,
	descend *swire.MsgTx, deal *DealInfo) error {
	return p.verifyPayout(req, descend, deal, &rgb11PayoutCheck{})
}

func (p *ContractRuntimeBase) verifyPayout(req *wwire.RemoteSignMoreData_Contract,
	descend *swire.MsgTx, deal *DealInfo, check *rgb11PayoutCheck) error {
	if !p.rgb11PublicContract() || deal.Reason != INVOKE_RESULT_WITHDRAW {
		return nil
	}
	material, err := rgbSignFromWire(req)
	if err != nil {
		return err
	}
	if !material.PairedDescend || descend == nil || material.Proof == nil {
		return fmt.Errorf("RGB11 withdrawal requires a paired descend and RGB11 proof")
	}
	if len(deal.SendInfo) == 0 || len(deal.SendInfo) > 9 {
		return fmt.Errorf("invalid RGB11 withdrawal recipient count")
	}
	var bitcoin *wire.MsgTx
	for _, info := range req.Tx {
		if info.L1Tx && info.Reason == "" {
			if bitcoin != nil {
				return fmt.Errorf("multiple RGB11 withdrawal Bitcoin transactions")
			}
			var err error
			bitcoin, err = DecodeMsgTx(info.Tx)
			if err != nil {
				return err
			}
		}
	}
	if bitcoin == nil {
		return fmt.Errorf("missing RGB11 withdrawal Bitcoin transaction")
	}
	txID := bitcoin.TxID()
	if check.chains != nil && check.txID != txID {
		return ErrRGB11Inconsistent
	}
	// The contract trusts its registered Core identity, not a signing key
	// or an unverified hash supplied with the request.
	core := p.GetCoreNodePubKey()
	if core == nil || req.ContractURL != p.URL() {
		return fmt.Errorf("RGB11 withdrawal mail has no authenticated contract origin")
	}
	recipients, err := checkRGB11WithdrawalMail(req.ContractURL, bitcoin, material.Proof, core)
	if err != nil {
		return err
	}
	if len(recipients) != len(deal.SendInfo) {
		return fmt.Errorf("incomplete RGB withdrawal recipient mail")
	}
	for _, recipient := range recipients {
		if deal.SendInfo[recipient] == nil {
			return fmt.Errorf("RGB withdrawal mail does not match the selected recipient")
		}
	}
	commitments := 0
	for _, output := range descend.TxOut {
		kind, data, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err == nil && kind == sindexer.CONTENT_TYPE_DESCENDING {
			if string(data) != txID || output.Value != 0 || len(output.Assets) != 1 ||
				output.Assets[0].Name != *p.runtime.GetAssetName() || output.Assets[0].BindingSat != 0 ||
				output.Assets[0].Amount.Cmp(deal.TotalAmt) != 0 {
				return fmt.Errorf("RGB11 descend must burn the exact outbound asset quantity")
			}
			commitments++
		}
	}
	if commitments != 1 {
		return fmt.Errorf("RGB11 withdrawal requires exactly one descend output")
	}
	asset, err := p.stp.GetWalletMgr().RGB11LocalAsset(p.runtime.GetAssetName())
	if err != nil {
		return err
	}
	var poolValue, poolChange int64
	for _, output := range deal.PreOutputs {
		if !bytes.Equal(output.OutValue.PkScript, p.pkScript) {
			continue
		}
		poolValue += output.Value()
		if amount := output.GetAsset(asset); amount != nil && amount.Sign() > 0 {
			source, err := p.stp.GetWalletMgr().loadRGB11ChannelSource(p.ChannelAddr, output.OutPointStr)
			if err != nil {
				return err
			}
			var authenticated swire.AssetInfo
			if input, ok := check.inputs[output.OutPointStr]; ok {
				if err := check.consume(p.stp.GetWalletMgr(), p.localWallet, source, output.Value(), output.OutValue.PkScript); err != nil {
					return err
				}
				authenticated = input.carriers.asset
			} else {
				validated, err := p.stp.GetWalletMgr().validateRGB11ChannelSource(context.Background(), p.localWallet,
					p.ChannelAddr, source, nativeproof.Current)
				if err != nil {
					return err
				}
				authenticated = validated.Asset
			}
			if authenticated.Name != *asset || authenticated.Amount.Cmp(amount) != 0 {
				return fmt.Errorf("RGB11 source amount differs from managed inventory")
			}
		}
	}
	for _, output := range bitcoin.TxOut {
		if bytes.Equal(output.PkScript, p.pkScript) {
			poolChange += output.Value
		}
	}
	if poolValue <= 0 || poolChange != poolValue {
		return fmt.Errorf("RGB11 withdrawal must preserve the full Bitcoin pool carrier")
	}
	if check.chains != nil {
		return check.finish()
	}
	return nil
}

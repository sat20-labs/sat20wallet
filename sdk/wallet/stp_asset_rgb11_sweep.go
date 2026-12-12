package wallet

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

func buildRGBSweepProof(tx *wire.MsgTx, raw []byte) (*RGB11SigningProof, error) {
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return nil, err
	}
	if tx == nil || len(pkg.Steps) == 0 {
		return nil, fmt.Errorf("channel sweep has no terminal transaction")
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	declared := new(wire.MsgTx)
	reader := bytes.NewReader(last.Tx)
	if declared.Deserialize(reader) != nil || reader.Len() != 0 || declared.TxHash() != tx.TxHash() || len(last.Consignment) == 0 {
		return nil, fmt.Errorf("channel sweep proof does not bind the exact transaction")
	}
	proof := &RGB11SigningProof{Consignment: append([]byte(nil), last.Consignment...)}
	for _, seal := range last.Reveals {
		proof.ChangeSeals = append(proof.ChangeSeals, append([]byte(nil), seal...))
	}
	return proof, nil
}

func (rgb11STPProtocol) sweepSigningProof(tx *wire.MsgTx, raw []byte) ([]byte, error) {
	proof, err := buildRGBSweepProof(tx, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(proof)
}

func (rgb11STPProtocol) rebuildSweepOutputs(p *Manager, tx *wire.MsgTx, raw []byte) ([]*TxOutput, []*TxOutput, error) {
	var proof *RGB11SigningProof
	if err := json.Unmarshal(raw, &proof); err != nil {
		return nil, nil, err
	}
	if proof == nil || len(proof.Consignment) == 0 || len(proof.RecipientMail) != 0 || len(proof.RecipientMailSignature) != 0 {
		return nil, nil, fmt.Errorf("invalid RGB11 sweep signing proof")
	}
	return p.rebuildRGB11TxOutput(tx, proof, true)
}

func (rgb11STPProtocol) validateSweepAsset(name *indexer.AssetName) error {
	if err := validateSTPFungibleAsset(name, rgb11wallet.Protocol, STPOpForceClose); err != nil {
		return err
	}
	_, err := dkvs.RGB11NameKey(name.Ticker)
	return err
}

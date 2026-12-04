package wallet

import (
	"encoding/json"
	"fmt"

	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

// Only the RGB adapter interprets this value. STP signs the transaction list
// together with the registered protocol's opaque dependency bytes.
type rgb11SigningDependency struct {
	Version       uint32                           `json:"version"`
	PairedDescend bool                             `json:"pairedDescend,omitempty"`
	Proof         *RGB11SigningProof               `json:"proof,omitempty"`
	Receipts      []*RGB11ChannelSettlementReceipt `json:"receipts,omitempty"`
}

type RGB11ChannelSettlementReceipt = wwire.RGB11ChannelSettlementReceipt
type RGB11SigningProof = wwire.RGB11SigningProof

func rgbSignToWire(material rgb11SigningDependency) (map[string][]byte, error) {
	material.Version = 1
	raw, err := json.Marshal(material)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{rgb11wallet.Protocol: raw}, nil
}

func rgbSignFromWire(envelope *wwire.RemoteSignMoreData_Contract) (rgb11SigningDependency, error) {
	var material rgb11SigningDependency
	raw, present := envelope.AssetDependencies[rgb11wallet.Protocol]
	if !present {
		return material, nil
	}
	if _, err := canonicalSignRequestFields(raw); err != nil {
		return material, err
	}
	if err := json.Unmarshal(raw, &material); err != nil {
		return material, err
	}
	if material.Version != 1 {
		return material, fmt.Errorf("invalid RGB signing dependency version")
	}
	return material, nil
}

func rgbPairedDescend(envelope *wwire.RemoteSignMoreData_Contract) bool {
	material, err := rgbSignFromWire(envelope)
	return err == nil && material.PairedDescend
}

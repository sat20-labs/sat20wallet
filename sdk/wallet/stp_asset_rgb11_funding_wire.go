package wallet

import (
	"bytes"
	"fmt"
)

// The protocol payload is the 32-byte channel entropy followed by the
// existing native funding proof. The signed outer map identifies the codec.
func (rgb11STPProtocol) encodeSpliceFunding(proof []byte, entropy [32]byte) ([]byte, error) {
	if len(proof) == 0 || entropy == ([32]byte{}) {
		return nil, fmt.Errorf("missing RGB11 splice funding or entropy")
	}
	return append(bytes.Clone(entropy[:]), proof...), nil
}

func (rgb11STPProtocol) decodeSpliceFunding(payload []byte) ([]byte, [32]byte, error) {
	var entropy [32]byte
	if len(payload) <= len(entropy) {
		return nil, entropy, fmt.Errorf("missing RGB11 splice funding or entropy")
	}
	copy(entropy[:], payload)
	if entropy == ([32]byte{}) {
		return nil, entropy, fmt.Errorf("missing RGB11 splice funding entropy")
	}
	return bytes.Clone(payload[len(entropy):]), entropy, nil
}

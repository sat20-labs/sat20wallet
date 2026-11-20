package xap

import (
	"fmt"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/txcore"
)

func (k *PersonalKeys) addressUniverse(network byte) error {
	universe, err := envelope.NetworkUniverse(network)
	if err != nil {
		return err
	}
	if k == nil || k.Universe != universe {
		return fmt.Errorf("%w: keys do not belong to the fixed environment Universe", txcore.ErrAddress)
	}
	return nil
}

// Address exposes only the existing public capability. The caller must use
// keys derived with the fixed Universe for the supplied trusted environment.
// Neither this codec nor an indexer response chooses that Universe.
func (k *PersonalKeys) Address(network byte) (string, error) {
	if err := k.addressUniverse(network); err != nil {
		return "", err
	}
	recipient, err := CompactRecipient(k)
	if err != nil {
		return "", err
	}
	return txcore.EncodeAddress(network, recipient)
}

// OwnsAddress checks both public fields against these local keys. It neither
// publishes a native address nor searches/discovers other HD subaccounts.
func (k *PersonalKeys) OwnsAddress(text string, network byte) (bool, error) {
	if err := k.addressUniverse(network); err != nil {
		return false, err
	}
	recipient, err := txcore.DecodeAddress(text, network)
	if err != nil {
		return false, err
	}
	ours, err := CompactRecipient(k)
	if err != nil {
		return false, err
	}
	return recipient == ours, nil
}

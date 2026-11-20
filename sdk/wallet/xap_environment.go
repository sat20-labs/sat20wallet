package wallet

import (
	"fmt"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Host test-network variants share the XAP test environment. Their actual
// genesis identities remain pinned by the Indexer Instance, not this label.
func xapEnvironment(chain string) (byte, error) {
	switch chain {
	case "mainnet":
		return envelope.Mainnet, nil
	case "testnet", "testnet3", "testnet4", "signet":
		return envelope.Testnet, nil
	case "regtest":
		return envelope.Regtest, nil
	default:
		return 0, fmt.Errorf("%w: unsupported XAP environment", indexapi.ErrUnsupported)
	}
}

func xapCheckUniverse(chain, configured string) error {
	network, err := xapEnvironment(chain)
	if err != nil {
		return err
	}
	universe, err := envelope.NetworkUniverse(network)
	if err != nil {
		return err
	}
	if configured != indexapi.Hex(universe) {
		return fmt.Errorf("%w: XAP Universe does not match the fixed environment", indexapi.ErrRequest)
	}
	return nil
}

package wallet

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/stretchr/testify/require"
)

func TestBTCLuckyMiningPayoutUsesSelectedWalletOrCurrentNetworkOverride(t *testing.T) {
	regtest := &chaincfg.RegressionNetParams
	selected, err := btcutil.NewAddressWitnessPubKeyHash(bytes.Repeat([]byte{4}, 20), regtest)
	require.NoError(t, err)
	other, err := btcutil.NewAddressTaproot(bytes.Repeat([]byte{7}, 32), regtest)
	require.NoError(t, err)

	payout, pk, err := btcLuckyMiningPayout("", selected.EncodeAddress(), regtest)
	require.NoError(t, err)
	require.Equal(t, selected.EncodeAddress(), payout)
	script, err := txscript.PayToAddrScript(selected)
	require.NoError(t, err)
	require.Equal(t, script, pk)

	payout, pk, err = btcLuckyMiningPayout(" "+strings.ToUpper(other.EncodeAddress())+" ", selected.EncodeAddress(), regtest)
	require.NoError(t, err)
	require.Equal(t, other.EncodeAddress(), payout)
	script, err = txscript.PayToAddrScript(other)
	require.NoError(t, err)
	require.Equal(t, script, pk)

	wrong, err := btcutil.NewAddressWitnessPubKeyHash(bytes.Repeat([]byte{4}, 20), &chaincfg.MainNetParams)
	require.NoError(t, err)
	for _, invalid := range []string{wrong.EncodeAddress(), "not-an-address"} {
		payout, pk, err = btcLuckyMiningPayout(invalid, selected.EncodeAddress(), regtest)
		require.ErrorContains(t, err, "current network")
		require.Empty(t, payout)
		require.Nil(t, pk)
	}
}

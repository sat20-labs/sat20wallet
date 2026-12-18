//go:build !xap_plan_chain || !xap_account_regtest

package xap

import (
	"context"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func validRuneRow(indexapi.AccountQuery, string, *account.Asset) bool { return false }
func needsBTCOrigin(BTCAccountRequest) bool                           { return false }
func btcRuneMint(BTCAccountRequest) bool                              { return false }
func appendBTCSource(*wire.MsgTx, BTCAccountRequest) error            { return nil }
func (*IndexClient) checkBTCOrigin(context.Context, indexapi.AccountStatus, BTCAccountRequest, btcAccountDraft) (func(*account.Transaction) error, error) {
	return nil, nil
}

func checkBTCName(BTCAccountRequest, envelope.Context, []byte) error { return nil }

func (*IndexClient) checkPlainCoins(context.Context, indexapi.AccountStatus, []wire.OutPoint) error {
	return nil
}

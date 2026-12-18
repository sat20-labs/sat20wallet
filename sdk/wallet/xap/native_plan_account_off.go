//go:build xap_plan_chain && xap_account_regtest && (!xap_m_account_research || !xap_m_compact || !xap_m_plan_a)

package xap

import (
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func openAccountArrival(nativeBook, *NativeTStatus, *PersonalKeys, bool) (txcore.SemiOpening, error) {
	return txcore.SemiOpening{}, indexapi.ErrUnsupported
}

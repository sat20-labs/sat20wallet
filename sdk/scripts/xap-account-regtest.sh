#!/bin/sh
set -eu

sdk_dir="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
bitcoind="$sdk_dir/../../xap-indexer/data/cache/bitcoin-download/bitcoin-31.0/bin/bitcoind"

selection='^TestAccountBTCRegtest'
capacity=false
while [ "$#" -gt 0 ]; do
  case "$1" in
    --m-only|--m-capacity)
      selection='^TestAccountBTCRegtestPrivate$'
      if [ "$1" = --m-capacity ]; then capacity=true; fi
      shift
      ;;
    --bitcoind)
      [ "$#" -ge 2 ] || { echo '--bitcoind needs a path' >&2; exit 2; }
      bitcoind=$2
      shift 2
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$bitcoind" in
  /*) ;;
  *) bitcoind="$(pwd -P)/$bitcoind" ;;
esac
[ -x "$bitcoind" ] || { echo "Missing Bitcoin Core executable: $bitcoind" >&2; exit 2; }
work="$(mktemp -d /tmp/xap-account-regtest.XXXXXXXX)"
trap 'rm -f "$work/xap-indexer" && rmdir "$work"' EXIT
printf 'XAP Bitcoin account regtest %s\n' "$(date -u +%Y%m%dT%H%M%SZ)"
(
  cd "$sdk_dir/../../xap-indexer"
  go build -mod=readonly -tags=badger,xapnative,xap_m_account_research -o "$work/xap-indexer" .
)
cd "$sdk_dir"
go test -mod=readonly -tags=badger,xapnative,xap_m_account_research,xap_account_regtest -count=1 -timeout=10m -v \
  -run "$selection" ./wallet/xap \
  -args "-xap.bitcoind=$bitcoind" "-xap.liveindex=$work/xap-indexer" "-xap.m-capacity=$capacity"

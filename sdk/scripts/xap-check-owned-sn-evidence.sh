#!/bin/sh
# Replay only the archived public blocks from the latest owned ETH T batch.
# The Go helper uses the same module graph and evidence verifier as the SDK.
set -eu
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
ROOT="$(python3 - <<'PY'
import json, os, re, stat
from pathlib import Path
jobs = Path.home() / "mcp/local_access/.cache/command-jobs"
for meta in sorted(jobs.glob("*/meta.json"), key=lambda p: p.stat().st_mtime, reverse=True):
    job = json.loads(meta.read_text())
    if job.get("name") != "script" or job.get("workingDirectory") != str(Path.home() / "github/sat20wallet_dev/sdk"):
        continue
    log = meta.parent / "output.log"
    if not log.is_file() or log.is_symlink():
        continue
    with log.open("rb") as f:
        raw = f.read(8192).decode("utf-8", "replace")
    m = re.match(r"\n=== XAP ETH local T ===\nOwned CompactTx run: (/tmp/xap-sdk-btc-sn\.[a-zA-Z0-9]+)\n", raw)
    if not m:
        continue
    root = Path(m[1]).resolve(strict=True)
    if root.parent != Path("/tmp").resolve() or root.name != Path(m[1]).name or root.stat().st_uid != os.geteuid() or stat.S_IMODE(root.stat().st_mode) != 0o700:
        raise SystemExit("scenario not owned")
    print(root)
    break
else:
    raise SystemExit("no owned ETH T scenario")
PY
)"
TMP="$(mktemp -d /tmp/xap-evidence-check.XXXXXX)"
trap 'rm -f "$TMP/check.go" "$TMP/compact-et.sdk.mod" "$TMP/compact-et.sdk.sum"; rmdir "$TMP"' EXIT
export GOWORK=off GOPROXY=off GONOPROXY=none GOTOOLCHAIN=local
python3 "$SDK/scripts/xap-compact-et-modfile.py" "$SDK" "$TMP/compact-et.sdk.mod"
cp "$SDK/scripts/xap-check-owned-sn-evidence.go.txt" "$TMP/check.go"
cd "$SDK"
go run -mod=readonly -modfile="$TMP/compact-et.sdk.mod" -tags badger "$TMP/check.go" "$ROOT"

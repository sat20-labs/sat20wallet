#!/bin/sh
# Inspect only SDK fixture logs in owned, private scenarios of the current
# ETH mainflow batch. Never print process arguments, env or wallet files.
set -eu
python3 - <<'PY'
import json, os, re, stat
from pathlib import Path
jobs = Path.home() / "mcp/local_access/.cache/command-jobs"
tmp = Path("/tmp").resolve(strict=True)
for meta in sorted(jobs.glob("*/meta.json"), key=lambda p: p.stat().st_mtime, reverse=True):
    try:
        job = json.loads(meta.read_text())
    except (OSError, ValueError):
        continue
    if job.get("name") != "script" or not str(job.get("workingDirectory", "")).endswith("/sat20wallet_dev/sdk"):
        continue
    output = meta.parent / "output.log"
    if not output.is_file() or output.is_symlink():
        continue
    with output.open("rb") as f:
        raw = f.read(65536).decode("utf-8", "replace")
    if not raw.startswith(("\n=== XAP ETH local T ===\n", "\n=== XAP ETH to SatoshiNet native T ===\n")):
        continue
    print("Batch", job["jobId"])
    for lane, root in re.findall(r"^=== XAP (ETH[^\n]+) ===\nOwned CompactTx run: (/tmp/xap-sdk-btc-sn\.[a-zA-Z0-9]+)$", raw, re.M):
        try:
            p = Path(root).resolve(strict=True)
            info = p.stat()
            if p.parent != tmp or p.name != Path(root).name or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
                continue
        except OSError:
            continue
        print("===", lane, root, "===")
        logs = [p / "satoshinet" / name for name in
                ("compact-et.log", "compact-native-eth-t.log", "compact-native-eth-sn-t.log")]
        # All lanes use the fixture's own numbered sidecar logs.
        logs.extend(sorted(p.glob("compact-service-*.log"))[-3:])
        if lane.startswith("ETH local "):
            logs.extend(p / "satoshinet" / name for name in ("satoshinet-et.log", "satoshinet-core-et.log"))
        if lane == "ETH to SatoshiNet native T":
            # Exact paired-node logs from the same owned fixture only.
            logs.extend(p / "satoshinet" / role / "native-eth-sn-t.log" for role in ("node", "core"))
        for log in logs:
            if not log.is_file() or log.is_symlink() or log.resolve(strict=True) != log or log.stat().st_uid != os.geteuid():
                continue
            print("---", log.name, "---")
            with log.open("rb") as f:
                # Retain the first actual validation/removal events even if
                # later repeated empty-mempool messages dominate the tail.
                detailed = log.name == "satoshinet-et.log"
                f.seek(max(0, log.stat().st_size-(512000 if detailed else 20000)))
                for line in f.read().decode("utf-8", "replace").splitlines():
                    if detailed and not re.search(r"reject|remove|evict|admit|registration|xap|candidate|submit|template|mempool|block connected|pos v2", line, re.I):
                        continue
                    if detailed and "mempool is empty" in line.lower():
                        continue
                    if any(x in line.lower() for x in ("mnemonic", "password", "private key", "cookie", "secret", "rpcpass", "rpcuser", "authorization", "credential", "token=")):
                        continue
                    line = re.sub(r'(https?://)[^/@\s]+@', r'\1[redacted]@', line)
                    print(line[:1500])
    break
PY

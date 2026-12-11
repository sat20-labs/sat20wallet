#!/bin/sh
# Read the latest MCP-owned isolated native-T test log.
set -eu
python3 - <<'PY'
from pathlib import Path
import os, stat, re
# Resolve only the newest native-T run recorded by this project's MCP jobs.
import json
jobs = Path.home() / "mcp/local_access/.cache/command-jobs"
root = None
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
        first = f.read(4096).decode("utf-8", "replace")
    match = re.search(r"^Owned CompactTx run: (/tmp/xap-sdk-btc-sn\.[a-zA-Z0-9]+)$", first, re.M)
    if not match:
        continue
    candidate = Path(match.group(1))
    marker = candidate / "compact-native-t-session"
    if marker.is_file() and not marker.is_symlink() and marker.read_bytes() == b"XAP-SDK-BTC-NATIVE-T-1\n":
        root = candidate
        print("job", job.get("jobId"), "scenario", root)
        break
if root is None:
    raise SystemExit("no prepared native-T scenario found")
physical = root.resolve(strict=True)
if physical.parent != Path("/tmp").resolve(strict=True) or physical.name != root.name:
    raise SystemExit("unexpected owned scenario")
info = physical.stat()
if info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
    raise SystemExit("not an owned scenario")
marker = physical / "compact-native-t-session"
if marker.is_symlink() or marker.read_bytes() != b"XAP-SDK-BTC-NATIVE-T-1\n":
    raise SystemExit("wrong native-T marker")
for rel in ("compact-native-t.log", "node/native-t.log", "core/native-t.log"):
    log = physical / "satoshinet" / rel
    if not log.exists():
        continue
    if log.resolve(strict=True) != log or log.stat().st_uid != os.geteuid() or not stat.S_ISREG(log.stat().st_mode):
        raise SystemExit("not an owned test log")
    print("===", rel, "===")
    with log.open("rb") as f:
        f.seek(max(0, log.stat().st_size - 20000))
        data = f.read().decode("utf-8", "replace")
    for line in data.splitlines():
        if any(x in line.lower() for x in ("mnemonic", "password", "private key", "cookie", "secret", "rpcpass")):
            continue
        line = re.sub(r'(https?://)[^/@\s]+@', r'\1[redacted]@', line)
        print(line[:1200])
PY

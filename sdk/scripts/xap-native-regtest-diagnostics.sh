#!/bin/sh
# Show the latest owned Go fixture result for each native tier, not secrets or node configs.
set -eu
python3 - <<'PY'
from pathlib import Path
import json, os, re, stat
jobs = Path.home() / "mcp/local_access/.cache/command-jobs"
seen = set()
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
        f.seek(max(0, output.stat().st_size - 65536))
        raw = f.read().decode("utf-8", "replace")
    for root in reversed(re.findall(r"^Owned CompactTx run: (/tmp/xap-sdk-btc-sn\.[a-zA-Z0-9]+)$", raw, re.M)):
        try:
            physical = Path(root).resolve(strict=True)
            info = physical.stat()
            if physical.parent != tmp or physical.name != Path(root).name or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
                continue
        except OSError:
            continue
        for tier in ("m", "f", "t", "et"):
            if tier in seen:
                continue
            fixture = "compact-et.log" if tier == "et" else "compact-native-" + tier + ".log"
            log = physical / "satoshinet" / fixture
            if not log.is_file() or log.is_symlink() or log.resolve(strict=True) != log or log.stat().st_uid != os.geteuid():
                continue
            seen.add(tier)
            print("=== native", tier.upper(), "job", job["jobId"], "scenario", root, "===")
            for rel in (fixture, "node/native-" + tier + ".log", "core/native-" + tier + ".log",
                        "node/native-" + tier + "-reopen.log", "core/native-" + tier + "-reopen.log",
                        "compact-service-1.log", "compact-service-2.log"):
                candidate = physical / rel if rel.startswith("compact-service-") else physical / "satoshinet" / rel
                if not candidate.is_file() or candidate.is_symlink() or candidate.resolve(strict=True) != candidate or candidate.stat().st_uid != os.geteuid():
                    continue
                print("===", rel, "===")
                with candidate.open("rb") as f:
                    f.seek(max(0, candidate.stat().st_size - 20000))
                    for line in f.read().decode("utf-8", "replace").splitlines():
                        if any(x in line.lower() for x in ("mnemonic", "password", "private key", "cookie", "secret", "rpcpass")):
                            continue
                        if rel.startswith(("node/", "core/", "compact-service-")) and not re.search(r"error|fail|panic|fatal|invalid|unavailable|reject|ERR|WRN", line, re.I):
                            continue
                        line = re.sub(r'(https?://)[^/@\s]+@', r'\1[redacted]@', line)
                        print(line[:1200])
    if len(seen) == 4:
        break
PY

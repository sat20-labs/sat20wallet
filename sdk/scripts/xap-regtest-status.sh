#!/bin/sh
# Read-only status of MCP-launched XAP regtest runners and their subprocesses.
# Do not display environment or command arguments (fixtures can carry keys).
set -eu
python3 - <<'PY'
import json, subprocess
from pathlib import Path
root = Path.home() / "mcp/local_access/.cache/command-jobs"
rows = subprocess.check_output(["ps", "-axo", "pid=,ppid=,etime=,pcpu=,rss=,comm="], text=True)
processes = {}
for row in rows.splitlines():
    fields = row.strip().split(None, 5)
    if len(fields) == 6:
        pid, ppid, elapsed, cpu, rss, name = fields
        processes[int(pid)] = (int(ppid), elapsed, cpu, rss, Path(name).name)
for meta in sorted(root.glob("*/meta.json"), key=lambda p: p.stat().st_mtime, reverse=True):
    try:
        job = json.loads(meta.read_text())
    except (OSError, ValueError):
        continue
    if job.get("name") != "script" or not str(job.get("workingDirectory", "")).endswith("/sat20wallet_dev/sdk"):
        continue
    pid = job.get("workerPid")
    if pid not in processes:
        continue
    print("job", job.get("jobId"))
    pending = [pid]
    seen = set()
    while pending:
        curr = pending.pop(0)
        if curr in seen:
            continue
        seen.add(curr)
        ppid, elapsed, cpu, rss, name = processes[curr]
        print(curr, "parent", ppid, elapsed, "cpu", cpu, "rss_kb", rss, name)
        pending.extend(p for p, info in processes.items() if info[0] == curr)
PY

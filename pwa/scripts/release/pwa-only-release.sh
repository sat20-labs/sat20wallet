#!/usr/bin/env bash
# Standalone PWA release client. No website build, generic SSH, or whole-site sync.
set -euo pipefail
exec python3 -I -B - "$@" <<'PWA_ONLY_RELEASE_PY'
import argparse, datetime as dt, hashlib, json, os, pathlib, re, stat, subprocess, sys
from html.parser import HTMLParser

ORIGIN, SCOPE = "https://sat20.org", "/pwa/"
GATES = {
    "candidate", "wallet_and_network", "account_and_recovery",
    "rgb_l1", "rgb_cross_layer", "iris", "ux_and_upgrade",
}
META = {
    "index.html", "version.json", "release-manifest.json",
    "integrity-manifest.json", "service-worker.js", "manifest.webmanifest",
}
WASM = {"wasm/wasm_exec.js", "wasm/sat20wallet.wasm"}
HEX = re.compile(r"[0-9a-f]{64}\Z")
BUILD = re.compile(r"[0-9]{8}T[0-9]{6}Z\Z")
ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{5,79}\Z")

class Stop(Exception):
    pass

def need(ok, code):
    if not ok:
        raise Stop(code)

def sha(b):
    return hashlib.sha256(b).hexdigest()

def canonical(s):
    need(isinstance(s, str) and s.startswith("/") and "\n" not in s, "absolute path required")
    p = pathlib.Path(s)
    need(str(p) == s and p.resolve(strict=True) == p, "canonical path required (no symlinks)")
    return p

def stamp(s):
    return s.st_dev, s.st_ino, s.st_size, s.st_mode, s.st_nlink, s.st_mtime_ns, s.st_ctime_ns

def read_file(p, limit, capture=True, dev=None):
    before = p.lstat()
    need(stat.S_ISREG(before.st_mode) and before.st_nlink == 1
         and before.st_size <= limit and (dev is None or before.st_dev == dev)
         and p.resolve(strict=True) == p, "unexpected file type, link, mount, or size")
    fd = os.open(p, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    h, n, data = hashlib.sha256(), 0, bytearray()
    with os.fdopen(fd, "rb") as f:
        need(stamp(os.fstat(f.fileno())) == stamp(before), "artifact changed on open")
        for b in iter(lambda: f.read(1024 * 1024), b""):
            n += len(b)
            need(n <= before.st_size, "artifact grew during read")
            h.update(b)
            if capture:
                data.extend(b)
        need(n == before.st_size and stamp(p.lstat()) == stamp(before)
             == stamp(os.fstat(f.fileno())), "artifact changed during read")
    return h.hexdigest(), n, bytes(data)

def pairs(items):
    out = {}
    for k, v in items:
        need(k not in out, "duplicate JSON key")
        out[k] = v
    return out

def obj(raw):
    x = json.loads(raw, object_pairs_hook=pairs)
    need(isinstance(x, dict), "JSON object required")
    return x

def pin_json(name, expected):
    need(isinstance(expected, str) and HEX.fullmatch(expected), "approved SHA-256 required")
    p = canonical(name)
    actual, _, raw = read_file(p, 65536)
    need(actual == expected, "pinned JSON SHA-256 mismatch")
    return p, obj(raw)

class Shell(HTMLParser):
    def __init__(self):
        super().__init__()
        self.ids, self.refs, self.web, self.csp = [], [], [], []
    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        need(tag != "base", "unexpected HTML base element")
        if tag == "meta" and a.get("name") == "sat20-release":
            self.ids.append(a.get("content"))
        if tag == "meta" and (a.get("http-equiv") or "").lower() == "content-security-policy":
            self.csp.append(a.get("content") or "")
        if tag == "script" and "src" in a:
            self.refs.append(a["src"])
        if tag == "link":
            rel = (a.get("rel") or "").lower().split()
            if "manifest" in rel:
                self.web.append(a.get("href"))
            if {"stylesheet", "modulepreload", "preload", "icon", "apple-touch-icon"} & set(rel):
                self.refs.append(a.get("href"))

def inventory(name):
    root = canonical(name)
    need(root.name == "dist" and root.is_dir(), "input must be the frozen production dist")
    dev = root.stat().st_dev
    files, bits, folded, dirs = {}, {}, set(), {}
    total = 0
    for path, sub, fs in os.walk(root, followlinks=False):
        d = pathlib.Path(path)
        dr = d.lstat()
        need(dr.st_dev == dev and stat.S_ISDIR(dr.st_mode), "unexpected directory or mount")
        dirs[d] = stamp(dr)
        for x in sub + fs:
            p = d/x
            rel = p.relative_to(root).as_posix()
            need(re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*", x)
                 and rel.casefold() not in folded and len(folded) < 10000,
                 "invalid, excessive, or case-colliding paths")
            folded.add(rel.casefold())
            if x in sub:
                st = p.lstat()
                need(st.st_dev == dev and stat.S_ISDIR(st.st_mode), "linked or mounted directory")
                continue
            need(not p.suffix.lower() in {".map", ".debug", ".symbols"},
                 "debug artifact in release")
            h, n, b = read_file(p, 4*1024**2 if rel in META else 512*1024**2, rel in META, dev)
            files[rel] = (h, n)
            total += n
            need(total <= 1024**3, "release tree larger than allowed")
            if rel in META:
                bits[rel] = b
    need(all(stamp(p.lstat()) == v for p,v in dirs.items()), "directory changed during inventory")
    need(META | WASM <= files.keys(), "release metadata or WASM missing")
    tree = sha("".join(f"{h}\t{n}\t{p}\n" for p, (h,n) in sorted(files.items())).encode("ascii"))

    v, r, w, m = (obj(bits[p]) for p in ("version.json", "release-manifest.json",
                                        "integrity-manifest.json", "manifest.webmanifest"))
    b, version, rid = v["buildId"], v["version"], r["releaseId"]
    need(isinstance(b,str) and BUILD.fullmatch(b) and
         isinstance(version,str) and re.fullmatch(r"\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?", version)
         and r["buildId"] == b and r["version"] == version
         and rid == f"{version}-{b}" == w["releaseId"]
         and r["schemaVersion"] == w["schemaVersion"] == 1, "release identity mismatch")
    swv = v["serviceWorker"]
    need(swv == r["serviceWorker"] and swv["releaseId"] == rid
         and swv["schemaVersion"] == 1 and swv["killSwitch"] is False
         and v["forceUpdate"] is False and isinstance(v["minVersion"],str),
         "unexpected update control; do not deploy with this policy")
    refs = {}
    mapped = {".js":"text/javascript",".css":"text/css",".html":"text/html",".wasm":"application/wasm"}
    for row in r["assets"]:
        p = row["path"]
        need(isinstance(p,str) and p.startswith("/") and p[1:] not in refs
             and (row["sha256"],row["size"]) == files.get(p[1:])
             and type(row["size"]) is int and row["size"] > 0
             and row["mime"] == mapped.get(pathlib.Path(p).suffix), "release manifest asset mismatch")
        refs[p[1:]] = row
    wc = {}
    for row in w["assets"]:
        p = row["path"]
        need(p in WASM and p not in wc and type(row["size"]) is int
             and (row["sha256"],row["size"]) == files.get(p), "WASM integrity mismatch")
        wc[p] = row["role"]
    js = {p for p in files if p.startswith("assets/") and pathlib.Path(p).suffix in {".js",".css"}}
    need(len(js)>0 and set(refs) == {"index.html"} | WASM | js
         and wc == {"wasm/wasm_exec.js":"go-runtime", "wasm/sat20wallet.wasm":"wallet-wasm"},
         "unexpected public asset set")
    sw = bits["service-worker.js"].decode("utf-8")
    def sw_obj(key, after):
        tag = "const " + key + " = "
        need(sw.count(tag) == 1, "embedded SW manifest marker missing or duplicate")
        rest = sw.split(tag, 1)[1]
        val, i = json.JSONDecoder(object_pairs_hook=pairs).raw_decode(rest)
        need(rest[i:].lstrip().startswith("const " + after + " = "), "unexpected SW embedding")
        return val
    need(sw_obj("RELEASE_MANIFEST","RELEASE_ID") == r
         and sw_obj("BUILD_ASSET_PATHS","RELEASE_MANIFEST") == ["/"+p for p in sorted(js)],
         "SW release and tested assets disagree")
    sh = Shell(); sh.feed(bits["index.html"].decode("utf-8")); sh.close()
    need(sh.ids == [rid] and sh.web == ["/pwa/manifest.webmanifest"] and sh.refs
         and all(isinstance(p,str) and p.startswith("/pwa/") and p[5:] in files for p in sh.refs)
         and all(m[k] == "." for k in ("id","scope","start_url")), "HTML or app manifest leaves /pwa/ scope")
    need(len(sh.csp) == 1, "production CSP missing or duplicate")
    directives = [d.split() for d in sh.csp[0].split(";") if d.strip()]
    scripts = [d[1:] for d in directives if d[0] == "script-src"]
    need(len(scripts) == 1 and "'wasm-unsafe-eval'" in scripts[0]
         and "'unsafe-eval'" not in scripts[0], "production script CSP is not the expected WASM profile")
    return root, dict(buildId=b, releaseId=rid, treeSha256=tree, files=len(files),
                      releaseManifestSha256=files["release-manifest.json"][0],
                      wasmSha256=files["wasm/sat20wallet.wasm"][0],
                      serviceWorkerSha256=files["service-worker.js"][0])

def acceptance(args, info):
    p, a = pin_json(args.receipt, args.receipt_sha256)
    need((a["schema"],a["network"],a["method"],a["result"],a["base"]) ==
         ("sat20-pwa-acceptance-v1","testnet4","manual-ui","PASS",SCOPE), "manual Testnet4 PASS is required")
    need(all(a[k] == info[k] for k in ("buildId","releaseId","treeSha256","releaseManifestSha256")),
         "approved receipt is for a different release")
    need(isinstance(a["gates"],dict) and all(a["gates"].get(k) == "PASS" for k in GATES),
         "one or more required UI gates have no PASS")
    return p

def report(stage, info=None):
    print(json.dumps({"stage":stage, **(info or {})}, ensure_ascii=False, sort_keys=True))

def driver_client(args, action, info=None, dist=None, receipt=None):
    pp, p = pin_json(args.policy,args.policy_sha256)
    ap, a = pin_json(args.approval,args.approval_sha256)
    need(p["schema"] == "sat20-pwa-owner-policy-v1" and p["origin"] == ORIGIN and
         p["scope"] == SCOPE and isinstance(p["ownerId"],str) and ID.fullmatch(p["ownerId"]),
         "unrecognized owner policy")
    need(a["schema"] == "sat20-pwa-owner-approval-v1" and a["ownerId"] == p["ownerId"]
         and a["origin"] == ORIGIN and a["scope"] == SCOPE and a["policySha256"] == args.policy_sha256
         and isinstance(a["operationId"],str) and ID.fullmatch(a["operationId"])
         and isinstance(a["expectedActiveBuildId"],str) and BUILD.fullmatch(a["expectedActiveBuildId"]),
         "approval not bound to this owner, scope, and live build")
    need(action == "status" or (a["action"] == action and
         dt.datetime.fromisoformat(a["expiresAt"].replace("Z","+00:00")) > dt.datetime.now(dt.timezone.utc)),
         "explicit current operation approval required")
    parts = pathlib.PurePosixPath(p["targetRoot"]).parts
    need(len(parts) >= 4 and parts[0] == "/" and parts[-1] == "pwa"
         and ".." not in parts and str(pathlib.PurePosixPath(p["targetRoot"])) == p["targetRoot"],
         "owner must pin a dedicated /pwa/ root, not a website root")
    exe = canonical(p["driverPath"])
    def check_exe():
        need(HEX.fullmatch(p["driverSha256"]) and not (exe.lstat().st_mode & 0o022)
             and os.access(exe,os.X_OK) and read_file(exe,128*1024**2,False)[0] == p["driverSha256"],
             "approved owner executable missing or changed")
    check_exe()
    request = dict(schema="sat20-pwa-owner-request-v1",ownerId=p["ownerId"],origin=ORIGIN,
                   scope=SCOPE,targetRoot=p["targetRoot"],operationId=a["operationId"],
                   expectedActiveBuildId=a["expectedActiveBuildId"],policySha256=args.policy_sha256,
                   approvalSha256=args.approval_sha256)
    if info is not None:
        need(all(a[k] == info[k] for k in ("buildId","releaseId","treeSha256","releaseManifestSha256"))
             and a["acceptanceSha256"] == args.receipt_sha256 and a["buildId"] != a["expectedActiveBuildId"],
             "approval mismatches staged bytes or current release")
        request.update(info,dist=str(dist),receipt=str(receipt),acceptanceSha256=args.receipt_sha256)
    if action == "rollback":
        old = a["restoreBuildId"]
        need(isinstance(old,str) and BUILD.fullmatch(old) and old != a["expectedActiveBuildId"],
             "rollback must name a prior approved build")
        request["restoreBuildId"] = old
        for k in ("restoreTreeSha256","restoreReleaseManifestSha256","restoreServiceWorkerSha256"):
            need(isinstance(a[k],str) and HEX.fullmatch(a[k]), "rollback must identify the immutable prior release bytes")
            request[k] = a[k]
    def call(verb):
        check_exe()
        try:
            proc = subprocess.run([str(exe),verb,"--policy",str(pp),"--approval",str(ap),"--request-json","-"],
                                  input=json.dumps(request,separators=(",",":")).encode("ascii"),
                                  stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
                                  env={"PATH":"/usr/bin:/bin","LC_ALL":"C"},timeout=120,check=False)
        except (subprocess.TimeoutExpired,OSError):
            raise Stop("owner outcome unverified; run read-only --status with the same approval, never retry blindly")
        need(proc.returncode == 0 and 0 < len(proc.stdout) <= 16384,
             "owner did not return a trusted receipt; use --status if a write was attempted")
        ans = obj(proc.stdout)
        need(ans["schema"] == "sat20-pwa-owner-receipt-v1" and ans["phase"] == verb
             and all(ans[k] == request[k] for k in ("ownerId","origin","scope","targetRoot","operationId")),
             "owner receipt identity unverified; use --status, do not retry")
        return ans
    if action == "status":
        s = call("status")
        statuses = {"not_found","staged","active","verified","rolled_back","failed","unknown"}
        need(s.get("status") in statuses, "unrecognized owner status")
        live = s.get("activeBuildId")
        return report("owner-status", {"status":s["status"],
                      "activeBuildId":live if isinstance(live,str) and BUILD.fullmatch(live) else None})
    pre = call("preflight")
    need(pre.get("status") == "ok" and pre.get("activeBuildId") == request["expectedActiveBuildId"]
         and all(pre.get(k) is True for k in ("pwaOnly","approvalVerified","activeBuildCAS",
             "atomicSameVolume","previousRetained","legacyReleaseRoutes","updateControlsUnchanged","websiteGuardCaptured")),
         "owner has not verified isolated origin, old-worker routes, or rollback guard")
    if action == "rollback":
        rb = call("rollback")
        need(rb.get("status") == "ok" and rb.get("activeBuildId") == request["restoreBuildId"],
             "rollback unverified; use --status")
        verify = call("verify")
        expected = request["restoreBuildId"]
        expected_hashes = (request["restoreTreeSha256"],request["restoreReleaseManifestSha256"],
                           request["restoreServiceWorkerSha256"])
    else:
        st = call("stage")
        expected_hashes = tuple(info[k] for k in ("treeSha256","releaseManifestSha256","serviceWorkerSha256"))
        token = st.get("stageToken")
        need(st.get("status") == "ok" and isinstance(token,str) and ID.fullmatch(token)
             and tuple(st.get(k) for k in ("treeSha256","releaseManifestSha256","serviceWorkerSha256")) == expected_hashes,
             "staged bytes are not the approved tree; activation not called")
        request["stageToken"] = token
        act = call("activate")
        need(act.get("status") == "ok" and act.get("activeBuildId") == info["buildId"]
             and tuple(act.get(k) for k in ("activeTreeSha256","activeReleaseManifestSha256","activeServiceWorkerSha256")) == expected_hashes,
             "activation outcome unverified; use --status")
        verify = call("verify")
        expected = info["buildId"]
    need(verify.get("status") == "ok" and verify.get("activeBuildId") == expected
         and tuple(verify.get(k) for k in ("activeTreeSha256","activeReleaseManifestSha256","activeServiceWorkerSha256")) == expected_hashes
         and all(verify.get(k) is True for k in ("originAssetsExact","edgeAssetsExact",
             "legacyReleaseRoutes","updateControlsUnchanged","websiteUnchanged")),
         "site verification did not pass; use --status before any separately approved rollback")
    report("verified-"+action,{"buildId":expected,"operationId":request["operationId"]})

def main():
    p = argparse.ArgumentParser(description="Verify a frozen /pwa/ release; apply only through a pinned PWA-only owner.")
    g = p.add_mutually_exclusive_group()
    for s in ("inspect","apply","rollback","status"):
        g.add_argument("--"+s, action="store_true")
    for s in ("dist","receipt","receipt-sha256","policy","policy-sha256","approval","approval-sha256"):
        p.add_argument("--"+s)
    a = p.parse_args()
    if a.rollback or a.status:
        need(all((a.policy,a.policy_sha256,a.approval,a.approval_sha256)), "pinned owner policy and approval required")
        return driver_client(a,"rollback" if a.rollback else "status")
    need(a.dist, "--dist is required")
    root, info = inventory(a.dist)
    if a.inspect:
        return report("artifact-inspected-only",info)
    need(a.receipt and a.receipt_sha256, "approved local Testnet4 results required; use --inspect to get artifact pins")
    receipt = acceptance(a,info)
    if not a.apply:
        return report("local-preflight-only",info)
    need(all((a.policy,a.policy_sha256,a.approval,a.approval_sha256)), "pinned PWA owner policy and operation approval required")
    driver_client(a,"apply",info,root,receipt)

try:
    main()
except Stop as e:
    print("STOP: "+str(e),file=sys.stderr)
    sys.exit(69)
except (ValueError,TypeError,KeyError,OSError,AttributeError):
    print("STOP: artifact, policy, or owner receipt not verifiable; check status before retrying any write",file=sys.stderr)
    sys.exit(69)
PWA_ONLY_RELEASE_PY

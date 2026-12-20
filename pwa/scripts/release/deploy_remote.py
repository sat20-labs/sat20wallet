"""Run over SSH on SAT20_177. The shared deploy.lock covers both switch methods."""
import ctypes
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import sys
import tarfile
import tempfile

TEST = Path("/var/www/test.sat20.org-pwa")
PROD = Path("/var/www/sat20.org/pwa")
ACTIVE = TEST / "active"
BUILD = r"[0-9]{8}T[0-9]{6}Z"


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def signature(path):
    s = path.lstat()
    require(stat.S_ISREG(s.st_mode) and s.st_nlink == 1 and 0 < s.st_size <= 256 * 1024**2,
            f"Unexpected file {path}")
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024**2), b""):
            h.update(block)
    return h.hexdigest(), s.st_size


def inventory(root):
    require(root.resolve(strict=True) == root and root.is_dir(), "Invalid release root")
    rows = {}
    for path in root.rglob("*"):
        require(not path.is_symlink(), "Linked artifact")
        if not path.is_dir():
            rows[path.relative_to(root).as_posix()] = signature(path)
    data = "".join(f"{h}\t{size}\t{name}\n" for name, (h, size) in sorted(rows.items()))
    return rows, hashlib.sha256(data.encode("ascii")).hexdigest()


def build_id(root):
    build = json.loads((root / "version.json").read_bytes())["buildId"]
    require(re.fullmatch(BUILD, build), "Invalid Build")
    return build


def version(root):
    # Match utils/versionPolicy.ts versionCompare, including numeric segment order.
    value = json.loads((root / "version.json").read_bytes())["version"]
    require(re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", value), "Invalid wallet version")
    return tuple(map(int, value.split(".")))


def current(target):
    if target == "prod":
        return PROD
    link = os.readlink(ACTIVE)
    require(re.fullmatch("releases/" + BUILD, link), "Unexpected active link")
    root = TEST / link / "dist"
    require(root.parent.name == build_id(root), "Active release mismatch")
    return root


def unpack(stage):
    total = 0
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
        for i, item in enumerate(archive):
            name = item.name
            require(i < 10000 and re.fullmatch(r"dist(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*", name),
                    "Unexpected archive path")
            dest = stage / name
            if item.isdir():
                dest.mkdir()
                continue
            total += item.size
            require(item.isreg() and 0 < item.size <= 256 * 1024**2 and total < 1024**3,
                    "Unexpected archive entry")
            with archive.extractfile(item) as src, dest.open("xb") as dst:
                shutil.copyfileobj(src, dst)


def prepare(stage, live, info):
    dist = stage / "dist"
    rows, tree = inventory(dist)
    require(tree == info["treeSha256"] and len(rows) == info["files"]
            and build_id(dist) == info["buildId"]
            and rows["version.json"][0] == info["versionSha256"]
            and rows["wasm/sat20wallet.wasm"][0] == info["wasmSha256"]
            and rows["release-manifest.json"][0] == info["releaseManifestSha256"]
            and rows["service-worker.js"][0] == info["serviceWorkerSha256"], "Upload mismatch")
    pin = info["solc"]
    name = pin["path"].removeprefix("/")
    require(re.fullmatch(r"solc-[0-9.]+-[A-Za-z0-9_-]+\.js", name) and name not in rows
            and pin["virtualPath"][1:] not in rows, "Invalid sidecar path")
    expected = (pin["sha256"], pin["size"])
    source = live / name
    require(source.is_file() and signature(source) == expected,
            f"目标站缺少匹配的 Solidity 编译器 {source}，需要 {pin['size']} 字节、"
            f"SHA-256 {pin['sha256']}，已停止切换")
    shutil.copyfile(source, dist / name)
    owner = live.stat()
    for path in [dist, *dist.rglob("*")]:
        os.chown(path, owner.st_uid, owner.st_gid)
        path.chmod(0o755 if path.is_dir() else 0o644)
    rows[name] = expected
    combined, digest = inventory(dist)
    require(combined == rows, "Combined tree mismatch")
    return digest


def exchange(dist):
    rename = ctypes.CDLL(None, use_errno=True).renameat2
    rename.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
    # AT_FDCWD, RENAME_EXCHANGE
    if rename(-100, os.fsencode(dist), -100, os.fsencode(PROD), 2):
        err = ctypes.get_errno()
        raise OSError(err, os.strerror(err))


def activate_test(stage, live, build):
    release = TEST / "releases" / build
    require(not os.path.lexists(release), "Test release already exists")
    owner = live.parent.stat()
    os.chown(stage, owner.st_uid, owner.st_gid)
    stage.chmod(0o755)
    link = TEST / (".pwa-active-" + stage.name)
    link.symlink_to("releases/" + build)
    try:
        stage.rename(release)
        try:
            os.replace(link, ACTIVE)
        except OSError:
            release.rename(stage)
            raise
    finally:
        link.unlink(missing_ok=True)


def publish(target, info):
    live = current(target)
    old = build_id(live)
    build = info["buildId"]
    require(re.fullmatch(BUILD, build), "Invalid Build")
    before = inventory(live)[1]
    parent = PROD.parent.parent if target == "prod" else TEST / "releases"
    stage = Path(tempfile.mkdtemp(prefix=f".sat20-pwa-rollout-{build}-", dir=parent))
    keep = False
    try:
        require(stage.stat().st_dev == live.stat().st_dev, "Different filesystems")
        unpack(stage)
        combined = prepare(stage, live, info)
        require(current(target) == live and inventory(live)[1] == before, "Active release changed")
        receipt = dict(target=target, buildId=build, previousBuild=old, treeSha256=combined)
        if build == old:
            require(combined == before, f"Build {build} 已存在，但文件内容不一致，拒绝覆盖")
            print(json.dumps(dict(receipt, status="already_current")), flush=True)
            return
        require(build > old, f"Build {build} must be newer than {old}")
        require(version(stage / "dist") >= version(live), "Wallet version downgrade refused")
        if target == "prod":
            exchange(stage / "dist")
            keep = True
            receipt.update(stage=str(stage), previousTree=before)
        else:
            activate_test(stage, live, build)
        new = current(target)
        require(build_id(new) == build and inventory(new)[1] == combined, "Active tree mismatch")
        print(json.dumps(dict(receipt, status="switched")), flush=True)
    finally:
        if keep:
            print("Previous production release protected at", stage, file=sys.stderr)
        elif stage.exists():
            shutil.rmtree(stage)


def cleanup(receipt):
    stage = Path(receipt["stage"])
    build = receipt["buildId"]
    require(receipt["status"] == "switched" and receipt["target"] == "prod"
            and re.fullmatch(BUILD, build) and stage.parent == PROD.parent.parent
            and re.fullmatch(r"\.sat20-pwa-rollout-" + build + r"-[a-z0-9_]+", stage.name)
            and stage.resolve(strict=True) == stage and list(stage.iterdir()) == [stage / "dist"]
            and build_id(PROD) == build and inventory(PROD)[1] == receipt["treeSha256"]
            and build_id(stage / "dist") == receipt["previousBuild"]
            and inventory(stage / "dist")[1] == receipt["previousTree"], "Cleanup guard failed")
    shutil.rmtree(stage)
    print("Production staging removed")


if __name__ == "__main__":
    action, target, data = sys.argv[1:]
    require(target in ("test", "prod"), "Unknown target")
    with (TEST / "deploy.lock").open("rb") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if action == "publish":
            publish(target, json.loads(data))
        else:
            require(action == "cleanup" and target == "prod", "Unknown action")
            cleanup(json.loads(data))

"""Publish one inspected PWA dist to both sites by default or to one explicit site."""
from datetime import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
from urllib.error import HTTPError
from urllib.request import HTTPRedirectHandler, Request, build_opener

HERE = Path(__file__).resolve().parent
PWA = HERE.parents[1]
DIST = PWA / "dist"
HOSTS = {"test": "https://test.sat20.org", "prod": "https://sat20.org"}
SSH = ["/usr/bin/ssh", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "SAT20_177"]
USAGE = """打包    npm run build
双站    npm run deploy（先发公测并核验，再用同一制品发正式）
公测    npm run deploy -- test
正式    npm run deploy -- prod"""
INSPECT_ERRORS = (OSError, ValueError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def tree_digest(rows):
    return digest("".join(f"{h}\t{size}\t{name}\n"
                          for name, (h, size) in sorted(rows.items())).encode("ascii"))


def check_latest_build():
    # A failed typecheck can leave the previous, internally valid dist in place.
    def timestamp(value):
        return datetime.strptime(value, "%Y-%m-%dT%H:%M:%S.%fZ")

    try:
        directory = os.environ.get("SAT20_PWA_BUILD_STATUS_DIR") or ".build-status"
        status_dir = Path(os.path.normpath(PWA / directory))
        status = json.loads((status_dir / "latest.json").read_bytes())
        if (status["status"] != "PASSED" or type(status["exitCode"]) is not int
                or status["exitCode"] != 0):
            raise ValueError("最近一次构建未成功")
        raw = (DIST / "version.json").read_bytes()
        if raw != (PWA / "public/version.json").read_bytes():
            raise ValueError("public 和 dist 的版本文件不一致")
        published = timestamp(json.loads(raw)["publishedAt"])
        if not timestamp(status["startedAt"]) <= published <= timestamp(status["endedAt"]):
            raise ValueError("dist 的发布时间不在本次构建时间内")
        return digest(raw)
    except (OSError, KeyError, TypeError, ValueError) as error:
        raise ValueError(f"无法确认 dist 来自最近一次成功构建，请先运行 npm run build。{error}") from None


def inspect_dist():
    version_sha = check_latest_build()
    raw = subprocess.check_output([
        "/bin/bash", str(HERE / "pwa-only-release.sh"), "--inspect", "--dist", str(DIST)
    ])
    info = json.loads(raw)
    sw = (DIST / "service-worker.js").read_bytes()
    if info["stage"] != "artifact-inspected-only" or digest(sw) != info["serviceWorkerSha256"]:
        raise ValueError("dist 在核包期间发生变化")
    pins = re.findall(r"^const SOLC = (.+)$", sw.decode(), re.MULTILINE)
    if len(pins) != 1:
        raise ValueError("Service Worker 缺少唯一的 SOLC 配置")
    pin = json.loads(pins[0])
    match = re.fullmatch(r"/solc-([0-9]+\.[0-9]+\.[0-9]+)-([A-Za-z0-9_-]+)\.js", pin["path"])
    if not (match and re.fullmatch(r"[0-9a-f]{64}", pin["sha256"])
            and type(pin["size"]) is int and 0 < pin["size"] <= 256 * 1024**2
            and pin["mime"] == "text/javascript"
            and pin["virtualPath"] == f"/assets/solc-{match[1]}-{info['buildId']}-{pin['sha256']}.mjs"):
        raise ValueError("SOLC 配置与当前 Build 不符")
    workers = list((DIST / "assets").glob("solc.worker-*.js"))
    if len(workers) != 1 or pin["virtualPath"] not in workers[0].read_text():
        raise ValueError("Solidity Worker 与 Service Worker 指向不同的编译器")
    if any(DIST.rglob("solc-*")):
        raise ValueError("编译器必须独立于 dist")
    # Bind the receipt to the complete site tree, including the pinned sidecar.
    rows = {p.relative_to(DIST).as_posix(): (digest(p.read_bytes()), p.stat().st_size)
            for p in DIST.rglob("*") if p.is_file()}
    if tree_digest(rows) != info["treeSha256"]:
        raise ValueError("dist 在核包期间发生变化")
    if rows["version.json"][0] != version_sha or check_latest_build() != version_sha:
        raise ValueError("核包期间构建版本已变更，请先运行 npm run build")
    rows[pin["path"][1:]] = (pin["sha256"], pin["size"])
    info.update(solc=pin, versionSha256=rows["version.json"][0],
                indexSha256=rows["index.html"][0], combinedSha256=tree_digest(rows))
    print(json.dumps(info, sort_keys=True), flush=True)
    return info


def command(action, target, info):
    script = (HERE / "deploy_remote.py").read_text()
    return SSH + [shlex.join(["/usr/bin/python3", "-I", "-B", "-c", script,
                              action, target, json.dumps(info)])]


def tar_args():
    options = ["--no-mac-metadata"] if sys.platform == "darwin" else []
    return ["/usr/bin/tar", *options, "-C", str(PWA), "-cf", "-", "dist"]


def seal_dist():
    # One private temporary archive; both sites read it from the beginning.
    archive = tempfile.TemporaryFile()
    try:
        subprocess.run(tar_args(), stdout=archive, check=True, timeout=180)
        if archive.tell() == 0:
            raise ValueError("发布归档为空")
        return archive
    except BaseException:
        archive.close()
        raise


def send_dist(receiver, archive=None):
    if archive is not None:
        archive.seek(0)
        try:
            result = subprocess.run(receiver, stdin=archive, stdout=subprocess.PIPE, timeout=180)
        except subprocess.TimeoutExpired:
            raise RuntimeError("传输超时，请先核对目标站实际状态") from None
        if result.returncode:
            raise RuntimeError(f"传输未确认 (tar=0, ssh={result.returncode})，请核对目标站实际状态")
        return result.stdout

    with subprocess.Popen(tar_args(), stdout=subprocess.PIPE) as tar:
        try:
            with tar.stdout as stream:
                result = subprocess.run(receiver, stdin=stream, stdout=subprocess.PIPE, timeout=180)
            tar.wait(timeout=10)
        except subprocess.TimeoutExpired:
            tar.kill()
            raise RuntimeError("传输超时，请先核对目标站实际状态") from None
        if result.returncode or tar.returncode:
            raise RuntimeError(f"传输未确认 (tar={tar.returncode}, ssh={result.returncode})，请核对目标站实际状态")
        return result.stdout


def publish(target, info, archive=None):
    output = send_dist(command("publish", target, info), archive)
    receipt = json.loads(output)
    build = info["buildId"]
    old = receipt["previousBuild"]
    if (receipt["target"] != target or receipt["buildId"] != build
            or receipt["treeSha256"] != info["combinedSha256"]
            or not re.fullmatch(r"[0-9]{8}T[0-9]{6}Z", old) or old > build
            or receipt["status"] != ("already_current" if old == build else "switched")):
        raise ValueError("远端回执与本次发布不符")
    if target == "prod" and old != build:
        if not (re.fullmatch(r"/var/www/\.sat20-pwa-rollout-" + build + r"-[a-z0-9_]+", receipt["stage"])
                and re.fullmatch(r"[0-9a-f]{64}", receipt["previousTree"])):
            raise ValueError("正式站回执的旧目录信息无效")
    elif "stage" in receipt or "previousTree" in receipt:
        raise ValueError("远端回执包含多余的旧目录信息")
    print(output.decode().strip(), flush=True)
    return receipt


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def verify_site(target, info):
    pin = info["solc"]
    opener = build_opener(NoRedirect())
    checks = {"/": info["indexSha256"],
              "/wasm/sat20wallet.wasm": info["wasmSha256"],
              "/version.json": info["versionSha256"],
              "/release-manifest.json": info["releaseManifestSha256"],
              "/service-worker.js": info["serviceWorkerSha256"],
              pin["path"]: pin["sha256"], pin["virtualPath"]: None}
    mime = {"/": "text/html", "/wasm/sat20wallet.wasm": "application/wasm", pin["path"]: pin["mime"]}
    for path, expected in checks.items():
        url = HOSTS[target] + "/pwa" + path
        req = Request(url, headers={"Cache-Control": "no-cache", "Accept-Encoding": "identity"})
        try:
            with opener.open(req, timeout=20) as response:
                if (response.status != 200 or response.geturl() != url
                        or expected is None or digest(response.read()) != expected
                        or (path in mime and response.headers.get_content_type() != mime[path])):
                    raise ValueError(f"公网校验失败 {url}")
        except HTTPError as error:
            if expected is not None or error.code != 404 or error.geturl() != url:
                raise
        print("OK", url, flush=True)


def deploy_target(target, info, archive=None):
    print(f"发布 {info['buildId']} → {HOSTS[target]}/pwa/", flush=True)
    try:
        receipt = publish(target, info, archive)
    except (Exception, KeyboardInterrupt) as error:
        print("未确认发布回执", str(error) if isinstance(error, (RuntimeError, ValueError))
              else type(error).__name__, file=sys.stderr)
        print("所选站可能已切换，先查线上版本，不要重发或回退", file=sys.stderr)
        return 1
    switched = receipt["status"] == "switched"
    state = "已切换" if switched else "已是相同制品，未切换"
    try:
        verify_site(target, info)
    except (Exception, KeyboardInterrupt) as error:
        print(f"{target} {state}，公网读回未通过，未执行旧目录清理。{error}", file=sys.stderr)
        return 1
    if switched and target == "prod":
        try:
            subprocess.run(command("cleanup", target, receipt), check=True, timeout=30)
        except (OSError, subprocess.SubprocessError, KeyboardInterrupt):
            print(f"正式站已切换并通过公网核验，旧目录清理未确认 {receipt['stage']}", file=sys.stderr)
            return 1
    print(f"{target} {state}，公网核验通过 {info['releaseId']}")
    return 0


def inspect_error(error):
    # CalledProcessError may include the full command.
    return type(error).__name__ if isinstance(error, (subprocess.SubprocessError, KeyboardInterrupt)) else str(error)


def deploy_both(info, archive):
    status = deploy_target("test", info, archive)
    if status:
        print("公测发布未确认或公网核验未通过，正式站未开始。", file=sys.stderr)
        return status

    try:
        # Repeat full artifact and latest-build validation, not just the Build ID.
        if inspect_dist() != info:
            raise ValueError("本地发布制品已变更")
    except (*INSPECT_ERRORS, KeyboardInterrupt) as error:
        print(f"公测已通过公网核验，无法确认本地仍是同一制品，正式站未开始。{inspect_error(error)}",
              file=sys.stderr)
        return 1

    status = deploy_target("prod", info, archive)
    if status:
        print("公测已通过公网核验；正式站的具体状态见前述结果，未自动回退。", file=sys.stderr)
    return status


def main(args):
    if args == ["--help"]:
        print(USAGE)
        return 0
    if args and (len(args) != 1 or args[0] not in HOSTS):
        print(USAGE, file=sys.stderr)
        return 64
    if args:
        return deploy_target(args[0], inspect_dist())

    try:
        info = inspect_dist()
        archive = seal_dist()
    except (*INSPECT_ERRORS, KeyboardInterrupt) as error:
        print(f"本地核包或归档未通过，公测和正式均未开始。{inspect_error(error)}", file=sys.stderr)
        return 1
    with archive:
        return deploy_both(info, archive)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except INSPECT_ERRORS as error:
        print("部署停止", inspect_error(error), file=sys.stderr)
        sys.exit(1)

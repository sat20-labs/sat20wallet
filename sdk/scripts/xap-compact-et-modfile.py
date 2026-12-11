#!/usr/bin/env python3
"""Prepare the exact offline E-T build overlay; never write repository locks."""

import os
from pathlib import Path
import stat
import sys


REQUIRES = (
    ("github.com/sat20-labs/indexer", "v0.3.0-20240926", "v1.2.3-0.20261121161103-16ac7bf018ec"),
    ("github.com/sat20-labs/rgb11", "v1.0.1-0.20261120161554-b2db359450c0", "v1.0.1-0.20261122044538-d71d2bf3142e"),
)

# The root SDK graph must also build the SatoshiNet command in E-T, not just
# import its libraries. These are its selected node-main-only module pins;
# import the exact sums already recorded by the designated node, not versions.
NODE_PINS = """\
github.com/KyleBanks/depth v1.2.1
github.com/PuerkitoBio/purell v1.1.1
github.com/PuerkitoBio/urlesc v0.0.0-20170810143723-de5bf2ad4578
github.com/aead/siphash v1.0.1
github.com/decred/dcrd/lru v1.1.3
github.com/gin-contrib/cors v1.7.2
github.com/go-openapi/jsonpointer v0.19.5
github.com/go-openapi/jsonreference v0.19.6
github.com/go-openapi/spec v0.20.4
github.com/go-openapi/swag v0.19.15
github.com/jessevdk/go-flags v1.6.1
github.com/josharian/intern v1.0.0
github.com/kkdai/bstream v1.0.0
github.com/mailru/easyjson v0.7.7
github.com/stretchr/objx v0.5.2
github.com/swaggo/files v1.0.1
github.com/swaggo/gin-swagger v1.6.0
github.com/swaggo/swag v1.16.3
golang.org/x/term v0.37.0
golang.org/x/tools v0.38.0
"""

RGB_SUMS = (
    ("", "h1:BOVxF2wVrUQsDTZDcu/nII7AeM00dzE1mhRhyOmUX8k="),
    ("/go.mod", "h1:hLB9/8omKXpYQBcOm8QdFgUZa1AGlYXGqqrU+daDKYg="),
)


def read_sums(path):
    rows = {}
    for row in path.read_text().splitlines():
        if not row:
            continue
        module, version, digest = row.split()
        key = module, version
        if not digest.startswith("h1:") or rows.setdefault(key, digest) != digest:
            raise ValueError(f"conflicting checksum in {path.name}: {module} {version}")
    return rows


def main(sdk, output):
    sdk, output = Path(sdk).resolve(strict=True), Path(output)
    parent = output.parent.resolve(strict=True)
    info = parent.stat()
    if (sdk.name != "sdk" or sdk.parent.name != "sat20wallet_dev" or output.name != "compact-et.sdk.mod" or
            not parent.is_relative_to(Path("/tmp").resolve(strict=True)) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700):
        raise ValueError("E-T overlay requires designated SDK and a new owned private /tmp directory")
    node = sdk.parent.parent / "satoshinet_dev"
    if node.resolve(strict=True) != node:
        raise ValueError("designated SatoshiNet node must not resolve to another checkout")
    mod = (sdk / "go.mod").read_text()
    for module, before, after in REQUIRES:
        line = f"\t{module} {before}\n"
        target = f"\t{module} {after}\n"
        if mod.count(line) == 1 and mod.count(target) == 0:
            mod = mod.replace(line, target, 1)
        elif mod.count(line) != 0 or mod.count(target) != 1:
            raise ValueError(f"SDK lock changed; re-audit the E-T pin for {module}")

    sdk_sums = read_sums(sdk / "go.sum")
    node_sums = read_sums(node / "go.sum")
    need = {}
    for line in NODE_PINS.splitlines():
        module, version = line.split()
        for suffix in ("", "/go.mod"):
            key = module, version + suffix
            if key not in node_sums:
                raise ValueError(f"missing designated node checksum: {key[0]} {key[1]}")
            need[key] = node_sums[key]
    module, _, version = REQUIRES[1]
    for suffix, digest in RGB_SUMS:
        need[module, version + suffix] = digest
    for key, digest in need.items():
        if sdk_sums.setdefault(key, digest) != digest:
            raise ValueError(f"SDK and E-T checksum disagree: {key[0]} {key[1]}")

    # Exclusive files under a fresh scenario only. Caller owns exact cleanup.
    os.umask(0o077)
    with (parent / output.name).open("x") as f:
        f.write(mod)
    with (parent / output.with_suffix(".sum").name).open("x") as f:
        for (module, version), digest in sdk_sums.items():
            f.write(f"{module} {version} {digest}\n")


if __name__ == "__main__":
    main(*sys.argv[1:])

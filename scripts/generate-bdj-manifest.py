#!/usr/bin/env python3
"""Generate Ether's release-time BD-J runtime manifest from built bundles."""

import argparse
import hashlib
import json
import tarfile
from pathlib import Path

SUPPORTED = ("linux-amd64", "linux-arm64", "darwin-arm64", "windows-amd64")
REQUIRED = {
    "ether-bdj-sidecar",
    "jre/bin/java",
    "jars/libbluray-j2se-1.3.4.jar",
}
WINDOWS_REQUIRED = {
    "ether-bdj-sidecar.exe",
    "libbluray-2.dll",
    "jre/bin/java.exe",
    "jre/bin/server/jvm.dll",
    "jars/libbluray-j2se-1.3.4.jar",
    "jars/libbluray-awt-j2se-1.3.4.jar",
    "NOTICE",
    "build-inputs.sha256",
}
REQUIRED_PREFIXES = ("fonts/", "licenses/", "source/")
EXECUTABLES = {"ether-bdj-sidecar", "jre/bin/java"}


def artifact(path: Path, base_url: str, platform: str) -> dict:
    windows = platform == "windows-amd64"
    required = WINDOWS_REQUIRED if windows else REQUIRED
    required_prefixes = REQUIRED_PREFIXES if windows else ("lib/", *REQUIRED_PREFIXES)
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(block)
    unpacked = 0
    members = set()
    with tarfile.open(path, "r:gz") as archive:
        for member in archive.getmembers():
            name = member.name.removeprefix("./")
            if name.startswith("/") or ".." in Path(name).parts or member.issym() or member.islnk():
                raise SystemExit(f"unsafe bundle member in {path}: {member.name}")
            if windows and any(c in name for c in (":", "\\")):
                raise SystemExit(f"unsafe Windows bundle member in {path}: {member.name}")
            if member.isfile():
                unpacked += member.size
                members.add(name)
                if windows and name in required and member.size == 0:
                    raise SystemExit(f"{path} contains an empty {name}")
                if not windows and name in EXECUTABLES and member.mode & 0o111 == 0:
                    raise SystemExit(f"{path} contains a non-executable {name}")
    missing = sorted(required - members)
    if missing:
        raise SystemExit(f"{path} is missing: {', '.join(missing)}")
    missing_prefixes = [
        prefix.rstrip("/")
        for prefix in required_prefixes
        if not any(name.startswith(prefix) for name in members)
    ]
    if missing_prefixes:
        raise SystemExit(f"{path} is missing bundle directories: {', '.join(missing_prefixes)}")
    return {
        "url": f"{base_url.rstrip('/')}/{path.name}",
        "sha256": digest.hexdigest(),
        "size": path.stat().st_size,
        "unpackedSize": unpacked,
    }


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--version", required=True, help="runtime version embedded in Ether")
    parser.add_argument("--base-url", required=True, help="release attachment URL prefix")
    parser.add_argument("--dist", type=Path, required=True, help="directory containing ether-bdj-*.tar.gz")
    parser.add_argument(
        "--output",
        type=Path,
        default=Path("internal/disc/bdj/manifest.json"),
    )
    args = parser.parse_args()
    artifacts = {}
    for platform in SUPPORTED:
        path = args.dist / f"ether-bdj-{platform}.tar.gz"
        if path.is_file():
            artifacts[platform] = artifact(path, args.base_url, platform)
    if not artifacts:
        raise SystemExit("no supported BD-J bundles found")
    manifest = {"version": args.version, "artifacts": artifacts}
    args.output.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
    print(f"wrote {args.output} with {len(artifacts)} artifact(s)")


if __name__ == "__main__":
    main()

"""Run Kilo's static package tests against an official T3 Code release."""

import argparse
from functools import partial
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import zipfile


RELEASES = "https://api.github.com/repos/pingdotgg/t3code/releases"
DOWNLOADS = "https://github.com/pingdotgg/t3code/releases/download"
TAG = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+(?P<nightly>-nightly(?:[.-][0-9A-Za-z]+)*)?")
ASSETS = {"darwin": "arm64.zip", "linux": "amd64.deb"}
TESTS = (
    "TestT3CodeKiloInstalledPackageContract",
    "TestT3CodePackagedSharedAgents",
    "TestT3CodePackagedLiteLLM",
    "TestT3CodeOfficialPrivateRuntimeMetadata",
)
MAX_PACKAGE = 512 * 1024 * 1024


def matches_channel(tag, channel):
    match = TAG.fullmatch(tag)
    return bool(match) and bool(match["nightly"]) == (channel == "nightly")


def download(url, limit, destination=None):
    cmd = ["curl", "-q", "--fail", "--silent", "--show-error", "--location",
           "--proto", "=https", "--max-time", "300", "--max-filesize", str(limit)]
    if destination:
        subprocess.run([*cmd, "--output", destination, url], check=True)
    else:
        return json.loads(subprocess.check_output([*cmd, url]))


def fetch_release(channel, tag):
    if tag:
        if not matches_channel(tag, channel):
            raise ValueError("Invalid tag for the requested T3 channel")
        return download(f"{RELEASES}/tags/{tag}", 2 << 20)
    if channel == "stable":
        return download(f"{RELEASES}/latest", 2 << 20)
    # Match the managed installer's bounded scan. Never fall back to stable.
    for page in range(1, 4):
        releases = download(f"{RELEASES}?per_page=100&page={page}", 32 << 20)
        for release in releases:
            if (release.get("draft") is False and release.get("prerelease") is True
                    and matches_channel(release["tag_name"], channel)):
                return release
        if len(releases) < 100:
            break
    raise ValueError("No published T3 nightly found")


def select_asset(release, channel, tag, platform):
    actual = release["tag_name"]
    if (release.get("draft") is not False or not release.get("published_at")
            or release.get("prerelease") is not (channel == "nightly")
            or not matches_channel(actual, channel) or (tag and actual != tag)):
        raise ValueError("Unexpected T3 tag or channel")
    name = f"T3-Code-{actual[1:]}-{ASSETS[platform]}"
    assets = [a for a in release["assets"] if a["name"] == name]
    if len(assets) != 1:
        raise ValueError(f"Expected one official {name} asset, found {len(assets)}")
    asset = assets[0]
    if (asset.get("state") != "uploaded"
            or asset.get("browser_download_url") != f"{DOWNLOADS}/{actual}/{name}"
            or type(asset.get("size")) is not int or not 0 < asset["size"] <= MAX_PACKAGE
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", asset.get("digest") or "")):
        raise ValueError(f"Invalid official metadata for {name}")
    return asset


def verify_archive(path, asset):
    if path.stat().st_size != asset["size"]:
        raise ValueError("T3 download size mismatch")
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    if "sha256:" + digest.hexdigest() != asset["digest"]:
        raise ValueError("T3 download SHA-256 mismatch")


def package_files(path, platform):
    if platform == "darwin":
        with zipfile.ZipFile(path) as archive:
            for item in archive.infolist():
                regular = stat.S_IFMT(item.external_attr >> 16) in (0, stat.S_IFREG)
                yield item.filename, item.file_size, regular, partial(archive.open, item)
        return
    # Stream only the DEB payload. Never install it or run maintainer scripts.
    cmd = (["bsdtar", "-xOf", path, "data.tar.xz"] if sys.platform == "darwin"
           else ["dpkg-deb", "--fsys-tarfile", path])
    with subprocess.Popen(cmd, stdout=subprocess.PIPE) as proc:
        with tarfile.open(fileobj=proc.stdout, mode="r|*") as archive:
            for item in archive:
                if not item.isdir():
                    yield item.name.removeprefix("./"), item.size, item.isfile(), partial(archive.extractfile, item)
        with open(os.devnull, "wb") as sink:
            shutil.copyfileobj(proc.stdout, sink)
        if proc.wait():
            raise ValueError("Cannot read T3 DEB payload")


def extract_resources(path, platform, root):
    # Only materialize app.asar and its public web assets. Do not copy
    # executables, symlinks, archive permissions or arbitrary member paths.
    mac = platform == "darwin"
    prefix = r"[^/]+\.app/Contents/Resources" if mac else r"opt/[^/]+/resources"
    pattern = re.compile(prefix + r"/app\.asar(?:\.unpacked/apps/server/dist/client/.+)?")
    packages = []
    count = 0
    remaining = 2 * MAX_PACKAGE
    for name, size, regular, opener in package_files(path, platform):
        if not pattern.fullmatch(name) or name.endswith("/"):
            continue
        count += 1
        if (not regular or "\\" in name or ":" in name or not 0 <= size <= remaining or count > 32768
                or any(part in ("", ".", "..") for part in name.split("/"))):
            raise ValueError(f"Unsafe T3 resource: {name!r}")
        remaining -= size
        target = root / name
        target.parent.mkdir(parents=True, exist_ok=True)
        with opener() as src, target.open("xb") as dst:
            shutil.copyfileobj(src, dst)
        if name.endswith("/app.asar") and "/app.asar.unpacked/" not in name:
            packages.append(target.parents[2] if mac else target.parents[1] / "t3code")
    if len(packages) != 1:
        raise ValueError(f"Expected one T3 desktop archive, found {len(packages)}")
    return packages[0]


def check_contract(package, metadata, channel, version, root):
    env = {"PATH": os.environ["PATH"], "HOME": str(root), "TMPDIR": str(root),
           "KILO_TEST_T3_PACKAGE": str(package), "KILO_TEST_T3_RUNTIME_APP": str(package),
           "KILO_TEST_T3_METADATA": str(metadata), "KILO_TEST_T3_CHANNEL": channel,
           "KILO_TEST_T3_VERSION": version}
    repo = Path(__file__).resolve().parents[1]
    caches = subprocess.check_output(["go", "env", "-json", "GOCACHE", "GOMODCACHE"], cwd=repo)
    env.update(json.loads(caches))
    pattern = "^(" + "|".join(TESTS) + ")$"
    result = subprocess.run(["go", "test", "-json", "-count=1", "-run", pattern, "."],
                            cwd=repo, env=env, stdout=subprocess.PIPE, text=True)
    passed, skipped = set(), set()
    for line in result.stdout.splitlines():
        event = json.loads(line)
        if "Output" in event:
            print(event["Output"], end="")
        if event["Action"] == "pass" and "Test" in event:
            passed.add(event["Test"])
        if event["Action"] == "skip" and "Test" in event:
            skipped.add(event["Test"])
    result.check_returncode()
    missing = (set(TESTS) - passed) | skipped
    if missing:
        raise RuntimeError(f"Required T3 tests did not pass: {sorted(missing)}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--channel", choices=("stable", "nightly"), required=True)
    parser.add_argument("--tag", default="")
    parser.add_argument("--work-dir", type=Path)
    parser.add_argument("--metadata", type=Path, help="Local copy of the GitHub release JSON")
    parser.add_argument("--archive", type=Path, help="Local copy of the corresponding ZIP or DEB")
    args = parser.parse_args()
    if bool(args.metadata) != bool(args.archive):
        parser.error("--metadata and --archive must be supplied together")
    if sys.platform not in ASSETS:
        parser.error("Use a macOS or Linux runner")
    release = (json.loads(args.metadata.read_bytes()) if args.metadata
               else fetch_release(args.channel, args.tag))
    asset = select_asset(release, args.channel, args.tag, sys.platform)
    print(f"Inspecting {asset['name']} {asset['digest']}", flush=True)
    with tempfile.TemporaryDirectory(dir=args.work_dir) as work:
        root = Path(work).resolve()
        metadata = root / "release.json"
        metadata.write_text(json.dumps(release), encoding="utf-8")
        archive = args.archive or root / asset["name"]
        if not args.archive:
            download(asset["browser_download_url"], asset["size"], archive)
        verify_archive(archive, asset)
        package = extract_resources(archive, sys.platform, root)
        check_contract(package, metadata, args.channel, release["tag_name"][1:], root)


if __name__ == "__main__":
    main()

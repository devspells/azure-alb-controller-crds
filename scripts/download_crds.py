#!/usr/bin/env python3
"""Download the ALB Controller CRDs from the alb-controller-crds image on MCR.

Every alb.networking.azure.io CRD of an image version is written to a folder
named after that version at the root of this repository.

Usage:
    scripts/download_crds.py [--force] [VERSION ...]

    VERSION   One or more image tags (e.g. 1.11.7). Default: every tag on MCR.
    --force   Re-download versions whose folder already exists.

Needs only Python 3.9+ and its standard library. Honours HTTPS_PROXY and
SSL_CERT_FILE.
"""

from __future__ import annotations

import argparse
import fnmatch
import hashlib
import http.client
import json
import os
import posixpath
import re
import shutil
import sys
import tarfile
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
import zlib
from pathlib import Path

REGISTRY = "https://mcr.microsoft.com"
REPOSITORY = "application-lb/images/alb-controller-crds"
CRD_PATTERN = "alb.networking.azure.io_*.yaml"
PLATFORM = ("linux", "amd64")

VERSION_RE = re.compile(r"[0-9]+\.[0-9]+\.[0-9]+")
DIGEST_RE = re.compile(r"sha256:[0-9a-f]{64}")
CRD_GROUP = "alb.networking.azure.io"
MAX_CRD_SIZE = 10 * 1024 * 1024
MAX_JSON_SIZE = 4 * 1024 * 1024
CHUNK = 1024 * 1024
RETRIES = 4
NETWORK_ERRORS = (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException)

INDEX_TYPES = (
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
)
MANIFEST_TYPES = (
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
)
LAYER_TYPES = (
    "application/vnd.oci.image.layer.v1.tar",
    "application/vnd.oci.image.layer.v1.tar+gzip",
    "application/vnd.docker.image.rootfs.diff.tar.gzip",
)

ROOT_DIR = Path(__file__).resolve().parent.parent


class DownloadError(Exception):
    pass


class HttpsOnlyRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if urllib.parse.urlsplit(newurl).scheme != "https":
            raise DownloadError(f"refusing non-HTTPS redirect to {newurl}")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


OPENER = urllib.request.build_opener(HttpsOnlyRedirects())


def request(url: str, accept: str | None = None):
    headers = {"User-Agent": "alb-crd-downloader"}
    if accept:
        headers["Accept"] = accept
    last_error: Exception | None = None
    for attempt in range(RETRIES + 1):
        try:
            return OPENER.open(urllib.request.Request(url, headers=headers), timeout=60)
        except urllib.error.HTTPError as err:
            err.close()
            if err.code < 500 and err.code != 429:
                raise DownloadError(f"GET {url}: HTTP {err.code}") from err
            last_error = err
        except NETWORK_ERRORS as err:
            last_error = err
        if attempt < RETRIES:
            time.sleep(2 ** attempt)
    raise DownloadError(f"GET {url}: {last_error}")


def get_json(url: str, accept: str | None = None,
             digest: str | None = None) -> tuple[dict, str | None]:
    try:
        with request(url, accept) as resp:
            body = resp.read(MAX_JSON_SIZE + 1)
            link = resp.headers.get("Link")
    except (NETWORK_ERRORS + (OSError,)) as err:
        raise DownloadError(f"GET {url}: {err}") from err
    if len(body) > MAX_JSON_SIZE:
        raise DownloadError(f"GET {url}: response too large")
    if digest and hashlib.sha256(body).hexdigest() != digest.split(":", 1)[1]:
        raise DownloadError(f"GET {url}: content does not match digest {digest}")
    try:
        data = json.loads(body)
    except ValueError as err:
        raise DownloadError(f"GET {url}: invalid JSON") from err
    if not isinstance(data, dict):
        raise DownloadError(f"GET {url}: unexpected JSON")
    return data, link


def list_tags() -> list[str]:
    tags: list[str] = []
    url: str | None = f"{REGISTRY}/v2/{REPOSITORY}/tags/list"
    seen: set[str] = set()
    registry = urllib.parse.urlsplit(REGISTRY)
    while url:
        seen.add(url)
        data, link = get_json(url)
        page = data.get("tags") or []
        if not isinstance(page, list):
            raise DownloadError("registry returned an invalid tag list")
        tags.extend(t for t in page if isinstance(t, str))
        match = re.search(r"<([^>]+)>\s*;\s*rel=\"?next\"?", link or "")
        url = urllib.parse.urljoin(REGISTRY, match.group(1)) if match else None
        if url:
            parts = urllib.parse.urlsplit(url)
            if (parts.scheme, parts.netloc) != (registry.scheme, registry.netloc):
                raise DownloadError(f"refusing tag page on another host: {url}")
            if url in seen:
                raise DownloadError("tag pagination loops")
    if not tags:
        raise DownloadError("registry returned no tags")
    return tags


def check_digest(digest: object) -> str:
    if not isinstance(digest, str) or not DIGEST_RE.fullmatch(digest):
        raise DownloadError(f"invalid digest {digest!r}")
    return digest


def resolve_layers(version: str) -> list[tuple[str, str]]:
    base = f"{REGISTRY}/v2/{REPOSITORY}/manifests"
    doc, _ = get_json(f"{base}/{version}", ", ".join(INDEX_TYPES + MANIFEST_TYPES))
    if doc.get("mediaType") in INDEX_TYPES or "manifests" in doc:
        entries = doc.get("manifests") or []
        if not isinstance(entries, list):
            raise DownloadError("invalid image index")
        matches = [
            m for m in entries
            if isinstance(m, dict) and isinstance(m.get("platform"), dict)
            and m["platform"].get("os") == PLATFORM[0]
            and m["platform"].get("architecture") == PLATFORM[1]
        ]
        if not matches:
            raise DownloadError(f"no {'/'.join(PLATFORM)} image")
        digest = check_digest(matches[0].get("digest"))
        doc, _ = get_json(f"{base}/{digest}", ", ".join(MANIFEST_TYPES), digest=digest)
    entries = doc.get("layers") or []
    if not isinstance(entries, list):
        raise DownloadError("invalid image manifest")
    layers = []
    for layer in entries:
        if not isinstance(layer, dict):
            raise DownloadError("invalid layer entry")
        media = layer.get("mediaType")
        if media not in LAYER_TYPES:
            raise DownloadError(f"unsupported layer type {media!r}")
        layers.append((check_digest(layer.get("digest")), media))
    if not layers:
        raise DownloadError("image has no layers")
    return layers


def download_blob(digest: str, dest: Path) -> None:
    url = f"{REGISTRY}/v2/{REPOSITORY}/blobs/{digest}"
    expected = digest.split(":", 1)[1]
    for attempt in range(RETRIES + 1):
        sha = hashlib.sha256()
        try:
            with request(url) as resp, open(dest, "wb") as out:
                while chunk := resp.read(CHUNK):
                    sha.update(chunk)
                    out.write(chunk)
        except (NETWORK_ERRORS + (OSError,)) as err:
            if attempt == RETRIES:
                raise DownloadError(f"download of {digest} failed: {err}") from err
            time.sleep(2 ** attempt)
            continue
        if sha.hexdigest() == expected:
            return
        if attempt == RETRIES:
            raise DownloadError(f"blob {digest} does not match its digest")
        time.sleep(2 ** attempt)


def _remove(files: dict[str, bytes], path: str, children_only: bool = False) -> None:
    prefix = f"{path}/" if path else ""
    for key in [k for k in files if k.startswith(prefix) or (not children_only and k == path)]:
        del files[key]


def apply_layer(blob: Path, files: dict[str, bytes]) -> None:
    """Apply one layer to `files` (image path -> content of matching CRDs).

    Whiteouts only hide content of lower layers, so they are applied before
    the layer's own entries.
    """
    try:
        with tarfile.open(blob, mode="r:*") as tar:
            members = []
            for member in tar.getmembers():
                path = posixpath.normpath(member.name.lstrip("/"))
                if path == ".." or path.startswith("../"):
                    continue
                parent, name = posixpath.split(path)
                if name == ".wh..wh..opq":
                    _remove(files, parent, children_only=True)
                elif name.startswith(".wh."):
                    _remove(files, posixpath.join(parent, name[len(".wh."):]))
                else:
                    members.append((path, name, member))

            for path, name, member in members:
                if not member.isdir():
                    # A non-directory entry replaces anything at or below its path.
                    _remove(files, path)
                if not fnmatch.fnmatchcase(name, CRD_PATTERN):
                    continue
                if not member.isreg():
                    raise DownloadError(f"{path} is not a regular file in the image")
                if member.size > MAX_CRD_SIZE:
                    raise DownloadError(f"{path} is too large ({member.size} bytes)")
                handle = tar.extractfile(member)
                if handle is None:
                    raise DownloadError(f"cannot read {path}")
                files[path] = handle.read()
    except (tarfile.TarError, EOFError, zlib.error) as err:
        raise DownloadError(f"cannot read layer: {err}") from err


def validate_crd(name: str, content: bytes) -> None:
    try:
        text = content.decode("utf-8")
    except UnicodeDecodeError as err:
        raise DownloadError(f"{name} is not UTF-8") from err
    # Exactly one YAML document: an optional leading "---" and no other separator.
    body = re.sub(r"\A---[ \t]*\r?\n", "", text)
    if re.search(r"^(---|\.\.\.)", body, re.MULTILINE):
        raise DownloadError(f"{name} contains more than one YAML document")
    checks = {
        "apiVersion": r"^apiVersion:\s*apiextensions\.k8s\.io/v1\s*$",
        "kind": r"^kind:\s*CustomResourceDefinition\s*$",
        "spec.group": r"^  group:\s*" + re.escape(CRD_GROUP) + r"\s*$",
    }
    for field, pattern in checks.items():
        if not re.search(pattern, body, re.MULTILINE):
            raise DownloadError(f"{name} is not an {CRD_GROUP} CRD ({field} check failed)")


def download_version(version: str, force: bool, work: Path) -> str:
    target = ROOT_DIR / version
    if target.exists() and not force:
        return "folder exists, skipped (use --force to re-download)"

    files: dict[str, bytes] = {}
    blob = work / "layer"
    for digest, _media in resolve_layers(version):
        download_blob(digest, blob)
        apply_layer(blob, files)
        blob.unlink()

    crds: dict[str, bytes] = {}
    for path, content in sorted(files.items()):
        name = posixpath.basename(path)
        if name in crds and crds[name] != content:
            raise DownloadError(f"conflicting copies of {name} in image")
        validate_crd(name, content)
        crds[name] = content
    if not crds:
        raise DownloadError("no CRDs found in image")

    staging = Path(tempfile.mkdtemp(prefix=f".{version}-", dir=ROOT_DIR))
    try:
        for name, content in crds.items():
            out = staging / name
            out.write_bytes(content)
            out.chmod(0o644)
        staging.chmod(0o755)
    except BaseException:
        shutil.rmtree(staging, ignore_errors=True)
        raise

    backup = None
    if target.exists():
        backup = Path(tempfile.mkdtemp(prefix=f".{version}-old-", dir=ROOT_DIR))
        backup.rmdir()
        target.rename(backup)
    try:
        staging.rename(target)
    except BaseException:
        if backup is not None:
            backup.rename(target)
        shutil.rmtree(staging, ignore_errors=True)
        raise
    if backup is not None:
        shutil.rmtree(backup)
    return f"{len(crds)} CRDs written to {version}/"


def version_key(version: str) -> tuple[int, ...]:
    return tuple(int(part) for part in version.split("."))


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--force", action="store_true",
                        help="re-download versions whose folder already exists")
    parser.add_argument("versions", nargs="*", metavar="VERSION",
                        help="image tags to download (default: all)")
    args = parser.parse_args()

    try:
        versions = args.versions or list_tags()
    except DownloadError as err:
        print(f"error: {err}", file=sys.stderr)
        return 1

    invalid = [v for v in versions if not VERSION_RE.fullmatch(v)]
    for version in invalid:
        print(f"{version}: not a version (expected N.N.N), skipped", file=sys.stderr)
    valid = sorted({v for v in versions if VERSION_RE.fullmatch(v)}, key=version_key)

    failed = list(invalid) if args.versions else []
    with tempfile.TemporaryDirectory() as work:
        for version in valid:
            try:
                print(f"{version}: {download_version(version, args.force, Path(work))}")
            except Exception as err:  # keep going with the remaining versions
                print(f"{version}: error: {err}", file=sys.stderr)
                failed.append(version)
            sys.stdout.flush()

    if failed:
        print(f"Failed versions: {' '.join(failed)}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

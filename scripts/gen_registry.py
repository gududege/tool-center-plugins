#!/usr/bin/env python3
"""Collect plugins/*/manifest.json into the repository-level registry.json.

Default mode only reads: it validates every manifest, skips broken plugins with a
warning, and writes registry.json. It never fails on a bad manifest, so one
mistake cannot take the whole registry down.

--sync refreshes the sha256 values of files that live inside this repository and
then generates the registry, so authors never hash by hand.

Usage:
    python3 scripts/gen_registry.py          # validate + write registry.json
    python3 scripts/gen_registry.py --sync   # refresh local sha256 first

Layout assumed (see README.md):

    plugins/<id>/manifest.json
    plugins/<id>/<platform>/plugin.json        # one directory per platform
    plugins/<id>/plugin.json                   # or flat, when one set of files
                                               # covers every listed platform
"""

from __future__ import annotations

import datetime as dt
import hashlib
import json
import os
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
PLUGINS_DIR = ROOT / "plugins"
REGISTRY_PATH = ROOT / "registry.json"

REGISTRY_SCHEMA_VERSION = 1
MANIFEST_SCHEMA_VERSION = "1.0"
PLATFORM_RE = re.compile(r"^(any|[a-z0-9]+/[a-z0-9]+)$")
SHA256_RE = re.compile(r"^[0-9a-fA-F]{64}$")
IN_GITHUB_ACTIONS = os.environ.get("GITHUB_ACTIONS") == "true"


def warn(message: str, path: Path | None = None) -> None:
    """Emit a warning, as a GitHub Actions annotation when running in CI."""
    location = ""
    if path is not None:
        try:
            location = f" file={path.relative_to(ROOT).as_posix()}"
        except ValueError:
            location = f" file={path.as_posix()}"
    if IN_GITHUB_ACTIONS:
        print(f"::warning{location}::{message}")
    else:
        print(f"warning: {message}", file=sys.stderr)


def sha256_of(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def write_json(path: Path, data: object) -> None:
    text = json.dumps(data, indent=2, ensure_ascii=False) + "\n"
    path.write_text(text, encoding="utf-8", newline="\n")


def is_relative_url(url: str) -> bool:
    """True for plain relative paths; false for http(s), absolute and file: urls."""
    if url.startswith(("http://", "https://", "file:")):
        return False
    return not os.path.isabs(url)


def resolve_local(manifest_path: Path, url: str) -> Path | None:
    """Resolve a relative url against the manifest directory.

    Returns None when the result escapes the repository, which would make the
    manifest depend on files that are not published with it.
    """
    candidate = (manifest_path.parent / url).resolve()
    try:
        candidate.relative_to(ROOT)
    except ValueError:
        return None
    return candidate


def sync_manifest(manifest_path: Path, manifest: dict) -> None:
    """Refresh sha256 for every file that lives inside this repository."""
    changed = False
    for artifact in manifest.get("artifacts") or []:
        for entry in (artifact.get("files") or {}).values():
            url = entry.get("url")
            if not isinstance(url, str) or not is_relative_url(url):
                continue
            local = resolve_local(manifest_path, url)
            if local is None or not local.is_file():
                continue
            digest = sha256_of(local)
            if entry.get("sha256") != digest:
                entry["sha256"] = digest
                changed = True
    if changed:
        write_json(manifest_path, manifest)
        print(f"synced checksums: {manifest_path.relative_to(ROOT).as_posix()}")


def collect_platforms(artifacts: list, manifest_path: Path) -> list[str] | None:
    platforms: list[str] = []
    for index, artifact in enumerate(artifacts):
        declared = artifact.get("platforms")
        if not isinstance(declared, list) or not declared:
            warn(f"artifacts[{index}].platforms must be a non-empty array", manifest_path)
            return None
        for platform in declared:
            if not isinstance(platform, str) or not PLATFORM_RE.match(platform):
                warn(f"artifacts[{index}] has invalid platform {platform!r}; expected any or GOOS/GOARCH", manifest_path)
                return None
            if platform not in platforms:
                platforms.append(platform)
    return platforms


def check_files(artifact: dict, index: int, manifest_path: Path, sync: bool) -> bool:
    """Validate one artifact's file map; returns False when the plugin must be skipped."""
    files = artifact.get("files")
    if not isinstance(files, dict) or not files:
        warn(f"artifacts[{index}].files must be a non-empty object", manifest_path)
        return False
    for install_path, entry in files.items():
        if not isinstance(install_path, str) or not install_path or install_path.startswith(("/", "\\")):
            warn(f"artifacts[{index}] has an invalid install path {install_path!r}", manifest_path)
            return False
        if not isinstance(entry, dict):
            warn(f"artifacts[{index}].files[{install_path!r}] must be an object", manifest_path)
            return False
        url = entry.get("url")
        if not isinstance(url, str) or not url:
            warn(f"artifacts[{index}].files[{install_path!r}] is missing url", manifest_path)
            return False
        digest = entry.get("sha256")
        if not isinstance(digest, str) or not SHA256_RE.match(digest):
            warn(f"artifacts[{index}].files[{install_path!r}] is missing a sha256 checksum", manifest_path)
            return False
        if not is_relative_url(url):
            continue  # http(s) / absolute: trust the declared checksum
        local = resolve_local(manifest_path, url)
        if local is None:
            warn(f"{url!r} resolves outside the repository", manifest_path)
            return False
        if not local.is_file():
            warn(f"{url!r} does not exist", manifest_path)
            return False
        if not sync and sha256_of(local) != digest.lower():
            warn(f"{url!r} does not match its sha256; run scripts/gen_registry.py --sync", manifest_path)
            return False
    return True


def read_plugin_json(manifest_path: Path, files: dict) -> dict | None:
    """Read the plugin.json of an artifact to reuse its display metadata."""
    entry = files.get("plugin.json")
    if not isinstance(entry, dict):
        return None
    url = entry.get("url")
    if not isinstance(url, str) or not is_relative_url(url):
        warn("plugin.json must be a local file: the registry needs its display metadata", manifest_path)
        return None
    local = resolve_local(manifest_path, url)
    if local is None or not local.is_file():
        warn(f"plugin.json {url!r} is missing", manifest_path)
        return None
    try:
        data = json.loads(local.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        warn(f"cannot read plugin.json: {exc}", manifest_path)
        return None
    return data if isinstance(data, dict) else None


def build_entry(manifest_path: Path, manifest: dict, sync: bool) -> dict | None:
    """Validate one manifest and turn it into a registry entry, or None when skipped."""
    if manifest.get("schemaVersion") != MANIFEST_SCHEMA_VERSION:
        warn(f"manifest schemaVersion must be {MANIFEST_SCHEMA_VERSION!r}", manifest_path)
        return None

    plugin_id = manifest.get("id")
    if not isinstance(plugin_id, str) or not plugin_id:
        warn("manifest id is missing", manifest_path)
        return None
    if plugin_id != manifest_path.parent.name:
        warn(f"manifest id {plugin_id!r} does not match its directory {manifest_path.parent.name!r}", manifest_path)
        return None

    version = manifest.get("version")
    if not isinstance(version, str) or not version:
        warn("manifest version is missing", manifest_path)
        return None

    artifacts = manifest.get("artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        warn("manifest artifacts must be a non-empty array", manifest_path)
        return None

    platforms = collect_platforms(artifacts, manifest_path)
    if platforms is None:
        return None

    for index, artifact in enumerate(artifacts):
        if not check_files(artifact, index, manifest_path, sync):
            return None

    plugin_json = read_plugin_json(manifest_path, artifacts[0]["files"])
    if plugin_json is None:
        return None
    if plugin_json.get("id") != plugin_id:
        warn(f"plugin.json declares id {plugin_json.get('id')!r}, manifest declares {plugin_id!r}", manifest_path)
        return None

    name = plugin_json.get("name")
    if not isinstance(name, str) or not name:
        warn("plugin.json name is missing", manifest_path)
        return None

    plugin_version = plugin_json.get("version")
    if isinstance(plugin_version, str) and plugin_version and plugin_version != version:
        warn(f"plugin.json version {plugin_version!r} differs from manifest version {version!r}", manifest_path)

    entry = {
        "id": plugin_id,
        "name": name,
        "version": version,
    }
    description = plugin_json.get("description")
    if isinstance(description, str) and description:
        entry["description"] = description
    group = (plugin_json.get("navigation") or {}).get("group")
    if isinstance(group, list) and group:
        entry["group"] = group
    entry["platforms"] = platforms
    entry["manifest"] = manifest_path.relative_to(ROOT).as_posix()
    return entry


def stable_generated_at(entries: list[dict]) -> str:
    """Reuse the previous timestamp while the plugin list is unchanged, so CI stays quiet."""
    if not REGISTRY_PATH.is_file():
        return now()
    try:
        previous = json.loads(REGISTRY_PATH.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return now()
    if not isinstance(previous, dict):
        return now()
    if previous.get("schemaVersion") != REGISTRY_SCHEMA_VERSION:
        return now()
    if previous.get("plugins") != entries:
        return now()
    generated_at = previous.get("generatedAt")
    return generated_at if isinstance(generated_at, str) else now()


def now() -> str:
    return dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def main(argv: list[str]) -> int:
    sync = "--sync" in argv[1:]

    manifests = sorted(PLUGINS_DIR.glob("*/manifest.json"))
    if not manifests:
        warn(f"no manifests found under {PLUGINS_DIR.relative_to(ROOT).as_posix()}")

    entries: list[dict] = []
    skipped = 0
    for manifest_path in manifests:
        try:
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            warn(f"cannot read manifest: {exc}", manifest_path)
            skipped += 1
            continue
        if not isinstance(manifest, dict):
            warn("manifest must be a JSON object", manifest_path)
            skipped += 1
            continue
        if sync:
            sync_manifest(manifest_path, manifest)
        entry = build_entry(manifest_path, manifest, sync)
        if entry is None:
            skipped += 1
            continue
        entries.append(entry)

    entries.sort(key=lambda item: item["id"])
    registry = {
        "schemaVersion": REGISTRY_SCHEMA_VERSION,
        "generatedAt": stable_generated_at(entries),
        "plugins": entries,
    }
    write_json(REGISTRY_PATH, registry)
    print(f"registry.json: {len(entries)} plugin(s), {skipped} skipped")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

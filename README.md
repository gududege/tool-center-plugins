# tool-center plugins

Remote plugin repository for [tool-center](https://github.com/gududege/tool-center).

Tool-center and its plugins are released independently: the application ships no
plugins, and clients install them from this repository. Every plugin has its own
version, so updating one plugin never requires a new application build.

## Layout

```
registry.json                  generated index of every installable plugin
scripts/gen_registry.py        index generator (Python 3, standard library only)
plugins/<id>/manifest.json     distribution metadata for one plugin
plugins/<id>/<platform>/...    one directory per platform, when files differ
plugins/<id>/...               or flat, when one file set covers every platform
```

Examples:

```
plugins/tcping/                        # target name differs per platform
├── manifest.json
├── windows-amd64/{plugin.json,tcping.exe,README.md}
├── linux-amd64/{plugin.json,tcping,README.md}
└── darwin-arm64/{plugin.json,tcping,README.md}

plugins/cli-print-python/              # one script for every platform
├── manifest.json
├── plugin.json
└── cli-print.py
```

A plugin directory is named after the plugin id, which must match
`^[a-zA-Z0-9._-]+$` and the `id` in `plugin.json`.

## plugin.json

`plugin.json` is owned by tool-center: it declares the UI form, the runner and the
CLI argument mapping. Its structure is frozen by the schema that is compiled into
the application binary, so this repository never adds fields to it:

- Schema: <https://github.com/gududege/tool-center/blob/main/plugin.schema.json>
- Authoring guide: <https://github.com/gududege/tool-center/blob/main/docs/usage.md>

`schemaVersion` must be `"2.0"`; unknown keys are rejected at load time.

## manifest.json

One `manifest.json` per plugin. It is the distribution contract: which files to
download, where they land, and what version they belong to.

```json
{
  "schemaVersion": "1.0",
  "id": "tcping",
  "version": "2.8.0",
  "artifacts": [
    {
      "platforms": ["windows/amd64"],
      "files": {
        "plugin.json": { "url": "windows-amd64/plugin.json", "sha256": "…" },
        "tcping.exe": { "url": "windows-amd64/tcping.exe", "sha256": "…" },
        "README.md": { "url": "windows-amd64/README.md", "sha256": "…" }
      }
    }
  ]
}
```

| Field | Required | Meaning |
| --- | --- | --- |
| `schemaVersion` | yes | Manifest format version, currently `"1.0"`. |
| `id` | yes | Plugin id; must equal the directory name and `plugin.json`'s `id`. |
| `version` | yes | Current released version (SemVer recommended). This is the number update checks compare against. |
| `artifacts` | yes | Non-empty array; one entry per file set. |
| `artifacts[].platforms` | yes | Platforms this file set covers: `GOOS/GOARCH` (for example `windows/amd64`) or `any`. |
| `artifacts[].files` | yes | Map of **install path → `{ url, sha256 }`**. |

`files` keys are the paths created **inside the plugin's install directory**
(`<plugin directory>/<id>/`), so `"plugin.json"` installs
`<plugin directory>/<id>/plugin.json` and `"bin/helper.exe"` installs into a
subdirectory.

`url` may be:

- **relative** — resolved against the directory containing `manifest.json`; this is
  what keeps the repository portable across forks, mirrors and raw/CDN hosting;
- **absolute** (`/…`, `C:\…`) — allowed, but only meaningful on a machine that has
  that path;
- **`http(s)://…`** — for artifacts hosted elsewhere, typically GitHub Release
  assets. Prefer Releases for large binaries that should not grow the git history.

## registry.json

`registry.json` is generated — do not edit it in this repository. It is a flat,
one-request index so clients can list and filter plugins without fetching every
manifest:

```json
{
  "schemaVersion": 1,
  "generatedAt": "2026-11-29T12:00:00Z",
  "plugins": [
    {
      "id": "tcping",
      "name": "TCPING",
      "description": "A cross-platform TCP ping utility …",
      "group": ["Network", "TCPING"],
      "version": "2.8.0",
      "platforms": ["windows/amd64", "linux/amd64", "darwin/arm64"],
      "manifest": "plugins/tcping/manifest.json"
    }
  ]
}
```

- Only canonical English metadata is duplicated here; the localized `*_cn` fields
  stay in `plugin.json` and are read by the client after install.
- `platforms` is the union over all artifacts: a client whose platform is absent
  filters the plugin out of the list.
- `manifest` is relative to `registry.json`. All relative paths in a manifest are
  relative to that manifest, so the whole tree can be served from
  `raw.githubusercontent.com`, jsDelivr, a local clone, or a private mirror
  without rewriting anything.
- Treated as generated here, but the format is plain JSON: local mirrors and
  private forks may edit their copy by hand.

## Platform identifiers

`platforms` entries are `runtime.GOOS/runtime.GOARCH` strings. `any` matches every
platform and is intended for scripts that run anywhere. Keep platform directory
names in the `GOOS-GOARCH` form (`windows-amd64`, `linux-amd64`, `darwin-arm64`);
they are only path segments, the manifest decides what a platform means.

If the same `plugin.json` and artifacts work on several platforms, use one flat
file set and list every platform:

```json
{ "platforms": ["linux/amd64", "darwin/arm64"], "files": { … } }
```

A plugin that only supports some platforms simply lists those platforms; the
registry then carries the intersection and clients on other platforms never see it.

## Checksums

Every file entry must have a `sha256`. It protects against truncated downloads,
cache races and tampered mirrors.

- Files stored in this repository: run `scripts/gen_registry.py --sync` and the
  checksums are filled in for you.
- `http(s)` and absolute urls: the author supplies the checksum; the generator
  cannot verify it.
- The generator verifies local files against their checksum and **skips the whole
  plugin** (with a warning) when one is missing, mismatched or not found. A broken
  plugin disappears from the registry until it is fixed; other plugins are
  unaffected.

This is why `.gitattributes` sets `* -text`: line-ending conversion would change
the bytes a client downloads and invalidate every checksum.

## Publishing a plugin

1. Create `plugins/<id>/` with `plugin.json`, the artifact and `manifest.json`.
   Use one subdirectory per platform when the files differ (at minimum when
   `execution.target` differs, as it does for Windows `.exe` names).
2. Fill in `version` in both `plugin.json` and `manifest.json`, and the `files`
   map with checksum placeholders.
3. Run:

   ```bash
   python3 scripts/gen_registry.py --sync   # fill sha256, then rebuild registry.json
   ```

4. Commit and push. CI regenerates `registry.json` (see below).

## Updating a plugin

Only the current version is published — there are no version directories and no
per-version tags. To update: replace the files, bump `version` in `manifest.json`
and `plugin.json`, run `--sync`, push. Clients compare the installed version
(recorded at install time) with `registry.json` and offer the update.

Rolling back means restoring the previous files and bumping the version again;
consumers never pin old versions.

## Using this repository with tool-center

A tool-center client reads registries from a local directory (default
`./registry`), scanning it recursively for `registry.json`, so it works the same
for a git clone, an unpacked archive or a mirror:

```bash
git clone https://github.com/gududege/tool-center-plugins registry/tool-center-plugins
```

Installed plugins land in the plugin directory, one subdirectory per plugin id,
using the `files` map. Repository copies keep the executable bit in Git
(`100755`), and the tool-center installer restores it after downloading: on Unix
an installed path is marked executable when it has no extension or ends in
`.sh`.

## Continuous integration

`.github/workflows/registry.yml` runs `scripts/gen_registry.py` on every push that
touches `plugins/**` or `scripts/**` and commits the regenerated `registry.json`
when it changed. Problems are reported as GitHub Actions warnings; a plugin with a
broken manifest is skipped rather than failing the run.

Run the same script locally before pushing to see the warnings early.

## License

Apache License 2.0 — see [LICENSE](LICENSE).

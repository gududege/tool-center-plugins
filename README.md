# tool-center plugins

Remote plugin repository for [tool-center](https://github.com/gududege/tool-center).

Tool-center and its plugins are released independently: the application ships no
plugins, and clients install them from this repository. Every plugin has its own
version, so updating one plugin never requires a new application build.

## Layout

```
registry.json                  generated index of every installable plugin
scripts/check.go               refreshes checksums, validates, writes check_result
scripts/aggregate.go           builds registry.json from the passing manifests
scripts/Taskfile.yml           local entry point, same steps as CI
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
| `check_result` | — | `"pass"`, or one validation reason per line. Written by `scripts/check.go`; nothing else in `registry.json` is built from a manifest whose value is not `"pass"`. Never edit it by hand. |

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
- Plugin `id`s must be unique inside one registry: the client treats a registry as a
  namespace and rejects an index that lists the same id twice. The aggregator fails
  the build (`scripts/aggregate.go` exits non-zero) if that ever happens.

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

## Checksums and validation

Every file entry must have a `sha256`, and every manifest must pass the same checks
the client applies when it pulls a registry. One command does both:

```bash
task -t scripts/Taskfile.yml check      # or: go run ./scripts/check.go plugins
```

It walks every `manifest.json` under `plugins/` and, per manifest:

1. discards the `check_result` of the previous run,
2. rewrites the checksum of every file it lists — local files are hashed where they
   are, `http(s)` files are downloaded into a per-manifest `.temp/` directory,
   hashed and deleted again,
3. validates the manifest the way the client does (schema version, id, platform
   tokens, install paths, urls, checksum format, and a `plugin.json` whose id and
   version agree with the manifest), and
4. writes the refreshed checksums plus the new `check_result`.

`check_result` is `"pass"` when nothing is wrong, otherwise it holds one reason per
line. A file that cannot be read or downloaded becomes one of those reasons while
the other entries of the same manifest are still refreshed, so one unreachable
mirror never blocks the rest of the plugin. The command exits non-zero when any
manifest failed.

`scripts/aggregate.go` (`task -t scripts/Taskfile.yml aggregate`) then builds
`registry.json` from the manifests whose `check_result` is `"pass"` only, so a
broken plugin disappears from the registry until it is fixed and the other plugins
are unaffected.

The scripts use nothing but the Go standard library: `go run scripts/check.go`
works without a `go.mod` and without downloading dependencies. Task is optional, the
`go run` commands above are the whole pipeline.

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
   task -t scripts/Taskfile.yml all
   # or, without Task:
   go run ./scripts/check.go plugins
   go run ./scripts/aggregate.go plugins
   ```

4. Commit and push. CI refreshes the checksums and regenerates `registry.json` (see
   below).

## Updating a plugin

Only the current version is published — there are no version directories and no
per-version tags. To update: replace the files, bump `version` in `manifest.json`
and `plugin.json` (the client compares the two as strings, so keep them identical),
run the check and aggregate steps, push. Clients compare the installed version with
`registry.json` and offer the update.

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

`.github/workflows/registry.yml` runs the same two commands as
`task -t scripts/Taskfile.yml all` on every push that touches `plugins/**` or
`scripts/**`:

1. `go run ./scripts/check.go plugins` refreshes checksums and `check_result`.
   Failures are recorded in the manifests and reported as Actions warnings but do
   not stop the run.
2. `go run ./scripts/aggregate.go plugins` rebuilds `registry.json` from the
   manifests that passed.

It commits the updated manifests and the regenerated `registry.json` when they
changed, and skips its own commit to avoid a second run.

Run the same two commands locally before pushing to see the warnings early.

## License

Apache License 2.0 — see [LICENSE](LICENSE).

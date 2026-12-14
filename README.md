# gh-history-rewrite-migration

> An end-to-end orchestrator for GitHub repo migrations that need git history rewritten before import — large-file removal, callback-based rewrites, or both.

`gh-history-rewrite-migration` wraps the `export → rewrite → remap → import` pipeline behind a single `migrate` command, with two interactive confirmation gates protecting the destructive operations. Under the hood it talks to the GitHub Migrations REST API, drives `git filter-repo`, remaps metadata with `gh-commit-remap`, and imports the rewritten local archives into the target organization via `gh gei migrate-repo`.

---

## Installation

```bash
gh extension install mona-actions/gh-history-rewrite-migration
```

Verify:

```bash
gh history-rewrite-migration --help
```

---

## Prerequisites

| Tool / value | Why | How to provide |
| --- | --- | --- |
| `gh` CLI | Extension host | https://cli.github.com |
| `gh-gei` extension (≥ **v1.10.0**) | Imports the rewritten archive via the hidden `--git-archive-path` / `--metadata-archive-path` flags | `gh extension install github/gh-gei` |
| `git filter-repo` | Performs the actual history rewrite | https://github.com/newren/git-filter-repo (must be on `PATH`) |
| `tar` | Extracts and re-tars archives | Standard on macOS / Linux |
| `GH_SOURCE_PAT` | Source PAT, `admin:org` on the source org (read access to the repo, plus the migrations API) | Environment variable |
| `GH_PAT` | Target PAT, `admin:org` on the target GHEC org | Environment variable |

Run the preflight checker before your first migration:

```bash
gh history-rewrite-migration doctor
```

`doctor` verifies all of the above, plus work-dir writability and free disk space (extraction + rewrite + retar typically needs **3–4× the archive size**).

---

## Quick start

Migrate `acme/legacy-monorepo` from `GHEC` into `acme-cloud` on GHEC-EMU, stripping any blobs larger than 400 MiB along the way:

```bash
export GH_SOURCE_PAT=ghp_xxx_source
export GH_PAT=ghp_xxx_target

gh history-rewrite-migration migrate \
    --org acme \
    --repo legacy-monorepo \
    --target-org acme-cloud \
    --work-dir ./work-legacy-monorepo \
    --strip-large-files
```

You will be prompted twice:

1. **Gate 1 — pre-strip.** A summary of the blobs over the threshold (count, largest, total size) is printed; confirm to rewrite history. With `--analyze` (path mode), a table of flagged paths is printed instead. Bypass non-interactively with `--yes`.
2. **Gate 2 — pre-import.** A post-rewrite summary is printed; confirm to push the rewritten archive into the target org. Bypass non-interactively with `--confirm`.

For CI / scripted use, pair `--non-interactive` with `--yes` and `--confirm` so the run fails fast instead of blocking on stdin:

```bash
gh history-rewrite-migration migrate \
    --org acme --repo legacy-monorepo --target-org acme-cloud \
    --strip-large-files \
    --non-interactive --yes --confirm
```

> [!NOTE]
> Earlier versions of `--strip-large-files` stripped whole paths across history using `git filter-repo --analyze`. It now strips only the blobs larger than `--large-file-threshold`, which is much faster on large repositories. Add `--analyze` to keep the path-based behavior, or use `--analyze` alone for a report without changes. See [`docs/large-files.md`](docs/large-files.md).

---

## Pipeline

```text
┌────────────┐     ┌────────────────┐     ┌───────────────────┐     ┌──────────────┐
│  Export    │ ──► │ Rewrite        │ ──► │ Remap             │ ──► │ Import       │
│ migrations │     │ git filter-repo│     │ gh-commit-remap   │     │ gh gei       │
└─────┬──────┘     └───────┬────────┘     └─────────┬─────────┘     └──────┬───────┘
      │                    │                        │                      │
      ▼                    ▼                        ▼                      ▼
raw git + metadata   rewritten git archive   metadata JSON SHAs      target repo on
archives in work-dir + commit-map            rewritten from map       GHEC
```

The end-to-end flow is:

1. **Export** from the source org with the GitHub Migrations REST API.
2. **Rewrite** the extracted bare repository with `git filter-repo` and copy its `commit-map` into the work directory.
3. **Remap** metadata JSON files with `gh-commit-remap`, replacing old commit SHAs with rewritten SHAs from the `commit-map`.
4. **Import** the final `git_archive.tar.gz` and `metadata_archive.tar.gz` with `gh gei migrate-repo --git-archive-path ... --metadata-archive-path ...`.

---

## Project structure

```text
.
├── cmd/                    # Cobra command definitions (root, export, rewrite, import, migrate, doctor)
├── internal/
│   ├── api/               # Authenticated GitHub API clients for GHES and GHEC
│   ├── atomicfs/          # Crash-safe file ops (write-tmp-then-rename) and sentinel tracking
│   ├── doctor/            # Preflight checks for tool dependencies and connectivity
│   ├── exporter/          # Orchestrates the export phase via the Migrations REST API
│   ├── filterrepo/        # Wraps the git filter-repo external tool
│   ├── importer/          # Wraps gh gei migrate-repo for archive import
│   ├── largefiles/        # Size scan and path analysis for oversized blobs
│   ├── migrate/           # End-to-end orchestrator (export → rewrite → remap → import)
│   ├── output/            # Structured console output helpers (tables, summaries)
│   ├── remap/             # Rewrites commit SHA references in metadata JSONs
│   ├── rewriter/          # Orchestrates the history-rewrite phase
│   └── workdir/           # Manages on-disk directory layout for a single migration
├── docs/                   # Extended documentation (large-files, callbacks, verification)
├── examples/               # Runnable callback script examples
└── main.go                 # Entry point
```

---

## Export modes

`--export-mode` controls how the source archives are produced:

| Mode | Behavior | Tradeoff |
| --- | --- | --- |
| `two` (default) | Runs two separate migration API calls: git-only and metadata-only. | Format-safe by construction because the local archives match the split archives `gh gei` itself produces. |
| `combined` | Runs one migration API call and splits the combined archive locally. | Reduces source-side migration load, but relies on the local splitter to recreate the split archive shape. |

Both modes normalize into the same downstream work-dir layout. The selected mode is persisted in `<work-dir>/.export-mode`; resuming with a different `--export-mode` is rejected so a partially completed work directory cannot be silently mixed across archive formats.

---

## Work directory layout

A completed v2 work directory contains:

```text
<work-dir>/
├── git_archive_raw.tar.gz       # raw git-only export
├── metadata_archive_raw.tar.gz  # raw metadata-only export
├── git_extracted/               # extracted git archive; contains repositories/<org>/<repo>.git/
├── metadata_extracted/          # extracted metadata archive; contains metadata JSONs
├── git_archive.tar.gz           # final rewritten git archive for gh gei import
├── metadata_archive.tar.gz      # final remapped metadata archive for gh gei import
├── commit-map                   # git filter-repo old-sha -> new-sha map
└── .export-mode                 # export mode used to create this work-dir
```

Large-file options add these artifacts when they apply: `large-blobs.txt` (size mode), `cleanup.txt` (path mode), and `analysis/` (the `--analyze` report).

`git_extracted/` and `metadata_extracted/` may also contain sentinel files used for resumability. Treat the entire work directory as sensitive migration data.

---

## The two confirmation gates

| Gate | When | Skipped by | Forced-error in CI by |
| --- | --- | --- | --- |
| **Gate 1** — strip preview | After the blob size scan (or after `git filter-repo --analyze` in path mode), before any history rewrite | `--yes` | `--non-interactive` (without `--yes`) |
| **Gate 2** — pre-import | After `rewrite` + `remap`, before `gh gei migrate-repo` | `--confirm` | `--non-interactive` (without `--confirm`) |

`--non-interactive` is a CI convenience: it converts any prompt that would otherwise block on stdin into an immediate error, so a misconfigured pipeline does not hang. Standalone `import` always requires `--confirm` when run without a TTY.

---

## Subcommands

| Command | Role |
| --- | --- |
| `migrate` | **Primary.** Runs `export → rewrite → remap → import` end-to-end with both confirmation gates. |
| `export` | Advanced. Downloads raw git and metadata archives from the source org. Honors `--export-mode two` and `--export-mode combined`. |
| `rewrite` | Advanced. Runs `git filter-repo` against the extracted bare repo (`--strip-large-files`, `--analyze`, `--filter-repo-script`, `--filter-repo-flag`, `--pre-rewrite-script`). |
| `import` | Advanced. Pushes a previously rewritten git+metadata archive pair into the target GHEC org via `gh gei migrate-repo`. |
| `doctor` | Preflight checks (binaries, versions, env vars, source reachability, disk space). |

Run `gh history-rewrite-migration <command> --help` for the full flag surface.

---

## Advanced troubleshooting: exclude refs before rewriting

The hidden `--exclude-ref-pattern` flag is available on `migrate` and `rewrite`.
Use it only when you have identified refs whose history should not migrate:

```bash
gh history-rewrite-migration migrate \
    --org acme --repo legacy-monorepo --target-org acme-cloud \
    --work-dir ./work-legacy-monorepo \
    --strip-large-files \
    --exclude-ref-pattern 'refs/__gh__/*' \
    --non-interactive --yes --confirm
```

Quote patterns to prevent shell expansion. Repeat the flag for additional
patterns; commas are literal, not separators. A pattern is a full `refs/` name
with at most one `*`, which matches zero or more characters **including `/`**.
Other glob syntax is rejected. An exact name matches only that ref. Nothing is
excluded by default, and the flag is intentionally absent from normal help.

Matching refs are deleted from the **extracted main repository only**, before
analysis, blob scanning, or filter-repo starts. The source, raw archives, and
companion wiki remain unchanged. The explicit flag authorizes deletion in that
copy without another prompt; existing strip/import gates still apply. A
zero-match selection warns and continues. Selections that delete every
resolvable ref or dangle a retained symbolic ref (including HEAD) are rejected.

After deleting refs, the tool expires main-repo reflogs and runs
`git gc --prune=now`, including for ref-only runs. This removes normally
unreachable objects before scanning and re-tarring; a later rewrite can run its
own GC again. Shared history reachable from retained refs is preserved. Cleanup
adds runtime, disk I/O, and memory use; it does not guarantee that a migration
will fit a particular runner or securely erase all excluded data. Kept packs,
alternate object stores, and other retention roots can retain objects.

**Metadata is not repaired for excluded history.** Commits reachable only from
excluded refs are absent from filter-repo's commit-map. Metadata SHAs without a
mapping remain unchanged and may cause import failures. Broken/dangling refs
omitted by Git's ref enumeration are unsupported and are not repaired or
guaranteed to be excluded.

Report-only `--analyze` rejects exclusions; combine it with
`--strip-large-files` for path-based stripping after exclusion. There is no
ref-exclusion preview mode.

The work directory records normalized patterns in `.exclude-ref-patterns.json`.
A combined-mode export's extracted inputs are first saved as raw archives so
retries do not require another export or reuse an already modified repository.
A failed attempt re-extracts from the raw archive and discards its stale
commit-map on retry. Completed archives are reused only with the same patterns
(order and duplicates do not matter). Use a **fresh work directory** to add,
remove, or change exclusions after completion; `--resume` does not rebuild
completed artifacts. Do not selectively delete final archives or the state file.

---

## Limitations

- **Single-repo only.** Multi-repo migration archives are rejected, but a companion wiki repo (`<name>.wiki.git`) next to the main repo is allowed. Run the orchestrator once per main repository.
- **Wiki history is migrated as-is.** Rewrites, large-file stripping, LFS checks, and commit-SHA remapping apply only to the main repo. Secrets or large files in wiki history are migrated unchanged, and commit SHAs referenced in wiki pages are not remapped.
- **Target is always GHEC (`github.com`).** `gh gei migrate-repo` does not support GHES targets, so this orchestrator does not expose a `--target-hostname` flag. Sources may be GHEC or GHES (set `--source-hostname` for GHES).
- **Upstream `gh-commit-remap` prefix list is incomplete.** Upstream's known SHA-bearing metadata prefixes do not currently include every file where commit SHAs may appear. This project extends the list in `internal/remap` via `SHABearingPrefixes`.
- **Upstream `gh-commit-remap` scans top-level metadata files only.** This project works around that by recursively discovering metadata roots with `FindMetadataDirs` before invoking the remapper.
- **`filter-repo` strips GPG signatures silently.** This is upstream behavior; signed-commit compliance teams should be aware. The post-rewrite summary surfaces whether signed commits were detected.
- **LFS pointer mappings are not rewritten.** LFS objects live outside the bare repo, so `filter-repo` cannot touch them. When `--strip-large-files` would touch an LFS-enabled archive, `--allow-lfs-rewrite` is required and the orchestrator surfaces a prominent warning.
- **Pushed forks downstream of rewritten history will diverge.** History rewriting changes every commit SHA from the strip point forward; consumers of the source repo must re-clone.

---

## Documentation

- [`docs/large-files.md`](docs/large-files.md) — `--strip-large-files` and `--analyze` walkthrough: size mode vs. path mode, threshold tuning, the Gate 1 preview, recovery.
- [`docs/callback-scripts.md`](docs/callback-scripts.md) — the eight callback-script suffixes, validation rules, raw-flag passthrough.
- [`docs/pre-rewrite-scripts.md`](docs/pre-rewrite-scripts.md) — `--pre-rewrite-script` pre-parse stream filters for history that crashes filter-repo's parser (e.g. malformed author idents). POSIX only (Linux/macOS/WSL).
- [`docs/manual-verification.md`](docs/manual-verification.md) — gei-import smoke test for validating archive compatibility beyond unit tests.
- [`examples/scripts/`](examples/scripts/) — runnable callback examples.

---

## Security

- **PATs are passed via environment variables** (`GH_SOURCE_PAT`, `GH_PAT`) and never via argv. Process listings (`ps`, `/proc`) will not leak credentials.
- **Callback script bodies are never logged** — only the script path and the upstream `filter-repo` stderr are surfaced on errors.
- **Do not commit your callback scripts to a public repo if they contain sensitive logic** (internal hostnames, employee email patterns, redaction rules). Treat them like any other piece of migration tooling.
- The work directory contains the extracted source repository and intermediate archives; clean it up (or store it in an encrypted volume) when done.

---

## License

MIT — see [LICENSE](LICENSE).

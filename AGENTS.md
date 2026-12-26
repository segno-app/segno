# Segno: instructions for agents

`CLAUDE.md` points here. The rules apply equally to people and agents.

Segno is a personal music server with its own apps: **one shared library, a few users with their own ratings and plays,
~30 000 songs, one Linux box at home**. Go, single binary, SQLite, external tools (`ffmpeg`, ImageMagick 7, `rsgain`).

If a gitignored `AGENTS.local.md` exists in this checkout, read it too (local machine and test-server overrides).

## Scope & Contract

- **Proportionality.** Hobby project: build the smallest clean solution; avoid speculative configurability. Focus tests
  on risks that can lose data or break playback: song/album identity and tombstones, change feed, queues/leases, auth,
  and never writing to library roots (REQ-FS-01). Decide small technical details in place; ask the maintainer for
  product choices.
- **Wire contract (`docs/api/api-v1.md`).** Clients read it standalone, so keep it self-contained (no BP, REQ or ADR
  ids; § numbers stay stable). Any contract change must identify affected clients, decide `apiVersions` (§2.6 in
  `internal/httpapi/server.go`), and note compatibility and required consumer updates in the commit.

## Where things are

- Requirements: `docs/requirements.md` (`REQ-…`); server behaviour: `docs/api/behaviour-rules.md` (`BP-…`).
- Architecture & ADRs: `docs/architecture.md`; wire contract: `docs/api/api-v1.md`.
- Install/upgrade: `docs/install.md`; release process: `docs/releasing.md`; changelog: `CHANGELOG.md`.
- Static homepage: `homepage/` (keep in sync with README/requirements when user-facing facts change).

## Working rules

- Small commits, one slice each; cite relevant `REQ-`/`BP-` ids in the commit message. Stage only intended changes.
- Never write inside a library root, not even tags (REQ-FS-01). Tests use `internal/synthlib`, never real music.
- Standard library first; a new dependency needs a one-line reason in the commit.
- **Logging:** use `log/slog` everywhere, never `fmt.Print*`, `log.Print*`, `println` or direct stderr writes (except
  CLI command output/errors for the person running `segno` subcommands).
- **Prototypes** stay on a branch and never add migrations to `main`. High-risk changes (queues, leases, auth,
  persistence, migrations) require independent review before merging.
- **Behaviour changes** add/update their `BP-` line in `docs/api/behaviour-rules.md` in the same commit (pure web
  layout/wording tweaks do not need one).
- **Migrations are immutable:** existing databases must upgrade in place (baseline
  `internal/store/migrations/0042_baseline.sql`; DBs below 42 are refused). Never edit committed migrations. Schema
  changes add a new numbered file and update `internal/store/testdata/schema.golden`
  (`go test ./internal/store -run TestSchemaGolden -update-schema`) only after inspecting the diff. Data-directory
  changes require upgrade code. Never commit dummy migrations.

## Verification & Commands

- `scripts/ci.sh` — `gofmt`, `go vet`, `go test -race ./...` (Mac/Linux).
- `scripts/ci-container.sh` — full suite inside Debian 13 (`scripts/Dockerfile.ci`; uses local Docker or
  `git config segno.buildHost`). Run before pushing.
- `go test ./internal/httpapi -update` — updates `testdata/contract/` golden files; **never regenerate a golden file
  merely to make a test pass** — explain the intended contract change and inspect the diff.
- Run affected checks after the final edit. Finish with commands run, results, any skipped/unavailable checks (a skipped
  check is not a pass), and remaining risks.

## Docs & Privacy

- Keep product docs only (no reviews, plans, proposals or private notes). Describe current behaviour in a neutral voice
  and update owning docs in the same commit as code; preserve useful ADR rationale when replacing decisions.
- Cite §, `REQ`, `BP` or `ADR` ids where they clarify non-obvious behaviour.
- Keep private host names, accounts, secrets, tokens and personal names out of code, tests, docs and commits.
- Maintainers push reviewed commits directly to `main`; outside contributors open PRs. Tagging/releases require
  maintainer approval.

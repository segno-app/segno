# Segno: instructions for agents

`CLAUDE.md` points here. The rules are the same for people.

Segno is a small personal music server with its own apps: **one shared library, a few users with their own ratings and
plays, ~30 000 songs, one Linux box at home**. Go, one binary, SQLite, external tools (ffmpeg, ImageMagick 7, rsgain).

If there is an `AGENTS.local.md`, read it as well: it holds what applies to your machine and servers only. Git ignores it,
so a new clone and a new worktree do not have it yet: put it there before you start.

## Proportionality

This is a hobby project.

- **Prefer the simple version.** Build the smallest thing that meets the requirement; leave an obvious seam for later
  extension instead of building the extension. No gold-plating, no speculative configurability.
- **Verification proportional to risk.** Things that can lose a user's data or break playback between devices get tests:
  song/album identity and tombstones, the change feed, queue versions, never writing to library roots (REQ-FS-01). The rest
  gets what is cheap: a happy-path test, a golden file, or a look in the client.
- **Decide small questions while building.** Take the simplest option that fits the contract, write it down in one line (the
  commit message, or a rule in `docs/api/behaviour-rules.md` if it changes behaviour), and move on. Ask the maintainer only
  for product choices.
- **The contract is the exception.** `docs/api/api-v1.md` is what the apps are built against, so a change there is a
  change for every app, and the commit says so. Clients read it on its own, so it names no BP, REQ or ADR ids and links
  to no other doc: write the rule out, and let the BP row point to its § number. § numbers stay stable.
  Whoever changes the contract also decides about the numbers in `apiVersions` (§2.6, sent by
  `internal/httpapi/server.go`): add one when apps can come to depend on something new, remove one when apps built for
  it no longer work. The commit says what was decided.

## Where things are

- Requirements: `docs/requirements.md` (ids `REQ-…`); server behaviour: `docs/api/behaviour-rules.md` (`BP-…`).
- Architecture: `docs/architecture.md` (ADRs, features). Install and upgrade: `docs/install.md`.
- Wire contract: `docs/api/api-v1.md`. Changes per version: `CHANGELOG.md`. Release procedure: `docs/releasing.md`.
- The homepage: `homepage/`, static pages that Vercel serves. What they say about Segno and its install steps changes with
  the README and the requirements.

## Working rules

- Small commits, one slice each; the message says which `REQ-`/`BP-` ids it implements.
- `go test ./...` (with `-race`) must pass before a push. The end-to-end tests run in the `debian:13` container.
- Never write inside a library root, not even tags (REQ-FS-01). Tests use the synthetic library, never real music.
- Standard library first; a new dependency needs a one-line reason in the commit.
- **Logging goes through `log/slog`**, never `fmt.Print*`, `log.Print*`, `println` or a direct write to stderr. The
  one exception is a CLI command's own result for the person who ran it (`segno version`, `token`, `check-sidecars`,
  `tools`, the summary lines of `useradd`, `userdel`, `passwd`, `autodj-dislike`, and a CLI command's error).
- **Prototypes stay on a branch and never add a migration to `main`.** A prototype
  reaches `main` only as a slice with ids and tests, and with a second review when it touches queues, leases or auth.
- **A change of server behaviour, even a quick one, gets its BP line and id in the same commit.** Looks
  (web layout, pictures, wording) need none; behaviour goes into
  `docs/api/behaviour-rules.md` with the commit that changes it.
- **Migrations are on:** existing databases must upgrade in place. The baseline is
  `internal/store/migrations/0042_baseline.sql`; a database below 42 is refused. Never edit the baseline or any other
  file already there: a schema change is a new numbered file after the newest one, and a deliberate change rewrites
  `internal/store/testdata/schema.golden` (`go test ./internal/store -run TestSchemaGolden -update-schema`; review the
  diff). A data-directory change needs upgrade code.
  The runner keeps a pre-migrate copy (`backups/pre-migrate-*.db`) and refuses a newer database. Never commit a dummy
  migration (tests use an in-memory one).

## Commands

- `scripts/ci.sh`: gofmt check, `go vet`, `go test -race` (Mac or Linux).
- `scripts/ci-container.sh`: the same inside the Debian 13 container (`scripts/Dockerfile.ci`, Debian's ffmpeg 7.1,
  ImageMagick 7.1.1, rsgain 3.6); uses local Docker, else Docker on the ssh host in
  `git config segno.buildHost`. Run it before a push.
- `go test ./internal/httpapi -update` rewrites the golden contract files in `testdata/contract/`; review the diff.
- Synthetic libraries for tests: `internal/synthlib` (FLACs via ffmpeg, sidecar files).
- `segno check-sidecars <dir>…`: read-only check of every sidecar (`segno.json`) below the directories.
- `segno useradd [--admin] <user>` / `segno userdel <user>`: add a user (password on stdin like `segno passwd`) or delete
  one with everything that is theirs (BP-AUTH-06, BP-AUTH-11); the web Users page does the same for admins.
- `segno token create [--user <name>] <device-name>` / `token list` / `token revoke <device-id>`: a device
  token without the app's login (for a client build with URL and token built in); the token is printed once on stdout.
- `segno autodj-dislike --user <name> --station <id> <file>`: bulk Auto-DJ dislikes from a file of album ids (idempotent).

## Docs

- Docs describe how things work now: no dates, names of people, "amended", "was/now" or "superseded" notes.
  When something changes, rewrite the section in place. History lives in git and `CHANGELOG.md`.
- This repo holds product docs only (README, API contract, requirements, behaviour rules, architecture/ADRs, developer
  and install guides, changelog), no reviews, plans, proposals or decision logs. An accepted proposal's rules go into the
  owning doc in the same commit as the code.
- **Private things stay out**: no names of your hosts, servers, accounts or people in code, tests or docs.
- One owner per fact, no copies between repos.
- A behaviour change updates its owning doc in the same commit. Removing a feature removes its docs, scripts and config
  in the same commit. A superseded ADR or section is deleted, not bannered.
- Code comments and test names cite § numbers, REQ, BP or ADR ids, never reviews, dates or people.
- A doc over about 60 KB gets trimmed or split before more is added; normative reference specs (`docs/api/api-v1.md`,
  `docs/api/behaviour-rules.md`, `docs/architecture.md`) are exempt so they stay searchable in one place. Specs use a
  neutral voice.
- A code review also checks the docs: history notes and private names in them, and behaviour changes without their doc
  change. Before a minor release, someone who did not write the changes checks the API spec and behaviour rules against
  the code.

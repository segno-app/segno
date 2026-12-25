# Releasing Segno

How a version goes from `main` to an installable package. A minor release (v0.N.0) runs every step; a patch release
(v0.N.P) skips the contract check of step 4 unless it changed the contract.

1. **Pick the version.** `vMAJOR.MINOR.PATCH`, one above the newest `v*` tag. A change to the wire contract or the
   upgrade path is a minor release; a fix that changes neither is a patch.
2. **Write the version's section** at the top of `CHANGELOG.md`:
   - `## X.Y.Z (date)` and one summary paragraph;
   - `### What changes`: one bullet per change, with its `REQ-`/`BP-` ids;
   - `### Upgrade`: migrations (number and what they do), the pre-migrate backup, and the rollback path;
   - `### For the apps`: what a client must or may do differently, with the `docs/api/api-v1.md` sections that carry the
     contract, and any number added to or removed from `apiVersions` (§2.6); "nothing" if there is no client-visible change.
3. **Run `scripts/ci-container.sh`** on the commit to release. It runs `scripts/ci.sh` (gofmt, `go vet`,
   `go test -race`) inside the Debian 13 container and must be green. It uses local Docker if present, else Docker on a
   remote host over ssh: the one given as argument, else the one in `git config segno.buildHost`.
   Then run `go run golang.org/x/vuln/cmd/govulncheck@latest ./...`. A known vulnerability that Segno's code reaches is fixed
   before the release: raise the module in `go.mod`, or for Go itself the `go` line there and the `golang` image in
   `scripts/Dockerfile.ci` and `packaging/docker/Dockerfile`.
4. **Contract check (minor releases).** Before the tag, someone who did not write the changes reads `docs/api/api-v1.md` and
   `docs/api/behaviour-rules.md` against the code and reports claims that the code does not back. Findings are
   fixed in the spec or the code before the tag.
5. **Tag and push.** Create an annotated tag on `main`: `git tag -a vX.Y.Z -m "Segno vX.Y.Z"`, then push `main` and
   the tag.
6. **Build the packages.** `scripts/build-deb.sh [ssh-host] [arch]` builds in the same container and writes
   `dist/segno_<version>_<arch>.deb`: run it once for `amd64` (the default) and once for `arm64`. It prints the path of
   the file. The source is the tracked files of the working tree (`git ls-files`), so uncommitted edits to tracked files
   are built too; build from a clean checkout of the tag. The version comes from `git describe`: an exact tag gives
   `0.N.P`, later commits give `0.N.P+<n>.g<hash>`, and uncommitted changes add `+dirty` (or `.dirty` when the version
   already contains `+`). It refuses to run when no `v*` tag is below HEAD.
7. **Try the package.** Install it on a test server, check `segno version`, that the web page opens and that the log shows
   a clean start with its migrations, before it goes on a server in daily use.

Install and upgrade of the package: [install.md](install.md).

## On GitHub

Three workflows do the same work for a repository on GitHub, in the same container and with the same scripts:

- `.github/workflows/check.yml` runs the tests on every push to `main` and every pull request, without the race detector
  (`scripts/ci-container.sh local quick`).
- `.github/workflows/release.yml` starts with a `v*` tag. It runs the full tests, then builds the packages for `amd64` and
  `arm64` and, as a trial, the Docker image. The packages and `SHA256SUMS` go into a draft release, which a person reads
  and publishes.
- `.github/workflows/docker.yml` starts when the release is published. It pushes the image for both architectures to
  ghcr.io, with the tags `X.Y.Z`, `X.Y` and `latest` (a pre-release only gets its own).
  After the first one, check that `docker pull` works without signing in; if not, make the package public in its settings
  on GitHub.

All three can be started by hand: they then test and build, and publish nothing.

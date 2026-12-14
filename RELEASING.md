# Releasing Caesium

Caesium follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
(`vMAJOR.MINOR.PATCH`). Releases are automated with
[release-please](https://github.com/googleapis/release-please) and published
only by CI (`.github/workflows/ci.yml`) after the full release-qualification
chain passes on the tagged commit.

## Commit and PR titles

PRs squash-merge onto `master` (or a `release-X.Y` branch), so the **PR title**
becomes the commit subject that `release-please` reads to choose the next
version and generate [CHANGELOG.md](CHANGELOG.md).

Every PR title must follow
[Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) (72
characters max, no trailing period), enforced by the `pr-conventions` workflow
(`.github/workflows/pr-conventions.yml`):

```text
<type>[(scope)][!]: <description>
```

| Type | SemVer bump | CHANGELOG section |
| --- | --- | --- |
| `feat` | minor | Added |
| `fix` | patch | Fixed |
| `perf`, `deps`, `revert` | patch | Changed |
| Any type with `!` (or `BREAKING CHANGE:` footer) | major | Breaking / section |
| `docs`, `refactor`, `test`, `build`, `ci`, `chore`, `style` | none | hidden |

## Cutting a stable release (`vX.Y.Z`)

1. **Let `release-please` maintain the release PR.** Every push to `master`
   runs `.github/workflows/release-please.yml`, which opens or updates a
   `chore(master): release X.Y.Z` PR bumping:
   - `.release-please-manifest.json`
   - `CHANGELOG.md`
   - `helm/caesium/Chart.yaml` (`version` and `appVersion` via `# x-release-please-version`)
   - `README.md` (the blocks between `<!-- x-release-please-start-version -->` and `<!-- x-release-please-end -->`)
2. **Rename any `## Unreleased` upgrade notes.** If
   [docs/upgrade-notes.md](docs/upgrade-notes.md) has `## Unreleased:`
   headings, rename them to `## vX.Y.Z:` in a `docs:` PR before merging the
   release PR. The `pr-conventions` check fails the release PR if any
   `## Unreleased` heading remains or if `Chart.yaml` disagrees with the
   manifest.
3. **Check release qualification on `master` (optional dry run).** You can
   exercise the full release chain without publishing by dispatching
   `.github/workflows/ci.yml` with `publish-dry-run=true`.
4. **Merge the release PR.** Once `ci-ok` and `pr-conventions` are green and
   approved, squash-merge the release PR.
5. **Wait for the tag's CI run.** Merging the release PR makes
   `release-please` push the `vX.Y.Z` tag and create a **draft** GitHub
   release containing the `CHANGELOG.md` section. The tag push triggers
   `.github/workflows/ci.yml`, whose `publish` job (after every job in
   `publish.needs` and `release-qualification` passes):
   - verifies `helm/caesium/Chart.yaml` `version` and `appVersion` match the tag;
   - verifies all four native CLI smoke markers (`linux/amd64`, `linux/arm64`,
     `darwin/amd64`, `darwin/arm64`) and writes `SHA256SUMS`;
   - packages `helm/caesium` as `caesium-X.Y.Z.tgz` and pushes it to
     `oci://ghcr.io/caesium-cloud/charts/caesium`;
   - pushes multi-arch Docker Hub manifests for `caesiumcloud/caesium`,
     `caesiumcloud/resource-stress`, and the four reagent images (`git-source`,
     `tf-discover`, `tf-warm`, `tf-runner`);
   - signs all pushed images and the OCI Helm chart keylessly with Sigstore
     `cosign` (OIDC identity bound to this workflow at `refs/tags/vX.Y.Z`);
   - generates SPDX SBOMs (`syft`) for the four CLI binaries and both
     architectures of the server image, and attaches image SBOMs as cosign
     attestations;
   - attests SLSA build provenance (`actions/attest-build-provenance`) for the
     CLI binaries, chart archive, and `caesiumcloud/caesium` image;
   - uploads the CLI binaries, `SHA256SUMS`, chart `.tgz`, and SBOMs to the
     draft GitHub release, appends install/verify instructions, sets `--latest`
     if `vX.Y.Z` is the highest stable tag, and un-drafts the release.

Re-running `publish` on the same tag is idempotent: assets upload with
`--clobber` and the install section replaces everything after the
`<!-- caesium-publish:install -->` marker.

## Release candidates (`vX.Y.Z-rc.N`)

Pre-releases are tagged by hand from `master` (or a `release-X.Y` branch)
without bumping `Chart.yaml` in git:

```sh
git tag -a v1.1.0-rc.1 -m "v1.1.0-rc.1"
git push origin v1.1.0-rc.1
```

On a hyphenated tag (`vX.Y.Z-...`), `publish`:
- skips the `Chart.yaml` equality check and packages the chart with
  `--version X.Y.Z-rc.N --app-version vX.Y.Z-rc.N`;
- publishes the GitHub release with `--prerelease --latest=false` using
  GitHub's generated release notes plus the standard install/verify footer.

## Maintenance branches (`release-X.Y`)

To ship a patch release for an older minor series while `master` has moved on:

1. Create the maintenance branch from the minor's base tag:
   ```sh
   git checkout -b release-1.0 v1.0.0
   git push -u origin release-1.0
   ```
2. Backport fixes with normal PRs targeting `release-1.0` using Conventional
   Commit PR titles (for example, `fix(raft): ...`). Both `ci.yml` and
   `pr-conventions.yml` run on `release-X.Y` branches.
3. `release-please.yml` runs on `release-1.0` pushes and maintains a
   `chore(release-1.0): release 1.0.1` PR.
4. Merging that PR tags `v1.0.1` and triggers `publish`. If a newer minor
   (such as `v1.1.0`) already exists, `publish` passes `--latest=false` so
   GitHub's `Latest` badge stays on the newest series.

## Verifying a release

Every published artifact can be verified against this repository's GitHub
Actions OIDC identity:

```sh
# 1. Container image (cosign keyless signature)
cosign verify docker.io/caesiumcloud/caesium:v1.0.0 \
  --certificate-identity "https://github.com/caesium-cloud/caesium/.github/workflows/ci.yml@refs/tags/v1.0.0" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# 2. Helm chart in GHCR (cosign keyless signature)
cosign verify ghcr.io/caesium-cloud/charts/caesium:1.0.0 \
  --certificate-identity "https://github.com/caesium-cloud/caesium/.github/workflows/ci.yml@refs/tags/v1.0.0" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# 3. CLI binary or chart archive (GitHub build provenance + checksum)
sha256sum --ignore-missing -c SHA256SUMS
gh attestation verify caesium-linux-amd64 --repo caesium-cloud/caesium
gh attestation verify caesium-1.0.0.tgz --repo caesium-cloud/caesium
```

Post-publish sanity checks:
- The GitHub release page lists all 4 CLI binaries, `SHA256SUMS`,
  `caesium-X.Y.Z.tgz`, and the 6 `.spdx.json` SBOMs.
- `docker manifest inspect caesiumcloud/caesium:vX.Y.Z` lists both
  `linux/amd64` and `linux/arm64`.
- `helm show chart oci://ghcr.io/caesium-cloud/charts/caesium --version X.Y.Z`
  shows `version: X.Y.Z` and `appVersion: vX.Y.Z`.
- `just tag=vX.Y.Z cli` yields a runnable `./.tmp/caesium-cli/caesium --help`.

## One-time repository setup

New maintainers setting up or auditing the release pipeline should confirm
these four GitHub settings:

1. **Release GitHub App** (required by `.github/workflows/release-please.yml`):
   Create a GitHub App in the `caesium-cloud` org with **Contents: Read &
   write** and **Pull requests: Read & write** permissions (no webhooks
   needed), install it on `caesium-cloud/caesium`, and save:
   - Repository variable `RELEASE_APP_ID` = the App ID
   - Repository secret `RELEASE_APP_PRIVATE_KEY` = the generated `.pem` key
   *(The default `GITHUB_TOKEN` cannot be used because GitHub suppresses
   downstream workflows on tags and PRs created by `GITHUB_TOKEN`.)*
2. **Squash-merge commit title**: In **Settings → General → Pull Requests**,
   set the default squash commit title to **Pull request title** (`PR_TITLE`)
   so single-commit PRs always use the checked PR title rather than an
   unchecked local commit message.
3. **Branch protection / rulesets**: Add `pr-conventions` to required status
   checks on `master`, and apply the same protection to `release-*` branches
   when maintenance branches are in use.
4. **Public GHCR chart package**: After the first `publish` pushes
   `ghcr.io/caesium-cloud/charts/caesium`, set the package visibility to
   **Public** in the org's Packages settings so users can `helm install`
   without logging in to GHCR.

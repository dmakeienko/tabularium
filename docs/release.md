# Releasing

Releases are automated end to end. Nobody tags by hand.

```
PR (conventional title) ──squash──▶ main ──▶ CI passes ──▶ release-please
                                                             │ opens / updates the release PR
                                       merge the release PR ─┘
                                                             ▼
                          tag + GitHub release ──▶ GoReleaser ──▶ Helm chart
                                                   binaries,     (OCI, signed)
                                                   image, SBOMs,
                                                   signatures
```

1. **Titles are the changelog.** Squash-merge every PR and give it a
   [Conventional Commits](https://www.conventionalcommits.org/) title
   (`feat: …`, `fix: …`, `ci: …`). The `PR title` check enforces it.
   `feat` bumps the minor version (while below 1.0, breaking changes do too);
   `fix`, `perf` and `chore` bump the patch. `test` is hidden from the notes
   and does not cut a release on its own.
2. **CI gates the release.** `ci.yml` calls `release.yml` only after the
   `CI passed` job succeeds on `main`, so a red `main` never publishes.
3. **The release PR collects changes.** release-please keeps one PR open that
   bumps `.release-please-manifest.json`, `CHANGELOG.md`, the chart's
   `version` / `appVersion` and the schema URL in the README. Merge it when you
   want to release.
4. **Publishing.** Merging it creates the `vX.Y.Z` tag and GitHub release;
   then GoReleaser attaches the archives, `checksums.txt` (with its cosign
   bundle), SBOMs and `config.schema.json`, and pushes the multi-arch image to
   `ghcr.io/dmakeienko/tabularium`. Finally the Helm chart is pushed to
   `oci://ghcr.io/dmakeienko/charts/tabularium` and signed.

## Verify a release

Everything is signed keylessly by the release workflow.

```sh
# image
cosign verify ghcr.io/dmakeienko/tabularium:X.Y.Z \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/dmakeienko/tabularium/\.github/workflows/(ci|release)\.yml@refs/heads/main$'

# binaries: verify the checksums file, then the archive against it
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/dmakeienko/tabularium/\.github/workflows/(ci|release)\.yml@refs/heads/main$'
sha256sum --check --ignore-missing checksums.txt

# chart
cosign verify ghcr.io/dmakeienko/charts/tabularium:X.Y.Z  # same flags as the image
```

## One-time repository setup

### Squash merges only

release-please reads commit messages. With merge commits every change is
counted twice (the PR commit and the merge commit repeat the same title).

```sh
gh api -X PATCH repos/dmakeienko/tabularium \
  -F allow_merge_commit=false -F allow_rebase_merge=false -F allow_squash_merge=true \
  -f squash_merge_commit_title=PR_TITLE -f squash_merge_commit_message=PR_BODY \
  -F delete_branch_on_merge=true
```

In a ruleset for `main`, require the `CI passed` status check (it covers every
other job, so new jobs need no settings change) and linear history.

### GitHub App for release-please

Pull requests created with the built-in `GITHUB_TOKEN` do not trigger
workflows, so the release PR would show no checks and could not satisfy a
required `CI passed`. The release job therefore mints a short-lived token
(one hour, this repository only) from a GitHub App. The App needs repository
permissions **Contents**, **Pull requests** and **Issues** (read and write;
Issues is for the `autorelease:` labels) and must be installed on this
repository. Do not grant *Workflows*.

The job requires two Actions secrets (the Client ID, not the numeric App ID):

```sh
gh secret set RELEASE_APP_CLIENT_ID   --repo dmakeienko/tabularium --body 'Iv23li…'
gh secret set RELEASE_APP_PRIVATE_KEY --repo dmakeienko/tabularium < app.private-key.pem
```

Without them the release job fails at the token step. Rotate the key by
generating a second one, updating the secret, then deleting the old key.

### Package visibility

The first push creates the `tabularium` image and `charts/tabularium` chart
packages on ghcr.io as private. Make them public under the package settings
once, if the project is public.

## Keeping actions current

Every action is pinned to a commit SHA with its version in a trailing comment.
Dependabot (`github-actions` group, weekly, 7-day cooldown) bumps the SHA and
the comment together. Never replace a pin with a tag. CodeQL's `actions`
analysis and `actionlint` (`make workflows`) check the workflows themselves.

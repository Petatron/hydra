# Releasing the hydra CLI

**A release is a PR that changes `VERSION`** (PET-92). The file at the repository root holds the
version `main` is at, without the `v`, e.g. `0.3.0`. When a commit reaches `main` with a `VERSION`
that has no tag yet (normally the bump's merge commit; a later one if that run was queued behind
another and superseded), `.github/workflows/release.yml`:

1. re-runs `make verify test lint vuln`, and refuses to publish if any fail;
2. builds `hydra-{linux,darwin}-{amd64,arm64}` and `checksums.txt` with `make dist VERSION=vX.Y.Z`,
   and checks that the linux/amd64 binary reports `hydra vX.Y.Z`;
3. creates the annotated tag `vX.Y.Z` on that commit, then the GitHub Release `vX.Y.Z` with the
   binaries and checksums attached. A version with a `-` (`0.4.0-rc.1`) is marked a pre-release;
4. publishes the release to the Homebrew tap (see [The Homebrew tap](#the-homebrew-tap)), unless it is
   a pre-release or not the newest release.

Any other push to `main` stops after the version job. A manual run (`workflow_dispatch`) builds the
binaries as a workflow artifact and never publishes.

## Cutting a release

```bash
git switch -c pet-NN/release-vX.Y.Z origin/main
make bump-patch      # fixes only
make bump-minor      # new behaviour, new commands or flags
make bump-major      # breaking changes to the CLI or hydra.yaml, once past v1
git add VERSION && git commit -m "chore: release vX.Y.Z"
```

Open the PR as usual (`[PET-NN] Release vX.Y.Z`). The bump can also ride in the PR that carries the
change. Its **`VERSION is releasable`** check (`make check-version`, in `ci.yml`) fails when
`VERSION` is malformed or behind the newest `v*` tag; its notice says which tag the merge creates.

A pre-release is written by hand: put `0.4.0-rc.1` in `VERSION`. `make bump-*` drops the `-rc.N`
suffix while it bumps, so to finalise `0.4.0-rc.2` write `0.4.0` by hand too.

Merging releases. Every release run, `main` and tag pushes alike, is serialised in one concurrency group, and a tag the workflow creates with `GITHUB_TOKEN`
does not start another run, so a version cannot be released twice. If a run fails, see
[Recovering a release](#recovering-a-release).

## Before merging a bump

- **Main is green**, including the e2e run.
- **The pinned provider is the one you mean.** `HydraVersion` / `MinHydraVersion` in
  `internal/bootstrap` name the provider release `hydra bootstrap` installs; a provider release does
  not change them. Bump them in a reviewed PR first if this release should ship a newer provider.
- **The README's "latest release" line** is updated in the same PR.

## Fallback: tagging by hand

Pushing a `v*` tag still runs the same release, for when the `VERSION` path is broken:

```bash
git fetch origin
git tag -a vX.Y.Z -m vX.Y.Z origin/main
git push origin vX.Y.Z
```

Then set `VERSION` to that version in a PR: until then it is behind the newest tag and every PR's
`VERSION is releasable` check fails.

**Avoid hand-tagging a version that `VERSION` already names but has not released yet.** It cannot
corrupt a release, because every release run shares one concurrency group and so never overlaps
another:

- **The `main` run goes first.** It releases. The tag push then finds the Release already there and
  publishes nothing over it.
- **The tag run goes first.** It releases the hand-tagged commit. The `main` run then finds the
  Release and does nothing, whichever commit the tag names. If the tag run failed and the tag names
  another commit, the `main` run refuses at its tag step, before it creates a Release.

GitHub keeps only one *pending* run per group, and a newer push replaces a queued one. If a queued
tag run is replaced, the tag exists with no Release. Re-run that cancelled run from the Actions tab.

## Recovering a release

The tag is the lock: once `vX.Y.Z` names a commit, only that commit can produce the release.

- **The run failed after the tag was created, and there is no Release yet.** Use either re-run
  button. "Re-run all jobs" works because the version job sees the tag on this commit with no
  Release and finishes the release.
- **The Release exists but its assets are incomplete.** This happens when `gh release create`
  created it and then failed attaching the binaries. Use **"Re-run failed jobs"**: it keeps the
  original decision to release and re-uploads the assets with `--clobber`. "Re-run all jobs" sees
  the Release and treats the version as done.
- **The tag names a commit that can never build**, or a newer commit's run warns
  "`vX.Y.Z` has no GitHub Release and names another commit". Delete the tag and let the next
  `main` run release from its own commit, or bump `VERSION` again:

  ```bash
  git push origin :refs/tags/vX.Y.Z
  ```

- **The run failed before the tag was created.** Fix it forward. The next green `main` run whose
  `VERSION` is still untagged releases from that commit.

## After releasing

```bash
gh release view vX.Y.Z -R Petatron/hydra --json assets --jq '.assets[].name'
v=vX.Y.Z; curl -fsSL "https://github.com/Petatron/hydra/releases/download/$v/hydra-darwin-arm64" -o /tmp/hydra \
  && chmod +x /tmp/hydra && /tmp/hydra version
brew update && brew upgrade petatron/tap/hydra && hydra version   # once the homebrew job is green
```

## The Homebrew tap

`brew install petatron/tap/hydra` installs from
[Petatron/homebrew-tap](https://github.com/Petatron/homebrew-tap), whose `Formula/hydra.rb` installs
the release binaries (PET-111). `hack/brew-formula.sh vX.Y.Z checksums.txt` prints the formula for a
release; nobody edits it by hand.

The release workflow's **Update the Homebrew tap** job runs after the Release is published:

- It renders the formula from the published Release's `checksums.txt`, so the formula matches the
  bytes users download.
- It commits it to the tap as `hydra X.Y.Z` with a token from the GitHub App `hydra-homebrew-tap`,
  minted for this run and limited to `contents: write` on the tap. This repository's own token stays
  read-only.
- It skips a pre-release, and a release that is not the newest `vX.Y.Z` tag (a hand-pushed backport
  must not move the tap back). It decides from the tags, not GitHub's "Latest" flag.
- It **fails** when the App's variable or secret is missing, rather than leaving the tap stale.
- A failure here never fails or undoes the release. Fix the cause, then **Re-run failed jobs**; an
  identical formula already in the tap is left alone. Never **Re-run all jobs**: the Release now
  exists, so the version job decides there is nothing to release, this job is skipped, and the run
  goes green with the tap still stale.

**The App** (made once by an org owner, never by an agent):

1. Org settings → Developer settings → GitHub Apps → New. Name `hydra-homebrew-tap`; no webhook;
   repository permission **Contents: Read and write** only (Metadata: Read is implied).
2. Install it on **Petatron/homebrew-tap only**.
3. In Petatron/hydra → Settings → Secrets and variables → Actions: variable
   `HOMEBREW_TAP_APP_CLIENT_ID` = the App's client ID, secret `HOMEBREW_TAP_APP_PRIVATE_KEY` = a
   private key generated for it. Delete the downloaded key file afterwards.

**By hand**, for a release the job did not publish (any person with write access to the tap):

```bash
gh release download vX.Y.Z -R Petatron/hydra -p checksums.txt -D /tmp/hydra-vX.Y.Z
hack/brew-formula.sh vX.Y.Z /tmp/hydra-vX.Y.Z/checksums.txt > /tmp/hydra-vX.Y.Z/hydra.rb \
  && mv /tmp/hydra-vX.Y.Z/hydra.rb ../homebrew-tap/Formula/hydra.rb   # a refusal leaves the tap untouched
```

Then commit it in the tap as `hydra X.Y.Z`. Before changing the formula's shape, prove it on a Mac
from a local tap (`brew tap-new`, copy the formula in): `brew install`, `brew test` and
`brew audit --strict --online` must all pass. `make test-brew-formula` checks the generator only.

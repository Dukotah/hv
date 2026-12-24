# Packaging: Scoop and winget

GoReleaser writes a Scoop manifest and winget manifests on every release
(`scoops:` and `winget:` in [`.goreleaser.yaml`](../.goreleaser.yaml)), from the
same Windows zips as the GitHub Release. Each installs both `hv.exe` and
`hv-awake.exe` on `PATH`, like `scripts/install.ps1` does.

**Publishing is off until the maintainer turns it on.** Each manifest is pushed
only when the release workflow has that manager's token secret. Without the
secret, GoReleaser writes the manifest to `dist/` and skips the upload, and the
release still succeeds. Nothing in this repository creates repositories or
opens pull requests elsewhere until these steps are done.

## See the manifests locally

```sh
goreleaser release --snapshot --clean --skip=sign,publish
ls dist/scoop/ dist/winget/
```

Needs [goreleaser](https://goreleaser.com/install/) v2 and
[syft](https://github.com/anchore/syft) on `PATH` (or add `sbom` to `--skip`).

## Turning on Scoop

1. Create a **public** repository `Dukotah/scoop-bucket` with default branch
   `main` and at least one commit (a README is enough). GoReleaser writes
   `bucket/hv.json` into it on each release.
2. Create a
   [fine-grained personal access token](https://github.com/settings/personal-access-tokens/new):
   resource owner `Dukotah`, repository access *only* `Dukotah/scoop-bucket`,
   repository permission **Contents: Read and write**. Nothing else.
3. In `Dukotah/hv` → Settings → Secrets and variables → Actions, add a
   repository secret `SCOOP_BUCKET_TOKEN` with that token.

From the next release on, users install with:

```powershell
scoop bucket add hv https://github.com/Dukotah/scoop-bucket
scoop install hv
```

## Turning on winget

winget packages live in [microsoft/winget-pkgs](https://github.com/microsoft/winget-pkgs);
each version is a pull request there, reviewed by its maintainers.

1. Fork `microsoft/winget-pkgs` to `Dukotah/winget-pkgs`.
2. Create a
   [classic personal access token](https://github.com/settings/tokens/new) with
   the **`public_repo`** scope. (A fine-grained token cannot open a pull request
   on a repository it does not own.) GoReleaser uses it to push a branch
   `hv-<version>` to the fork and open a pull request from it against
   `microsoft/winget-pkgs` `master`.
3. Add it to `Dukotah/hv` as a repository secret `WINGET_PKGS_TOKEN`.

The first submission of `Dukotah.hv` gets a manual review and can take days;
later versions usually merge automatically once winget's validation passes.
After the first one is merged, users install with:

```powershell
winget install Dukotah.hv
```

## Turning either off again

Delete the secret. The release keeps writing the manifest to `dist/` and stops
publishing it.

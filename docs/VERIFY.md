# Verifying a release

Every hv release from the first one cut with this pipeline (after v0.3.0) ships
three things besides the archives:

| File | What it is |
| --- | --- |
| `checksums.txt` | SHA-256 of every archive and SBOM in the release |
| `checksums.txt.sigstore.json` | a [Sigstore](https://www.sigstore.dev/) bundle: a keyless signature of `checksums.txt` and the certificate that made it |
| `<archive>.sbom.json` | an [SPDX](https://spdx.dev/) software bill of materials for that archive, written by [syft](https://github.com/anchore/syft) |

and GitHub stores a [build-provenance attestation](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations)
for each archive and SBOM.

There is no long-lived signing key. The release workflow
(`.github/workflows/release.yml`) asks GitHub for an OIDC token, Sigstore's
Fulcio issues a short-lived certificate naming that workflow and tag, and the
signature is recorded in Sigstore's public Rekor transparency log. Verifying
checks that the file was signed **by hv's release workflow, running for that
tag**, not merely that someone holds a key.

Releases up to and including v0.3.0 were built before this was added: they have
`checksums.txt` only, with no signature, SBOM or attestation.

## 1. Check the archive against `checksums.txt`

Download the archive, `checksums.txt` and `checksums.txt.sigstore.json` from the
release into one directory, then:

```sh
sha256sum -c checksums.txt --ignore-missing      # Linux, WSL
shasum -a 256 -c checksums.txt --ignore-missing  # macOS
```

```powershell
# Windows: compare by eye with the line for your file in checksums.txt
(Get-FileHash .\hv_0.4.0_windows_amd64.zip -Algorithm SHA256).Hash.ToLower()
```

This only proves the download matches `checksums.txt`. Step 2 proves
`checksums.txt` is the one hv's release workflow produced.

## 2. Check the signature on `checksums.txt` (cosign)

With [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
v3 (the bundle uses Sigstore's newer bundle format; old v2 releases cannot read
it), and the tag you downloaded in place of `v0.4.0`:

```sh
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity "https://github.com/Dukotah/hv/.github/workflows/release.yml@refs/tags/v0.4.0" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

It prints `Verified OK` and exits 0, or exits non-zero. The identity pins the
repository, the workflow file and the tag; a signature made from a fork, a
different workflow or a different tag fails.

## 3. Check build provenance (GitHub CLI)

With [`gh`](https://cli.github.com/) 2.49 or later:

```sh
gh attestation verify hv_0.4.0_linux_amd64.tar.gz -R Dukotah/hv \
  --signer-workflow Dukotah/hv/.github/workflows/release.yml
```

This checks the archive itself (no `checksums.txt` needed) against the
attestation GitHub stored when the release workflow built it, and prints the
commit and workflow run it came from. It works the same on Windows.

## SBOMs

`hv_<version>_<os>_<arch>.<ext>.sbom.json` lists the Go modules compiled into
that archive's binaries, with versions. Feed it to a scanner, for example:

```sh
grype sbom:hv_0.4.0_linux_amd64.tar.gz.sbom.json
```

The SBOMs are listed in `checksums.txt`, so steps 1 and 2 cover them too.

## Reporting a problem

If verification fails for a file downloaded from
<https://github.com/Dukotah/hv/releases>, do not run it. Report it privately as
described in [SECURITY.md](../SECURITY.md).

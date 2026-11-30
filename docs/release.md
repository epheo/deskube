# Releasing DeskuBe

A release is a tag `v<VERSION>` on main, VERSION from the Makefile.
`.github/workflows/release.yaml` builds it, checks it, and publishes it.

## What a release is

- `install.yaml`: `make build-installer` of the tag's commit. The CRDs,
  RBAC, the admission policies and the manager, from the committed
  `config/default`.
- Every image in it pinned by digest:
  - the operator, and the door as `--door-image`, built from the tag by
    `images.yaml` in the same run;
  - the web bridge as `--bridge-image`, the digest the manager's code
    pins, its `-help` default.
- `SHA256SUMS` of it.
- Its notes: `docs/releases/<VERSION>.md`, then the three images.
- The images `ghcr.io/epheo/deskube:<VERSION>` and
  `ghcr.io/epheo/deskube-door:<VERSION>`.
- Build provenance attestations of both images and of `install.yaml`,
  signed through Sigstore as `release.yaml` at the tag. On ghcr beside
  the images, and in the repository's attestations:

      gh attestation verify install.yaml --repo epheo/deskube
      gh attestation verify oci://ghcr.io/epheo/deskube@sha256:<digest> --repo epheo/deskube

## Turning it on

Off until the repository variable `DESKUBE_PUBLISH` is `true`:

    gh variable set DESKUBE_PUBLISH --repo epheo/deskube --body true

Or Settings, Secrets and variables, Actions, Variables.
`gh variable delete DESKUBE_PUBLISH --repo epheo/deskube` turns it off.

Off, a tag runs every job but publish: it pushes its images, checks
them, renders the manifest and keeps it as the run's artifact
`release`, 14 days, and attests them. No GitHub release.
A public repository's attestations go to Sigstore's public log.
A tag pushed with it off is a rehearsal.

0.1.0 goes in two steps:

1. VERSION `0.1.0-rc.1`, its notes pointing at 0.1.0's. After merge,
   tag `v0.1.0-rc.1` with `DESKUBE_PUBLISH` unset: images, render and
   `release-verify.sh` run end to end on the runner, and publish no
   release. Read the run's summary and its artifact.
2. A one-line pull request, VERSION `0.1.0`. Then `DESKUBE_PUBLISH`
   true, and tag `v0.1.0`.

## Cutting a release

1. A pull request, reviewed and merged as any other:
   - `VERSION ?=` in the Makefile;
   - `docs/releases/<VERSION>.md`: what is in, and the upgrade notes,
     from the README's Upgrading sections.
   CI's `release` job checks that VERSION is semver, that its notes
   exist, and that the manifest renders pinned.
2. `DESKUBE_PUBLISH` is `true`.
3. Tag main's merged commit, and push the tag:

       git fetch origin
       git tag -a v0.1.0 -m "DeskuBe 0.1.0" origin/main
       git push origin v0.1.0

4. Watch the run: `gh run watch --repo epheo/deskube`.
5. Check what it published:

       gh release download v0.1.0 --repo epheo/deskube
       sha256sum -c SHA256SUMS

A version with a hyphen, `0.2.0-rc.1`, is published as a prerelease.

## What each job does

| Job | Checks or does | Publishes |
| --- | --- | --- |
| version | The tag's commit is on main; the tag is `v$(make version)`; the notes exist. Before any image is pushed. | Nothing. |
| images | `images.yaml`, called: builds the operator and the door, outputs their digests. | `ghcr.io/epheo/deskube:<VERSION>` and `deskube-door:<VERSION>`, with the variable off too. |
| manifest | `make build-installer` with those digests. `hack/release-verify.sh`: each image's labels name the tag's commit and the version, `<image>:<VERSION>` is the digest pinned, and the bridge resolves, as deskube-images built it. | The run's artifact. |
| attest | `actions/attest-build-provenance` on the two digests and `install.yaml`, once manifest has checked them. The only job with id-token and attestations write. | Three attestations: two on ghcr beside the images, all three in the repository's attestations and Sigstore's public log, with the variable off too. |
| publish | Only on a v tag, with `DESKUBE_PUBLISH` true, after attest. | The GitHub release `v<VERSION>`: `install.yaml`, `SHA256SUMS`, the notes. |

A tag builds its images once, in the release run: `images.yaml` no
longer runs on v tags.
A tag's images carry no `sha-` tag and no `latest`: their version
alone.
A second push of a tag waits for the run in progress: none is
cancelled.
Only a tag `v<semver>` starts a release: `v0.1.0`, `v0.2.0-rc.1`. Any
other tag, `vtest-door.3` say, starts no workflow at all.

## Test images of a branch

Before a branch merges, its images for a test cluster:

    gh workflow run images.yaml --repo epheo/deskube --ref <branch>

- It builds the branch's head, and pushes
  `ghcr.io/epheo/deskube:sha-<short>` and
  `ghcr.io/epheo/deskube-door:sha-<short>` alone: no branch tag, no
  `main`, no `latest`, no version.
- `<short>` is the first 7 characters of the commit, as `make deploy`
  takes it. The run's summary prints both digests.
- Then, from a checkout of that commit: `make deploy`, or
  `make deploy IMG=ghcr.io/epheo/deskube@sha256:<digest>`.
- The door runs from `--door-image`, a pinned default otherwise. To
  run the branch's door:

      oc -n deskube-system patch deployment deskube-controller-manager --type=json \
        -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--door-image=ghcr.io/epheo/deskube-door@sha256:<digest>"}]'

- GitHub dispatches a workflow only when main's copy has the trigger,
  and runs the branch's copy: branch from main once this is merged.
- Dispatched for a commit main has built, it pushes that commit's
  `sha-` tag again, onto another digest of the same source.
- A tag is no longer the way: it starts nothing.

## When a run fails

- Before publish: fix it on main, then delete the tag and tag again.
  The next run's images replace the version's image tags.

      git push --delete origin v0.1.0
      git tag -d v0.1.0

- A release already published is never replaced: publish fails. Delete
  it first, `gh release delete v0.1.0 --repo epheo/deskube`, then rerun
  the run's failed jobs.

## What CI checks without publishing

On every pull request and push to main, `ci.yaml`'s `release` job:

- VERSION is semver, and `docs/releases/<VERSION>.md` exists;
- `make build-installer` renders with placeholder digests, and its own
  checks pass: one image, the manager's; one `--door-image` and one
  `--bridge-image`; one CRD per file of `config/crd/bases`; every
  admission policy bound to deny;
- an operator image by tag is refused.

The registry checks run in the release only: they need the tag's own
images.

## Actions

Every action in `.github/workflows` is pinned by commit, its version in
a comment: the release path holds contents write and packages write,
and a tag moved on an action could push an image or a release.
To bump one, resolve the new version's tag in the action's own
repository, an annotated tag to its commit:

    gh api repos/<owner>/<repo>/git/ref/tags/<tag> --jq .object
    gh api repos/<owner>/<repo>/git/tags/<sha> --jq .object.sha   # when .object.type is tag

Then change the commit and the comment together.
Go tools come by `go install` at a version, checked by sum.golang.org.

## No OLM bundle

OLM carries neither of two things DeskuBe needs.

- The admission policies. ValidatingAdmissionPolicy and its binding
  are not kinds of a registry+v1 bundle. `operator-sdk generate bundle`
  drops all 18 without a word. Added by hand, `operator-sdk bundle
  validate` fails: "unsupported media type registry+v1 for bundle
  object". OLM's catalog operator fails an InstallPlan holding one.
- DeskuBe's RBAC. For every CRD a CSV owns, OLM makes ClusterRoles
  aggregated into the cluster's own: get, list and watch into `view`,
  create, update, patch and delete into `edit`, `*` into `admin`.
  `view` would read every pending VdiPairing PIN. `admin` would hold
  `seat` on pools, the verb only the manager may hold. Every OLM
  release, v0.46.0 the latest, does so. An OLMConfig switch,
  `features.roleAggregation`, merged on its main on 2026-11-23, in no
  release yet.

Until both change there is no bundle and no catalog image.

## Not yet

- Images carry no cosign signature: a node's signature policy, CRI-O's
  on OpenShift, reads signatures, not GitHub attestations.
- Images are built for linux/amd64 only.
- A release is not installed on a cluster before it is published.

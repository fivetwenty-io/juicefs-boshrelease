# Contributing to juicefs-boshrelease

Thank you for contributing. This document covers the development workflow, blob management, and the release process.

## Prerequisites

- [BOSH CLI](https://bosh.io/docs/cli-v2/) v7 or later

- Ruby and Bundler, for the template specs

- `tar`, `curl`, and `sha256sum` or `shasum` for `scripts/add-blob.sh`

- A BOSH director for integration testing

## Development Setup

Clone the repository and install the gems.

```bash
git clone https://github.com/fivetwenty-io/juicefs-boshrelease
cd juicefs-boshrelease
bundle install
```

## Adding or Updating Blobs

Blobs are not stored in git. The helper script downloads the JuiceFS binary, verifies it against upstream's `checksums.txt`, and registers it with the BOSH CLI, which updates `config/blobs.yml`.

```bash
scripts/add-blob.sh 1.4.2
```

The package expects exactly one JuiceFS archive, so remove the old blob with `bosh remove-blob` before you add a new version. Because the BOSH CLI needs `config/blobs.yml` to exist, a fresh clone starts with the file holding an empty mapping.

To upload blobs to the S3 blobstore, which requires `config/private.yml`, run these commands.

```bash
cp config/private.yml.example config/private.yml
# Edit config/private.yml with valid S3 credentials
bosh upload-blobs
```

`config/private.yml` is git-ignored and must never be committed.

## Creating a Dev Release

```bash
bosh create-release --force
bosh -e <your-director> upload-release
```

## Testing Template Changes

The template specs live under `spec/jobs`, and they run with `bundle exec rspec`. Run them after every template change. The lifecycle specs render the scripts and run them under bash with a fake curl, so they need bash and openssl on the machine.

Then build a dev release and deploy it, and run the `smoke-tests` errand. The specs cannot mount a file system, so a change to the mount job needs a real deploy on a stemcell.

## Creating a Final Release

Final releases are created by CI on tag push. See `docs/RELEASE.md`.

## Guidelines

- Keep changes focused on a single logical concern.

- Never put a secret on a command line, in a BPM manifest, or in a test fixture. Tests use placeholders such as `test-access-key-placeholder`.

- Update `CHANGELOG.md` with a summary of changes.

- Do not commit `config/private.yml`, `blobs/`, or `.dev_builds/`.

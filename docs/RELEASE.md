# Release Process

This document covers how to cut a new final release of juicefs-boshrelease.

## Prerequisites

- `bosh` CLI installed and in `PATH` (`bosh --version`)

- S3 blobstore credentials in `config/private.yml` (see `config/private.yml.example`)

- Git configured with push access to the release repository

- GitHub repository secrets `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` set

`config/private.yml` is git-ignored, and it must contain the following.

```yaml
---
blobstore:
  provider: s3
  options:
    access_key_id: YOUR_ACCESS_KEY_ID
    secret_access_key: YOUR_SECRET_ACCESS_KEY
```

## Steps

### Step 1: Fetch the upstream JuiceFS binary

Run the helper script from the release root.

```bash
scripts/add-blob.sh 1.4.2
```

The script takes one argument, the JuiceFS version without the leading `v`. It downloads the linux-amd64 archive from the JuiceFS GitHub releases, verifies its SHA-256 checksum against upstream's `checksums.txt` file, and registers the blob in the local blob cache and `config/blobs.yml`. It refuses to register the blob when upstream publishes no checksum for it or when the checksum does not match.

Remove the previous JuiceFS blob with `bosh remove-blob` before you add the new one, because the package and the release workflow both expect exactly one JuiceFS archive.

### Step 2: Upload blobs to S3

```bash
bosh upload-blobs
```

This pushes the locally cached blob to the S3 blobstore declared in `config/final.yml`, and it updates `config/blobs.yml` with the blobstore `object_id` and SHA.

### Step 3: Create the final release

```bash
bosh create-release --final --version X.Y.Z
```

Replace `X.Y.Z` with the release version, such as `0.1.0`. This version is independent of the upstream JuiceFS version, and we use [semantic versioning](https://semver.org/) for it.

The command does three things.

1. It finalizes all packages and jobs into `.final_builds/`.

2. It writes `releases/juicefs/juicefs-X.Y.Z.yml`, which is the release manifest.

3. It updates `releases/juicefs/index.yml`.

### Step 4: Commit release artifacts

```bash
git add config/blobs.yml releases/juicefs/juicefs-X.Y.Z.yml releases/juicefs/index.yml
git commit -m "Release X.Y.Z"
```

Do not commit `config/private.yml` or `blobs/` directory contents.

### Step 5: Tag and push

```bash
git tag vX.Y.Z
git push origin main
git push origin vX.Y.Z
```

The `vX.Y.Z` tag push triggers the CI release workflow (`.github/workflows/release.yml`).

### Step 6: CI takes over

The GitHub Actions workflow takes these steps.

1. It installs the `bosh` CLI.

2. It reconstructs `config/private.yml` from repository secrets.

3. It re-downloads the JuiceFS binary named in `config/blobs.yml`, verifies it against upstream's `checksums.txt` and the digest in `config/blobs.yml`, and re-runs `bosh upload-blobs`.

4. It runs `bosh create-release --final --version X.Y.Z` to produce the release manifest.

5. It runs `bosh create-release <manifest> --tarball juicefs-X.Y.Z.tgz` to produce a self-contained tarball.

6. It computes a SHA-256 checksum of the tarball.

7. It commits the updated `releases/juicefs/` index back to `main`.

8. It creates a GitHub Release with the tarball and checksum as attached assets.

## Updating the JuiceFS Binary Version

When a new upstream JuiceFS version is available, we follow these steps.

1. Remove the current blob with `bosh remove-blob juicefs/juicefs-OLD_VERSION-linux-amd64.tar.gz`.

2. Run `scripts/add-blob.sh NEW_VERSION`.

3. Read the upstream release notes for changes to `format`, `config`, `mount`, `gateway`, or `webdav` flags, and compare them with `juicefs COMMAND --help`. The templates pass `--no-agent`, `--no-usage-report`, `--metrics`, `--cache-dir`, `--cache-size`, `--buffer-size`, and `--no-bgjob`.

4. Build a dev release, deploy it, and run the `smoke-tests` errand.

5. Update the version references in `README.md` and add a `CHANGELOG.md` entry.

6. Run `bosh upload-blobs`.

7. Create a new final release following Steps 3 to 6 above.

## Required Repository Secrets

| Secret | Description |
|--------|-------------|
| `AWS_ACCESS_KEY_ID` | S3 blobstore access key |
| `AWS_SECRET_ACCESS_KEY` | S3 blobstore secret access key |

# The OCFP JuiceFS Release

This page describes how `juicefs-ocfp` differs from `cloudfoundry/juicefs-release`, how our jobs find the volume, how a deploy starts, how we test, and how we cut a release. The release overview, the quick start, and the property tables are in `README-OCFP.md`.

## How the Repository Relates to Upstream

The `main` branch is upstream's history with a linear stack of our patches on top. We never merge, so every update rebases the stack onto `upstream/main`, and a patch that upstream has merged drops out by its patch ID. Because `main` is rebased, it moves under anyone who follows it. The legacy branch `legacy/juicefs-0.1` and the tag `v0.1.0` keep the history of release 0.1.0 reachable.

The stack has five layers, from the bottom up.

- Upstream pull request branches
  Patches that we offered upstream, which live on the fork `fivetwenty-io/juicefs-release` as clean branches.

- Proof-of-concept commits
  These are fixes that have no pull request branch yet.

- New upstream-able patches
  These are the JuiceFS 1.4.2 bump, the launcher's format options, encryption at rest, the metadata backup interval, and `--no-agent` on format and config.

- OCFP-only changes to upstream files
  These are the `all_squash` default of `2000:2000` on the volume driver and the metrics address of the mount.

- OCFP-only additions
  These are the release rename, the blob mirror and sync scripts, our three jobs, our rspec harness, our sample manifests, and these documents.

Our patches also edit upstream's `README.md`, `AGENTS.md`, and `deployment/runtime-configs/README.md`, so a rebase can conflict in any of those three files. The rest of `deployment/` stays as upstream wrote it.

## How the Jobs Find the Volume

The gateway, WebDAV, and smoke-tests jobs consume the `juicefs_mount` link under the consumer name `juicefs_volume`, which is the name that upstream's volume driver uses. In a deployment the provider is upstream's `juicefs-volume` job, which formats the volume when `juicefs.volume.initialize` is true, mounts it, and publishes `juicefs.volume.name`, `juicefs.volume.mount_point`, `juicefs.metadata`, `juicefs.storage`, and `juicefs.encryption.passphrase`.

```mermaid
flowchart LR
  subgraph juicefs["juicefs instance group"]
    V["juicefs-volume<br/>formats and mounts"]
    G["juicefs-gateway<br/>bpm"]
    W["juicefs-webdav<br/>bpm"]
    B["juicefs-broker<br/>CF volume service only"]
  end
  S["smoke-tests errand"]
  D["juicefs-volume-driver<br/>Diego cells"]
  V -- "juicefs_mount" --> G
  V -- "juicefs_mount" --> W
  V -- "juicefs_mount" --> B
  V -- "juicefs_mount" --> S
  V -- "juicefs_mount, shared" --> D
```

Each of our jobs uses the link when it gives a value, and falls back to its own property of the same name when it does not. The rule applies to each property on its own, so a link that supplies the metadata hash but no object store CA leaves the CA to the job's `juicefs.storage` property. A job in another deployment either consumes the shared link with `from: juicefs_mount, deployment: <name>`, or sets the properties and needs no link at all.

### What a consumer takes from the link

| Need | Source | How our job uses it |
|------|--------|---------------------|
| Metadata URL | `juicefs.metadata` type, host, port, database, user, and options | The template builds `postgres://USER:@HOST:PORT/DB?OPTIONS` or `mysql://USER:@(HOST:PORT)/DB?OPTIONS`, which are the strings the launcher builds, and the run script passes the URL on the command line |
| Metadata password | `juicefs.metadata.password` | `META_PASSWORD` in `config/env.sh`, and the template fails when it is empty |
| Object store CA | `juicefs.storage.ca_cert` | Pre-start builds a bundle from the stemcell trust store and this CA, and `SSL_CERT_FILE` points at it |
| Encryption passphrase | `juicefs.encryption.passphrase` | `JFS_RSA_PASSPHRASE` in `config/env.sh` |
| Volume name | `juicefs.volume.name` | The volume name in the error messages, and the S3 bucket name that the smoke test uses when `smoke_tests.gateway.bucket` is empty |
| Instance addresses | The link's instances | The smoke-test target addresses, unless the errand sets its own |

The jobs read no object store keys, because a JuiceFS client reads them from the metadata engine. The templates support PostgreSQL and MySQL only, and they refuse any other `juicefs.metadata.type`, any `password=` in the options, and a metadata block that lacks a host, user, or database. They do not support the Azure PostgreSQL proxy or managed identity storage, because those paths need launcher environment handling that our templates do not copy.

### Consequences we accept

- Every gateway VM also carries the FUSE mount
  `juicefs-volume` always mounts, so the gateway VM runs one more JuiceFS client. The noble stemcell has `/dev/fuse`, and a root FUSE mount works there.

- The mount owns the background jobs
  Upstream's `juicefs-volume` turns the background jobs on by default. Our gateway and WebDAV jobs leave them off, and the kit sets `juicefs.volume.backup_meta` on the mount to keep the metadata backups. Scaling the `juicefs` group past one instance needs a decision about which instance holds the background jobs, because the volume job turns them on for every instance.

- The gateway can start before the volume exists
  See the next section.

## How a Deploy Starts

Upstream's `juicefs-volume` formats the volume inside its monit start, not in pre-start. Every pre-start finishes before monit starts any process, so on a first deploy the gateway and WebDAV processes can run before the format has finished. The wait therefore lives in each job's `bin/run`, which is the process bpm starts.

The run script sources the environment file and then runs `juicefs --no-agent status` against the metadata URL. When the command succeeds, the script execs the server. When it fails, the script sleeps five seconds and tries again, until `volume_wait_secs` passes, and then it prints one line that names the volume and the exit code and exits with status 1. Each attempt has a 30-second limit, and the script discards the output of `status`, because the output names object store settings.

The post-start script keeps polling the server until `post_start.timeout_secs` runs out. Its default of 300 seconds is above the default wait of 180 seconds, and a deployment that raises the wait raises the post-start timeout with it.

## Flags Every Process Gets

Every client process runs with `--no-agent`, which stops the pprof listener on port 6060, and with an explicit `--metrics` address, because the upstream default of 9567 collides when more than one client shares a VM. The gateway keeps 9567, WebDAV keeps 9568, and the mount needs its own port, which the sample manifest sets to 9569. The gateway and WebDAV commands also get `--no-usage-report`.

## The Gateway

The gateway is the MinIO server code that JuiceFS embeds. It presents the whole volume as one bucket, named after the volume, and it accepts only the one credential pair that we set.

The embedded server has no certificate flag, and it reads `public.crt` and `private.key` from `$HOME/.minio/certs`. The job therefore sets `HOME` to its own data directory and installs the pair there at pre-start. When we set both `juicefs.gateway.tls.certificate` and `juicefs.gateway.tls.key`, the port speaks HTTPS only, and setting just one of them fails the template render.

The post-start script polls `/minio/health/ready` and then signs a ListBuckets request with the gateway credentials. The health endpoint answers 200 as soon as the listener runs, so it proves only that the process is up. The signed request proves that the gateway reaches the metadata engine and checks credentials.

## Smoke Tests

The errand checks only what its properties turn on. The gateway check probes `/minio/health/ready` on every gateway address, and then it writes, reads, verifies, and deletes one object through the first address. The WebDAV check does the same with PUT, GET, and DELETE. The mount check writes and removes one file under `smoke_tests.mount.path`, which must exist on the VM that runs the errand.

The errand computes AWS Signature Version 4 in bash with openssl and curl, and it feeds both the HMAC and the request headers to the tools on standard input, so neither the keys nor the signature ever appears on a command line.

## Testing

Four suites cover the release, and we run all of them before we push.

| Suite | Command | Covers |
|-------|---------|--------|
| Upstream's template tests | `ruby tests/render_templates.rb` | Upstream's jobs |
| Our job specs | `bundle exec rspec` | The gateway, WebDAV, and smoke-tests jobs, including their scripts run under bash with a fake curl and a fake juicefs |
| The deployment tests | `(cd deployment/tests && go test -count=1 ./...)` | Upstream's manifests and ops files |
| The Go tests | `scripts/test-go` | The launcher, the broker, the driver, and the other Go modules. The script needs Linux. |

Our rspec specs render each template with bosh-template, and they check that no secret reaches a command line. The lifecycle specs run the rendered scripts, with a `juicefs` stand-in that fails `status` until a chosen call, so they prove the wait for the volume. A spec cannot mount a file system, so a change to the mount needs a deploy on a real stemcell.

## Releasing

### Dev releases

```bash
git submodule update --init --recursive
bosh create-release --force --tarball /tmp/juicefs-ocfp-dev.tgz
```

The build needs Go 1.25 and the Go module proxy, because `pre_packaging` runs `go mod vendor`. The BOSH CLI fetches upstream's vendored packages, `golang-1.25-linux` and `nginx_webdav`, by the blob IDs in `.final_builds/`, and `config/final.yml` points it at our bucket. `scripts/mirror-upstream-blobs` copies any blob that our bucket lacks from upstream's public bucket under the same ID, and it reads credentials from the environment or from `config/private.yml`.

### Staying current with upstream

`scripts/sync-upstream` fetches upstream and the fork, rebases `main` onto `upstream/main`, runs all four test suites, mirrors the blobs, builds a dev release, and pushes `main` with `--force-with-lease`. On a system other than Linux, it runs the Go tests in a Docker container. It stops at the first failure.

### Final releases

We keep final release records only on tagged commits that are not on `main`, because upstream's release workflow commits the same `.final_builds` and `releases/` files, and records on `main` would conflict on almost every rebase. To cut release X.Y.Z, we check out the tip of `main` in detached HEAD, run `scripts/mirror-upstream-blobs`, and run `bosh create-release --final --version X.Y.Z --tarball juicefs-ocfp-X.Y.Z.tgz`.

We then commit `.final_builds` and `releases/juicefs-ocfp/` on that detached commit, tag it `vX.Y.Z`, push only the tag, and attach the tarball to a GitHub release. The next release lacks the earlier records, so the CLI uploads our changed packages again under new blob IDs, which costs only bucket space.

Release 0.1.0 of the old `juicefs` release stays where it was. The tag `v0.1.0` and its GitHub release asset `juicefs-0.1.0.tgz` still work for every environment pinned to it, and the new release name starts at 0.2.0.

## Deploying Without Genesis

The sample manifest deploys the release straight from the BOSH CLI.

1. Upload the cloud config
   `manifests/ocfp/cloud-config.yml` provides the `juicefs` VM type, the `juicefs` network, and the `default` network that the manifest and its ops files use. The release keeps no state on the VM, so there is no disk type. We edit the `cloud_properties` for our IaaS first, and the inline comments show several.

2. Upload the releases and the stemcell
   We build and upload the dev release as in the quick start, upload the bpm release that the manifest pins, and upload an ubuntu-noble stemcell.

3. Write a vars file
   The file holds the metadata hash, the storage hash, and the gateway user, as the quick start shows. It contains secrets, so we keep it out of git.

4. Deploy and verify
   `bosh -d juicefs deploy manifests/ocfp/juicefs.yml -l vars.yml` deploys it, with `-o` for each ops file we want. When every instance reports running, `bosh -d juicefs run-errand smoke-tests` checks the gateway, and WebDAV when its ops file is on.

A stop of the volume job waits up to `juicefs.volume.stop_timeout` seconds, which is 120 by default, for the client to flush and unmount, so a deploy that restarts it can take that long. Applications that write to the mount should stop first.

## Changes Since Release 0.1.0

### Jobs

- `juicefs-volume` and `juicefs-mount` of release 0.1.0 are gone
  Upstream's `juicefs-volume` replaces both. It formats, mounts, and provides the link, and its mount is always on.

- `juicefs-gateway`, `juicefs-webdav`, and `smoke-tests` consume `juicefs_mount`
  They consume it under the name `juicefs_volume`, and the release 0.1.0 `juicefs` link type is gone.

- The gateway leaves the background jobs off by default
  The default of `juicefs.gateway.background_jobs` changed from true to false, because the mount owns them.

- The start waits for the volume
  `juicefs.gateway.volume_wait_secs` and `juicefs.webdav.volume_wait_secs` are new, and the post-start timeouts rose from 120 to 300 seconds.

- The package is built from source
  The `juicefs` package builds JuiceFS 1.4.2 on the compile VM, and the official static binary and its blob are gone.

### Properties

| Release 0.1.0 | Now |
|---------------|-----|
| `juicefs.volume_name` | `juicefs.volume.name` |
| `juicefs.meta_url` | The `type`, `host`, `port`, `database`, `user`, and `options` keys of `juicefs.metadata` |
| `juicefs.meta_password` | `juicefs.metadata.password` |
| `juicefs.ca` | `juicefs.storage.ca_cert` |
| `juicefs.storage`, `juicefs.bucket`, `juicefs.access_key`, `juicefs.secret_key` | The `type`, `bucket`, `access_key`, and `secret_key` keys of `juicefs.storage`, set on `juicefs-volume` |
| `juicefs.block_size`, `juicefs.compress`, `juicefs.hash_prefix` | `juicefs.volume.block_size_kib`, `juicefs.volume.compression`, `juicefs.volume.hash_prefix` |
| `juicefs.trash_days`, `juicefs.capacity`, `juicefs.inodes` | `juicefs.volume.trash_days`, `juicefs.volume.capacity_gib`, `juicefs.volume.inodes` |
| `juicefs.upload_limit`, `juicefs.download_limit` | `juicefs.volume.upload_limit_mbps`, `juicefs.volume.download_limit_mbps` |
| `juicefs.encryption.rsa_key`, `algo`, `passphrase` | The same names, now on upstream's `juicefs-volume` |
| `juicefs.format_options` | Removed, because the launcher validates every input |
| `juicefs.mount.point`, `juicefs.mount.metrics_address`, `juicefs.mount.stop_timeout_secs`, `juicefs.mount.background_jobs`, `juicefs.mount.backup_meta` | `juicefs.volume.mount_point`, `juicefs.volume.metrics_address`, `juicefs.volume.stop_timeout`, `juicefs.volume.background_jobs`, `juicefs.volume.backup_meta` |
| `juicefs.mount.read_only`, `subdir`, `writeback`, `cache_size`, `buffer_size`, `extra_options`, and `post_start.timeout_secs` | No counterpart, because upstream's mount takes none of them |

Two defaults differ from release 0.1.0. Upstream's trash retention is 0 days where ours was 1, and the launcher applies it on every start, so a deployment must set `juicefs.volume.trash_days` explicitly to keep the trash on an existing volume. Upstream's compression default is `lz4` where ours was `none`, and a mismatch on an existing volume only logs one line.

### Metadata engines

PostgreSQL and MySQL are the only supported metadata engines, which matches upstream. A volume on Redis, SQLite, or any other engine cannot move to this release.

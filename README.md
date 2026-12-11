# juicefs-boshrelease

A BOSH release for [JuiceFS Community Edition](https://github.com/juicedata/juicefs), a POSIX file system that keeps file data in an object store and file metadata in a database.

## Overview

This release deploys JuiceFS 1.4.2. It packages the pre-built linux-amd64 binary from the official JuiceFS GitHub releases, so the package needs no compiler and runs the same on every stemcell.

JuiceFS has no server of its own. A volume is a name in a metadata engine, such as PostgreSQL, MySQL, or Redis, plus a bucket in an object store, such as RustFS, MinIO, or any S3-compatible service. Clients do the work. This release therefore ships one job that creates the volume, three jobs that run clients, and an errand that tests them, and none of them stores data on the VM.

The release runs on the Ubuntu Noble (24.04) stemcell, and the manifests target it. We have not run it on Resolute, although `manifests/ops/resolute.yml` switches the stemcell and pins a compatible bpm for anyone who wants to try it.

The metadata engine and the object store are not part of this release. We deploy them separately, and we give this release their addresses and credentials. We recommend a PostgreSQL service for metadata and our RustFS release for the object store.

## Features

- **Volume creation**

  The `juicefs-volume` job formats the volume on every start with `format --no-update`, which leaves an existing volume alone, and then applies the settings that can change later, such as quotas and trash retention. It holds the object store keys, and no other job does.

- **S3 gateway**

  The `juicefs-gateway` job serves the volume as one S3 bucket on port 9000, with optional TLS.

- **WebDAV server**

  The `juicefs-webdav` job serves the volume over WebDAV on port 9007 with basic authentication and optional TLS.

- **FUSE mount**

  The `juicefs-mount` job mounts the volume on the VM. It colocates on any other deployment, and it needs only the metadata URL and password.

- **Link or plain properties**

  The volume job provides a `juicefs` link, and the client jobs read the volume name, the metadata URL, and the metadata password from it. Without a link, each client job reads the same values from its own properties.

- **Secrets stay off command lines**

  Every secret reaches JuiceFS through an environment variable that a rendered file sets. No secret appears in an argument list or in a BPM manifest, and the metadata URL never holds a password.

- **Smoke-tests errand**

  The errand writes, reads, and deletes one object through the gateway, one file through WebDAV, and one file under a local mount.

## Requirements

| Requirement | Minimum |
|-------------|---------|
| Stemcell | ubuntu-noble (24.04) |
| BOSH director | v271 or later |
| bpm release | 1.4.22 on noble, 1.4.41 on resolute |
| Metadata engine | PostgreSQL, MySQL, Redis, or another engine that JuiceFS supports, reachable from every client |
| Object store | Any store that JuiceFS supports, reachable from every client |
| FUSE | The `/dev/fuse` device on every VM that runs `juicefs-mount` |

The bpm pins matter. bpm 1.4.31 cannot start any process on a cgroup v2 stemcell such as Noble, and bpm releases older than 1.4.41 do not compile on Resolute.

## Quick Start

### Prerequisites

We need the BOSH CLI v7 or later, a director with a noble stemcell, a metadata engine, and an object store where we have access to a bucket.

### Fetch blobs

The release stores the JuiceFS binary as a blob. This script downloads it from the upstream release, checks it against the upstream `checksums.txt`, and registers it.

```bash
scripts/add-blob.sh 1.4.2
```

### Create a dev release

```bash
bosh create-release --force
bosh -e <your-director> upload-release
```

### Deploy

The sample manifest deploys one instance that runs the volume job and the gateway. It expects these variables in a vars file or in CredHub.

| Variable | Meaning |
|----------|---------|
| `juicefs_meta_url` | Metadata URL with no password, such as `postgres://juicefs@10.0.20.5:5432/juicefs` |
| `juicefs_meta_password` | Password of the metadata user |
| `juicefs_bucket` | Bucket URL, such as `https://10.0.30.5:9000/juicefs` |
| `juicefs_access_key` | Object store access key |
| `juicefs_secret_key` | Object store secret key |
| `juicefs_gateway_root_user` | The S3 access key that the gateway accepts |

The director generates `juicefs_gateway_root_password`.

```bash
bosh update-cloud-config manifests/cloud-config.yml
bosh -d juicefs deploy manifests/juicefs.yml -l vars.yml
```

The ops files change the sample in these ways.

- `manifests/ops/webdav.yml`
adds the WebDAV server and its check.

- `manifests/ops/mount.yml`
mounts the volume on the same instance.

- `manifests/ops/gateway-tls.yml`
serves the gateway over TLS with generated certificates.

- `manifests/ops/standalone.yml`
moves the deployment to the `default` network for bosh-lite.

- `manifests/ops/resolute.yml`
switches to the Resolute stemcell and bpm 1.4.41.

- `manifests/ops/mount-on-another-deployment.yml`
shows the mount job on an unrelated deployment with plain properties and no link.

### Run smoke tests

```bash
bosh -d juicefs run-errand smoke-tests
```

## Properties

The job specs under `jobs/*/spec` document every property. These tables list the ones that most deployments touch.

### Shared by all jobs

The volume job needs these. The client jobs take them from the link, and fall back to the property of the same name when no link exists.

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.volume_name` | none | Volume name, 3 to 63 lowercase letters, digits, and hyphens |
| `juicefs.meta_url` | none | Metadata URL, with no password in it |
| `juicefs.meta_password` | empty | Metadata password |
| `juicefs.ca` | empty | CA of the object store certificate |
| `juicefs.encryption.passphrase` | empty | Passphrase of the volume's RSA key |

### juicefs-volume

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.storage` | `s3` | Object store type |
| `juicefs.bucket` | none | Bucket URL |
| `juicefs.access_key` | empty | Object store access key |
| `juicefs.secret_key` | empty | Object store secret key |
| `juicefs.block_size` | 4096 | Block size in KiB, fixed at first format |
| `juicefs.compress` | `none` | `none`, `lz4`, or `zstd`, fixed at first format |
| `juicefs.hash_prefix` | false | Hash prefix on object names, fixed at first format |
| `juicefs.trash_days` | 1 | Trash retention, applied on every start |
| `juicefs.capacity` | 0 | Quota in GiB, applied on every start |
| `juicefs.inodes` | 0 | Quota on files, applied on every start |
| `juicefs.upload_limit` | 0 | Upload limit in Mbps |
| `juicefs.download_limit` | 0 | Download limit in Mbps |
| `juicefs.encryption.rsa_key` | empty | PEM key for encryption at rest |
| `juicefs.encryption.algo` | `aes256gcm-rsa` | Encryption algorithm |
| `juicefs.format_options` | `[]` | Extra arguments for `format` |

### juicefs-gateway

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.gateway.root_user` | none | S3 access key, at least 3 characters |
| `juicefs.gateway.root_password` | none | S3 secret key, at least 8 characters |
| `juicefs.gateway.port` | 9000 | S3 port |
| `juicefs.gateway.metrics_address` | `127.0.0.1:9567` | Metrics address |
| `juicefs.gateway.tls.certificate` and `key` | empty | TLS pair, both or neither |
| `juicefs.gateway.tls.ca` | empty | CA for the post-start probe |
| `juicefs.gateway.background_jobs` | true | Run the trash, garbage collection, and backup tasks |
| `juicefs.gateway.cache_size` | 1024 | Cache size in MiB |

### juicefs-webdav

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.webdav.user` and `password` | none | Basic authentication, required unless `allow_anonymous` is true |
| `juicefs.webdav.port` | 9007 | WebDAV port |
| `juicefs.webdav.metrics_address` | `127.0.0.1:9568` | Metrics address |
| `juicefs.webdav.tls.certificate` and `key` | empty | TLS pair, both or neither |
| `juicefs.webdav.background_jobs` | false | Run the background tasks |

### juicefs-mount

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.mount.point` | `/var/vcap/data/juicefs-mount/mnt` | Where the volume appears |
| `juicefs.mount.metrics_address` | `127.0.0.1:9569` | Metrics address |
| `juicefs.mount.read_only` | false | Mount read-only |
| `juicefs.mount.subdir` | empty | Mount only this sub-directory |
| `juicefs.mount.writeback` | false | Acknowledge writes from the local cache |
| `juicefs.mount.background_jobs` | false | Run the background tasks |
| `juicefs.mount.stop_timeout_secs` | 120 | How long a stop waits after TERM |

## Secrets

JuiceFS reads its secrets from environment variables, and this release sets them in a rendered file for each job. The file is `config/env.sh`, and the job's `bin/run` script or `ctl` script sources it just before it starts JuiceFS. BOSH renders the file as root and the vcap group, and the mount job tightens it to root alone at pre-start. The BPM manifest carries no secret.

| Variable | Set by | Meaning |
|----------|--------|---------|
| `META_PASSWORD` | all jobs that open the volume | Metadata password |
| `ACCESS_KEY`, `SECRET_KEY` | the volume job | Object store keys, stored in the metadata engine by `format` and `config` |
| `MINIO_ROOT_USER`, `MINIO_ROOT_PASSWORD` | the gateway and the smoke-tests errand | Gateway S3 credentials |
| `WEBDAV_USER`, `WEBDAV_PASSWORD` | the WebDAV job and the errand | WebDAV credentials |
| `JFS_RSA_PASSPHRASE` | all jobs that open an encrypted volume | Passphrase of the RSA key |

The upstream client stores the object store keys in the metadata engine, so the client jobs never need them. We therefore deliver them to the volume job alone.

There is one limit that we want to state plainly. Upstream applies `META_PASSWORD` only for PostgreSQL and MySQL metadata URLs. For Redis we also export `REDIS_PASSWORD`, which Redis URLs read. For any other engine, the password must travel another way, and the template refuses a URL that carries one. A PostgreSQL or MySQL URL still needs a user name before the at sign, because upstream inserts the password after it.

## The Gateway

The gateway is the MinIO server code that JuiceFS embeds. It presents the whole volume as one bucket, named after the volume, and it accepts only the one credential pair that we set.

The gateway can serve TLS. We confirmed from the v1.4.2 source and by running the binary that the embedded server has no certificate flag, and that it reads `public.crt` and `private.key` from `$HOME/.minio/certs`. The job therefore sets `HOME` to its own data directory and installs the pair there at pre-start. When we set both `juicefs.gateway.tls.certificate` and `juicefs.gateway.tls.key`, the port speaks HTTPS only, and a plain HTTP request earns a 400 response. Setting just one of them fails the template render.

The post-start script polls `/minio/health/ready`, and then it signs a ListBuckets request with the gateway credentials. The health endpoint answers 200 as soon as the listener runs, so it proves only that the process is up. The signed request proves that the gateway reaches the metadata engine and checks credentials. When the gateway listens on a wildcard address, the probe dials the loopback address.

## Background Jobs

Every JuiceFS client can run the volume's background jobs, which are the trash expiry, the cleanup of leaked objects, and the metadata backup. Upstream expects one client to do this for each volume. The gateway therefore has `background_jobs` on by default, and the WebDAV and mount jobs have it off. We should keep exactly one client per volume with it on, and we should turn it on in a different job if we remove the gateway.

## FUSE Mounts

The mount job runs under monit, not BPM, because mounting needs root and BPM would hide the mount from the rest of the VM. Pre-start fails the deploy when `/dev/fuse` is missing. The control script clears a stale mount left by a client that died, and then it replaces itself with `juicefs mount` in the foreground.

On stop, the script sends TERM and waits up to `juicefs.mount.stop_timeout_secs`, which defaults to 120 seconds. Upstream forces an exit 30 seconds after TERM, so a longer wait lets the client flush staged blocks and unmount cleanly. When the process outlives the wait, the script unmounts lazily and sends KILL. The monit stop timeout is 300 seconds, so the timeout property may not exceed 240.

The data cache lives under `/var/vcap/data/juicefs-mount/cache`, and the mount point defaults to `/var/vcap/data/juicefs-mount/mnt`.

## Flags Every Process Gets

Every client process runs with `--no-agent`, which stops the pprof listener on port 6060, and with an explicit `--metrics` address, because the upstream default of 9567 would collide when more than one client shares a VM. The gateway, WebDAV, and mount commands also get `--no-usage-report`.

Two commands behave differently. `format` and `config` do not accept `--no-usage-report`, and they do not send a usage report, because upstream starts the report only in the mount, gateway, and WebDAV code. We pass `--no-agent` to them as a global flag, which upstream accepts anywhere on the command line.

## Architecture

```mermaid
flowchart LR
  subgraph vm["juicefs instance group"]
    volume["juicefs-volume\nformat, then config"]
    gateway["juicefs-gateway\nS3 on 9000"]
    webdav["juicefs-webdav\nWebDAV on 9007"]
    mount["juicefs-mount\nFUSE mount"]
  end
  volume -. juicefs link .-> gateway
  volume -. juicefs link .-> webdav
  volume -. juicefs link .-> mount
  meta[("Metadata engine")]
  store[("Object store")]
  volume --> meta
  volume --> store
  gateway --> meta
  gateway --> store
  webdav --> meta
  webdav --> store
  mount --> meta
  mount --> store
  client["S3 clients"] --> gateway
  dav["WebDAV clients"] --> webdav
```

## Packages

| Package | Contents |
|---------|----------|
| `juicefs` | The `juicefs` binary from the upstream linux-amd64 archive |

## Smoke Tests

The errand checks only what its properties turn on. The gateway check probes `/minio/health/ready` on every gateway address. It then writes, reads, verifies, inspects the headers of, and deletes one object through the first address, and it confirms the object is gone. The WebDAV check does the same with PUT, GET, and DELETE. The mount check writes and removes one file under `smoke_tests.mount.path`, and that path must exist on the VM that runs the errand.

The errand computes AWS Signature Version 4 in bash with openssl and curl, and it feeds both the HMAC and the request headers to the tools on standard input, so neither the keys nor the signature appear on a command line.

## Release Process

See `docs/RELEASE.md`. The tag-driven workflow in `.github/workflows/release.yml` verifies the blob against upstream's checksums, creates the final release, and publishes the tarball.

## Contributing

See `CONTRIBUTING.md`. Run `bundle exec rspec` after every template change.

## License

Apache License 2.0. See `LICENSE`.

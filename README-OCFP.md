# juicefs-ocfp

A BOSH release of [JuiceFS Community Edition](https://github.com/juicedata/juicefs), a POSIX file system that keeps file data in an object store and file metadata in a database. We build it on the history of [cloudfoundry/juicefs-release](https://github.com/cloudfoundry/juicefs-release), so everything that release ships is here, and a small stack of our own patches and jobs sits on top. Upstream's own `README.md`, `AGENTS.md`, and `deployment/` directory still describe the jobs that come from upstream, with additions for our patches, and this file and `docs/ocfp.md` describe the jobs that we add.

## Overview

JuiceFS has no server of its own. A volume is a name in a metadata engine, which here is PostgreSQL or MySQL, plus a bucket in an object store such as RustFS or any S3-compatible service. Clients do the work, and none of them keeps data on the VM. This release deploys JuiceFS 1.4.2, which the compile VM builds from source with the vendored Go toolchain, so each stemcell compiles its own binary.

Upstream's `juicefs-volume` job formats the volume, mounts it through FUSE, and publishes the settings that every other job needs through a `juicefs_mount` link. We add an S3 gateway, a WebDAV server, and a smoke-test errand that consume that link, and we add a set of patches to upstream's launcher. The patches add format options, encryption at rest, a metadata backup interval, a metrics address, and a few fixes for the stop and start of the mount.

The metadata engine and the object store are not part of this release. We deploy them separately, and we give this release their addresses and credentials. We recommend a PostgreSQL service for metadata and our RustFS release for the object store.

## Jobs

| Job | Origin | Purpose |
|-----|--------|---------|
| `juicefs-volume` | Upstream, with our patches | Formats the volume, mounts it through FUSE under monit, and provides the `juicefs_mount` link |
| `juicefs-gateway` | Ours | Serves the volume over the S3 API under bpm |
| `juicefs-webdav` | Ours | Serves the volume over WebDAV with basic authentication under bpm |
| `smoke-tests` | Ours | Errand that writes, reads, and deletes one object, one WebDAV file, and one file on a mount |
| `juicefs-broker`, `juicefs-volume-driver`, `register-broker`, `deregister-broker` | Upstream | The Cloud Foundry volume service |
| `format-volume`, `juicefs-acceptance-tests`, `verify-backends`, `blobstore`, `azure-postgres-auth-proxy` | Upstream | Not used by our deployments, and they ship with the release |

## Requirements

| Requirement | Minimum |
|-------------|---------|
| Stemcell | ubuntu-noble (24.04) |
| BOSH director | v271 or later |
| bpm release | 1.4.22 on noble, 1.4.41 on resolute |
| Metadata engine | PostgreSQL or MySQL, reachable from every client |
| Object store | An S3-compatible store, reachable from every client |
| FUSE | The `/dev/fuse` device on every VM that runs `juicefs-volume` |

The bpm pins matter. bpm 1.4.31 cannot start any process on a cgroup v2 stemcell such as noble, and bpm releases older than 1.4.41 do not compile on resolute.

## Architecture

```mermaid
flowchart LR
  subgraph vm["juicefs instance group"]
    volume["juicefs-volume<br/>formats and mounts"]
    gateway["juicefs-gateway<br/>S3 on 9000"]
    webdav["juicefs-webdav<br/>WebDAV on 9007"]
  end
  smoke["smoke-tests errand"]
  meta[("Metadata engine")]
  store[("Object store")]
  volume -- "juicefs_mount link" --> gateway
  volume -- "juicefs_mount link" --> webdav
  volume -- "juicefs_mount link" --> smoke
  volume --> meta
  volume --> store
  gateway --> meta
  gateway --> store
  webdav --> meta
  webdav --> store
  s3["S3 clients"] --> gateway
  dav["WebDAV clients"] --> webdav
```

## Quick Start

We need the BOSH CLI v7 or later, Go 1.25 with access to the Go module proxy, a director with a noble stemcell, a metadata engine, and an object store with a bucket.

### Create a dev release

The release builds JuiceFS from the `src/juicefs` submodule, and its `pre_packaging` script runs `go mod vendor` on the machine that builds the release, so we check out the submodules and have Go on the path first.

```bash
git submodule update --init --recursive
bosh create-release --force
bosh -e <your-director> upload-release
```

### Deploy

The sample manifest deploys one instance that runs the volume job and the gateway, with the smoke-tests errand beside it. It expects these variables in a vars file or in CredHub.

| Variable | Meaning |
|----------|---------|
| `juicefs_metadata` | A hash with `type` (`postgres` or `mysql`), `host`, `port`, `database`, `user`, and `password` |
| `juicefs_storage` | A hash with `type` (`s3`), `bucket` (the bucket URL), `access_key`, `secret_key`, and `ca_cert` |
| `juicefs_gateway_root_user` | The S3 access key that the gateway accepts |

The director generates `juicefs_gateway_root_password`. A vars file looks like this, with real values in place of the placeholders.

```yaml
juicefs_metadata:
  type: postgres
  host: 10.0.20.5
  port: 5432
  database: juicefs
  user: juicefs
  password: <metadata password>
juicefs_storage:
  type: s3
  bucket: https://10.0.30.5:9000/juicefs
  access_key: <object store access key>
  secret_key: <object store secret key>
  ca_cert: ""
juicefs_gateway_root_user: <S3 access key for the gateway>
```

```bash
bosh update-cloud-config manifests/ocfp/cloud-config.yml
bosh -d juicefs deploy manifests/ocfp/juicefs.yml -l vars.yml
```

The ops files in `manifests/ocfp/ops` adjust the sample as follows.

- `webdav.yml`
  adds the WebDAV server and its check.

- `gateway-tls.yml`
  serves the gateway over TLS with generated certificates.

- `standalone.yml`
  moves the deployment to the `default` network for bosh-lite.

- `resolute.yml`
  switches to the resolute stemcell and bpm 1.4.41.

- `mount-on-another-deployment.yml`
  places the volume job on an unrelated deployment, where it consumes the shared link.

### Run the smoke tests

```bash
bosh -d juicefs run-errand smoke-tests
```

## Properties

The job specs under `jobs/*/spec` document every property. These tables list the ones that most deployments touch, and `docs/ocfp.md` explains how the link and the properties combine.

### Shared by the gateway, WebDAV, and smoke-tests jobs

Each job takes these values from the `juicefs_mount` link, and falls back to the property of the same name when the link gives no value. The smoke-tests errand reads only the volume name.

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.volume.name` | none | Volume name, 3 to 63 lowercase letters, digits, and hyphens |
| `juicefs.metadata` | `{}` | A hash with `type`, `host`, `port`, `database`, `user`, `password`, and `options` |
| `juicefs.storage` | `{}` | The object store hash, of which these jobs read only `ca_cert` |
| `juicefs.encryption.passphrase` | empty | Passphrase of the volume's RSA key |

### juicefs-gateway

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.gateway.root_user` | none | S3 access key, at least 3 characters |
| `juicefs.gateway.root_password` | none | S3 secret key, at least 8 characters |
| `juicefs.gateway.port` | 9000 | S3 port |
| `juicefs.gateway.metrics_address` | `127.0.0.1:9567` | Metrics address |
| `juicefs.gateway.tls.certificate` and `key` | empty | TLS pair, both or neither |
| `juicefs.gateway.tls.ca` | empty | CA for the post-start probe |
| `juicefs.gateway.background_jobs` | false | Run the trash, garbage collection, and backup tasks |
| `juicefs.gateway.volume_wait_secs` | 180 | How long the start waits for the volume to exist |
| `juicefs.gateway.cache_size` | 1024 | Cache size in MiB |

### juicefs-webdav

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.webdav.user` and `password` | none | Basic authentication, required unless `allow_anonymous` is true |
| `juicefs.webdav.port` | 9007 | WebDAV port |
| `juicefs.webdav.metrics_address` | `127.0.0.1:9568` | Metrics address |
| `juicefs.webdav.tls.certificate` and `key` | empty | TLS pair, both or neither |
| `juicefs.webdav.background_jobs` | false | Run the background tasks |
| `juicefs.webdav.volume_wait_secs` | 180 | How long the start waits for the volume to exist |

### juicefs-volume

The job belongs to upstream, and its spec documents every property. The ones we use most are these.

| Property | Default | Meaning |
|----------|---------|---------|
| `juicefs.metadata` and `juicefs.storage` | `{}` | The metadata engine and the object store, which only the providing job sets |
| `juicefs.volume.name` | `juicefs-poc` | Volume name |
| `juicefs.volume.initialize` | false | Format an unformatted volume on the bootstrap instance |
| `juicefs.volume.trash_days` | 0 | Trash retention, applied on every start |
| `juicefs.volume.compression` | `lz4` | Compression of a new volume |
| `juicefs.volume.backup_meta` | 0 | Seconds between metadata backups, with 0 for none |
| `juicefs.volume.metrics_address` | empty | Metrics address of the mount, which only this job has |
| `juicefs.volume.mount_point` | `/var/vcap/data/juicefs-volume/mount` | Where the volume appears |
| `juicefs.encryption.rsa_key`, `algo`, and `passphrase` | empty | Encryption at rest |

## Secrets

JuiceFS reads its secrets from environment variables, and the gateway, WebDAV, and smoke-tests jobs set them in a rendered file for each job. The file is `config/env.sh`, and the job's `bin/run` script sources it just before it starts JuiceFS. BOSH renders the file readable by root and the vcap group, and the bpm manifest carries no secret.

| Variable | Set by | Meaning |
|----------|--------|---------|
| `META_PASSWORD` | the gateway and WebDAV jobs | Metadata password |
| `JFS_RSA_PASSPHRASE` | the gateway and WebDAV jobs, when the volume is encrypted | Passphrase of the RSA key |
| `MINIO_ROOT_USER`, `MINIO_ROOT_PASSWORD` | the gateway and the smoke-tests errand | Gateway S3 credentials |
| `WEBDAV_USER`, `WEBDAV_PASSWORD` | the WebDAV job and the errand | WebDAV credentials |

The metadata URL that a job builds never holds a password, because JuiceFS reads `META_PASSWORD` for PostgreSQL and MySQL URLs. The object store keys never reach the gateway or WebDAV jobs, because a client reads them from the metadata engine.

## More Documentation

`docs/ocfp.md` covers the link design, the start order, testing, and the release process, and it lists what changed since release 0.1.0.

## License

Apache License 2.0. See `LICENSE`.

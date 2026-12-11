# Changelog

All notable changes to juicefs-boshrelease are documented here.

## 0.1.0 - 2026-12-11

### Added

- The first version of the release, which packages JuiceFS Community Edition 1.4.2.

- The `juicefs-volume` job formats the volume with `format --no-update` and applies later changes with `config`. It provides the `juicefs` link.

- The `juicefs-gateway` job serves the volume over the S3 API, with optional TLS read from `$HOME/.minio/certs`, and its post-start check signs a ListBuckets request.

- The `juicefs-webdav` job serves the volume over WebDAV with basic authentication and optional TLS.

- The `juicefs-mount` job mounts the volume through FUSE under monit, with a stop that waits beyond the 30-second forced-exit window that upstream applies.

- The `smoke-tests` errand checks the gateway, WebDAV, and a local mount.

- Sample manifests and ops files, including one that colocates the mount job on another deployment.

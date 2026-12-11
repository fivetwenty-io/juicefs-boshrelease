# Manual BOSH Deployment

This guide walks through deploying the juicefs release directly with the BOSH CLI, without Genesis.

## Prerequisites

- BOSH CLI installed and targeted at a director (`bosh env` shows a healthy director)

- The juicefs release uploaded to that director

- The `bpm` release uploaded

- An Ubuntu Noble stemcell uploaded (`bosh stemcells` shows it)

- A metadata engine with an empty database and a user that owns it

- An object store with an access key and secret key that can create and write a bucket

## Step 1: Upload the cloud-config

The sample cloud-config at `manifests/cloud-config.yml` provides the `juicefs` vm_type, the `juicefs` network, and the `default` network that the manifest and its ops files use. The release keeps no state on the VM, so there is no disk type.

Edit `manifests/cloud-config.yml` to match your IaaS before applying. The inline comments show the required `cloud_properties` for several IaaS providers.

```bash
bosh update-cloud-config manifests/cloud-config.yml
```

## Step 2: Upload releases and stemcell

```bash
# juicefs release
bosh create-release --force
bosh upload-release

# bpm release, pinned to the version the manifest names
bosh upload-release "https://bosh.io/d/github.com/cloudfoundry/bpm-release?v=1.4.22"
```

Upload the stemcell if it is not already present, and confirm that both releases and the stemcell appear.

```bash
bosh releases
bosh stemcells
```

## Step 3: Write a vars file

The vars file holds the values that the manifest does not generate. It contains secrets, so we keep it out of git.

```yaml
juicefs_meta_url: postgres://juicefs@10.0.20.5:5432/juicefs
juicefs_meta_password: <metadata password>
juicefs_bucket: https://10.0.30.5:9000/juicefs
juicefs_access_key: <object store access key>
juicefs_secret_key: <object store secret key>
juicefs_gateway_root_user: <S3 access key for the gateway>
```

The metadata URL carries a user name and no password. The password goes in `juicefs_meta_password`.

## Step 4: Deploy

```bash
bosh -d juicefs deploy manifests/juicefs.yml -l vars.yml
```

We add ops files with `-o`. The WebDAV, mount, and gateway TLS ops files stack with each other, and the standalone ops file moves the deployment to the bosh-lite network.

```bash
bosh -d juicefs deploy manifests/juicefs.yml -l vars.yml \
  -o manifests/ops/webdav.yml \
  -o manifests/ops/mount.yml
```

The first deploy formats the volume in the pre-start of `juicefs-volume`. Keep the instance count at one for that deploy, and scale out afterward, because two instances that start together would both try to format a new volume.

Wait until BOSH finishes its tasks and every instance reports running before we go on.

```bash
bosh -d juicefs instances --vitals
```

## Step 5: Verify

The smoke-tests errand covers the gateway, and WebDAV when its ops file is on.

```bash
bosh -d juicefs run-errand smoke-tests
```

We can also check the gateway by hand. The health endpoint answers 200 once the listener is up, and an unauthenticated request to the root answers 403.

```bash
curl -s -o /dev/null -w '%{http_code}\n' http://<instance-ip>:9000/minio/health/ready
```

The first line of trouble is usually in the logs.

```bash
bosh -d juicefs logs juicefs
```

## Step 6: Mount the volume on another deployment

`manifests/ops/mount-on-another-deployment.yml` is a sample for an unrelated deployment. It adds the juicefs release and the mount job to an instance group named `app`, with the metadata URL and password as plain properties. The mount needs `/dev/fuse` on that VM, and it fails pre-start when the device is missing.

## Stopping and Upgrading

A stop of the mount job waits up to two minutes for the client to flush and unmount, so a deploy that restarts it can take that long. Applications that write to the mount should stop first.

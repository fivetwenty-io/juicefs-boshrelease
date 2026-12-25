# Rotating the object store keys

JuiceFS saves the object store access key, secret key, and session token in the metadata of a filesystem when it formats it, and every client reads them from there. Changing `juicefs.storage.access_key`, `secret_key`, or `session_token` in the manifest therefore changes nothing on an existing filesystem. JuiceFS reads the `ACCESS_KEY`, `SECRET_KEY`, and `SESSION_TOKEN` environment variables only when the format command creates a filesystem, and `juicefs config` changes the saved keys only when it is given the `--access-key`, `--secret-key`, and `--session-token` flags.

The launcher's `admin rotate-keys` action applies the keys from the rendered configuration to the filesystem in one `juicefs config` run.

## What rotate-keys does

The action passes the configured storage type, bucket, access key, secret key, and session token to `juicefs config`. JuiceFS writes, reads, and deletes a test object with the new settings before it saves them, and it saves nothing when that test fails. In that case the launcher exits with status 1 and the message `rotate-keys failed, so the filesystem keeps its current object store keys`, and the error that JuiceFS logged above it explains why.

The action is safe to run more than once, and it is safe to run when the keys have not changed. JuiceFS saves the secret key and session token on every run, so a repeat run saves the same values again. A session token that the configuration no longer has is cleared.

The running mounts on every VM, including the Diego cells, read the new keys from the metadata within about 12 seconds and switch to them without a restart. Each mount logs the switch, with the new access key in the clear, to its own log.

## The keys are on the command line for one command

JuiceFS 1.4.2 has no other way to take new keys. They cannot come from a file, from standard input, or from the environment. While `juicefs config` runs, which is usually a second or two, the access key, secret key, and session token are visible in the process list of the VM, for example in `ps auxww` or `/proc/<pid>/cmdline`. The stemcell's audit log also records the command line, so the keys stay in that log, and in any copy that the VM forwards, after the command ends. We run it only on a VM that no one else shares. The launcher itself never prints the command or the keys, and it masks the access key that `juicefs config` prints when it reports the change.

Every other launcher action passes the keys through the environment only.

## Running it

We run the command as root on any VM with the `juicefs-volume` job. The configuration carries the keys of the provider mount, or of the linked volume on a consumer.

```sh
bosh -d <deployment> ssh <instance-group>/0 -c 'sudo /var/vcap/packages/juicefs-launcher/bin/juicefs-launcher admin /var/vcap/jobs/juicefs-volume/config/config.json rotate-keys'
```

A successful run prints the settings that changed, such as `access-key: removed -> removed` and `secret-key: updated`.

## The order of a rotation

1. Create the new keys in the object store, and keep the old ones valid.

2. Deploy the new keys in `juicefs.storage`.

3. Run `admin rotate-keys`, and check that it exits with status 0.

4. Wait at least a minute, so that every running mount has switched, and then revoke the old keys.

When we revoke the old keys before step 3, every mount fails to read or write objects until someone runs `admin rotate-keys`. The action still works while the mounts are down, because it needs only the metadata engine and the object store.

## Why a start does not apply the keys

The mount that initializes the filesystem converges the storage type, bucket, trash retention, quotas, and bandwidth limits on every start, but it leaves the keys alone. JuiceFS cannot tell whether a secret key has changed, so applying the keys on start would put them on the process list at every start of that VM. It would also make every start depend on the object store test, and a mistyped key in the manifest would stop the mount even though the saved keys still work. Rotation is an explicit action instead, so a failure stays contained and does not take the mount down.

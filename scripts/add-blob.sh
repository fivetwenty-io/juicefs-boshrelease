#!/usr/bin/env bash
# Usage: scripts/add-blob.sh [VERSION]
#
# Fetch a JuiceFS Community Edition upstream binary and register it with the
# BOSH blobstore.  Must be run from the release root directory.
#
# Arguments:
#   VERSION   JuiceFS release version without the leading v, e.g. 1.4.2
#             (default: 1.4.2)
#
# Prerequisites:
#   - bosh CLI in PATH
#   - config/private.yml populated with S3 blobstore credentials (only
#     needed later, for bosh upload-blobs)
#
# After running this script, execute:
#   bosh upload-blobs
set -e -u -o pipefail

VERSION="${1:-1.4.2}"

# Upstream tags carry a 'v' prefix, and the asset name carries the bare
# version.  The BOSH blob key keeps the upstream asset name, which
# packages/juicefs/spec matches with a glob.
ASSET="juicefs-${VERSION}-linux-amd64.tar.gz"
BASE_URL="https://github.com/juicedata/juicefs/releases/download/v${VERSION}"
URL="${BASE_URL}/${ASSET}"
SUMS_URL="${BASE_URL}/checksums.txt"

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

echo "==> Fetching ${URL}"
if ! curl -fL --progress-bar -o "${TMP}/${ASSET}" "${URL}"; then
  echo "ERROR: download failed — verify VERSION '${VERSION}' exists at" >&2
  echo "       https://github.com/juicedata/juicefs/releases" >&2
  exit 1
fi

# Verify the archive against upstream's checksums.txt.  Upstream publishes
# the file with every release, so a missing file or a missing entry stops
# the script instead of registering an unverified blob.
echo "==> Fetching ${SUMS_URL}"
if ! curl -fLs -o "${TMP}/checksums.txt" "${SUMS_URL}"; then
  echo "ERROR: could not download ${SUMS_URL}; refusing to add an unverified blob" >&2
  exit 1
fi
EXPECTED=$(awk -v asset="${ASSET}" '$2 == asset || $2 == "*" asset {print $1}' "${TMP}/checksums.txt")
if [[ -z "${EXPECTED}" ]]; then
  echo "ERROR: ${ASSET} is not listed in checksums.txt; refusing to add an unverified blob" >&2
  exit 1
fi
# sha256sum ships with Linux coreutils and shasum with macOS.
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL=$(sha256sum "${TMP}/${ASSET}" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL=$(shasum -a 256 "${TMP}/${ASSET}" | awk '{print $1}')
else
  echo "ERROR: neither sha256sum nor shasum is installed" >&2
  exit 1
fi
if [[ "${EXPECTED}" != "${ACTUAL}" ]]; then
  echo "ERROR: SHA256 mismatch" >&2
  echo "  expected: ${EXPECTED}" >&2
  echo "  actual:   ${ACTUAL}" >&2
  exit 1
fi
echo "==> SHA256 OK: ${ACTUAL}"

# Register the blob with BOSH under the key that packages/juicefs/spec matches.
BLOB_KEY="juicefs/${ASSET}"
echo "==> Adding blob as ${BLOB_KEY}"
bosh add-blob "${TMP}/${ASSET}" "${BLOB_KEY}"

echo ""
echo "Done. Run 'bosh upload-blobs' to push to the blobstore."
echo "Then run 'bosh create-release' or 'bosh create-release --final' as needed."

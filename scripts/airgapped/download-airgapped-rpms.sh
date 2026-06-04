#!/usr/bin/env bash
#
# download-airgapped-rpms.sh
#
# Downloads ALL RPMs needed for a whpg-deploy airgapped_local install,
# resolves their dependencies, builds the repodata, and bundles
# everything into a tarball you can ship to your air-gapped network.
#
# Output: ./whpg-airgapped-bundle/  (deploy-able directly to /var/local/whpg-rpms)
#         ./whpg-airgapped-bundle.tar.gz  (for transport)
#
# Run this on ANY internet-connected RHEL/Rocky 9 (or 8) host.
# It's idempotent — safe to re-run if it gets interrupted.
#
# Required env:
#   EDB_SUBSCRIPTION_TOKEN  your EDB token (from enterprisedb.com/repos-downloads)
#
# Optional env:
#   OS_MAJOR     8 or 9 (default: detected from /etc/os-release)
#   OUTPUT_DIR   where to write the bundle (default: ./whpg-airgapped-bundle)
#   SKIP_TARBALL set to 1 to skip the .tar.gz creation step
#
# Examples:
#   EDB_SUBSCRIPTION_TOKEN=xxx ./download-airgapped-rpms.sh
#   EDB_SUBSCRIPTION_TOKEN=xxx OS_MAJOR=8 ./download-airgapped-rpms.sh
#   EDB_SUBSCRIPTION_TOKEN=xxx SKIP_TARBALL=1 ./download-airgapped-rpms.sh

set -euo pipefail

# --------------------------------------------------------------------
# 1. Configuration
# --------------------------------------------------------------------

# Detect OS major if not set explicitly.
if [[ -z "${OS_MAJOR:-}" ]]; then
  OS_MAJOR=$(. /etc/os-release; echo "${VERSION_ID%%.*}")
fi
OUTPUT_DIR="${OUTPUT_DIR:-$PWD/whpg-airgapped-bundle}"
SKIP_TARBALL="${SKIP_TARBALL:-0}"

# All packages whpg-deploy may install. If you don't use a particular
# extension you can comment it out — but disk is cheap, recommended is
# to keep the full set so any cluster.yaml works against this bundle.
WHPG_PACKAGES=(
  warehouse-pg-7
  warehouse-pg-7-clients
)

WHPG_ADDONS=(
  whpg-backup
  whpg7-flow-server
  edb-whpg-copy
)

WHPG_EXTENSIONS=(
  edb-whpg7-pgvector
  edb-whpg7-vectorchord
  edb-whpg7-pgaudit
  edb-whpg7-pgaa
  edb-whpg7-pxf
  edb-whpg7-diskquota
)

# WEM + observability collector (optional but small).
WHPG_OBSERVABILITY=(
  edb-whpg-observability-collector
  whpg-enterprise-manager
)

# EPEL deps WHPG actually needs at runtime.
EPEL_PACKAGES=(
  libuv
  libyaml
  libzstd
)

# Java for PXF.
JAVA_PACKAGES=(
  java-17-openjdk-headless
)

# --------------------------------------------------------------------
# 2. Preflight
# --------------------------------------------------------------------

echo "==> Preflight"

if [[ -z "${EDB_SUBSCRIPTION_TOKEN:-}" ]]; then
  echo "ERROR: EDB_SUBSCRIPTION_TOKEN is not set." >&2
  echo "  Get yours from https://www.enterprisedb.com/repos-downloads" >&2
  exit 1
fi

if [[ "$OS_MAJOR" != "8" && "$OS_MAJOR" != "9" ]]; then
  echo "ERROR: OS_MAJOR must be 8 or 9 (got '$OS_MAJOR')" >&2
  exit 1
fi

# Need root for dnf operations on this host.
if [[ "$EUID" -ne 0 ]]; then
  echo "ERROR: must run as root (uses dnf, writes to /etc/yum.repos.d/)" >&2
  echo "  rerun with: sudo -E $0" >&2
  exit 1
fi

# Check required tools.
MISSING=()
for tool in dnf createrepo_c curl rpm; do
  command -v "$tool" >/dev/null 2>&1 || MISSING+=("$tool")
done
if [[ ${#MISSING[@]} -gt 0 ]]; then
  echo "Installing missing tools: ${MISSING[*]}"
  dnf -y install dnf-plugins-core createrepo_c
fi

# Detected versions
echo "  OS major:    $OS_MAJOR"
echo "  Output dir:  $OUTPUT_DIR"
echo "  Token:       ${EDB_SUBSCRIPTION_TOKEN:0:4}…(${#EDB_SUBSCRIPTION_TOKEN} chars)"
echo

# --------------------------------------------------------------------
# 3. Add repositories on this host (so dnf can find what we want)
# --------------------------------------------------------------------

echo "==> Configuring source repositories"

# EDB repo via gpsupp setup script.
if ! ls /etc/yum.repos.d/ 2>/dev/null | grep -qE 'enterprisedb|edb-'; then
  echo "  Installing EDB gpsupp repo..."
  curl -1sSLf "https://downloads.enterprisedb.com/$EDB_SUBSCRIPTION_TOKEN/gpsupp/setup.rpm.sh" | bash
else
  echo "  EDB repo already configured."
fi

# EPEL.
if ! rpm -q epel-release >/dev/null 2>&1; then
  echo "  Installing epel-release..."
  dnf -y install "https://dl.fedoraproject.org/pub/epel/epel-release-latest-${OS_MAJOR}.noarch.rpm" || true
else
  echo "  epel-release already installed."
fi

# Refresh metadata.
dnf -y clean all
dnf -y makecache

# Find the actual EDB repo ID (varies by token / version).
EDB_REPO_ID=$(dnf repolist --enabled 2>/dev/null \
  | awk '/enterprisedb|edb-/ {print $1; exit}')
if [[ -z "$EDB_REPO_ID" ]]; then
  echo "ERROR: could not find an enabled EDB repo after setup" >&2
  echo "  enabled repos:" >&2
  dnf repolist --enabled >&2
  exit 1
fi
echo "  EDB repo:  $EDB_REPO_ID"
echo

# --------------------------------------------------------------------
# 4. Create output dir + download all packages
# --------------------------------------------------------------------

echo "==> Preparing output directory"
mkdir -p "$OUTPUT_DIR"
cd "$OUTPUT_DIR"

# Combine all the package lists into one big array.
ALL_PACKAGES=(
  "${WHPG_PACKAGES[@]}"
  "${WHPG_ADDONS[@]}"
  "${WHPG_EXTENSIONS[@]}"
  "${WHPG_OBSERVABILITY[@]}"
  "${JAVA_PACKAGES[@]}"
  "${EPEL_PACKAGES[@]}"
)

echo "==> Downloading ${#ALL_PACKAGES[@]} packages + their dependencies"
echo "    (this can take a few minutes — ~1-3 GB total)"
echo

# `dnf download --resolve` follows the full dep tree.
# `--alldeps` ensures even already-installed-on-this-host deps are downloaded.
# `--destdir` writes to the output dir.
SUCCESS=()
SKIPPED=()
for pkg in "${ALL_PACKAGES[@]}"; do
  if dnf info "$pkg" >/dev/null 2>&1; then
    echo "  ↓ $pkg"
    if dnf -y download --resolve --alldeps --destdir="$OUTPUT_DIR" "$pkg" >/dev/null 2>&1; then
      SUCCESS+=("$pkg")
    else
      echo "      WARN: download failed for $pkg, skipping"
      SKIPPED+=("$pkg")
    fi
  else
    echo "  - $pkg (not in any enabled repo, skipping)"
    SKIPPED+=("$pkg")
  fi
done

echo
echo "  Downloaded:  ${#SUCCESS[@]}"
echo "  Skipped:     ${#SKIPPED[@]}"
if [[ ${#SKIPPED[@]} -gt 0 ]]; then
  echo "  Skipped packages: ${SKIPPED[*]}"
fi
echo

# --------------------------------------------------------------------
# 5. Verify we got the critical packages
# --------------------------------------------------------------------

echo "==> Verifying critical packages"
CRITICAL=(warehouse-pg-7 warehouse-pg-7-clients libuv)
MISSING_CRITICAL=()
for pkg in "${CRITICAL[@]}"; do
  if ls "$OUTPUT_DIR/${pkg}"-*.rpm >/dev/null 2>&1; then
    rpm_file=$(ls "$OUTPUT_DIR/${pkg}"-*.rpm | head -1)
    echo "  ✓ $pkg → $(basename "$rpm_file")"
  else
    echo "  ✗ $pkg — MISSING"
    MISSING_CRITICAL+=("$pkg")
  fi
done

if [[ ${#MISSING_CRITICAL[@]} -gt 0 ]]; then
  echo
  echo "ERROR: critical packages missing: ${MISSING_CRITICAL[*]}" >&2
  echo "  The bundle will be incomplete. Common causes:" >&2
  echo "    - EDB token doesn't grant access to warehouse-pg-7" >&2
  echo "    - epel-release not enabled (libuv comes from EPEL)" >&2
  exit 1
fi
echo

# --------------------------------------------------------------------
# 6. Generate repository metadata
# --------------------------------------------------------------------

echo "==> Generating repository metadata"
createrepo_c --update "$OUTPUT_DIR"

if [[ -f "$OUTPUT_DIR/repodata/repomd.xml" ]]; then
  echo "  ✓ repodata/repomd.xml created"
else
  echo "  ✗ repodata/repomd.xml MISSING — createrepo_c failed" >&2
  exit 1
fi
echo

# --------------------------------------------------------------------
# 7. Export GPG keys (so the bundle is signature-verifiable later)
# --------------------------------------------------------------------

echo "==> Exporting GPG keys"
for pattern in 'ENTERPRISEDB' 'EDB' "EPEL-${OS_MAJOR}"; do
  for keyfile in /etc/pki/rpm-gpg/*${pattern}*; do
    if [[ -f "$keyfile" ]]; then
      cp -v "$keyfile" "$OUTPUT_DIR/"
    fi
  done
done
echo

# --------------------------------------------------------------------
# 8. Quick stats + summary
# --------------------------------------------------------------------

echo "==> Bundle summary"
echo
echo "  Location:    $OUTPUT_DIR"
echo "  RPM count:   $(ls "$OUTPUT_DIR"/*.rpm 2>/dev/null | wc -l)"
echo "  Total size:  $(du -sh "$OUTPUT_DIR" | cut -f1)"
echo "  GPG keys:    $(ls "$OUTPUT_DIR"/RPM-GPG-KEY-* 2>/dev/null | wc -l)"
echo

# --------------------------------------------------------------------
# 9. Optional: tarball for transport
# --------------------------------------------------------------------

if [[ "$SKIP_TARBALL" != "1" ]]; then
  echo "==> Creating tarball for transport"
  TARBALL="${OUTPUT_DIR}.tar.gz"
  tar -czf "$TARBALL" -C "$(dirname "$OUTPUT_DIR")" "$(basename "$OUTPUT_DIR")"
  echo "  ✓ $TARBALL ($(du -h "$TARBALL" | cut -f1))"
  echo
fi

# --------------------------------------------------------------------
# 10. Next steps
# --------------------------------------------------------------------

cat <<NEXTSTEPS
==> Next steps

  1. Transfer the bundle to each cluster host:

       # via rsync (fastest if hosts are reachable):
       for h in node1 node2 node3; do
         rsync -av $OUTPUT_DIR/ \$h:/var/local/whpg-rpms/
       done

       # via tarball (works in true air-gapped scenarios — USB stick, etc.):
       scp ${OUTPUT_DIR}.tar.gz user@cluster-host:/tmp/
       # then on each cluster host:
       sudo mkdir -p /var/local/whpg-rpms
       sudo tar -xzf /tmp/$(basename "$OUTPUT_DIR").tar.gz \\
                 -C /var/local/whpg-rpms --strip-components=1

  2. Verify on each cluster host:

       ls /var/local/whpg-rpms/repodata/repomd.xml
       ls /var/local/whpg-rpms/*.rpm | wc -l       # should match: $(ls "$OUTPUT_DIR"/*.rpm 2>/dev/null | wc -l)

  3. Configure cluster.yaml:

       edb:
         source: airgapped_local
         os_major: $OS_MAJOR
         airgapped_local:
           rpm_dir: /var/local/whpg-rpms
           gpg_check: false

  4. Validate + deploy:

       ./whpg-deploy --config cluster.yaml validate
       ./whpg-deploy --config cluster.yaml all

NEXTSTEPS


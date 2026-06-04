#!/usr/bin/env bash
#
# build-mirror.sh — populate an internal RPM mirror from the public EDB repo.
#
# Run this ONCE on a host with internet access (and a valid
# EDB_SUBSCRIPTION_TOKEN). Output is a self-contained directory tree
# suitable for serving via nginx, copying to a USB stick for true air-gap
# transfer, or rsyncing into your internal mirror.
#
# After this script:
#   - For HTTP/HTTPS mirror: rsync the output to your internal nginx
#     server, point edb.airgapped_http.base_url at it.
#   - For local file mirror: rsync the output to /var/local/whpg-rpms
#     on each cluster host, point edb.airgapped_local.rpm_dir at it.
#
# Required env:
#   EDB_SUBSCRIPTION_TOKEN — your EDB token (same one online installs use)
#
# Optional env:
#   OS_MAJOR   — 8 or 9 (default 9)
#   OUTPUT_DIR — where to write the mirror tree (default ./whpg-mirror)
#   EXTENSIONS — space-separated list of extension package basenames to
#                pull (default: all common ones)
#
# Examples:
#   EDB_SUBSCRIPTION_TOKEN=xxx ./build-mirror.sh
#   EDB_SUBSCRIPTION_TOKEN=xxx OS_MAJOR=8 OUTPUT_DIR=/srv/mirror ./build-mirror.sh

set -euo pipefail

OS_MAJOR="${OS_MAJOR:-9}"
OUTPUT_DIR="${OUTPUT_DIR:-./whpg-mirror}"
EXTENSIONS="${EXTENSIONS:-edb-whpg7-pgvector edb-whpg7-vectorchord edb-whpg7-pgaudit edb-whpg7-pgaa edb-whpg7-pxf edb-whpg7-diskquota}"

# -- preflight --------------------------------------------------------------
if [[ -z "${EDB_SUBSCRIPTION_TOKEN:-}" ]]; then
  echo "ERROR: EDB_SUBSCRIPTION_TOKEN is not set" >&2
  echo "Get yours from https://www.enterprisedb.com/repos-downloads" >&2
  exit 1
fi
if [[ "$OS_MAJOR" != "8" && "$OS_MAJOR" != "9" ]]; then
  echo "ERROR: OS_MAJOR must be 8 or 9 (got '$OS_MAJOR')" >&2
  exit 1
fi
for tool in dnf createrepo_c reposync rpm; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: $tool not found in PATH" >&2
    case "$tool" in
      createrepo_c|reposync)
        echo "  install with: dnf install -y createrepo_c dnf-plugins-core" >&2 ;;
    esac
    exit 1
  fi
done

mkdir -p "$OUTPUT_DIR"
cd "$OUTPUT_DIR"

# -- 1. configure source repos (temporary, on this builder host) -----------
echo "==> configuring source repos on builder host"
if [[ ! -f /etc/yum.repos.d/enterprisedb-gpsupp.repo ]]; then
  curl -1sSLf "https://downloads.enterprisedb.com/$EDB_SUBSCRIPTION_TOKEN/gpsupp/setup.rpm.sh" | sudo bash
fi
sudo dnf -y install "https://dl.fedoraproject.org/pub/epel/epel-release-latest-${OS_MAJOR}.noarch.rpm" || true

# -- 2. reposync the EDB repo ----------------------------------------------
EDB_REPO_ID=$(dnf repolist --enabled 2>/dev/null \
  | awk '/enterprisedb|edb-/ {print $1; exit}')
if [[ -z "$EDB_REPO_ID" ]]; then
  echo "ERROR: could not find an enabled EDB repo" >&2
  echo "  expected something like 'enterprisedb-gpsupp' or 'edb-whpg7'" >&2
  echo "  check /etc/yum.repos.d/ and dnf repolist" >&2
  exit 1
fi
echo "==> source EDB repo: $EDB_REPO_ID"

echo "==> reposync EDB → ./edb-whpg7-mirror/rhel${OS_MAJOR}/"
mkdir -p "edb-whpg7-mirror/rhel${OS_MAJOR}"
sudo dnf -y reposync \
  --repo="$EDB_REPO_ID" \
  --download-path="edb-whpg7-mirror/rhel${OS_MAJOR}" \
  --norepopath
sudo chown -R "$(whoami):$(whoami)" "edb-whpg7-mirror"

# -- 3. selectively download extension packages ----------------------------
# (Some extensions ship in addon repos. We use 'dnf download' to pull them
# explicitly so the operator doesn't have to enable extra repos.)
echo "==> downloading extension packages"
for pkg in $EXTENSIONS; do
  if dnf info "$pkg" >/dev/null 2>&1; then
    echo "  - $pkg"
    (cd "edb-whpg7-mirror/rhel${OS_MAJOR}" && \
     sudo dnf -y download --resolve "$pkg" >/dev/null 2>&1) || \
      echo "    WARN: $pkg not in repo, skipping"
  else
    echo "  - $pkg (not available in repo, skipping)"
  fi
done

# -- 4. mirror EPEL deps WHPG actually needs --------------------------------
# (We don't sync ALL of EPEL — that's 50+ GB. Just the runtime deps.)
echo "==> downloading EPEL runtime deps"
mkdir -p "epel/${OS_MAJOR}"
EPEL_PKGS="libuv libyaml libzstd"
(cd "epel/${OS_MAJOR}" && \
 sudo dnf -y download --resolve $EPEL_PKGS >/dev/null 2>&1) || true
sudo chown -R "$(whoami):$(whoami)" "epel"

# -- 5. createrepo_c on both directories -----------------------------------
echo "==> createrepo_c edb-whpg7-mirror/rhel${OS_MAJOR}"
createrepo_c --update "edb-whpg7-mirror/rhel${OS_MAJOR}"
echo "==> createrepo_c epel/${OS_MAJOR}"
createrepo_c --update "epel/${OS_MAJOR}"

# -- 6. export GPG keys -----------------------------------------------------
echo "==> exporting GPG keys"
# EDB's signing key lives in /etc/pki/rpm-gpg after the gpsupp setup script.
for keyfile in /etc/pki/rpm-gpg/*ENTERPRISEDB* /etc/pki/rpm-gpg/*EDB*; do
  if [[ -f "$keyfile" ]]; then
    cp -v "$keyfile" "edb-whpg7-mirror/RPM-GPG-KEY-EDB"
    break
  fi
done
for keyfile in /etc/pki/rpm-gpg/RPM-GPG-KEY-EPEL-${OS_MAJOR}*; do
  if [[ -f "$keyfile" ]]; then
    cp -v "$keyfile" "epel/RPM-GPG-KEY-EPEL-${OS_MAJOR}"
    break
  fi
done

# -- 7. summary -------------------------------------------------------------
echo
echo "==> mirror ready at: $(pwd)"
echo
echo "Layout:"
find . -maxdepth 3 -type d | sort | sed 's|^\./|  |'
echo
echo "Stats:"
du -sh edb-whpg7-mirror epel 2>/dev/null
echo
echo "Next steps:"
echo "  HTTP mirror:  rsync $(pwd)/ user@nginx-host:/srv/mirror/"
echo "                edb.airgapped_http.base_url:"
echo "                  https://nginx-host/edb-whpg7-mirror/rhel${OS_MAJOR}"
echo
echo "  Local mirror: rsync $(pwd)/edb-whpg7-mirror/rhel${OS_MAJOR}/ \\"
echo "                  cluster-host:/var/local/whpg-rpms/"
echo "                edb.airgapped_local.rpm_dir: /var/local/whpg-rpms"



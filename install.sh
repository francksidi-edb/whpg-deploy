#!/usr/bin/env bash
# whpg-deploy bootstrap installer
#
# Installs Go (if absent), clones whpg-deploy from GitHub, and builds the
# whpg-deploy and whpg-deploy-ui binaries.
#
# Usage from a fresh RHEL/Rocky/Oracle Linux 8 or 9 host:
#
#   curl -sSL https://raw.githubusercontent.com/EnterpriseDB/whpg-deploy/main/install.sh | bash
#
# Or for review-before-running:
#   curl -sSL https://raw.githubusercontent.com/EnterpriseDB/whpg-deploy/main/install.sh -o install.sh
#   less install.sh
#   bash install.sh
#
# Env vars that change behavior:
#   WHPG_DEPLOY_DIR   target install dir, default /root/deploy/whpg-deploy
#   WHPG_DEPLOY_REF   git ref to check out, default main
#   WHPG_GO_VERSION   Go toolchain version to install when none is found, default 1.22.7

set -euo pipefail

WHPG_DEPLOY_DIR="${WHPG_DEPLOY_DIR:-/root/deploy/whpg-deploy}"
WHPG_DEPLOY_REF="${WHPG_DEPLOY_REF:-main}"
WHPG_GO_VERSION="${WHPG_GO_VERSION:-1.22.7}"
REPO_URL="https://github.com/EnterpriseDB/whpg-deploy.git"

log() { printf '\033[0;36m[install.sh]\033[0m %s\n' "$*"; }
err() { printf '\033[0;31m[install.sh ERROR]\033[0m %s\n' "$*" >&2; }

# 1. Sanity checks --------------------------------------------------------

if [[ "$(id -u)" -ne 0 ]]; then
  err "Run as root (sudo bash install.sh)."
  exit 1
fi

if [[ ! -f /etc/redhat-release ]]; then
  err "This script targets RHEL/Rocky/Oracle Linux. Other distros aren't supported."
  exit 1
fi

OS_MAJOR="$(awk '{for (i=1;i<=NF;i++) if ($i ~ /^[0-9]+\./) {split($i,a,"."); print a[1]; exit}}' /etc/redhat-release)"
if [[ "$OS_MAJOR" != "8" && "$OS_MAJOR" != "9" ]]; then
  err "RHEL major $OS_MAJOR not supported (need 8 or 9). Continuing anyway since you asked nicely."
fi

# 2. Install prerequisite tools -------------------------------------------

log "Installing prerequisites (git, tar, curl)..."
dnf install -y -q git tar curl >/dev/null 2>&1 || dnf install -y git tar curl

# 3. Install Go if absent or too old --------------------------------------

NEEDS_GO=true
if command -v go >/dev/null 2>&1; then
  CURRENT_GO_VERSION="$(go version | awk '{print $3}' | sed 's/^go//')"
  # Compare major.minor only (Go 1.21 and Go 1.22 are both fine here)
  CURRENT_MAJOR_MINOR="$(echo "$CURRENT_GO_VERSION" | awk -F. '{print $1"."$2}')"
  if [[ "$CURRENT_MAJOR_MINOR" =~ ^1\.(2[1-9]|[3-9][0-9])$ ]]; then
    log "Go already installed: version $CURRENT_GO_VERSION (good — keeping it)"
    NEEDS_GO=false
  else
    log "Go $CURRENT_GO_VERSION is too old (need ≥ 1.21). Will install $WHPG_GO_VERSION."
  fi
fi

if [[ "$NEEDS_GO" == true ]]; then
  log "Downloading Go $WHPG_GO_VERSION..."
  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64) GO_ARCH=amd64 ;;
    aarch64) GO_ARCH=arm64 ;;
    *) err "unsupported architecture: $ARCH"; exit 1 ;;
  esac
  GO_TARBALL="go${WHPG_GO_VERSION}.linux-${GO_ARCH}.tar.gz"
  TMPDIR="$(mktemp -d)"
  trap 'rm -rf "$TMPDIR"' EXIT
  curl -fsSL "https://go.dev/dl/${GO_TARBALL}" -o "$TMPDIR/$GO_TARBALL"
  rm -rf /usr/local/go
  tar -C /usr/local -xzf "$TMPDIR/$GO_TARBALL"
  ln -sf /usr/local/go/bin/go /usr/local/bin/go
  ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
  log "Installed: $(go version)"
fi

# 4. Clone or update the repo ---------------------------------------------

if [[ -d "$WHPG_DEPLOY_DIR/.git" ]]; then
  log "Repo already cloned at $WHPG_DEPLOY_DIR — pulling latest"
  git -C "$WHPG_DEPLOY_DIR" fetch origin
  git -C "$WHPG_DEPLOY_DIR" checkout "$WHPG_DEPLOY_REF"
  git -C "$WHPG_DEPLOY_DIR" pull --ff-only origin "$WHPG_DEPLOY_REF" || \
    log "warning: pull --ff-only failed (you may have local changes — skipping)"
else
  log "Cloning $REPO_URL into $WHPG_DEPLOY_DIR..."
  mkdir -p "$(dirname "$WHPG_DEPLOY_DIR")"
  git clone --branch "$WHPG_DEPLOY_REF" "$REPO_URL" "$WHPG_DEPLOY_DIR"
fi

# 5. Build the binaries ---------------------------------------------------

cd "$WHPG_DEPLOY_DIR"
log "Building whpg-deploy..."
go build -o whpg-deploy ./cmd/whpg-deploy
log "Building whpg-deploy-ui..."
go build -o whpg-deploy-ui ./cmd/whpg-deploy-ui

# 6. Done -----------------------------------------------------------------

cat <<EOF

────────────────────────────────────────────────────────────────
  whpg-deploy installed at: $WHPG_DEPLOY_DIR
────────────────────────────────────────────────────────────────

Next steps:

  cd $WHPG_DEPLOY_DIR

  # Create your cluster.yaml with the interactive wizard:
  ./whpg-deploy init

  # Or copy and edit one of the examples:
  cp configs/cluster.3node-pxf.yaml cluster.yaml
  vi cluster.yaml

  # Set required env vars:
  export EDB_SUBSCRIPTION_TOKEN=...        # required for dnf install
  export PXF_S3_SECRET_KEY=...             # only if PXF + S3 is enabled

  # Verify hosts are reachable:
  ./whpg-deploy --config cluster.yaml preflight

  # Run the full pipeline:
  ./whpg-deploy --config cluster.yaml all

  # Or use the web UI on http://0.0.0.0:7878:
  ./whpg-deploy-ui --config cluster.yaml --addr 0.0.0.0:7878

EOF

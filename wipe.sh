#!/usr/bin/env bash
#
# wipe.sh
#
# Tears down a whpg-deploy cluster on the configured hosts so the next
# pipeline run starts from a clean state. By default it removes EVERYTHING
# managed by the deployer:
#   - running processes (gpadmin, postgres, pxf, alloy, wem, seafowl, prometheus, loki)
#   - WHPG + extension + observability + WEM RPM packages
#   - data directories (coordinator + primaries + mirrors + PXF base)
#   - generated /etc/yum.repos.d/whpg-airgapped*.repo + gpsupp .repo files
#   - whpg-deploy-managed config (/etc/wem, /etc/sudoers.d/gpadmin,
#     /var/lib/whpg-observability-collector, /etc/alloy)
#   - the Prometheus + Loki servers installed by the prometheus/loki steps
#     (units, binaries in /usr/local/bin, /etc/{prometheus,loki},
#     /var/lib/{prometheus,loki}, and the prometheus/loki service users)
#   - locks + sockets in /tmp
#   - the local whpg-deploy CLI cluster.sav state file
#
# What it does NOT touch:
#   - the gpadmin user account itself (and its SSH keys, .bashrc env block)
#   - /etc/hosts (the managed block stays — re-applied on next run)
#   - cgroup v2 setup (gpdb.service stays — needed for resource_manager)
#   - the airgapped RPM bundle on disk (/var/local/whpg-rpms stays)
#   - any cluster.yaml or .env files
#
# Modes:
#   --keep-rpms     don't uninstall RPMs (faster, useful between iterations
#                   of the same deploy). Just clears data + state.
#   --keep-config   don't delete /etc/wem, /etc/sudoers.d/gpadmin,
#                   /var/lib/whpg-observability-collector, /etc/alloy.
#                   Useful when only data needs reset.
#   --no-confirm    skip the "Are you sure?" prompt (CI usage).
#
# Required env:
#   HOSTS         space-separated list of cluster hosts (default: node1 node2 node3)
#
# Optional env:
#   SSH_USER      ssh user (default: root)
#   ADMIN_USER    cluster admin user (default: gpadmin)
#
# Examples:
#   ./scripts/wipe.sh
#   HOSTS="ch1 ch2 ch3 ch4 ch5 ch6" ./scripts/wipe.sh
#   ./scripts/wipe.sh --keep-rpms --no-confirm
#   ./scripts/wipe.sh --keep-rpms --keep-config

set -euo pipefail

# ─── Configuration ────────────────────────────────────────────────────
HOSTS="${HOSTS:-node1 node2 node3}"
SSH_USER="${SSH_USER:-root}"
ADMIN_USER="${ADMIN_USER:-gpadmin}"

KEEP_RPMS=0
KEEP_CONFIG=0
NO_CONFIRM=0

for arg in "$@"; do
  case "$arg" in
    --keep-rpms)   KEEP_RPMS=1 ;;
    --keep-config) KEEP_CONFIG=1 ;;
    --no-confirm)  NO_CONFIRM=1 ;;
    -h|--help)
      sed -n '2,40p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown flag: $arg" >&2
      echo "Run with --help for usage." >&2
      exit 2
      ;;
  esac
done

# Data + WHPG paths to wipe. Adjust for non-default cluster.yaml layouts
# by overriding these in the env (e.g. DATA_DIRS="/data/cd /data/p1 ...").
DATA_DIRS="${DATA_DIRS:-/data/coordinator /data/primary /data/primary1 /data/primary_mirror /data/primary_mirror1 /usr/local/pxf-base}"

# RPM groups. Listed in dependency order (extensions first, then base).
# We use globs liberally — dnf is happy with them and it future-proofs us
# against version bumps.
RPM_EXTENSIONS=(
  "edb-whpg7-pgvector"
  "edb-whpg7-vectorchord"
  "edb-whpg7-pgaudit"
  "edb-whpg7-pgaa"
  "edb-whpg7-pxf"
  "edb-whpg7-diskquota"
  "edb-whpg7-*"            # catch-all for any extension we missed
)

RPM_OBSERVABILITY=(
  "edb-whpg-observability-collector"
  "whpg-enterprise-manager"
  "alloy"                  # collector's runtime
)

RPM_ADDONS=(
  "whpg-backup"
  "whpg7-flow-server"
  "edb-whpg-copy"
)

RPM_BASE=(
  "warehouse-pg-7"
  "warehouse-pg-7-clients"
)

# ─── Confirmation ─────────────────────────────────────────────────────
if [[ "$NO_CONFIRM" != "1" ]]; then
  echo
  echo "═══════════════════════════════════════════════════════════════"
  echo "  About to WIPE the following on each host:"
  echo "    Hosts:        $HOSTS"
  echo "    Data dirs:    $DATA_DIRS"
  if [[ "$KEEP_RPMS" == "1" ]]; then
    echo "    RPMs:         KEPT (--keep-rpms)"
  else
    echo "    RPMs:         REMOVED (extensions + observability + WEM + WHPG base)"
  fi
  if [[ "$KEEP_CONFIG" == "1" ]]; then
    echo "    Config dirs:  KEPT (--keep-config)"
  else
    echo "    Config dirs:  REMOVED (/etc/wem, /etc/alloy, /var/lib/whpg-observability-collector)"
  fi
  echo "    /etc/hosts managed block: KEPT (re-applied on next deploy)"
  echo "    /var/local/whpg-rpms (airgapped bundle): KEPT"
  echo "═══════════════════════════════════════════════════════════════"
  echo
  read -r -p "Type 'wipe' to proceed: " confirm
  if [[ "$confirm" != "wipe" ]]; then
    echo "Aborted."
    exit 1
  fi
fi

START=$(date +%s)

# ─── Phase 1 : Stop running processes ─────────────────────────────────
echo
echo "═══ Phase 1: stopping processes ════════════════════════════════"

# Local: kill any whpg-deploy CLI/UI still running on the controller.
pkill -9 -f whpg-deploy-ui  2>/dev/null || true
pkill -9 -f whpg-deploy     2>/dev/null || true
sleep 1

for h in $HOSTS; do
  echo "─── $h ──────────────────────"
  ssh -o StrictHostKeyChecking=accept-new "${SSH_USER}@${h}" "
    set +e

    # Graceful first
    systemctl stop wem        2>/dev/null
    systemctl stop alloy      2>/dev/null
    systemctl stop seafowl    2>/dev/null
    systemctl stop prometheus 2>/dev/null
    systemctl stop loki       2>/dev/null

    # PXF + database — graceful then hard
    pkill -TERM -u $ADMIN_USER  2>/dev/null
    pkill -TERM -f postgres     2>/dev/null
    pkill -TERM -f pxf          2>/dev/null
    sleep 2

    # Hard kill anything still alive
    pkill -9 -u $ADMIN_USER  2>/dev/null
    pkill -9 -f postgres     2>/dev/null
    pkill -9 -f pxf          2>/dev/null

    # Disable services so they don't restart on reboot during testing
    systemctl disable wem        2>/dev/null
    systemctl disable alloy      2>/dev/null
    systemctl disable seafowl    2>/dev/null
    systemctl disable prometheus 2>/dev/null
    systemctl disable loki       2>/dev/null

    echo \"  [\$(hostname)] processes stopped\"
  " || echo "  ⚠ $h: ssh or stop step had errors (continuing)"
done

# ─── Phase 2 : Uninstall RPMs ─────────────────────────────────────────
if [[ "$KEEP_RPMS" != "1" ]]; then
  echo
  echo "═══ Phase 2: uninstalling RPMs ════════════════════════════════"

  ALL_RPMS="${RPM_EXTENSIONS[*]} ${RPM_OBSERVABILITY[*]} ${RPM_ADDONS[*]} ${RPM_BASE[*]}"

  for h in $HOSTS; do
    echo "─── $h ──────────────────────"
    ssh "${SSH_USER}@${h}" "
      set +e
      # dnf -y remove with a glob list. We pipe through a filter so
      # 'No match for argument' lines (when a package was never
      # installed) don't pollute the output.
      dnf -y remove $ALL_RPMS 2>&1 | grep -vE 'No match for argument|No packages marked for removal' | tail -10

      # Verify
      remaining=\$(rpm -qa | grep -E 'warehouse-pg|edb-whpg|whpg-enterprise-manager|whpg-backup|whpg7-flow-server|edb-whpg-observability|^alloy-' | wc -l)
      if [ \"\$remaining\" -gt 0 ]; then
        echo \"  ⚠ [\$(hostname)] \$remaining whpg/edb/alloy RPMs still installed:\"
        rpm -qa | grep -E 'warehouse-pg|edb-whpg|whpg-enterprise-manager|whpg-backup|whpg7-flow-server|edb-whpg-observability|^alloy-' | sed 's/^/      /'
      else
        echo \"  ✓ [\$(hostname)] all whpg/edb/observability RPMs removed\"
      fi
    " || echo "  ⚠ $h: dnf remove had errors (continuing)"
  done
else
  echo
  echo "═══ Phase 2: SKIPPED (--keep-rpms) ════════════════════════════"
fi

# ─── Phase 3 : Wipe data directories + /tmp locks ─────────────────────
echo
echo "═══ Phase 3: wiping data dirs + /tmp locks ════════════════════"

for h in $HOSTS; do
  echo "─── $h ──────────────────────"
  ssh "${SSH_USER}@${h}" "
    set +e

    # /tmp: fix sticky bit + clear postgres + gp lock files
    chmod 1777 /tmp 2>/dev/null
    rm -f /tmp/.s.PGSQL.* /tmp/cluster_tmp_file.* /tmp/gpinit_lock_* /tmp/.gp* 2>/dev/null

    # Wipe data dirs (preserve the directories themselves — gpinitsystem
    # checks they exist and have correct ownership)
    for d in $DATA_DIRS; do
      if [ -d \"\$d\" ]; then
        cd \"\$d\" && shopt -s dotglob nullglob && rm -rf -- * 2>/dev/null
      fi
    done

    # Verify
    err=0
    for d in $DATA_DIRS; do
      if [ -d \"\$d\" ]; then
        n=\$(ls -A \"\$d\" 2>/dev/null | wc -l)
        if [ \"\$n\" != \"0\" ]; then
          echo \"  ⚠ \$d still has \$n entries\"
          err=1
        fi
      fi
    done

    # Verify gpadmin can write to /tmp
    if su - $ADMIN_USER -c 'touch /tmp/.wipe-test-\$\$ && rm -f /tmp/.wipe-test-\$\$' 2>/dev/null; then
      echo \"  ✓ [\$(hostname)] data dirs cleared, /tmp writable by $ADMIN_USER\"
    else
      echo \"  ⚠ [\$(hostname)] $ADMIN_USER cannot write to /tmp\"
      err=1
    fi
    exit \$err
  " || echo "  ⚠ $h: wipe step had errors (continuing)"
done

# ─── Phase 4 : Remove whpg-deploy-managed config + .repo files ────────
if [[ "$KEEP_CONFIG" != "1" ]]; then
  echo
  echo "═══ Phase 4: removing config dirs + .repo files ═══════════════"

  for h in $HOSTS; do
    echo "─── $h ──────────────────────"
    ssh "${SSH_USER}@${h}" "
      set +e

      # Repo files written by whpg-deploy or by the gpsupp setup script.
      # We keep /var/local/whpg-rpms (the bundle itself) untouched —
      # operators don't want to re-distribute it on every wipe.
      rm -f /etc/yum.repos.d/whpg-airgapped*.repo \
            /etc/yum.repos.d/edb-gpsupp*.repo \
            /etc/yum.repos.d/enterprisedb-*.repo \
            /etc/yum.repos.d/edb-*.repo

      # Generated config dirs
      rm -rf /etc/wem \
             /etc/alloy \
             /var/lib/whpg-observability-collector \
             /var/log/wem

      # Prometheus + Loki servers (installed by the prometheus/loki pipeline
      # steps as tarball/zip, not RPMs — so removed explicitly): systemd units,
      # binaries, config, data, and the dedicated service users.
      rm -f  /etc/systemd/system/prometheus.service \
             /etc/systemd/system/loki.service
      rm -rf /etc/prometheus /var/lib/prometheus /opt/prometheus /opt/prometheus-* \
             /etc/loki       /var/lib/loki
      rm -f  /usr/local/bin/prometheus /usr/local/bin/promtool /usr/local/bin/loki
      systemctl daemon-reload 2>/dev/null
      userdel prometheus 2>/dev/null; groupdel prometheus 2>/dev/null
      userdel loki       2>/dev/null; groupdel loki       2>/dev/null

      # sudoers entries we added
      rm -f /etc/sudoers.d/gpadmin

      # systemd unit files we added (gpdb.service stays — see below)
      # Note: we DO NOT remove /etc/systemd/system/gpdb.service because
      # the cgroup v2 setup is reusable across deploys. It's harmless
      # to leave running.

      # Clean dnf cache so next install gets fresh metadata
      dnf -y clean all >/dev/null 2>&1

      echo \"  ✓ [\$(hostname)] config + .repo files removed\"
    " || echo "  ⚠ $h: config cleanup had errors (continuing)"
  done
else
  echo
  echo "═══ Phase 4: SKIPPED (--keep-config) ═══════════════════════════"
fi

# ─── Phase 5 : Local controller cleanup ───────────────────────────────
echo
echo "═══ Phase 5: local controller cleanup ════════════════════════"

# whpg-deploy state file (cluster.sav holds the current pipeline state)
if [[ -f cluster.sav ]]; then
  rm -f cluster.sav
  echo "  ✓ removed local cluster.sav"
fi

# Old per-run logs — keep last 5 for forensics, drop the rest
if [[ -d logs ]]; then
  count_before=$(ls logs/whpg-deploy-*.log 2>/dev/null | wc -l)
  if [[ "$count_before" -gt 5 ]]; then
    ls -t logs/whpg-deploy-*.log | tail -n +6 | xargs -r rm -f
    count_after=$(ls logs/whpg-deploy-*.log 2>/dev/null | wc -l)
    echo "  ✓ logs/ pruned: $count_before → $count_after files (kept 5 newest)"
  else
    echo "  ✓ logs/ untouched ($count_before files, threshold 5)"
  fi
fi

# ─── Done ─────────────────────────────────────────────────────────────
ELAPSED=$(( $(date +%s) - START ))
echo
echo "═══════════════════════════════════════════════════════════════"
echo "  ✓ Wipe complete in ${ELAPSED}s"
echo "═══════════════════════════════════════════════════════════════"
echo
echo "Next steps:"
echo "  ./whpg-deploy --config cluster.yaml validate"
echo "  ./whpg-deploy --config cluster.yaml all"


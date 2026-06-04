# whpg-deploy

> Production-grade automation for **EDB Postgres AI on WarehousePG 7.x**.
> One YAML file. One command. A ready cluster in ~14 minutes.

`whpg-deploy` turns a hand-shaped deployment process — SSH bootstrap, OS tuning, package install, gpinitsystem, cgroup-v2 resource manager activation, extension wiring, PXF + S3 setup, observability collector, Enterprise Manager portal — into a single declarative pipeline. It runs as a CLI for ops/CI use, or as a web UI with streaming logs for hands-on operators.

---

## Why this exists

Bringing up a new WarehousePG 7.x cluster the textbook way is a half-day of careful yak-shaving:

- n-to-n SSH key exchange between every pair of hosts, plus `/etc/hosts`, `sshd_config` tuning, gpadmin user
- OS tuning: `sysctl` per host (RAM-dependent), `limits.conf`, `RemoveIPC`, `MaxStartups`, plus `/tmp` permissions
- cgroup v2 setup: `gpdb.service` systemd unit, controller delegation, SELinux exceptions, optionally a kernel reboot on RHEL 8
- Multi-step extension installs — different recipe per extension. Some need `shared_preload_libraries` + `gpstop -ar` rollouts, some (like `diskquota`) need a singleton config DB pre-created and a one-time `init` UDF call after `CREATE EXTENSION`
- PXF + S3 by itself: Java install, `PXF_BASE`, `pxf cluster prepare/sync/register/start`, `JAVA_HOME` patch in `pxf-env.sh`, server XML config, S3 bucket prep
- Resource manager activation: `gp_resource_manager = group-v2` + a full restart (`gpstop -far`) once cgroup v2 is in place
- Observability: WHPG observability collector on every host pushing to Prometheus + Loki, then WEM portal on the coordinator

`whpg-deploy` encodes all of that into a 14-step idempotent pipeline. Each step is a Go package that does one thing well, and steps are resumable from any point.

---

## Quick start

### 1. Bootstrap n-to-n root SSH between your 3 nodes

If you've just created 3 cloud instances, run the helper scripts in
[`scripts/ssh-bootstrap/`](scripts/ssh-bootstrap/) — they take you
from "bare AMIs" to "all 9 SSH connections work" in ~2 minutes:

```bash
cd scripts/ssh-bootstrap
vi 00-variables.sh                   # set KEY, NODEx_PUB, NODEx_PRIV
source ./00-variables.sh
./init-root-access.sh                # enable root SSH (cloud AMIs)
./bloc1-etc-hosts.sh
./bloc2-bootstrap-key.sh
./bloc3-ssh-config.sh
./bloc4-validate.sh                  # must show 9 OK
```

See [`scripts/ssh-bootstrap/README.md`](scripts/ssh-bootstrap/README.md)
for the full procedure and troubleshooting matrix.

### 2. One-line install on a fresh RHEL/Rocky/Oracle Linux 8 or 9 host

```bash
cd /tmp
curl -sSL https://go.dev/dl/go1.22.7.linux-amd64.tar.gz | tar -xzf - -C /usr/local
echo 'export PATH=/usr/local/go/bin:$PATH' >> /root/.bashrc
export PATH=/usr/local/go/bin:$PATH
go version
curl -sSL https://raw.githubusercontent.com/EnterpriseDB/whpg-deploy/main/install.sh | bash
```

This installs Go (if absent), clones the repo to `/root/deploy/whpg-deploy`, and builds both binaries. Idempotent — re-running pulls and rebuilds.

### 3. Generate a `cluster.yaml` interactively

You have two options — pick whichever fits your workflow:

**Option A — CLI:**

```bash
cd /root/deploy/whpg-deploy
./whpg-deploy init
```

The wizard asks for hostnames, coordinator/standby roles, primaries per host, and which optional extensions to include (pgvector, vchord, pgaudit, pgaa, PXF). Defaults pre-fill a sensible 3-node test layout. The generated YAML is fully commented so you can edit it later without re-running the wizard.

**Option B — Web UI Wizard tab** (recommended for air-gapped setups):

```bash
./whpg-deploy-ui   # then open http://127.0.0.1:7878 → Wizard tab
```

The web wizard exposes everything the CLI does, plus the more elaborate fields that don't fit a stack of y/n prompts: package source mode (online / airgapped_http / airgapped_local with all their parameters), addon picker (3 defaults + free-text custom RPMs), custom extension entries (your own private RPMs with name/package/database/restart flags). Live YAML preview as you fill the form, atomic save with auto-backup of any existing `cluster.yaml`. See [§ Web UI](#or-use-the-web-ui) below.

### 4. Set required env vars (in `.env` or your shell)

The deployer auto-loads a `.env` from the current directory (or `~/.config/whpg-deploy/env`). Copy the example and fill in:

```bash
cp .env.example .env
chmod 600 .env
vi .env
# → EDB_SUBSCRIPTION_TOKEN=...
# → PXF_S3_SECRET_KEY=...     (only if PXF + S3 is enabled)
```

Process env vars always win over `.env`, so CI/CD systems can inject secrets directly without touching the file.

### 5. Validate, then deploy

```bash
./whpg-deploy validate                         # parse cluster.yaml, no SSH
./whpg-deploy --config cluster.yaml preflight  # check hosts are reachable
./whpg-deploy --config cluster.yaml all        # run the whole pipeline
```

### 6. Or use the web UI

```bash
./whpg-deploy-ui --config cluster.yaml
```

Opens a React-based dashboard at `http://127.0.0.1:7878`. Set `WHPG_UI_ADDR=0.0.0.0:7878` in `.env` to bind on all interfaces (then restrict via firewall / SG rule).

The UI has two tabs:

- **Pipeline** — every step is a card with status, run button, run-from-here, and a streaming log pane for the selected step. Same engine as the CLI, same idempotency.
- **Wizard** — interactive form to generate `cluster.yaml` with live YAML preview. Seven sections (package source / topology / SSH+OS / extensions / addon packages / custom extensions / output) covering every configurable field. Two action buttons: `👁 Preview YAML` (no disk I/O, just renders) and `💾 Save` (atomic write with auto-backup of any existing file as `cluster.yaml.backup-YYYYMMDD-HHMMSS`).

---

## The pipeline

| # | Step | What it does |
|---|---|---|
| 1 | `preflight` | Validates OS major (7/8/9), RAM, filesystem (XFS recommended) |
| 2 | `osprep` | Applies `sysctl`, `limits`, gpadmin user, SELinux, `RemoveIPC`, sshd `MaxStartups`, `/tmp` perms; renders managed `/etc/hosts` block; sets up cgroup v2 + `gpdb.service` |
| 3 | `install` | Adds the EDB repo, installs the WarehousePG server + clients (`warehouse-pg-<major>` + `warehouse-pg-clients`) + addon packages via `yum` (EL7) or `dnf` (EL8/9) |
| 4 | `ssh-keys` | gpadmin SSH key generation, `gpssh-exkeys` n-to-n exchange |
| 5 | `datadirs` | Creates and chowns coordinator + segment + mirror directories |
| 6 | `verify` | `gpssh` fan-out smoke test across all hosts |
| 7 | `initdb` | `gpinitsystem` + `gpinitstandby` + bashrc/profile setup for gpadmin |
| 8 | `extensions` | dnf installs, `createdb` for diskquota-style singleton DBs, `shared_preload_libraries` + rolling restart, `CREATE EXTENSION`, post-install `init_function` UDFs, PXF init/sync/start |
| 9 | `smoketest` | `psql` health checks: version, segment count, segment status |
| 10 | `perftest` *(optional)* | `gpcheckperf` disk + network benchmarks |
| 11 | `prometheus` *(optional)* | Installs + starts a Prometheus server (remote-write receiver enabled) on the coordinator, as the metrics backend. Auto-enabled when `wem.enabled` is true and no `prometheus` block is supplied |
| 12 | `loki` *(optional)* | Installs + starts a Grafana Loki server (log backend) on the coordinator. **Required by the collector** — its `deploy-observability` tool refuses to configure alloy unless Loki is reachable. Auto-enabled when `wem.enabled` is true and no `loki` block is supplied |
| 13 | `collector` | WHPG observability collector (alloy) on every host pushing metrics to Prometheus and logs to Loki |
| 14 | `wem` | EDB WHPG Enterprise Manager portal on the coordinator (port 8080) — DB, web UI, optional AI assistant |

Run individually:
```bash
./whpg-deploy --config cluster.yaml osprep
./whpg-deploy --config cluster.yaml loki
./whpg-deploy --config cluster.yaml extensions
```

Resume from any step:
```bash
./whpg-deploy --config cluster.yaml from initdb
```

Re-deploy from scratch (destroys data):
```bash
./whpg-deploy reset --yes
./whpg-deploy from initdb
```

---

## WarehousePG version & OS support

The deployer targets **WarehousePG 6 and 7** across **RHEL / Rocky / Oracle Linux 7, 8, and 9**. Everything version- and OS-specific is derived from two fields — you don't edit code or package names by hand:

| `version` | `edb.os_major` | Package manager | Install prefix | Server / clients packages |
|---|---|---|---|---|
| `7.x` | 8 or 9 | `dnf` | `/usr/edb/whpg7` | `warehouse-pg-7` + `warehouse-pg-clients` |
| `6.x` | 7 or 8 | `7`→`yum`, `8`→`dnf` | `/usr/edb/whpg6` | `warehouse-pg-6` + `warehouse-pg-clients` |

`edb.whpg_major` (6 or 7) is normally inferred from the leading integer of `version`; set it explicitly only if your version string is unusual. Addon/extension RPMs follow the `edb-whpg<major>-*` convention and the FlowServer addon is `whpg<major>-flow-server`, both derived automatically.

**EDB doesn't publish every combination.** WarehousePG 6 ships for EL7/EL8 only, and WarehousePG 7 for EL8/EL9 only — so `whpg-deploy validate` rejects WHPG 6 + EL9 and WHPG 7 + EL7 up front with a clear message rather than failing deep inside the package install.

**cgroup v2 on EL7.** RHEL/Oracle Linux 7's 3.10 kernel has no usable cgroup v2 hierarchy. On EL7 keep `os.enable_cgroup_v2: false` (validation enforces this). There is no dedicated `gp_resource_manager` activation step in the pipeline; if you need per-resource-group quotas, configure them out of band (cgroup-v1 `group` model on EL7, `group-v2` on EL8/9).

A ready-to-edit example for the EL7 target lives at [`configs/cluster_whpg6_el7.yaml`](configs/cluster_whpg6_el7.yaml).

## The `prometheus` step

`collector` remote-writes metrics into Prometheus and `wem` queries Prometheus over HTTP, but historically neither installed it — you had to point the deployer at an existing instance. The `prometheus` step (run **before** `collector` and `wem`) stands one up for you on a cluster host:

```yaml
prometheus:
  enabled: true
  version: "2.55.1"
  # install_host: node1        # default: coordinator
  listen_port: 9090
  retention_time: 15d
  enable_remote_write_receiver: true   # lets the collector remote_write in
  # tarball_path: /var/local/prometheus-2.55.1.linux-amd64.tar.gz   # air-gapped
```

It detects the host arch, creates the `prometheus` user + dirs, downloads the official release tarball (or uses `tarball_path` on air-gapped hosts), installs the binaries, renders `prometheus.yml` + a systemd unit with `--web.enable-remote-write-receiver`, starts the service, and polls `/-/ready`. When enabled, it **auto-fills** `wem.prometheus_url` and `wem.prometheus_remote_write_url` at the new instance if you leave them blank. The block is auto-enabled when `wem.enabled` is true and you didn't supply a `prometheus` block, so a from-scratch deploy gets a metrics backend with no extra wiring.

> The `loki` step (next) installs the log backend. The collector's `deploy-observability` tool **requires** a reachable Loki before it will configure alloy, so on a from-scratch deploy let the `loki` step run (it's auto-enabled with WEM) or point `wem.loki_url` / `wem.loki_endpoint` at an existing Loki.

## The `loki` step

Runs right after `prometheus` and before `collector`. It installs a single-binary Grafana Loki (monolithic mode, filesystem storage) on the configured host — by default the coordinator — and waits for `/ready`.

```yaml
loki:
  enabled: true
  version: "latest"          # GitHub releases/latest/download redirect; or pin e.g. "3.7.0"
  # install_host: node1       # default: coordinator
  listen_port: 3100
  data_dir: /var/lib/loki
  # zip_path: /var/local/loki-linux-amd64.zip   # air-gapped
```

This step exists because the collector's `deploy-observability` tool performs a readiness gate against **both** Prometheus and Loki and will not generate the alloy config unless both answer — so a missing Loki silently breaks metrics too, not just logs. When enabled it auto-fills `wem.loki_url` / `wem.loki_endpoint` at the new instance if you leave them blank, and it's auto-enabled when `wem.enabled` is true and no `loki` block is supplied. Loki is a static Go binary and runs on EL7; for air-gapped hosts stage a `loki-linux-<arch>.zip` and set `zip_path`.

---

## Web UI

`whpg-deploy-ui` is a single Go binary with an embedded React frontend. No Node, no separate web server, no static asset directory — `go build` produces one file that serves everything. Two tabs at the top of the page:

### Pipeline tab

Same engine as the CLI, mirrored to a browser:

- One row per step (preflight, osprep, install, …) with status, duration, and a "Run from here" button.
- Streaming logs via Server-Sent Events — log lines appear in real time as `dnf install` does its thing on each host.
- Cluster summary cards (version, coordinator, segment count, mirror state) refresh as the deployment progresses.
- Runs survive a browser disconnect — the runner keeps state server-side and replays the buffered log on reconnect.

### Wizard tab

Interactive form to generate `cluster.yaml`. Drives the same `wizard.Render()` the CLI uses — single source of truth, no template duplication.

| Section | What it controls |
|---|---|
| **1. Package source** | Three-button toggle: `online` (default, public EDB repo), `airgapped_http` (internal mirror with optional GPG + basic auth + EPEL mirror), `airgapped_local` (`file://` repo path on every host). Mode-specific fields appear conditionally. |
| **2. Topology** | Hosts (comma-separated), coordinator, standby, mirroring on/off, primaries per host. |
| **3. SSH + OS** | SSH user, key path, WarehousePG major (6 or 7) + RHEL/Rocky/OL major (7/8/9), root-EBS toggle. |
| **4. Extensions & observability** | pgvector + vchord, pgaa + Seafowl, PXF + MinIO (with conditional endpoint/access fields), gpcheckperf, WEM (with conditional Prometheus/Loki URLs). |
| **5. Addon packages** | Three default RPMs (`whpg-backup`, `whpg7-flow-server`, `edb-whpg-copy`) as checkboxes. Add your own RPMs via a free-text input — added entries show as removable badges. |
| **6. Custom extensions (advanced)** | User-defined extension entries — name, package, database, plus `requires_restart` and `cascade` toggles. For private extension RPMs that follow the same shape as the bundled ones. |
| **7. Output** | Filename (defaults to the file the runner was started with). |

Two action buttons at the bottom:

- **`👁 Preview YAML`** — renders server-side, displays in a dark monospace pane on the right. No disk I/O.
- **`💾 Save`** — atomic write to disk. If the target file already exists, it's renamed to `<path>.backup-YYYYMMDD-HHMMSS` before the new file is written. The success banner shows both the saved path and the backup path so you can `diff` after editing.

API surface (POST JSON, returns JSON):

```
/api/wizard/preview  → { yaml: string }
/api/wizard/save     → { ok, path, backup }
```

Validation runs on both endpoints — coordinator must be in the hosts list, standby ≠ coordinator, OS major in {7, 8, 9}, airgapped_http requires `base_url` (and `gpg_key_url` if `gpg_check`), airgapped_local requires an absolute `rpm_dir`. Errors come back as `{error: string}` with a 400 status and render as a red banner above the form.

### Auth + binding

By default the UI binds to `127.0.0.1:7878` and emits a warning if no auth token is set. Two ways to lock it down for shared networks:

```bash
# Option 1 — bind locally and tunnel via SSH
./whpg-deploy-ui --config cluster.yaml
ssh -L 7878:localhost:7878 deploy@node1   # from your laptop

# Option 2 — bind on all interfaces with a token
WHPG_UI_ADDR=0.0.0.0:7878 \
WHPG_UI_TOKEN=$(openssl rand -hex 32) \
./whpg-deploy-ui --config cluster.yaml
# Then access via http://node1:7878?token=<the-token>
```

Front the UI with nginx + TLS for production deployments. The binary itself does no TLS termination — that's an explicit decision, the cert lifecycle is somebody else's problem.

---

## Architecture

```
┌──────────────────────┐    ┌──────────────────────┐
│ whpg-deploy (CLI)    │    │ whpg-deploy-ui (Web) │
│ Cobra commands       │    │ React + SSE          │
└──────────┬───────────┘    └──────────┬───────────┘
           │                           │
           └───────────┬───────────────┘
                       │
                       ▼
        ┌──────────────────────────────┐
        │ internal/                    │
        │  preflight  osprep  install  │
        │  ssh-keys  datadirs  verify  │
        │  initdb  extensions          │
        │  extensions  smoketest       │
        │  perftest  prometheus        │
        │  collector  wem              │
        │  reset  env  wizard          │
        └──────────────┬───────────────┘
                       │
        ┌──────────────┴────────────────┐
        ▼              ▼                ▼
      node1          node2            node3
```

Both binaries share the same `internal/` packages — the UI is a thin shell over the same engine the CLI uses. Adding a new step means a new package + one entry in `cmd/whpg-deploy/main.go` and `internal/server/runner.go`.

---

## Configuration reference

A minimal 3-node `cluster.yaml`:

```yaml
version: "7.4.0"
admin_user: gpadmin
admin_password: "admin"

coordinator:
  hostname: node1
  address: node1
standby:
  hostname: node2
  address: node2
segments:
  - { hostname: node1, address: node1 }
  - { hostname: node2, address: node2 }
  - { hostname: node3, address: node3 }

ssh:
  user: root
  private_key_path: /root/.ssh/whpg_bootstrap
  port: 22

edb:
  source: online                # online | airgapped_http | airgapped_local
  subscription_token: ""        # reads from $EDB_SUBSCRIPTION_TOKEN (online mode only)
  os_major: 9
  # See "Air-gapped deployment" below for airgapped_http / airgapped_local examples.

os:
  disable_selinux: true
  disable_firewalld: true
  apply_sysctl: true
  apply_limits: true
  configure_etc_hosts: true     # render managed /etc/hosts block on every host
  enable_cgroup_v2: true        # set up cgroup v2 + gpdb.service systemd unit
  reboot_after_osprep: false    # set true to reboot every host after osprep

data_dirs:
  coordinator_dir: /data/coordinator
  segment_dirs:
    - /data/primary
    - /data/primary1
  mirror_dirs:
    - /data/primary_mirror
    - /data/primary_mirror1

initdb:
  db_name: gpadmin
  enable_mirroring: true
  primary_port_base: 6000
  mirror_port_base: 7000
  coordinator_port: 5432
  encoding: UNICODE
  allow_root_ebs_test: true     # test/dev only — allows data dirs on /
  force_reinit: true            # set false once cluster is stable

addon_packages:
  - whpg-backup
  - whpg7-flow-server
  - edb-whpg-copy

extensions:
  - name: vector
    package: edb-whpg7-pgvector
    databases: [gpadmin]

  - name: vchord
    package: edb-whpg7-vectorchord
    databases: [gpadmin]
    requires_restart: true

  - name: pgaudit
    package: edb-whpg7-pgaudit
    databases: [gpadmin]
    requires_restart: true

  - name: pgaa
    package: edb-whpg7-pgaa
    databases: [gpadmin]
    requires_restart: true
    library_name: pgaa,pgfs
    cascade: true
    systemd_service: seafowl

  - name: pxf
    package: edb-whpg7-pxf
    databases: [gpadmin]
    java_package: java-17-openjdk-headless
    pxf_init: true
    pxf_base: /usr/local/pxf-base
    pxf_servers:
      - name: minio
        endpoint: "http://172.31.26.242:9000"
        access_key: "minioadmin"
        secret_key_env: PXF_S3_SECRET_KEY
        path_style_access: true

  - name: diskquota
    package: edb-whpg7-diskquota
    library_name: diskquota-2.3        # version-suffixed; auto-corrected if missing
    requires_restart: true              # diskquota library must be in shared_preload_libraries
    create_database: true               # createdb diskquota BEFORE the rolling restart
    databases: [gpadmin]
    init_function: diskquota.init_table_size_table   # SELECT after CREATE EXTENSION

perftest:
  enabled: true
  disk_test: true
  network_test: true
  test_size_mb: 1024
  net_rounds: 1
```

`primaries_per_host` is auto-derived from `len(segment_dirs)` if omitted. If you set both, they must agree.

A documented example ships at [`configs/cluster_3nodes_pxf_perf.yaml`](configs/cluster_3nodes_pxf_perf.yaml).

---

## Air-gapped deployment

For sites without outbound internet egress, `whpg-deploy` supports two air-gapped modes that fully replace the public EDB repository. Set `edb.source` in `cluster.yaml` to select.

| Mode | When to use | Outbound traffic from cluster |
|---|---|---|
| `online` *(default)* | Cloud / DC with internet access | `downloads.enterprisedb.com` + `dl.fedoraproject.org` |
| `airgapped_http` | DC with internal nginx/apache mirror | Internal mirror only |
| `airgapped_local` | True air-gap (USB stick, NFS, classified networks) | None |

Air-gapped support is **end-to-end**: every step that installs RPMs (install, extensions, collector, wem) honours `edb.source`. In airgapped modes, dnf is scoped with `--disablerepo='*' --enablerepo='whpg-airgapped*'` so dependency resolution can NEVER fall back to the public internet — a missing package fails with a clear "package not found" error instead of a silent download.

Three ready-to-copy sample configs ship in [`configs/`](configs/):

- [`cluster_online.yaml`](configs/cluster_online.yaml) — internet access
- [`cluster_airgapped_http.yaml`](configs/cluster_airgapped_http.yaml) — internal HTTP/HTTPS mirror
- [`cluster_airgapped_local.yaml`](configs/cluster_airgapped_local.yaml) — file:// repo on each host
- [`README-airgapped-samples.md`](configs/README-airgapped-samples.md) — decision matrix + comparison table

### Quick path: `airgapped_local` end-to-end (3 scripts)

For mode 3 (local file:// repo) the helper toolchain in [`scripts/airgapped/`](scripts/airgapped/) handles the full pipeline. Run on a host with internet access (operator's laptop or jump host), then transfer the bundle to your air-gapped cluster.

**Step 1 — download the bundle (internet host, ~3 minutes, 1–3 GB):**

```bash
export EDB_SUBSCRIPTION_TOKEN=<your token>
export OS_MAJOR=9                                  # auto-detected on RHEL/Rocky 9
./scripts/airgapped/download-airgapped-rpms.sh
# → ./whpg-airgapped-bundle/   (single dir with all RPMs + repodata + GPG keys)
# → ./whpg-airgapped-bundle.tar.gz   (for transport via USB / scp)
```

The script downloads WHPG core + extensions + observability collector + WEM + EPEL deps + RHEL deps via `dnf download --resolve --alldeps`, runs `createrepo_c`, and verifies critical packages (`warehouse-pg-7`, `libuv`) are present. Fails fast if anything's missing.

**Step 2 — distribute to cluster hosts:**

```bash
# Either rsync (default, fast, requires SSH from controller to nodes):
HOSTS="node1 node2 node3" ./scripts/airgapped/distribute-rpms.sh

# Or via tarball + USB for true air-gap:
MODE=tarball TARBALL=./whpg-airgapped-bundle.tar.gz ./scripts/airgapped/distribute-rpms.sh
```

The script wipes `/var/local/whpg-rpms/` on each host, transfers the bundle, and verifies `repodata/repomd.xml` exists post-transfer.

**Step 3 — verify each host is install-ready:**

```bash
HOSTS="node1 node2 node3" ./scripts/airgapped/verify-airgapped.sh
```

Per host: checks repodata exists, RPM count ≥ 30, critical packages present (warehouse-pg-7, libuv), file:// repo usable by dnf, dry-run install of warehouse-pg-7 succeeds. Optionally with `CHECK_OUTBOUND=1` it also verifies your iptables LOG rules show no public traffic.

**Step 4 — point `cluster.yaml` at the bundle and deploy:**

```yaml
edb:
  source: airgapped_local
  os_major: 9
  airgapped_local:
    rpm_dir:   /var/local/whpg-rpms
    gpg_check: false                 # often disabled for true air-gap
```

```bash
./whpg-deploy --config cluster.yaml all
```

Expected: install completes in 30–60s (real install from local repo), collector + wem complete in 15–30s each (no outbound traffic). Total pipeline: ~5 minutes for a 3-node cluster.

### Mode 2 — internal HTTP/HTTPS mirror

For larger deployments where you maintain a central nginx/apache mirror, build the mirror tree once with `build-mirror.sh` (uses `reposync` for incremental updates):

```bash
export EDB_SUBSCRIPTION_TOKEN=<your token>
export OS_MAJOR=9
./scripts/airgapped/build-mirror.sh
# → ./whpg-mirror/edb-whpg7-mirror/rhel9/   (rsync this to your nginx server)
# → ./whpg-mirror/epel/9/                   (separately rsync this too)
```

Then in `cluster.yaml`:

```yaml
edb:
  source: airgapped_http
  os_major: 9
  airgapped_http:
    base_url:    "https://repo.internal.corp/edb-whpg7-mirror/rhel9"
    gpg_key_url: "https://repo.internal.corp/edb-whpg7-mirror/RPM-GPG-KEY-EDB"
    gpg_check:   true
    epel_base_url:    "https://repo.internal.corp/epel/9"
    epel_gpg_key_url: "https://repo.internal.corp/epel/RPM-GPG-KEY-EPEL-9"
    # Optional HTTP basic auth
    # username: deploy
    # password_env: INTERNAL_REPO_PASSWORD
```

The deployer renders `/etc/yum.repos.d/whpg-airgapped.repo` on every cluster host pointing at the internal mirror, imports the GPG key via `rpm --import`, and refreshes metadata. No `gpsupp setup.rpm.sh` curl, no public-internet traffic.

### Verifying the air-gap

To prove zero outbound traffic during a deploy, set up iptables LOG rules before running the pipeline:

```bash
for h in node1 node2 node3; do
  ssh $h '
    iptables -I OUTPUT -d downloads.enterprisedb.com -j LOG --log-prefix "EDB-OUT: "
    iptables -I OUTPUT -d dl.fedoraproject.org      -j LOG --log-prefix "EPEL-OUT: "
    dmesg --clear
  '
done

./whpg-deploy --config cluster.yaml all

for h in node1 node2 node3; do
  ssh $h 'dmesg | grep -E "EDB-OUT|EPEL-OUT"'
done
# Should be EMPTY for a true air-gapped run
```

### Library version safety

When an extension declares a versioned `library_name` (e.g. `diskquota-2.3`) and the requested `.so` is missing on the coordinator, the deployer reads the extension's `.control` file (`default_version` field) and **auto-corrects** with a clear warning. This prevents the gpstart-can't-load-library death spiral when the EDB-shipped version drifts from what the YAML declares (e.g. doc says `diskquota-2.2` but EDB shipped 2.3).

### Resetting the cluster (`scripts/wipe.sh`)

To tear down a cluster between iterations (especially useful when testing airgapped from a state with online repos still present):

```bash
./scripts/wipe.sh                       # full wipe with confirm
./scripts/wipe.sh --no-confirm          # no prompt (CI)
./scripts/wipe.sh --keep-rpms           # fast reset between iterations of same deploy
./scripts/wipe.sh --keep-config         # preserve /etc/wem + /etc/alloy + .repo files
HOSTS="node1 node2 node3 node4" ./scripts/wipe.sh   # custom topology
```

Five phases: stops processes (wem, alloy, seafowl, postgres, pxf, gpadmin) → uninstalls RPMs (extensions + observability + WEM + WHPG base) → wipes data dirs + /tmp locks → removes `.repo` files + generated config (`/etc/wem`, `/etc/alloy`) → local cleanup (`cluster.sav`, prune old logs).

Intentionally preserved: `gpadmin` user account + SSH keys, `/etc/hosts` managed block, `/etc/systemd/system/gpdb.service` (cgroup v2 setup), `/var/local/whpg-rpms` (the airgapped bundle stays distributed).

### `/etc/hosts` management

When `os.configure_etc_hosts: true`, `osprep` maintains a marker-delimited block in `/etc/hosts` on every cluster host:

```
# Existing operator entries above stay untouched
127.0.0.1    localhost

# BEGIN whpg-deploy managed block — do not edit between markers
172.31.28.25     node1
172.31.30.143    node2
172.31.20.57     node3
# END whpg-deploy managed block

# Operator entries below also preserved
192.168.1.42    internal-monitoring
```

**Why this matters.** Greenplum/WarehousePG resolves hostnames intensively at runtime: `gpinitsystem` contacts segments by hostname, `gp_segment_configuration` stores hostnames for primary→mirror replication, `gpssh` fan-outs, and bashrc exports all depend on it. If DNS is unreliable (private VPC without Route53 internal, corp DNS overloaded, no DNS at airgap bootstrap), operations fail with cryptic "could not translate host name" errors. The `/etc/hosts` block makes the cluster self-contained — no DNS dependency.

**Properties.** Idempotent (re-running only replaces the managed block), atomic (awk-based extract + temp file + `mv`, so a killed run never leaves a half-written `/etc/hosts`), and preserves manual entries outside the markers.

### Verifying zero outbound traffic

To prove your cluster doesn't reach the public internet during `install`:

```bash
# Before running install:
sudo iptables -I OUTPUT -d downloads.enterprisedb.com -j LOG --log-prefix "EDB-OUT: "
sudo iptables -I OUTPUT -d dl.fedoraproject.org      -j LOG --log-prefix "EPEL-OUT: "

./whpg-deploy --config cluster.yaml install

# Expected: empty
dmesg | grep -E "EDB-OUT|EPEL-OUT"
```

See [`scripts/airgapped/README.md`](scripts/airgapped/README.md) for the full air-gap workflow including nginx config, USB stick transfer pattern, and frozen-tarball compliance audit notes.

---

## Extensions

| Extension | Package | Notes |
|---|---|---|
| `pgvector` | `edb-whpg7-pgvector` | Vector embeddings for similarity search |
| `vchord` | `edb-whpg7-vectorchord` | High-performance vector index. Requires restart (`shared_preload_libraries`) |
| `pgaudit` | `edb-whpg7-pgaudit` | Detailed session and object audit logging |
| `pgaa + pgfs` | `edb-whpg7-pgaa` | Analytics accelerator. Installs `pgaa` and `pgfs`, manages `seafowl` systemd service |
| `pxf` | `edb-whpg7-pxf` | Federated S3/HDFS queries via Hadoop FileSystem API. Needs Java 17 |
| `diskquota` | `edb-whpg7-diskquota` | Per-schema/role/tablespace disk quotas. Singleton config DB + post-install UDF init |

Each extension entry supports:
- `package` — dnf package name
- `databases` — list of DBs to `CREATE EXTENSION` in
- `requires_restart` — adds to `shared_preload_libraries` + rolling restart (`gpstop -ar`)
- `library_name` — explicit library name(s) for `shared_preload_libraries` (comma-separated for multi). Versioned names like `diskquota-2.3` are validated against `/usr/edb/whpg7/lib/postgresql/`; if the requested `.so` is missing, the deployer reads the extension's `.control` file and **auto-corrects** with a clear warning. This prevents the gpstart-can't-load-library death spiral when EDB ships a newer point release.
- `cascade` — issues `CREATE EXTENSION ... CASCADE`
- `systemd_service` — start + enable a systemd unit shipped by the package
- `create_database` — runs `createdb <Name>` on the coordinator **before** the SPL update + restart. Required for extensions with a singleton config DB the shared library opens at startup (`diskquota` documents this as install step 1). Idempotent via `pg_database` lookup.
- `init_function` — fully-qualified function name (e.g. `diskquota.init_table_size_table`) executed via `SELECT <init_function>();` in each target DB **after** `CREATE EXTENSION` succeeds. Required for extensions with a one-time setup UDF (`diskquota` is non-functional until this runs).

PXF specifics (top-level fields on the extension):
- `java_package` — JDK to install (default `java-17-openjdk-headless`; PXF 8 requires Java 17 or 21)
- `pxf_init` — runs `pxf cluster prepare/register/start` and patches `JAVA_HOME` in `pxf-env.sh`
- `pxf_base` — path for `$PXF_BASE` (default `/usr/local/pxf-base`)
- `pxf_servers[]` — list of named S3 backends. Each renders `$PXF_BASE/servers/<name>/s3-site.xml` and is selectable from SQL via `&SERVER=<name>` in the LOCATION URL

---

## Querying the data lake

Once PXF is up:

```sql
CREATE EXTERNAL TABLE prices (
  symbol text, date date, open float, close float, volume int8
)
LOCATION ('pxf://pxf-test/prices_*.csv?SERVER=minio&PROFILE=s3:text')
FORMAT 'CSV';

SELECT symbol, COUNT(*) FROM prices GROUP BY symbol;
```

The query runs in parallel across all segments. Multiple `pxf_servers` entries can coexist — point at different MinIO instances, different AWS accounts, or different regions.

---

## CLI reference

```
whpg-deploy [command] [flags]

Setup / one-shot commands:
  init                 Generate a cluster.yaml interactively
  validate             Parse cluster.yaml and report any issues (no SSH)

Pipeline steps:
  preflight            Validate OS, RAM, filesystem
  osprep               Apply OS tuning, /etc/hosts block, cgroup v2, gpdb.service
  install              Install WHPG packages
  ssh-keys             Configure passwordless SSH for gpadmin
  datadirs             Create coordinator + segment + mirror directories
  verify               gpssh fan-out connectivity test
  initdb               Run gpinitsystem + gpinitstandby
  extensions           Install extensions and addon packages (incl. diskquota)
  smoketest            Run psql health checks
  perftest             Run gpcheckperf (disk + network)
  prometheus           Install + run a Prometheus server (metrics backend)
  loki                 Install + run a Grafana Loki server (log backend, required by collector)
  collector            Deploy WHPG observability collector (alloy → Prometheus + Loki)
  wem                  Deploy WHPG Enterprise Manager portal on the coordinator

Composite + maintenance:
  all                  Run the entire pipeline (preflight → wem)
  from <step>          Resume the pipeline from <step> through the end
  reset [--yes]        DESTRUCTIVE — tear down cluster (gpdeletesystem +
                       wipe data dirs + wipe PXF_BASE + clean rc files)
  psql                 Open a psql shell on the coordinator

Persistent flags:
  --config <path>      Path to cluster.yaml (default: ./cluster.yaml)
  --env <path>         Path to .env file (default: ./.env, then
                       ~/.config/whpg-deploy/env)
```

Web UI:

```
whpg-deploy-ui [flags]
  --config <path>      Path to cluster.yaml (default: ./cluster.yaml)
  --addr <host:port>   Bind address (overrides WHPG_UI_ADDR)
  --log-dir <path>     Audit log directory (overrides WHPG_LOG_DIR)
  --env <path>         Path to .env file
```

---

## Environment variables

Both binaries auto-load `.env` from the current directory, then `~/.config/whpg-deploy/env`. Process env always wins over file values, so CI systems can inject secrets directly.

| Variable | When required | Purpose |
|---|---|---|
| `EDB_SUBSCRIPTION_TOKEN` | Always | Authenticates to EDB private dnf repos |
| `PXF_S3_SECRET_KEY` | If a `pxf_servers[*].secret_key_env` entry references it | The S3 secret to write into `s3-site.xml` |
| `WHPG_LOG_DIR` | Optional | Audit log directory (default `/var/log/whpg-deploy`) |
| `WHPG_AUDIT_LOG` | Optional | Override the auto-generated audit log filename |
| `WHPG_TRACE_LOG` | Optional | Separate path for verbose SSH command echo |
| `WHPG_UI_ADDR` | Optional | UI bind address (default `127.0.0.1:7878`) |
| `WHPG_UI_AUTH_TOKEN` | Optional | If set, UI requires `Authorization: Bearer <token>` |

`secret_key_env` is configurable per server, so you can have multiple S3 backends each reading from a different env var (e.g., `MINIO_KEY` and `AWS_KEY`).

`.env.example` ships in the repo as a documented template. `.env` itself is gitignored.

---

## Operating notes

- **Re-runnable.** Every step is idempotent. If something fails, fix it and re-run from that step or `from <step>`.
- **Logs.** CLI tees output to stderr and an audit log file under `WHPG_LOG_DIR`. UI persists per-run audit logs in the same directory plus a `whpg-deploy-latest.log` symlink to the current run.
- **Secrets.** `cluster.yaml` and `.env` are both gitignored. Use `configs/cluster.*.yaml` examples as templates and never commit your real one.
- **Test mode.** `allow_root_ebs_test: true` lets data dirs live on `/` — convenient for quick AWS testing, **never** in production.
- **Reboot.** OS tuning is applied via `sysctl --system` and effective immediately. If you need a clean state (pre-existing kernel tuning suspected), set `os.reboot_after_osprep: true` for an automated sequential reboot. **RHEL 8** also needs a reboot to flip cgroup v1 → v2 if `enable_cgroup_v2` is set; the deployer detects this and surfaces the requirement.
- **`/tmp` permissions.** Some RHEL/Rocky AMIs ship `/tmp` at mode 0755 instead of the standard 1777. `osprep` forces it back idempotently — gpadmin must be able to write there or `gpinitsystem` FATALs early with `/tmp/cluster_tmp_file.<pid>: Permission denied`.
- **`/etc/hosts`.** With `os.configure_etc_hosts: true`, the deployer maintains a marker-delimited block on every host with all cluster members. Manual entries outside the block are preserved. Required when DNS isn't reliable for the cluster's private addresses.
- **cgroup v2.** With `os.enable_cgroup_v2: true`, `osprep` installs `/etc/systemd/system/gpdb.service` and delegates the `+cpuset +io +cpu +memory` controllers to gpadmin. Setting `gp_resource_manager = group-v2` and reloading is left to the operator (run `gpconfig -c gp_resource_manager -v group-v2` then `gpstop -far`); there is no longer a dedicated `resgroup` pipeline step.
- **Library version safety.** When an extension declares a versioned `library_name` like `diskquota-2.3` and the corresponding `.so` is missing on the coordinator, the deployer reads the extension's `.control` file (`default_version` field) and auto-corrects with a clear warning. Prevents the gpstart-can't-load-library death spiral that bricks the whole cluster on a stale `library_name` (e.g. doc says `diskquota-2.2` but EDB shipped 2.3).
- **alloy startup race.** The `collector` step retries `systemctl is-active alloy` for up to 30 seconds after `deploy-observability` returns, since alloy can take a few seconds to transition `activating` → `active` while reading + validating its config.
- **Reset and redeploy.** `whpg-deploy reset --yes` is the symmetric inverse of `all`: stops PXF and Seafowl, runs `gpdeletesystem -df`, wipes data dirs and `$PXF_BASE`, removes the deployer block from gpadmin's bashrc/profile, then verifies clean state. Useful for iterating on YAML changes during dev — combined with `from initdb` it's a ~5 min round trip vs. ~14 min for `all`.

---

## Project layout

```
.
├── cmd/
│   ├── whpg-deploy/             # Cobra CLI entrypoint
│   └── whpg-deploy-ui/          # HTTP server entrypoint
├── internal/
│   ├── config/                  # YAML schema + Validate()
│   ├── env/                     # .env loader (autoload + process env override)
│   ├── ssh/                     # Pool of SSH clients with FanOut helpers
│   ├── logx/                    # Logger interface shared by all steps
│   ├── preflight/
│   ├── osprep/                  # sysctl/limits + /etc/hosts + cgroup v2 + gpdb.service
│   ├── install/
│   ├── sshkeys/
│   ├── datadirs/
│   ├── verify/
│   ├── initdb/
│   ├── extensions/              # CREATE EXTENSION + libraries + PXF init + diskquota
│   ├── smoketest/
│   ├── perftest/                # gpcheckperf wrapper
│   ├── prometheus/              # installs the Prometheus metrics backend
│   ├── loki/                    # installs the Loki log backend (required by collector)
│   ├── collector/               # alloy → Prometheus + Loki
│   ├── wem/                     # WHPG Enterprise Manager portal
│   ├── reset/                   # tear-down + verify-clean
│   ├── wizard/                  # `whpg-deploy init` interactive YAML generator
│   └── server/                  # HTTP API + embedded React UI
│       └── web/index.html       # Single-file React app (go:embed)
├── configs/                     # Example cluster.yaml files (sanitized)
├── scripts/
│   └── ssh-bootstrap/           # n-to-n root SSH setup helpers
├── docs/                        # Project deck (.pptx) and other docs
├── install.sh                   # Bootstrap installer
├── .env.example                 # Documented .env template
└── README.md
```

---

## Roadmap

Shipped:
- 14-step pipeline with resume-from-step
- CLI + Web UI sharing the same engine
- Interactive wizard with annotated YAML output
- 6 extensions (pgvector, vchord, pgaudit, pgaa, pxf, diskquota)
- PXF named servers (multiple S3 backends)
- gpcheckperf integration + audit logging
- `.env` autoload, `validate`, `reset` commands
- SSH bootstrap helper scripts (`scripts/ssh-bootstrap/`)
- Logo + favicon in UI
- Managed `/etc/hosts` block on every cluster host
- cgroup v2 + `gpdb.service` + delegated controllers
- `prometheus` + `loki` backend install steps (auto-enabled with WEM)
- Extension lifecycle hooks: `create_database` (pre-restart) + `init_function` (post-CREATE EXTENSION)
- Library-version auto-correction from `.control` files (avoids gpstart load failures)
- Observability collector (alloy → Prometheus + Loki) with retry-aware health check
- WEM portal step (Enterprise Manager on the coordinator)
- **Air-gapped installation: HTTP/HTTPS internal mirror or local file:// repo** — `build-mirror.sh` helper for one-shot mirror creation

Planned:
- Pre-built binaries via GitHub Releases (no Go install needed)
- Auto-discovery (`whpg-deploy detect node1,node2,node3`)
- `add-standby` / `add-segments` for live cluster expansion
- More PXF backends (HDFS, JDBC, Hive)
- Backup/restore wiring (`gpbackup` + S3)
- `whpg-deploy status` — interactive cluster health view
- UI Bearer auth middleware (env var defined, middleware TBD)
- Kubernetes operator wrapper (long-term)

---

## License

Apache 2.0.

---

## Contact

Franck Sidi · `franck.sidi@enterprisedb.com`
GitHub · [github.com/EnterpriseDB/whpg-deploy](https://github.com/EnterpriseDB/whpg-deploy)


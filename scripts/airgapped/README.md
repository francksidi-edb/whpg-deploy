# Air-gapped deployment helpers

For sites without outbound internet access. Two strategies are supported:

| Strategy | Pros | Cons |
|---|---|---|
| **Internal HTTP/HTTPS mirror** | One repo, all hosts share. Easy to update. | Requires reachability between cluster hosts and the mirror. |
| **Local file-system repo** | Truly air-gapped, no networking. Works on USB stick. | Each host needs its own copy of the RPMs. |

## Workflow

### 1. On a host WITH internet access (the "builder")

```bash
export EDB_SUBSCRIPTION_TOKEN=<your token>
export OS_MAJOR=9                          # or 8

./build-mirror.sh
```

Output: a `whpg-mirror/` directory with:

```
whpg-mirror/
├── edb-whpg7-mirror/
│   ├── rhel9/                         # all WHPG + extension RPMs
│   │   ├── repodata/
│   │   └── *.rpm
│   └── RPM-GPG-KEY-EDB
└── epel/
    ├── 9/                             # EPEL deps WHPG needs
    │   ├── repodata/
    │   └── *.rpm
    └── RPM-GPG-KEY-EPEL-9
```

Typical size: 1-3 GB depending on extensions.

### 2a. Deploy to internal HTTPS mirror

```bash
rsync -av whpg-mirror/ \
  user@nginx-host:/srv/www/mirror/

# Configure nginx (one-time):
cat > /etc/nginx/conf.d/whpg-mirror.conf <<'EOF'
server {
  listen 443 ssl http2;
  server_name repo.internal.corp;
  ssl_certificate     /etc/pki/tls/certs/repo.internal.corp.crt;
  ssl_certificate_key /etc/pki/tls/private/repo.internal.corp.key;
  root /srv/www/mirror;
  autoindex on;
}
EOF
systemctl reload nginx
```

Then in your `cluster.yaml`:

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
```

### 2b. Deploy to truly air-gapped hosts (file mirror)

Copy the mirror tree to each cluster host (USB stick, secure file transfer, etc.):

```bash
# On the air-gapped controller:
for h in node1 node2 node3; do
  rsync -av whpg-mirror/edb-whpg7-mirror/rhel9/ \
    root@$h:/var/local/whpg-rpms/
done
```

Then in your `cluster.yaml`:

```yaml
edb:
  source: airgapped_local
  os_major: 9
  airgapped_local:
    rpm_dir:   /var/local/whpg-rpms
    gpg_check: false                     # often disabled for true airgap
```

### 3. Run the deployer normally

The deployer auto-detects `edb.source` and skips all the
`downloads.enterprisedb.com` curl calls:

```bash
./whpg-deploy --config cluster.yaml validate
./whpg-deploy --config cluster.yaml all
```

## Verification

To confirm zero outbound traffic during the install step:

```bash
# On any cluster host, before running install:
sudo iptables -I OUTPUT -d downloads.enterprisedb.com -j LOG --log-prefix "EDB-OUT: "
sudo iptables -I OUTPUT -d dl.fedoraproject.org      -j LOG --log-prefix "EPEL-OUT: "

./whpg-deploy --config cluster.yaml install

# Check kernel log:
dmesg | grep -E "EDB-OUT|EPEL-OUT"
# Expected: nothing
```

## Updating the mirror

The mirror tree is just a directory. To pull new package versions:

```bash
# On the builder, with internet:
./build-mirror.sh                # idempotent — only downloads new RPMs

# Then re-rsync to your nginx host or cluster hosts.
```

## Pinning versions

If you want a frozen snapshot (e.g. for reproducible compliance audits):

```bash
# On the builder:
./build-mirror.sh
tar -czf whpg-mirror-2026-05-06.tar.gz whpg-mirror/

# Copy the tarball to your air-gapped network. Untar there, configure
# repo, deploy. The exact same RPM bytes will be used by every host
# every time.
```



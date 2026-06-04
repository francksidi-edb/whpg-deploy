# SSH Bootstrap for 3-Node Cluster

Sets up passwordless root SSH between three AWS EC2 nodes (`node1b`, `node2b`, `node3b`) using a shared ed25519 bootstrap key. After running, any node can `ssh root@nodeXb` to any other node — required for cluster software like Greenplum.

## Prerequisites

- 3 EC2 instances launched from the same AWS keypair (`greenplum.pem`)
- The `.pem` file at `~/Downloads/greenplum.pem`
- Security groups allowing SSH (port 22) between the three private IPs
- `ec2-user` is the default login user (Amazon Linux)

## Files

| File | Purpose |
|---|---|
| `variables.sh` | Defines `$KEY`, `$NODE{1,2,3}_PUB`, `$NODE{1,2,3}_PRIV`. **Edit this when IPs change.** |
| `nodes.sh` | Sets hostname on each node, copies `ec2-user`'s authorized_keys to root, enables root SSH by key |
| `bloc1.sh` | Writes `/etc/hosts` cluster entries on all 3 nodes |
| `bloc2.sh` | Generates ed25519 bootstrap key on node1b, distributes priv+pub to node2b/3b, adds pub to all `authorized_keys` |
| `bloc3.sh` | Writes `/root/.ssh/config` on all 3 nodes so `ssh node2b` uses the bootstrap key automatically |
| `bloc4.sh` | Runs a 3×3 SSH matrix test from node1b |
| `keys.sh` | All-in-one alternative: does bloc1 + bloc2 + bloc3 from a single SSH session into node1b |
| `validate.sh` | Same as bloc4 — standalone matrix test |

## Two paths to the same result

### Path A — All-in-one (faster)

```bash
. variables.sh
. nodes.sh
. keys.sh
. validate.sh
```

### Path B — Step by step (more visibility, easier to debug)

```bash
. variables.sh
. nodes.sh
. bloc1.sh
. bloc2.sh
. bloc3.sh
. bloc4.sh
```

> **Important:** use `.` (source) or `source`, **not** `bash` or `./`. The env vars from `variables.sh` must persist into the other scripts.

## Updating for new VMs

When AWS rotates your instances, only `variables.sh` needs editing. Get the new IPs from `nodes.txt` (format: `PRIV_IP PUB_IP hostname`), then update the 6 IP variables. Everything else is hostname/IP-agnostic.

## Expected output

`bloc4.sh` / `validate.sh` should print exactly 9 lines:

```
[OK]   node1b -> node1b
[OK]   node1b -> node2b
[OK]   node1b -> node3b
[OK]   node2b -> node1b
[OK]   node2b -> node2b
[OK]   node2b -> node3b
[OK]   node3b -> node1b
[OK]   node3b -> node2b
[OK]   node3b -> node3b
```

Anything else means a step is broken — see troubleshooting below.

## How it works

1. **`nodes.sh`** logs in as `ec2-user` (the only user with the AWS keypair pre-installed), then `sudo`s to copy `~/.ssh/authorized_keys` to `/root/.ssh/`. It also strips Amazon Linux's `command="echo Please login as ec2-user..."` wrapper that would otherwise block root login, and sets `PermitRootLogin prohibit-password` so root can log in **only** by key.

2. **`bloc1.sh`** populates `/etc/hosts` with the **private** IPs of all three nodes mapped to `node1b/2b/3b`. This lets nodes refer to each other by hostname inside the VPC without DNS.

3. **`bloc2.sh`** generates a fresh ed25519 keypair on node1b (`/root/.ssh/whpg_bootstrap`), trusts it on node1b, then copies both halves to node2b and node3b and adds the public key to each node's `authorized_keys`. Result: any node can `ssh` to any node as root.

4. **`bloc3.sh`** writes `/root/.ssh/config` on each node so that `ssh node2b` (without `-i`) automatically uses the bootstrap key.

5. **`bloc4.sh`** runs a 3×3 matrix from node1b: it SSHes to each `src`, then from `src` SSHes to each `dst`, and checks the returned hostname matches.

## Security note

The `whpg_bootstrap` key is shared between all three nodes (priv key on every node). That's deliberate — it's how cluster tools expect mutual passwordless SSH to work — but it means **a compromise of any one node = compromise of all three**. The original AWS keypair (`aws-keypair.pem`) is *not* needed for cluster operation after bootstrap; only `keys.sh` copies it to node1b, and you can delete it afterward:

```bash
ssh -i $KEY root@$NODE1_PUB 'rm -f /root/.ssh/aws-keypair.pem'
```

## Troubleshooting

**`/root/.ssh/whpg_bootstrap: No such file or directory` during `bloc2.sh`**
You ran an old version of `bloc2.sh` that assumed the key already existed. The current version generates it automatically. Re-pull `bloc2.sh`.

**`[FAIL] ... : Warning: Permanently added ... hostname` in `bloc4.sh`**
First-time `known_hosts` warning bleeding into stdout. The current version uses `LogLevel=ERROR` to suppress these. Re-pull `bloc4.sh`.

**`[FAIL] ... Permission denied (publickey)`**
The bootstrap key isn't in `authorized_keys` on the target. Re-run `bloc2.sh`.

**Connection timeouts between private IPs**
Security group is blocking. Make sure all 3 instances share an SG (or have rules) allowing port 22 from each other's private IPs / the VPC CIDR.

**`echo $NODE1_PUB` prints blank**
You ran `bash variables.sh` instead of `. variables.sh`. Re-source it.

**`bloc1.sh` re-run appends duplicates to `/etc/hosts`**
The `sed` cleanup only matches when there's a blank line after the cluster block. If `/etc/hosts` ends mid-block, it won't clean up. Manually edit or wipe the cluster block before re-running.

## File locations on the nodes after bootstrap

```
/root/.ssh/
├── authorized_keys       # contains AWS pubkey + whpg_bootstrap.pub
├── config                # auto-uses whpg_bootstrap for node1b/2b/3b
├── known_hosts           # populated on first SSH to each peer
├── whpg_bootstrap        # private key (600)
└── whpg_bootstrap.pub    # public key (644)
```

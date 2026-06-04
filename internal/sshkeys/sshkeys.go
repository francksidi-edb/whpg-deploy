package sshkeys

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Setup performs the equivalent of the install-guide ssh-copy-id + gpssh-exkeys flow,
// but driven entirely by the controller — we never need an interactive password prompt
// because we already have root SSH on every host (via the controller key) and we install
// gpadmin's keypair through that channel.
//
// Sequence:
//  1. Generate a keypair as gpadmin on the coordinator (idempotent).
//  2. Read the resulting public key.
//  3. Append it to ~gpadmin/.ssh/authorized_keys on every host (1-n passwordless SSH).
//  4. Build the hostfile_exkeys with all hostnames + extra interface names.
//  5. Run gpssh-exkeys on the coordinator to enable n-n passwordless SSH.
func Setup(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH connection to coordinator %s", c.Coordinator.Address)
	}

	log.Info("generating gpadmin keypair on coordinator (if missing)")
	gen := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'test -f ~/.ssh/id_rsa || ssh-keygen -t rsa -b 4096 -N "" -f ~/.ssh/id_rsa'`,
		c.AdminUser)
	if _, err := coord.MustRun(ctx, gen); err != nil {
		return fmt.Errorf("generate gpadmin key on coordinator: %w", err)
	}

	pub, err := coord.MustRun(ctx, fmt.Sprintf("cat /home/%s/.ssh/id_rsa.pub", c.AdminUser))
	if err != nil {
		return fmt.Errorf("read gpadmin pubkey: %w", err)
	}
	pub = strings.TrimSpace(pub)
	if pub == "" {
		return fmt.Errorf("empty pubkey from coordinator")
	}

	log.Info("distributing gpadmin pubkey to every host")
	if err := pool.FanOut(ctx, 16, func(ctx context.Context, host string, cli *ssh.Client) error {
		add := fmt.Sprintf(
			`grep -qxF %[2]q /home/%[1]s/.ssh/authorized_keys || echo %[2]q >> /home/%[1]s/.ssh/authorized_keys`,
			c.AdminUser, pub)
		_, err := cli.MustRun(ctx, add)
		return err
	}); err != nil {
		return fmt.Errorf("distribute pubkey: %w", err)
	}

	var lines []string
	for _, h := range c.AllHosts() {
		lines = append(lines, h.Hostname)
		lines = append(lines, h.Interfaces...)
	}
	hostfile := strings.Join(lines, "\n") + "\n"
	hostfilePath := fmt.Sprintf("/home/%s/hostfile_exkeys", c.AdminUser)

	log.Info(fmt.Sprintf("writing hostfile_exkeys with %d entries", len(lines)))
	if err := coord.Put(ctx, []byte(hostfile), hostfilePath, "0644"); err != nil {
		return fmt.Errorf("write hostfile_exkeys: %w", err)
	}
	if _, err := coord.MustRun(ctx, fmt.Sprintf("chown %[1]s:%[1]s %s", c.AdminUser, hostfilePath)); err != nil {
		return err
	}

	// Pre-populate gpadmin's known_hosts on the coordinator with each host's keys.
	// gpssh-exkeys uses paramiko under the hood, which honors known_hosts but does NOT
	// read ~/.ssh/config — so StrictHostKeyChecking=no there has no effect. The reliable
	// fix is to ssh-keyscan every host (including node1 itself) and write the result to
	// gpadmin's known_hosts before invoking gpssh-exkeys.
	var scanTargets []string
	for _, h := range c.AllHosts() {
		scanTargets = append(scanTargets, h.Hostname)
		// Also scan by address if it differs from hostname (e.g. IP address). This avoids
		// repeated entries when address == hostname.
		if h.Address != "" && h.Address != h.Hostname {
			scanTargets = append(scanTargets, h.Address)
		}
		scanTargets = append(scanTargets, h.Interfaces...)
	}
	log.Info(fmt.Sprintf("populating gpadmin known_hosts (ssh-keyscan %d targets)", len(scanTargets)))
	scanCmd := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'mkdir -p ~/.ssh && chmod 700 ~/.ssh && `+
			`ssh-keyscan -t rsa,ecdsa,ed25519 -T 5 %s 2>/dev/null > ~/.ssh/known_hosts && `+
			`chmod 600 ~/.ssh/known_hosts'`,
		c.AdminUser, strings.Join(scanTargets, " "))
	if _, err := coord.MustRun(ctx, scanCmd); err != nil {
		return fmt.Errorf("ssh-keyscan for known_hosts: %w", err)
	}

	// Also write a permissive ssh_config — even though gpssh-exkeys ignores it, gpadmin's
	// interactive shells and other gp* tools (gpssh, gpstart) honor it, and it stops the
	// "yes/no" prompt on first ssh after the cluster is up.
	prep := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'cat > /home/%[1]s/.ssh/config <<EOF
Host *
    StrictHostKeyChecking no
    LogLevel ERROR
EOF
chmod 600 /home/%[1]s/.ssh/config'`, c.AdminUser)
	if _, err := coord.MustRun(ctx, prep); err != nil {
		return fmt.Errorf("write gpadmin ssh config: %w", err)
	}

	log.Info("running gpssh-exkeys for n-n passwordless SSH (as gpadmin login shell)")
	exkeys := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && gpssh-exkeys -f %s'`,
		c.AdminUser, hostfilePath)
	if _, err := coord.MustRun(ctx, exkeys); err != nil {
		return fmt.Errorf("gpssh-exkeys: %w", err)
	}
	return nil
}

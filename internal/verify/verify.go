package verify

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run executes `gpssh -f hostfile_exkeys -e 'ls -ld /usr/edb/whpg7'` on the coordinator
// as the gpadmin login shell (so greenplum_path.sh can be re-sourced cleanly and PAM
// session limits apply, matching how an operator would run it interactively).
//
// gpssh -e prefixes every output line with [hostname]. We log everything verbatim
// so the operator can see exactly what each host reported, then check that each
// host returned at least one line whose ls output mentions the admin user.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}
	log.Info("running gpssh ls " + product.Home(c) + " across the cluster (as gpadmin login shell)")
	cmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && gpssh -f /home/%[1]s/hostfile_exkeys -e "ls -ld `+product.Home(c)+`"'`,
		c.AdminUser)
	out, err := coord.MustRun(ctx, cmd)
	if err != nil {
		// Dump whatever output we got so the operator can diagnose.
		for _, l := range strings.Split(out, "\n") {
			if l != "" {
				log.Info(l)
			}
		}
		return fmt.Errorf("verify: gpssh failed: %w", err)
	}

	// Index every line by host. gpssh -e emits lines like "[hostname] <text>".
	// For each host that appears in the output, we want to confirm the admin user
	// shows up SOMEWHERE in that host's lines (i.e. in its ls output).
	hostsSeen := map[string]bool{}
	hostsOK := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		log.Info(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		rb := strings.Index(line, "] ")
		if rb < 0 {
			continue
		}
		host := line[1:rb]
		body := strings.TrimSpace(line[rb+2:])
		hostsSeen[host] = true
		if strings.Contains(body, c.AdminUser) {
			hostsOK[host] = true
		}
	}

	if len(hostsSeen) == 0 {
		return fmt.Errorf("verify: gpssh produced no recognizable host output (got %d bytes)", len(out))
	}
	var bad []string
	for h := range hostsSeen {
		if !hostsOK[h] {
			bad = append(bad, h)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("verify: %d host(s) did not show %s ownership of "+product.Home(c)+": %s",
			len(bad), c.AdminUser, strings.Join(bad, ", "))
	}
	log.Info(fmt.Sprintf("verified "+product.Home(c)+" ownership on %d hosts: %s",
		len(hostsOK), strings.Join(keysOf(hostsOK), ", ")))
	return nil
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

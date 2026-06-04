for ip in $NODE1_PUB $NODE2_PUB $NODE3_PUB; do
  echo "=== ssh config on $ip ==="
  ssh -i $KEY root@$ip "bash -s" <<'EOF'
cat > /root/.ssh/config <<CFG
Host node1b node2b node3b
    User root
    IdentityFile /root/.ssh/whpg_bootstrap
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
    UserKnownHostsFile /root/.ssh/known_hosts
CFG
chmod 600 /root/.ssh/config
echo "  config OK on $(hostname):"
cat /root/.ssh/config
EOF
done

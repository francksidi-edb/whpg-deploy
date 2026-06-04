scp -i $KEY $KEY root@$NODE1_PUB:/root/.ssh/aws-keypair.pem
ssh -i $KEY root@$NODE1_PUB 'chmod 400 /root/.ssh/aws-keypair.pem'

# Tout le reste se fait depuis node1b
ssh -i $KEY root@$NODE1_PUB "bash -s" <<EOF
set -e

# Génère la clé bootstrap n-to-n
ssh-keygen -t ed25519 -N '' -C 'whpg-bootstrap' -f /root/.ssh/whpg_bootstrap

# Auto-trust pour node1b lui-même
cat /root/.ssh/whpg_bootstrap.pub >> /root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys

# Distribue vers node2b et node3b
for target in $NODE2_PRIV $NODE3_PRIV; do
  echo "=== Pushing bootstrap key to \$target ==="
  scp -i /root/.ssh/aws-keypair.pem -o StrictHostKeyChecking=accept-new \
      /root/.ssh/whpg_bootstrap /root/.ssh/whpg_bootstrap.pub root@\$target:/root/.ssh/
  ssh -i /root/.ssh/aws-keypair.pem root@\$target "
    chmod 600 /root/.ssh/whpg_bootstrap
    chmod 644 /root/.ssh/whpg_bootstrap.pub
    grep -qF \"\$(cat /root/.ssh/whpg_bootstrap.pub)\" /root/.ssh/authorized_keys || \
      cat /root/.ssh/whpg_bootstrap.pub >> /root/.ssh/authorized_keys
    chmod 600 /root/.ssh/authorized_keys
    echo \"  bootstrap key added on \$(hostname)\"
  "
done

# Configure /etc/hosts and /root/.ssh/config sur les 3 nodes
for target in localhost $NODE2_PRIV $NODE3_PRIV; do
  if [ "\$target" = "localhost" ]; then
    KEY_OPT=""
  else
    KEY_OPT="-i /root/.ssh/aws-keypair.pem"
  fi
  echo "=== Configuring \$target ==="
  ssh \$KEY_OPT -o StrictHostKeyChecking=accept-new root@\$target "bash -s" <<INNER
# /etc/hosts
sed -i '/# whpg cluster/,/^\$/d' /etc/hosts 2>/dev/null
cat >> /etc/hosts <<HOSTS

# whpg cluster
$NODE1_PRIV   node1b
$NODE2_PRIV   node2b
$NODE3_PRIV   node3b
HOSTS

# /root/.ssh/config — auto-use whpg_bootstrap for node1b/2b/3b
cat > /root/.ssh/config <<CFG
Host node1b node2b node3b
    User root
    IdentityFile /root/.ssh/whpg_bootstrap
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
    UserKnownHostsFile /root/.ssh/known_hosts
CFG
chmod 600 /root/.ssh/config
echo "  /etc/hosts and ssh config OK on \$(hostname)"
INNER
done

echo "=== ALL DONE ==="
EOF

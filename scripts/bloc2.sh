# 2a. Generate bootstrap key on node1b if it doesn't exist, then trust it locally
ssh -i $KEY root@$NODE1_PUB "bash -s" <<'EOF'
if [ ! -f /root/.ssh/whpg_bootstrap ]; then
  ssh-keygen -t ed25519 -N '' -C 'whpg-bootstrap' -f /root/.ssh/whpg_bootstrap
  echo "  bootstrap key generated on node1b"
else
  echo "  bootstrap key already exists on node1b"
fi
PUB=$(cat /root/.ssh/whpg_bootstrap.pub)
grep -qF "$PUB" /root/.ssh/authorized_keys || echo "$PUB" >> /root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys
echo "  node1b authorized_keys count: $(wc -l < /root/.ssh/authorized_keys)"
EOF

# 2b. Grab the bootstrap pub & priv from node1b
PUBKEY=$(ssh -i $KEY root@$NODE1_PUB 'cat /root/.ssh/whpg_bootstrap.pub')
echo "Pub key: ${PUBKEY:0:50}..."

ssh -i $KEY root@$NODE1_PUB 'cat /root/.ssh/whpg_bootstrap' > /tmp/whpg_bootstrap_priv
chmod 600 /tmp/whpg_bootstrap_priv

# Sanity check — refuse to proceed if the key looks empty
if [ ! -s /tmp/whpg_bootstrap_priv ]; then
  echo "ERROR: /tmp/whpg_bootstrap_priv is empty — aborting"
  rm -f /tmp/whpg_bootstrap_priv
  return 1 2>/dev/null || exit 1
fi

# 2c. Distribute priv + pub to node2b and node3b, and add the pub to authorized_keys
for pair in "$NODE2_PUB:node2b" "$NODE3_PUB:node3b"; do
  ip="${pair%:*}"
  name="${pair#*:}"
  echo "=== Pushing bootstrap key to $name ($ip) ==="
  
  scp -i $KEY -o StrictHostKeyChecking=accept-new \
      /tmp/whpg_bootstrap_priv root@$ip:/root/.ssh/whpg_bootstrap
  
  ssh -i $KEY root@$ip "bash -s" <<EOF
chmod 600 /root/.ssh/whpg_bootstrap
echo '$PUBKEY' > /root/.ssh/whpg_bootstrap.pub
chmod 644 /root/.ssh/whpg_bootstrap.pub

grep -qF "$PUBKEY" /root/.ssh/authorized_keys || echo "$PUBKEY" >> /root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys

echo "  bootstrap key on \$(hostname):"
ls -la /root/.ssh/whpg_bootstrap*
echo "  authorized_keys count:"
wc -l /root/.ssh/authorized_keys
EOF
done

rm -f /tmp/whpg_bootstrap_priv
echo "OK — bootstrap key distributed"

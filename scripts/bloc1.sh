for pair in "$NODE1_PUB:node1b" "$NODE2_PUB:node2b" "$NODE3_PUB:node3b"; do
  ip="${pair%:*}"
  name="${pair#*:}"
  echo "=== /etc/hosts on $name ($ip) ==="
  ssh -i $KEY -o StrictHostKeyChecking=accept-new root@$ip "bash -s" <<EOF
sed -i '/# whpg cluster/,/^\$/d' /etc/hosts 2>/dev/null
cat >> /etc/hosts <<HOSTS

# whpg cluster
$NODE1_PRIV   node1b
$NODE2_PRIV   node2b
$NODE3_PRIV   node3b
HOSTS
echo "  Updated. Cluster lines:"
grep -E 'node[123]b' /etc/hosts
EOF
done

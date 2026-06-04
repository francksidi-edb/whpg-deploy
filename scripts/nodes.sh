for pair in "$NODE1_PUB:node1b" "$NODE2_PUB:node2b" "$NODE3_PUB:node3b"; do
  ip="${pair%:*}"
  name="${pair#*:}"
  echo "=== $name ($ip) ==="
  ssh -i $KEY -o StrictHostKeyChecking=accept-new ec2-user@$ip "sudo bash -s" <<EOF
hostnamectl set-hostname $name
mkdir -p /root/.ssh
chmod 700 /root/.ssh
cp /home/ec2-user/.ssh/authorized_keys /root/.ssh/authorized_keys
# Strip the "Please login as ec2-user" command= wrapper if present
sed -i 's|^.*command="echo .Please login.*\(ssh-rsa.*\)\$|\1|' /root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys
chown -R root:root /root/.ssh
# Allow root login by key (not by password)
sed -i 's|^PermitRootLogin .*|PermitRootLogin prohibit-password|' /etc/ssh/sshd_config 2>/dev/null
for f in /etc/ssh/sshd_config.d/*.conf; do
  [ -f "\$f" ] && sed -i 's|^PermitRootLogin .*|PermitRootLogin prohibit-password|' "\$f" 2>/dev/null
done
systemctl reload sshd
echo "  hostname set, root SSH enabled"
EOF
done

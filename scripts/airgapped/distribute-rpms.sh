for h in node1 node2 node3; do
  ssh $h 'mkdir -p /var/local/whpg-rpms'
  rsync -av /root/whpg-mirror/edb-whpg7-mirror/rhel9/ $h:/var/local/whpg-rpms/
done

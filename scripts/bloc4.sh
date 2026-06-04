ssh -i $KEY root@$NODE1_PUB "bash -s" <<'EOF'
echo "=== SSH matrix test (run from node1b) ==="
for src in node1b node2b node3b; do
  for dst in node1b node2b node3b; do
    result=$(ssh -o ConnectTimeout=5 -o LogLevel=ERROR $src "ssh -o ConnectTimeout=5 -o LogLevel=ERROR $dst hostname 2>/dev/null" 2>/dev/null | tr -d '\n\r')
    if [ "$result" = "$dst" ]; then
      echo "[OK]   $src -> $dst"
    else
      echo "[FAIL] $src -> $dst : $result"
    fi
  done
done
EOF

#!/usr/bin/env bash
set -euo pipefail

# One-time setup script for Ubuntu on OCI VM.Standard.E2.1.Micro (1 OCPU, 1 GB RAM).
if [ ! -f /swapfile ]; then
  sudo fallocate -l 2G /swapfile
  sudo chmod 600 /swapfile
  sudo mkswap /swapfile
  sudo swapon /swapfile
  echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
fi

if ! grep -q '^vm.swappiness=10' /etc/sysctl.conf; then
  sudo sysctl vm.swappiness=10
  echo 'vm.swappiness=10' | sudo tee -a /etc/sysctl.conf
fi

sudo mkdir -p /opt/oplify-agent/backups
sudo chown -R ubuntu:ubuntu /opt/oplify-agent
sudo chmod 700 /opt/oplify-agent /opt/oplify-agent/backups

echo "VM prep complete. Next:"
echo "1. Copy .env to /opt/oplify-agent/.env (chmod 600)"
echo "2. Copy compiled oplify-agent binary to /opt/oplify-agent/oplify-agent (chmod +x)"
echo "3. sudo cp deploy/oplify-agent.service /etc/systemd/system/ && sudo systemctl daemon-reload && sudo systemctl enable --now oplify-agent"

#!/usr/bin/env bash
set -euo pipefail

# Pull the latest WAL-consistent SQLite backup from the OCI VM to your local machine.
SSH_KEY="${SSH_KEY:-$HOME/.ssh/oci_vm}"
OCI_HOST="${OCI_HOST:-140.245.233.1}"
OCI_USER="${OCI_USER:-ubuntu}"
DEST_DIR="${DEST_DIR:-$HOME/Backups/oplify-agent}"

umask 077
mkdir -p "$DEST_DIR"
STAMP="$(date +%Y%m%d-%H%M%S)"
scp -i "$SSH_KEY" "$OCI_USER@$OCI_HOST:/opt/oplify-agent/backups/agent-latest.db.gz" "$DEST_DIR/agent-$STAMP.db.gz"
chmod 600 "$DEST_DIR/agent-$STAMP.db.gz"
echo "Saved off-VM backup to $DEST_DIR/agent-$STAMP.db.gz"

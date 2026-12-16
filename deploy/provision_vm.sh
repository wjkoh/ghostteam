#!/usr/bin/env bash
set -euo pipefail

GCP_PROJECT="${GCP_PROJECT:-my-gcp-project}"
GCP_ZONE="${GCP_ZONE:-us-west1-a}"
GCP_VM="${GCP_VM:-ghostdesk-vm}"
MACHINE_TYPE="${MACHINE_TYPE:-e2-small}"

echo "Provisioning isolated GhostDesk VM: ${GCP_VM} (${MACHINE_TYPE}) in ${GCP_PROJECT}/${GCP_ZONE}..."

command gcloud compute instances create "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --machine-type="${MACHINE_TYPE}" \
  --image-family="debian-12" \
  --image-project="debian-cloud" \
  --boot-disk-size="20GB" \
  --boot-disk-type="pd-balanced" \
  --scopes="https://www.googleapis.com/auth/cloud-platform" \
  --tags="ghostdesk-agent"

echo "Bootstrapping ghostdesk system user and directories over IAP SSH..."
command gcloud compute ssh "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --tunnel-through-iap \
  --command="
    set -euo pipefail
    sudo useradd --system --home-dir /var/lib/ghostdesk --shell /usr/sbin/nologin ghostdesk || true
    sudo install -d -o root -g ghostdesk -m 0750 /etc/ghostdesk
    sudo install -d -o ghostdesk -g ghostdesk -m 0750 /var/lib/ghostdesk
    sudo touch /etc/ghostdesk/env
    sudo chown root:ghostdesk /etc/ghostdesk/env
    sudo chmod 0640 /etc/ghostdesk/env
    echo 'Bootstrap complete. Upload whitelist.json, ghostdesk.service, and binary via task deploy:vm.'
  "

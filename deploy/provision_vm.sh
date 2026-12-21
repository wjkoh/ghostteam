#!/usr/bin/env bash
set -euo pipefail

GCP_PROJECT="${GCP_PROJECT:?set GCP_PROJECT to your GCP project ID}"
GCP_ZONE="${GCP_ZONE:-us-west1-a}"
GCP_VM="${GCP_VM:-ghostteam-vm}"
MACHINE_TYPE="${MACHINE_TYPE:-e2-small}"
VM_SERVICE_ACCOUNT="${VM_SERVICE_ACCOUNT:?set VM_SERVICE_ACCOUNT to a dedicated least-privilege service account email}"

echo "Provisioning isolated GhostTeam VM: ${GCP_VM} (${MACHINE_TYPE}) in ${GCP_PROJECT}/${GCP_ZONE}..."

command gcloud compute instances create "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --machine-type="${MACHINE_TYPE}" \
  --service-account="${VM_SERVICE_ACCOUNT}" \
  --scopes="https://www.googleapis.com/auth/cloud-platform" \
  --no-address \
  --shielded-secure-boot \
  --shielded-vtpm \
  --shielded-integrity-monitoring \
  --image-family="debian-12" \
  --image-project="debian-cloud" \
  --boot-disk-size="20GB" \
  --boot-disk-type="pd-balanced" \
  --tags="ghostteam-agent"

echo "Bootstrapping ghostteam system user and directories over IAP SSH..."
command gcloud compute ssh "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --tunnel-through-iap \
  --command="
    set -euo pipefail
    sudo useradd --system --home-dir /var/lib/ghostteam --shell /usr/sbin/nologin ghostteam || true
    sudo install -d -o root -g ghostteam -m 0750 /etc/ghostteam
    sudo install -d -o ghostteam -g ghostteam -m 0750 /var/lib/ghostteam
    sudo touch /etc/ghostteam/env
    sudo chown root:ghostteam /etc/ghostteam/env
    sudo chmod 0640 /etc/ghostteam/env
    echo 'Bootstrap complete. Upload whitelist.json, ghostteam.service, and binary via task deploy:vm.'
  "

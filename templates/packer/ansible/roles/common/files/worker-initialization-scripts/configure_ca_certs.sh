#!/bin/bash
set -euo pipefail
source /tmp/cloud_init_vars

echo "Adding CA certs."

CA_CERTS_ARN=${CA_CERTS_ARN:-}
if [[ -z "$CA_CERTS_ARN" ]]; then
  echo "CA_CERTS_ARN not defined, skipping."
  exit 0
fi

/usr/local/bin/aws secretsmanager get-secret-value \
  --endpoint-url "${SECRETS_MANAGER_ENDPOINT_URL}" \
  --secret-id "${CA_CERTS_ARN}" | jq -r ".SecretString" > /tmp/ca-certs.json

echo "Adding RH CA"
RH_CA=$(jq -r '.rh_ca' /tmp/ca-certs.json)

if [[ -z "$RH_CA" || "$RH_CA" == null ]]; then
  echo "RH_CA not set in json, exiting."
  exit 0
fi

sudo tee "/etc/pki/ca-trust/source/anchors/ca-$(uuidgen).pem" > /dev/null <<EOF
$RH_CA
EOF

sudo update-ca-trust

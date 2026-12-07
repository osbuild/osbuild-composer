#!/bin/bash
set -euo pipefail
source /tmp/cloud_init_vars

echo "Deploy credentials for custom repositories on packages.(stage.)redhat.com."

PKGS_RH_ACCOUNT_IMAGE_BUILDER_ARN=${PKGS_RH_ACCOUNT_IMAGE_BUILDER_ARN:-}
if [[ -z "$PKGS_RH_ACCOUNT_IMAGE_BUILDER_ARN" ]]; then
  echo "PKGS_RH_ACCOUNT_IMAGE_BUILDER_ARN not defined, skipping."
  exit 0
fi

/usr/local/bin/aws secretsmanager get-secret-value \
                   --endpoint-url "${SECRETS_MANAGER_ENDPOINT_URL}" \
                   --secret-id "${PKGS_RH_ACCOUNT_IMAGE_BUILDER_ARN}" | jq -r ".SecretString" > /tmp/pkgs_rh_creds.json
USER=$(jq -r ".user" /tmp/pkgs_rh_creds.json)
PASSWORD=$(jq -r ".password" /tmp/pkgs_rh_creds.json)
BASEURL=$(jq -r ".baseurl" /tmp/pkgs_rh_creds.json)
PROXY=$(jq -r ".proxy" /tmp/pkgs_rh_creds.json)
rm /tmp/pkgs_rh_creds.json

sudo tee /etc/osbuild-worker/pkgs-rh-com-user > /dev/null << EOF
$USER
EOF
sudo chmod 600 /etc/osbuild-worker/pkgs-rh-com-user

sudo tee /etc/osbuild-worker/pkgs-rh-com-password > /dev/null << EOF
$PASSWORD
EOF
sudo chmod 600 /etc/osbuild-worker/pkgs-rh-com-password

sudo tee -a /etc/osbuild-worker/osbuild-worker.toml > /dev/null << EOF
[repository_basic_auth]
baseurl = "$BASEURL"
basic_auth_username_path = "/etc/osbuild-worker/pkgs-rh-com-user"
basic_auth_password_path = "/etc/osbuild-worker/pkgs-rh-com-password"
EOF

if [ "$PROXY" != null ]; then
    sudo tee -a /etc/osbuild-worker/osbuild-worker.toml > /dev/null << EOF
proxy = "$PROXY"
EOF
fi

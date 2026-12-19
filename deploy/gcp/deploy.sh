#!/usr/bin/env bash
# Deploy Thand Agent to Cloud Run, pulling the image straight from GitHub
# Container Registry (ghcr.io) through an Artifact Registry remote repository.
#
# The remote repository is a pull-through cache: Cloud Run pulls from
# LOCATION-docker.pkg.dev/PROJECT_ID/REPOSITORY/thand-io/agent:TAG and
# Artifact Registry fetches the image from ghcr.io the first time a tag is
# requested. Nothing has to be built or pushed into GCP.
#
# Cloud Run pins the image digest at deploy time, so it never follows a moving
# tag on its own. Run this script again (by hand, from CI or from a Cloud
# Scheduler job) to roll out a new release.
#
# Usage:
#   PROJECT_ID=my-project ./deploy.sh            # latest GitHub release
#   PROJECT_ID=my-project TAG=v0.7.15 ./deploy.sh
set -euo pipefail

: "${PROJECT_ID:?Set PROJECT_ID to your GCP project id}"
REGION="${REGION:-europe-west1}"
REPOSITORY="${REPOSITORY:-ghcr}"
SERVICE="${SERVICE:-thand-agent}"
IMAGE="${IMAGE:-thand-io/agent}"

# Default to the newest published release rather than the moving `latest`
# tag, so every deploy is a known version and can be rolled back.
if [[ -z "${TAG:-}" ]]; then
  TAG="$(curl -fsSL https://api.github.com/repos/thand-io/agent/releases/latest \
    | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1)"
  [[ -n "${TAG}" ]] || { echo "Could not look up the latest release; set TAG" >&2; exit 1; }
fi

# Create the remote repository once. A standard repository cannot be turned
# into a remote one, so this is a separate repository.
if ! gcloud artifacts repositories describe "${REPOSITORY}" \
    --project="${PROJECT_ID}" --location="${REGION}" >/dev/null 2>&1; then
  gcloud artifacts repositories create "${REPOSITORY}" \
    --project="${PROJECT_ID}" \
    --location="${REGION}" \
    --repository-format=docker \
    --mode=remote-repository \
    --remote-docker-repo=https://ghcr.io \
    --description="Pull-through cache of ghcr.io"
fi

IMAGE_URL="${REGION}-docker.pkg.dev/${PROJECT_ID}/${REPOSITORY}/${IMAGE}:${TAG}"
echo "Deploying ${IMAGE_URL} to Cloud Run service ${SERVICE}"

# Only the image changes; env vars, secrets, service account and scaling set
# on an existing service are kept.
gcloud run deploy "${SERVICE}" \
  --project="${PROJECT_ID}" \
  --region="${REGION}" \
  --image="${IMAGE_URL}"

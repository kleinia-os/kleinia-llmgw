#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (c) 2026 The Kleinia Authors
#
# Publish the RPM-carrier artifact image. $KLN_REGISTRY contract: default
# pushes to ghcr.io/<owner> with the workflow token — a fork publishes to its
# own namespace; a repo variable points this at the internal registry. Tags:
# X.Y.Z on a version tag, X.Y.Z-<release> otherwise (scripts/version.sh), and
# the floating main.
# Credentials: KLN_REGISTRY_USER/KLN_REGISTRY_PASSWORD, or GITHUB_TOKEN on
# ghcr.io. Without any, the push fails (non-zero exit). TLS verification is
# always on. The registry session is logged out at the end, whether the push
# succeeded or failed.
set -euo pipefail
REG="${KLN_REGISTRY:-ghcr.io/${GITHUB_REPOSITORY_OWNER:-kleinia-os}}"
IMG="kleinia-llmgw"
TAG="$("$(dirname "$0")/version.sh" tag)"

if ! podman image exists localhost/kleinia/kleinia-llmgw:rpm; then
  echo "FATAL: artifact image not built (run: just artifact)" >&2
  exit 2
fi

user="${KLN_REGISTRY_USER:-}"; pass="${KLN_REGISTRY_PASSWORD:-}"
if [ -z "$user" ] || [ -z "$pass" ]; then
  if [ "${REG%%/*}" = ghcr.io ] && [ -n "${GITHUB_TOKEN:-}" ]; then
    user="${GITHUB_REPOSITORY_OWNER:-kleinia-os}"; pass="$GITHUB_TOKEN"
  else
    echo "FATAL: no credentials for $REG: set KLN_REGISTRY_USER and KLN_REGISTRY_PASSWORD" >&2
    exit 1
  fi
fi

echo "$pass" | podman login "$REG" -u "$user" --password-stdin >/dev/null
trap 'podman logout "$REG" >/dev/null 2>&1 || true' EXIT
podman tag localhost/kleinia/kleinia-llmgw:rpm "$REG/$IMG:$TAG" "$REG/$IMG:main"
podman push "$REG/$IMG:$TAG"
podman push "$REG/$IMG:main"
echo "pushed: $REG/$IMG:$TAG , $REG/$IMG:main"

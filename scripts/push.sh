#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (c) 2026 The Kleinia Authors
#
# Publish the RPM-carrier artifact image. $KLN_REGISTRY contract: default
# pushes to ghcr.io/<owner> with the workflow token — a fork publishes to its
# own namespace; a repo variable points this at the internal registry. Tags:
# <version> + floating main.
# Credentials: KLN_REGISTRY_USER/KLN_REGISTRY_PASSWORD, or GITHUB_TOKEN on
# ghcr.io. Without any, the push fails (non-zero exit). TLS verification is
# always on. The registry session is logged out at the end, whether the push
# succeeded or failed.
set -euo pipefail
REG="${KLN_REGISTRY:-ghcr.io/${GITHUB_REPOSITORY_OWNER:-kleinia-os}}"
IMG="kleinia-llmgw"
VER="$(git describe --tags --always 2>/dev/null || echo 0.1.0)"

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
podman tag localhost/kleinia/kleinia-llmgw:rpm "$REG/$IMG:$VER" "$REG/$IMG:main"
podman push "$REG/$IMG:$VER"
podman push "$REG/$IMG:main"
echo "pushed: $REG/$IMG:$VER , $REG/$IMG:main"

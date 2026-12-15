#!/usr/bin/env bash
# 01-pg.yaml mounts a ConfigMap named "pg-migrations" into the
# postgres container's /docker-entrypoint-initdb.d. A k8s manifest
# cannot glob files from disk, so create/refresh the ConfigMap from
# the repo's migrations/ before applying 01-pg.yaml — and re-run
# after every migration addition:
#
#   bash deploy/k8s/create-pg-migrations.sh
#
# Note: initdb only runs on an EMPTY pgdata volume. Upgrading an
# existing cluster's schema is a manual psql step (see
# docs/operations-manual.md §migrations), not a ConfigMap refresh.
set -euo pipefail
cd "$(dirname "$0")/../.."

kubectl -n gvos create configmap pg-migrations \
  --from-file=migrations/ \
  --dry-run=client -o yaml | kubectl apply -f -

echo "configmap gvos/pg-migrations synced from migrations/ ($(ls migrations/*.sql | wc -l | tr -d ' ') files)"

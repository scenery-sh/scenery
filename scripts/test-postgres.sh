#!/usr/bin/env bash
set -euo pipefail

# Runs Scenery's live PostgreSQL integration tests (Rust --ignored tests and
# Go durable store tests) against a disposable Docker container using the
# pinned PostgreSQL image declared in cmd/scenery/dev_services_postgres.go.
# Never falls back to host postgres/initdb binaries.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker is required to run PostgreSQL integration tests" >&2
  exit 1
fi

IMAGE="$(sed -nE 's/^[[:space:]]*postgresServerImage[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' cmd/scenery/dev_services_postgres.go | head -n 1)"
if [[ -z "$IMAGE" ]]; then
  echo "error: failed to read postgresServerImage from cmd/scenery/dev_services_postgres.go" >&2
  exit 1
fi

CID="$(docker run -d --rm -p 127.0.0.1:0:5432 -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=scenery_test "$IMAGE")"
cleanup() {
  docker rm -f "$CID" >/dev/null 2>&1 || true
}
trap cleanup EXIT

PORT="$(docker port "$CID" 5432/tcp | head -n 1 | awk -F: '{print $NF}')"
if [[ -z "$PORT" ]]; then
  echo "error: failed to resolve mapped PostgreSQL port for container $CID" >&2
  exit 1
fi

READY=0
for _ in $(seq 1 80); do
  if docker exec "$CID" psql -h 127.0.0.1 -U postgres -d scenery_test -Atc "SELECT 1" >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 0.25
done
if [[ "$READY" -ne 1 ]]; then
  echo "error: PostgreSQL container ($IMAGE) did not become ready in time" >&2
  docker logs "$CID" >&2 || true
  exit 1
fi

SERVER_VERSION="$(docker exec "$CID" psql -h 127.0.0.1 -U postgres -d scenery_test -Atc "SELECT version()")"
echo "Running live PostgreSQL integration tests against: $SERVER_VERSION"

export DATABASE_URL="postgres://postgres@127.0.0.1:${PORT}/scenery_test?sslmode=disable"
export SCENERY_APP_DATABASE_URL="$DATABASE_URL"
export SCENERY_TEST_DATABASE_URL="$DATABASE_URL"

cargo test --locked --manifest-path sdk/rust/scenery-kernel/Cargo.toml -- --ignored --test-threads=1 "$@"
GO_OUT="$(go test -count=1 -v -run '^TestSharedPoolMultiplexesSchemasOnSingleConnection$' ./internal/postgresdb && go test -count=1 -v ./internal/durable/store/... && go test -count=1 -v -run '^TestWorkerDurableJobs$' ./cmd/scenery)"
echo "$GO_OUT"
if grep -q '^--- SKIP:' <<<"$GO_OUT"; then
  echo "error: live Go PostgreSQL tests were unexpectedly skipped" >&2
  exit 1
fi

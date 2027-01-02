#!/usr/bin/env bash
# Runs every backend test against throwaway Postgres and Redis containers. The
# tests delete rows (all of email_outbox, for one), so never point them at a
# development database. Extra arguments go to go test, e.g. -run TestBilling.
set -euo pipefail

cd "$(dirname "$0")/../apps/backend"

db="sapanjai-itest-db-$$"
redis="sapanjai-itest-redis-$$"
trap 'docker rm -f "$db" "$redis" >/dev/null 2>&1 || true' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Docker picks free host ports, so this can run next to `make up`.
docker run -d --rm --name "$db" -p 127.0.0.1::5432 --tmpfs /var/lib/postgresql/data \
	-e POSTGRES_USER=test -e POSTGRES_PASSWORD=test -e POSTGRES_DB=sapanjai_test \
	postgres:16-alpine >/dev/null
docker run -d --rm --name "$redis" -p 127.0.0.1::6379 redis:7-alpine >/dev/null

# -h 127.0.0.1 skips the image's temporary init server, which has no TCP.
ready() {
	docker exec "$db" pg_isready -q -h 127.0.0.1 -U test &&
		docker exec "$redis" redis-cli ping >/dev/null
}
for _ in $(seq 60); do
	if ready 2>/dev/null; then break; fi
	sleep 0.5
done
ready || { echo "test containers did not become ready" >&2; exit 1; }

db_addr="$(docker port "$db" 5432/tcp)"
redis_addr="$(docker port "$redis" 6379/tcp)"
export DATABASE_URL="postgres://test:test@$db_addr/sapanjai_test?sslmode=disable"
export REDIS_URL="redis://$redis_addr"
export JWT_ACCESS_SECRET=test-access-secret-not-a-real-secret-32c
export JWT_REFRESH_SECRET=test-refresh-secret-not-a-real-secret-32
CONNECTOR_MASTER_KEY="$(openssl rand -base64 32)"
export CONNECTOR_MASTER_KEY

go run ./cmd/migrate up
go test -count=1 "$@" ./...

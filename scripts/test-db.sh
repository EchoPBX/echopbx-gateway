#!/bin/sh
# Starts the disposable PostgreSQL used by the database tests and prints the URL
# to export. Usage: eval "$(scripts/test-db.sh)"
set -eu

name=echopbx-test-pg
password=devonly

if ! docker inspect "$name" >/dev/null 2>&1; then
	docker run -d --name "$name" -e POSTGRES_PASSWORD="$password" \
		-p 127.0.0.1:55432:5432 postgres:17-alpine >/dev/null
elif [ "$(docker inspect -f '{{.State.Running}}' "$name")" != true ]; then
	docker start "$name" >/dev/null
fi

# TCP, because the server that runs during initialisation only has a socket.
tries=0
until docker exec "$name" pg_isready -q -h 127.0.0.1 -U postgres; do
	tries=$((tries + 1))
	if [ "$tries" -ge 60 ]; then
		echo "PostgreSQL in $name did not become ready" >&2
		exit 1
	fi
	sleep 1
done

for role in echopbx_app echopbx_migrator; do
	found=$(docker exec "$name" psql -U postgres -Atc "SELECT 1 FROM pg_roles WHERE rolname='$role'")
	if [ -z "$found" ]; then
		docker exec "$name" psql -U postgres -v ON_ERROR_STOP=1 -qc "CREATE ROLE $role LOGIN PASSWORD '$password'"
	fi
done

echo "export ECHOPBX_TEST_DATABASE_URL='postgres://postgres:$password@127.0.0.1:55432/postgres?sslmode=disable'"

#!/bin/sh
# Starts the disposable Asterisk (PBX and phone) used by the Asterisk tests and
# prints what to export. Usage: eval "$(sh scripts/test-asterisk.sh)"
# The first run compiles Asterisk. Stop with:
#   docker compose -f test/asterisk/compose.yaml down
set -eu

compose="$(dirname "$0")/../test/asterisk/compose.yaml"

# Recreated every time: configuration is read at start, and no calls or
# registrations from an earlier run survive.
if ! docker compose -f "$compose" up -d --build --force-recreate --wait >&2; then
	docker compose -f "$compose" logs --tail 40 >&2 || true
	# For eval: without this "eval ... && go test" carries on, every test skips
	# for lack of the variables, and the run reports ok.
	echo false
	exit 1
fi

echo "export ECHOPBX_TEST_ARI_URL='http://127.0.0.1:58088'"
echo "export ECHOPBX_TEST_AMI_ADDR='127.0.0.1:55038'"
echo "export ECHOPBX_TEST_PHONE_ARI_URL='http://127.0.0.1:58089'"
echo "export ECHOPBX_TEST_PHONE_AMI_ADDR='127.0.0.1:55039'"

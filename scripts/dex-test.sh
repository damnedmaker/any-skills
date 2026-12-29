#!/usr/bin/env bash
# Sign in through a real Dex in Docker and check the token type setting against
# its tokens. Needs Docker. Usage: scripts/dex-test.sh (from anywhere inside the repo)
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

image=ghcr.io/dexidp/dex:v2.45.1@sha256:8499afd690c437f52301efd2b05b2455da5bd2dfc20332cd697dc9937f808462
issuer=http://127.0.0.1:5556/dex

id=$(docker run -d -p 127.0.0.1:5556:5556 -v "$PWD/internal/auth/testdata/dex.yaml:/etc/dex/test.yaml:ro" "$image" dex serve /etc/dex/test.yaml)
trap '[ $? = 0 ] || docker logs "$id" 2>&1 | tail -n 40; docker rm -f "$id" >/dev/null' EXIT

curl -fsS --retry 30 --retry-delay 1 --retry-all-errors -o /dev/null "$issuer/.well-known/openid-configuration"

ANY_SKILLS_TEST_DEX_ISSUER=$issuer go test -count=1 -run '^TestDexLogin$' -v ./internal/auth/

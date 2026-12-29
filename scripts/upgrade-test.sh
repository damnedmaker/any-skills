#!/usr/bin/env bash
# Upgrade test (mise run test:upgrade), for changes that add or change a migration
# since the newest released tag HEAD contains: that release writes data, this
# tree reads it, then the release starts on the migrated database again, as a
# rollback after a failed upgrade would, and keeps serving reads and writes.
# A release that refuses newer data, on a database this tree moved to a newer
# migration version, is first checked to refuse, then started with
# database.unsafe_allow_newer_schema; else it starts without it.
# SQLite always runs; PostgreSQL too when ANY_SKILLS_TEST_POSTGRES_URL names an
# empty database. Needs git with the release tags, go, curl and jq.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
repo=$PWD
port=${UPGRADE_PORT:-18194}
api=http://127.0.0.1:$port/api/v1
pg=${ANY_SKILLS_TEST_POSTGRES_URL:-}
die() { echo "upgrade test: $*" >&2; exit 1; }

# Tags on HEAD are left out: that is the release under test, not the previous one.
tags=$(git tag --list 'v*' --merged HEAD --no-contains HEAD --sort=-v:refname)
tag=$(grep -m1 -xE 'v[0-9]+\.[0-9]+\.[0-9]+' <<<"$tags") ||
  die "no release tag found; fetch the tags and the full history"

tmp=$(mktemp -d)
server=
stop() {
  [ -z "$server" ] || { kill "$server" 2>/dev/null || true; wait "$server" 2>/dev/null || true; }
  server=
}
cleanup() {
  local code=$?
  stop
  [ "$code" = 0 ] || tail -n 40 "$tmp/serve.log" >&2 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

mkdir "$tmp/src"
git archive "$tag" | tar -x -C "$tmp/src"
same() { diff -rq "$tmp/src/internal/migrations/$1" "$repo/internal/migrations/$1" >/dev/null; }
if same sqlite && same postgres; then
  echo "upgrade test: skipped, no migration added or changed since $tag"
  exit 0
fi

go -C "$tmp/src" build -o "$tmp/old" ./cmd/any-skills
go build -o "$tmp/new" ./cmd/any-skills
refuses=
if grep -q unsafe_allow_newer_schema "$tmp/src/internal/config/config.go"; then refuses=1; fi

# Neither binary may pick up a config file or setting of the caller.
for v in $(compgen -e | grep '^ANY_SKILLS_' || true); do unset "$v"; done
export HOME=$tmp XDG_CONFIG_HOME=$tmp ANY_SKILLS_VIEWS__LISTEN=127.0.0.1:$((port + 2))
cd "$tmp"

start() { # start <binary>
  "$1" serve --listen "127.0.0.1:$port" >"$tmp/serve.log" 2>&1 &
  server=$!
  curl -fs -o /dev/null --retry 60 --retry-delay 1 --retry-connrefused "http://127.0.0.1:$port/readyz"
  kill -0 "$server" || die "the server exited; is port $port taken?"
}
send() { # send <method> <path> <json>
  curl -fsS -o /dev/null -X "$1" "$api/$2" -H 'Content-Type: application/json' -d "$3" || die "$1 $2 failed"
}
read_all() { # read_all <file>: everything written, one JSON object
  local q
  for q in categories skills skills/release 'skills/release?version=1' skills/release/versions skills/plain tools; do
    curl -fsS "$api/$q" | jq --arg q "$q" '{($q): .}'
  done | jq -s --arg file "$(curl -fsS "$api/skills/release/files/notes.txt")" 'add + {file: $file}' >"$1"
}
# Every field the writer answered is still there with its value; a newer reader
# may add fields, an array may not gain or lose entries.
keeps() { # keeps <written.json> <read.json>
  jq -en --slurpfile a "$1" --slurpfile b "$2" '
    def keeps($a; $b):
      if ($a | type) == "object" then ($b | type) == "object" and all($a | keys[]; . as $k | keeps($a[$k]; $b[$k]))
      elif ($a | type) == "array" then ($b | type) == "array" and ($a | length) == ($b | length) and all(range($a | length); . as $i | keeps($a[$i]; $b[$i]))
      else $a == $b end;
    keeps($a[0]; $b[0])' >/dev/null || { diff <(jq -S . "$1") <(jq -S . "$2") >&2 || true; die "data changed: $3"; }
}

version() { # version <tree> <driver>: its newest migration
  local f
  f=$(printf '%s\n' "$1/internal/migrations/$2"/*.sql | tail -n 1)
  f=${f##*/}
  echo "$((10#${f%%_*}))"
}

upgrade() { # upgrade <driver> <url>
  export ANY_SKILLS_DATABASE__DRIVER=$1 ANY_SKILLS_DATABASE__URL=$2
  unset ANY_SKILLS_DATABASE__UNSAFE_ALLOW_NEWER_SCHEMA
  echo "== $1: $tag writes"
  start "$tmp/old"
  curl -fsS "$api/categories" | jq -e '. == []' >/dev/null || die "the $1 database is not empty"
  send POST categories '{"name":"upgrade"}'
  send PUT skills/release '{"description":"Release it","trigger":"on release","category":"upgrade","markdown":"# Release\n\nWritten before the upgrade.\n"}'
  send PUT skills/plain '{"description":"Plain","category":"upgrade","markdown":"# Plain\n\nText.\n"}'
  local rev
  rev=$(curl -fsS "$api/skills/release/draft" | jq -er .draft_rev)
  curl -fsS -o /dev/null -X PUT --data-binary 'A file of the skill.' \
    "$api/skills/release/draft/files/notes.txt?draft_rev=$rev" || die "the file upload failed"
  rev=$(curl -fsS "$api/skills/release/draft" | jq -er .draft_rev)
  send POST skills/release/publish "{\"note\":\"with a file\",\"draft_rev\":$rev}"
  send PUT tools/github '{"tools":[{"name":"list_tags","description":"List the tags"}]}'
  read_all "$tmp/written.json"
  stop

  echo "== $1: this tree reads"
  start "$tmp/new"
  read_all "$tmp/upgraded.json"
  keeps "$tmp/written.json" "$tmp/upgraded.json" "this tree reads $tag data differently"
  stop

  echo "== $1: $tag starts on the migrated database"
  if [ -n "$refuses" ] && [ "$(version "$repo" "$1")" -gt "$(version "$tmp/src" "$1")" ]; then
    # serve, not a data command: those report the refusal as an internal error.
    local code=0
    timeout 60 "$tmp/old" serve --listen "127.0.0.1:$port" >"$tmp/serve.log" 2>&1 || code=$?
    [ "$code" != 0 ] && [ "$code" != 124 ] || die "$tag opened newer data without the flag"
    grep -q 'newer than version' "$tmp/serve.log" || die "$tag failed for another reason than the newer schema"
    export ANY_SKILLS_DATABASE__UNSAFE_ALLOW_NEWER_SCHEMA=true
  fi
  start "$tmp/old"
  read_all "$tmp/rolled-back.json"
  keeps "$tmp/written.json" "$tmp/rolled-back.json" "$tag reads differently after the upgrade"
  send PUT skills/plain "{\"description\":\"Plain\",\"category\":\"upgrade\",\"markdown\":\"# Plain\\n\\nUpdated after the rollback.\\n\",\"draft_rev\":$(curl -fsS "$api/skills/plain/draft" | jq -er .draft_rev)}"
  curl -fsS "$api/skills/plain" | jq -e '.markdown | contains("after the rollback")' >/dev/null ||
    die "the skill update after the rollback was lost"
  send POST categories '{"name":"after-rollback"}'
  curl -fsS "$api/categories" | jq -e 'any(.[]; .name == "after-rollback")' >/dev/null ||
    die "the category written after the rollback is missing"
  stop
  echo "upgrade test: ok on $1 from $tag"
}

upgrade sqlite "file:$tmp/upgrade.db"
if [ -n "$pg" ]; then upgrade postgres "$pg"; fi

# Operations

## Migrations

Migrations are forward-only goose files for SQLite and Postgres. `any-skills serve` applies pending ones at start; `any-skills migrate` applies them to the configured database and exits (`-o json` prints driver and version).

With several replicas on Postgres, run `migrate` once before the servers start so they do not race. The chart does this in an initContainer (`migrate.enabled`, default true, Postgres only); SQLite has one replica and migrates on open.

A release refuses a database that a newer one has migrated: every command that opens it, `serve`, `migrate` and the chart's initContainer included, fails with both schema versions. The check runs at start only, so servers already running keep running, but on Postgres a pod of the older release that restarts during a rollout is refused. `database.unsafe_allow_newer_schema: true` (env `ANY_SKILLS_DATABASE__UNSAFE_ALLOW_NEWER_SCHEMA`, chart value `database.unsafeAllowNewerSchema`) starts anyway; the older release does not know the newer schema and may damage data, so back up first and turn it off afterwards. Releases up to 0.15 have no such check.

```sh ci
ANY_SKILLS_DATABASE__URL="file:$PWD/ops.db" any-skills migrate -o json
```

## Backups

All state is the database. Back it up with the tools of its engine: `pg_dump` (or your platform snapshots) for Postgres, a copy of the SQLite file taken while the server is stopped, or `sqlite3 <file> ".backup <copy>"`. To move between SQLite and Postgres, or to keep an engine-neutral copy, use [admin export and import](admin-backup.md). Back up the OIDC and UI secrets with your secret manager; any-skills holds no other secrets.

## Upgrades

Back up first: see the [migration guide](migration.md).

## Health

`/healthz` is liveness and `/readyz` readiness (database reachable); `log.format: json` suits log shippers.

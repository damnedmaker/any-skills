# Operations

## Migrations

Migrations are goose files for SQLite and Postgres. `any-skills serve` applies pending ones at start; `any-skills migrate` applies them to the configured database and exits (`-o json` prints driver and version).

With several replicas on Postgres, run `migrate` once before the servers start so they do not race. The chart does this in an initContainer (`migrate.enabled`, default true, Postgres only); SQLite has one replica and migrates on open.

A release refuses a database that a newer one has migrated: every command that opens it, `serve`, `migrate` and the chart's initContainer included, fails with both schema versions. The check runs at start only, so servers already running keep running, but on Postgres a pod of the older release that restarts during a rollout is refused. `database.unsafe_allow_newer_schema: true` (env `ANY_SKILLS_DATABASE__UNSAFE_ALLOW_NEWER_SCHEMA`, chart value `database.unsafeAllowNewerSchema`) starts anyway; the older release does not know the newer schema and may damage data, so back up first and turn it off afterwards. Releases up to 0.15 have no such check.

`any-skills migrate down <version>` takes the database back to a schema version, the one the older release migrates to. Take it from the record you made before the upgrade, or run `migrate` of the older release on a new, empty database and read what it prints; never run the older release's `migrate` on the upgraded database, which refuses it, or up to 0.15 only prints the newer version. Stop the servers, run it with the newer release, then install the older one; any command of the newer release that opens the database migrates it up again. With SQLite, each `--tenant` (or `ANY_SKILLS_TENANT`) has its own file and `migrate down` takes down only the selected one, so repeat it with each tenant in use, and without one for the configured database. Data held only by the reverted schema is lost. It refuses a version below 5: the migrations up to there are forward-only, so restore a backup instead.

```sh ci
ANY_SKILLS_DATABASE__URL="file:$PWD/ops.db" any-skills migrate -o json
```

## Backups

All state is the database. Back it up with the tools of its engine: `pg_dump` (or your platform snapshots) for Postgres, a copy of the SQLite file taken while the server is stopped, or `sqlite3 <file> ".backup <copy>"`. To move between SQLite and Postgres, or to keep an engine-neutral copy, use [admin export and import](admin-backup.md). Back up the OIDC and UI secrets with your secret manager; any-skills holds no other secrets.

## Upgrades

Back up first: see the [migration guide](migration.md).

## Health

`/healthz` is liveness and `/readyz` readiness (database reachable); `log.format: json` suits log shippers.

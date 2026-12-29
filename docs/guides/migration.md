# Migration

Two moves: a newer version of any-skills, and a local database going to a shared instance.

## Upgrade to a newer version

What the code does:

- The database migrations are embedded in the binary. Those up to schema 5 are forward-only; later ones can be reverted with `migrate down` ([operations](operations.md#migrations)).
- Every command that opens the local database applies the pending ones, `serve` and `admin export` included. `any-skills migrate` applies them and exits ([operations](operations.md#migrations)).
- A binary [refuses a database that a newer one has migrated](operations.md#migrations), so a rollback fails at start until the schema is taken down or the backup is restored. Releases up to 0.15 have no such check and start on it.

So:

1. Read the [changelog](../../CHANGELOG.md) from your version to the new one.
2. Stop the writers, back up with the version you run now ([backups](operations.md#backups)) and record its schema version (`any-skills migrate` of that version prints it). A new binary migrates the database before it exports, and an [admin backup](admin-backup.md) restores only into a binary of the same schema version.
3. Install the new [release](../running/install.md) or image tag (image, chart and binary share the release number).
4. Start it and check `GET /readyz`. Keep `ui.session_key` unchanged so browser sessions survive.

With the chart installed as on the [Kubernetes page](../running/kubernetes.md), keep your settings and take the new defaults (Helm 3.14 or newer):

```sh
helm upgrade any-skills oci://ghcr.io/damnedmaker/charts/any-skills --version X.Y.Z --reset-then-reuse-values
```

An `image.tag` you set earlier is kept too, and keeps the old image until you change it.

With SQLite the chart stops the old pod before it starts the new one. With Postgres it rolls: the new pod's `migrate` initContainer changes the schema while the old pod still serves, so scale the Deployment to 0 first if that is not acceptable. A pod of the older release that restarts after the new one has migrated a Postgres database is refused until the rollout finishes.

To go back past schema 5, or to keep the data as it was, install the old version and restore the backup taken with it: a `pg_dump` or a SQLite file copy in place of the migrated database (remove leftover `-wal` and `-shm` files), or an admin archive imported into a new, empty database.

## Move from a local database to a shared one

[`admin export` and `admin import`](admin-backup.md) copy a whole database, from SQLite to SQLite or Postgres. Run both with the same release: import needs the same schema version. It runs where the shared database is reachable, not through the API ([on Kubernetes](admin-backup.md#kubernetes)).

It does not merge. Import needs an empty target, or `--replace`, which wipes every tenant there, and two local databases cannot be combined into one.

Choose the tenant before you write data:

- Rows keep their tenant, and no command renames one. The shared instance must serve that tenant name to your users ([OIDC and tenants](oidc-and-tenants.md)).
- Without `--tenant` local data goes to `tenancy.default_tenant` (`default`). With SQLite, `--tenant` or `ANY_SKILLS_TENANT` uses a separate file per tenant, `<data_dir>/tenants/<tenant>.db`, and overrides `database.url`, so export with the same flag you wrote with.
- With SQLite on the server side, import without `--tenant`: with it the data lands in that tenant's own file, not in the database the server reads.

This writes under the tenant `team-a`, moves it to a shared database and reads it there:

```sh ci
mkdir -p move && cd move
printf 'data_dir: ./data\n' >local.yaml
printf 'database: {url: "file:./shared.db"}\ntenancy: {default_tenant: team-a}\n' >shared.yaml
any-skills --config local.yaml --tenant team-a category create git
any-skills --config local.yaml --tenant team-a admin export --out local.tar.gz
any-skills --config shared.yaml admin import local.tar.gz
any-skills --config shared.yaml category list | grep -q git
```

### Add single skills to a shared instance

To keep what the shared instance already holds, copy skills one by one. This moves the published text and files, not the drafts, versions or history. The trigger line is not in the export (pass `--trigger`), and a `[[skill:name]]` mention arrives as the plain name in backticks, no longer a reference. With `remote.url` set in the environment after [login](../quickstart/remote-client.md):

```sh
any-skills skill export commit-messages ./commit-messages     # local, without remote.url
export ANY_SKILLS_REMOTE__URL=https://skills.example.com
any-skills category create git                                # once per category
any-skills skill put commit-messages ./commit-messages --category git
```

A skill of the same name is refused until you pass its `--draft-rev`.

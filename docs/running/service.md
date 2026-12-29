# Service

`any-skills serve` runs the HTTP API and MCP endpoint selected by `server.roles` (`api`, `mcp`, `ui`; the default is `api,mcp,ui`) on `server.listen` (default `127.0.0.1:8080`, override with `--listen`). It migrates the database at start, serves `/healthz` and `/readyz`, and shuts down gracefully on SIGINT or SIGTERM.

- Storage: SQLite (`database.driver: sqlite`) fits one replica; for several use Postgres (`database.driver: postgres`, `database.url` from `ANY_SKILLS_DATABASE__URL`).
- Auth: set `auth.oidc.issuer`, `auth.oidc.audience` and `server.public_url`, and with the `ui` role (on by default) also `auth.oidc.client_id` and `ui.session_key`. Without an issuer the server accepts only a loopback listen address unless `--insecure`. Tenants and roles come from token groups, see [concepts](../concepts.md).

The commands are in the [service quickstart](../quickstart/service.md), the routes in the [API reference](../reference/api.md), and the container is `ghcr.io/damnedmaker/any-skills:<version>`. For a cluster use the [chart](kubernetes.md).

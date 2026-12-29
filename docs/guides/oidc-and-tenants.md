# OIDC and tenants

Set `auth.oidc.issuer` and the server verifies bearer tokens. Without it every caller is the local principal and `serve` binds loopback only unless `--insecure`. A complete file is [`examples/oidc`](../../examples/oidc/config.yaml); keys are in the [configuration reference](../reference/config.md).

## Token checks

- `auth.oidc.issuer`: https, or http on a loopback host. `audience` is required to serve, and so is `server.public_url`, which names the protected resource (RFC 9728 metadata at `/.well-known/oauth-protected-resource`). With the `ui` role (a default role) `auth.oidc.client_id` and `ui.session_key` (at least 32 characters) are required too. How long a web login lasts is decided by the identity provider (its SSO session and idle times): any-skills has no session lifetime setting, keeps the refresh token in its database and renews on use; see [the web UI](../running/web-ui.md).
- A bearer token must be signed by the issuer, name `audience`, be within its `exp` and `nbf`, and carry the claim `typ` with the value `Bearer`, as a Keycloak access token does. A provider whose access tokens carry no such claim, such as Dex, needs `auth.oidc.token_type_check: none`: a token without `typ` is then accepted, any other value than `Bearer` is still refused. The other checks stay, but any-skills then cannot tell an ID token without `typ` from an access token: such an ID token issued for `audience` is accepted too. Keep the default with a provider that sends the claim.
- With `none`, use a separate audience for API tokens where the provider allows it (otherwise the web UI's ID token is an API credential).
- Agents are recognised by the `azp` claim (`auth.agent_clients`). Dex sends none on a token with one audience, so such a caller counts as a person and the agent publish and import rules do not apply to it: do not give an agent a login with a write role there. To give an agent write access safely, create a Dex client of its own for it, list that client in `auth.agent_clients`, name it in `trustedPeers` of the any-skills client and have the agent request the scope `audience:server:client_id:<audience>`: the token then carries `azp`.
- Dex puts groups in a token only when the `groups` scope is requested, and without them a login gets no role from `access` or `tenancy.tenants`: set `auth.oidc.extra_scopes: [groups]`, on the server for the web UI and in the CLI's configuration for `any-skills login`. With Dex add `offline_access` too (`[groups, offline_access]`), otherwise Dex issues no refresh token and people must sign in again when the token expires. Other clients, such as MCP clients, are told to request `openid profile` and must add `groups` themselves.
- Groups come from `auth.claims.groups` (a top-level claim, else a dotted path such as `realm_access.roles`). `groups_prefix` is stripped first, then `groups_map` renames (`eng-leads: skills-admins`).

## Tenants

Tenants come only from groups, never from a token claim. Each `tenancy.tenants[]` entry has a `name` (lowercase letters, digits, `-`, `_`) and the `groups` it admits. A caller in groups of several tenants must pick one with the `X-Any-Skills-Tenant` header (the UI has a picker); a name the groups do not grant, or no grant at all, is refused. Without a `tenants` list every caller is in `tenancy.default_tenant`.

## Roles

Per tenant, `access` lists groups:

| Role | Allows |
|---|---|
| `readers` | read |
| `writers` | create and change data |
| `admins` | every role, publishing over a failed check, bringing back deleted skills, and the admin commands |

One exception: an [agent client](#agent-clients) publishes only when its login is also in the group named by `auth.agent_publish_group`, whatever its role ([which agents may publish](agents.md#which-agents-may-publish)).

A tenant without an `access` block uses the top-level `access`. `local.principal.groups: ["*"]` is for local mode only.

## Agent clients

Agents usually reach any-skills through a proxy that has a client of its own in the identity provider. List that client in `auth.agent_clients`, as the client id (the token's `azp` claim) mapped to the name shown in the history:

```yaml
auth:
  agent_clients:
    agent-proxy: agents
```

For a token of such a client, `X-Any-Skills-Agent: <agent>` (`^[a-z0-9][a-z0-9-]{0,62}$`) names the agent in the history, shown as `agents (implementor)`. The header is read for no other client and never changes tenant, groups or role. The name shown must match `^[\p{L}\p{N}._@+-]{1,64}$`, so no person can sign in under it. These clients are also the ones that `import.agent_repos` limits: an agent may scan and import only from the listed repositories (`owner/name`, `owner/*` or `*`), and from none when the list is empty. See [import from GitHub](github-import.md) and the [agents guide](agents.md).

## Removing a tenant for good

Deleting a skill keeps everything, so removing a tenant from the config leaves its rows in the database. `any-skills admin tenant-purge <name>` deletes them: every row of the tenant, including the cards, files and versions of its deleted skills, in one transaction. Without `--yes` it deletes nothing, prints the rows per table that would go and exits 2. A tenant that is still in the config is refused. Like the other admin commands it is local only and needs an admin of every tenant; stop the server first.

## Login

`any-skills login` signs a CLI in against `remote.url` with `auth.oidc.issuer` and `client_id`: browser with PKCE by default, `--device` for SSH. The token is cached per `remote.url` (mode 0600) and refreshed on use, before each request, under a lock file; `logout` revokes it at the issuer and removes it. In CI set `ANY_SKILLS_REMOTE__TOKEN`, which wins over the cache.

```sh ci
mkdir -p .any-skills
cat >.any-skills/config.yaml <<'YAML'
auth:
  oidc:
    issuer: https://id.example.com/realms/main
    audience: any-skills
  agent_clients:
    agent-proxy: agents
import:
  agent_repos:
    - example-org/skills
tenancy:
  tenants:
    - name: platform
      groups: [platform-team]
      access:
        readers: [platform-team]
        writers: [platform-team]
YAML
any-skills config validate
export ANY_SKILLS_DATABASE__URL="file:$PWD/purge.db"
any-skills migrate
status=0
any-skills admin tenant-purge old-team 2>purge.err || status=$?
test "$status" -eq 2
grep -q 'nothing deleted; pass --yes to delete these rows' purge.err
any-skills admin tenant-purge old-team --yes | grep -q '^0 rows$'
```

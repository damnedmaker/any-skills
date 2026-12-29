# Kubernetes via the chart

[`charts/any-skills`](../../charts/any-skills) deploys one `any-skills serve`: Deployment, Service, ConfigMap with the YAML config, optional Ingress and SQLite volume. The chart never holds secret values: it references Secrets you create (`secretEnv` in its values).

The chart defaults to `insecure: false` and the server refuses a non-loopback listen without OIDC, so set `config.auth.oidc.issuer`, `config.auth.oidc.audience` (the audience your issuer puts in access tokens) and `config.server.public_url` (the URL clients reach the service at); with the bare defaults the chart renders but the pod exits at start. `insecure: true` is for a private trial only.

Create the database Secret, then install from the OCI registry (chart version and image tag both equal the release):

```sh
kubectl create secret generic any-skills-db --from-literal=url='postgres://anyskills:CHANGE_ME@db.example.com:5432/anyskills?sslmode=require'
helm install any-skills oci://ghcr.io/damnedmaker/charts/any-skills --version 0.18.1 \
  --set database.driver=postgres --set secretEnv.databaseUrl.secretName=any-skills-db \
  --set config.auth.oidc.issuer=https://id.example.com/realms/main \
  --set config.auth.oidc.audience=any-skills \
  --set config.server.public_url=https://any-skills.example.com
```

The chart leaves the [web UI](web-ui.md) off (`config.server.roles` is `[api, mcp]`). To turn it on, add the `ui` role, the id of a public client of your issuer (redirect URI `<public_url>/auth/callback`) and a session key of at least 32 characters, generated straight into a Secret:

```sh
openssl rand -hex 32 | tr -d '\n' | kubectl create secret generic any-skills-ui --from-file=session-key=/dev/stdin
helm upgrade any-skills oci://ghcr.io/damnedmaker/charts/any-skills --version 0.18.1 --reuse-values \
  --set 'config.server.roles={api,mcp,ui}' \
  --set config.auth.oidc.client_id=any-skills-ui \
  --set secretEnv.uiSessionKey.secretName=any-skills-ui
```

From a checkout use `charts/any-skills` and `--set image.tag=0.15.4`. A quick look without an ingress: `kubectl port-forward svc/any-skills 8080:8080`, then `curl -s http://127.0.0.1:8080/readyz`. `mise run check:chart` lints and renders the chart in CI. Every value is documented in [`values.yaml`](../../charts/any-skills/values.yaml).

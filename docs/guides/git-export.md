# Git export

A server with the API role can copy the published skills to a branch of a git repository, so you always have them in git too. It works one way: changes made in git are not read back. The export is off until `export.git.url` is set.

```sh ci
export ANY_SKILLS_DATABASE__URL="file:$PWD/git.db"
mkdir -p .any-skills
cat >.any-skills/config.yaml <<'YAML'
export:
  git:
    url: git@git.example.com:owner/skills.git
    branch: main
    key_file: /var/run/secrets/any-skills-git/key
    host_key: ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
    interval: 30s
YAML
any-skills config validate
rm -rf .any-skills
```

## Set up

1. Create a repository, private unless every published skill of every tenant may be public. It may be empty.
2. Make a key pair without a passphrase and give the public half write access to this repository only (a deploy key).
3. Take the host key of the git server from its documentation and put it in `host_key`. A server that shows another key is refused.
4. Set `url`: `user@host:path`, or `ssh://user@host:port/path` for another port. An address with a password is refused; there is no export over HTTPS.

With the chart, put the private key in a Secret of your own and name it in `gitExport.secretName` (key `ssh-key`); the chart mounts it and sets `key_file`. The rest goes in `config.export.git`. The key file is read at each push, so a new key needs no restart. The pod needs network access to the git server.

## What is exported

Every `interval` the server compares the current published version of each skill, in every tenant, with what it pushed last, and commits what differs: each skill goes to `<tenant>/<skill>/` as `SKILL.md` and its supporting files, and the folder of a deleted, renamed or purged skill is removed. Drafts are never exported, manual-only skills are. The history of the branch keeps earlier versions, those of deleted skills too.

The file `.any-skills-export` at the root lists the folders the export made. It changes nothing outside them, so you can keep a README or other folders beside them; a change you make inside them is overwritten at the next export. Do not edit the list.

A skill is left out, with a warning in the log, when a file path or a folder name is not safe (such as `.git/config`, or `nul`, a device on Windows), or when the repository has a folder of its name that the export did not make, even an identical one. Only when the list is missing altogether, an identical folder is taken back as the export's own. A folder moved out of the way is filled at the next change of any skill or restart.

## Failures and metrics

Publishing never waits for git. When the server cannot be reached or refuses the push, the log says why and the next pass tries again. The push is never forced.

While the export is on, the views listener (`views.listen`, port 8081 in the chart, not routed by its ingress) serves `GET /metrics` without a token:

| Metric | Meaning |
|---|---|
| `any_skills_git_export_last_success_timestamp_seconds` | When a pass last ended without an error; 0 for never since the start |
| `any_skills_git_export_backlog_skills` | Skills whose published, changed or deleted state is not in git yet, those left out included |

Alert when the second stays above 0. The first also moves when nothing changed and git was not contacted, so a revoked key shows only at the next publish.

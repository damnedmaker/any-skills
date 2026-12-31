## any-skills self-update

Replace this program with the newest release, or the one of --version

### Synopsis

Download a release from GitHub, check its signature and checksum, and replace this program with it, whatever installed it. On a failure the program stays as it is.

After an update to a newer release the new program migrates the local database of this configuration and tenant, if there is one and remote.url is not set. Running servers keep the old release until they are restarted.

It refuses in a container (update the image), for a 'go install' build (it prints the command to run) and for a development build. --check works in all of them.

```
any-skills self-update [flags]
```

### Options

```
      --allow-downgrade[=true|false]   install a release older than this one; run 'any-skills migrate down' with this one first
      --check[=true|false]             only print this version and the newest one
  -h, --help[=true|false]              help for self-update
      --skip-signature[=true|false]    install an old release that has no signature, on its checksum alone; needs --version
      --version string                 release to install, X.Y.Z (default: the newest)
```

### Options inherited from parent commands

```
      --config string         path to a config file layered over the discovered ones (default: $ANY_SKILLS_CONFIG)
      --database-url string   database URL
      --log-format string     log format: text or json
      --log-level string      log level: debug, info, warn, error
  -o, --output string         output format: text or json (default "text")
      --tenant string         local tenant (ANY_SKILLS_TENANT wins over this flag)
```

### SEE ALSO

* [any-skills](any-skills.md)	 - Skills for AI agents: service, CLI and MCP server in a single binary


# Agent Plugin Composer

`apc` combines Git repositories into one [Agent Plugin](https://agent-plugins.org/specification) on Linux. Install it locally or build an image containing the same plugin. A separate client handles execution, harness selection and MCP connections.

**Use trusted repositories only.** Review transitive setup commands, Dockerfiles, lock changes and the files you package. Local setup runs with your permissions. The plugin payload intentionally bypasses Docker ignore rules. Keep secrets outside the source snapshot.

## Quick start

Build with Go 1.26 or later. Installation uses Git, GNU cp and /bin/sh. Setup also uses ln and rm to refresh command links. Image builds also require Docker with Buildx and named BuildKit contexts.

```sh
go build -o /tmp/apc .
/tmp/apc install /path/to/myplugin
/tmp/apc install --dest ./plugins --version v1.2.0 github.com/lumiqo/myplugin
/tmp/apc build --tag myplugin:dev /path/to/myplugin
```

Paths and repositories in the examples are illustrative. For a standalone example, run the following in an empty directory after building the binary.

```sh
git init
mkdir -p .lumiqo bin
printf '#!/bin/sh\necho hello\n' > bin/hello
chmod +x bin/hello
cat > .lumiqo/apc.yaml <<'YAML'
version: 1
name: hello
docker:
  base: ubuntu:24.04
setup:
  - test -x bin/hello
YAML
/tmp/apc install
/tmp/apc build --tag hello:dev
```

Both commands take flags before the optional root (default current directory). Use `apc install -h` or `apc build -h` for flags. Diagnostics on stderr list selected repos and the winner for each exposed name.

* Local roots must be Git working tree roots. Identity comes from origin, falling back to `local/workspace/<directory>` when absent. Local snapshots include tracked files with working edits and non-ignored untracked files. Commit input files for reproducible distribution. Submodules are unsupported.
* Remote roots accept `--version` (default `HEAD`). Identities use `domain/owner/repo`. HTTPS and `git@domain:owner/repo.git` spellings normalize to the same identity. Domains and GitHub paths are lowercased. Fetches use HTTPS with Git's configured authentication and URL rewrites.
* `--update` refreshes refs across the graph. Otherwise a matching root manifest reuses locked commits. Local runs write `.lumiqo/apc.lock` after success. Commit it to share pins. A remote root uses its published lock on first resolution and keeps subsequent locks under `$XDG_CACHE_HOME/apc/locks`. Git objects are cached under `$XDG_CACHE_HOME/apc/git` (default cache home `~/.cache`).
* `--dest` sets the local plugins directory. Default is `$XDG_DATA_HOME/apc/plugins` with data home defaulting to `~/.local/share`. Unchanged payloads skip setup based on a stored digest. This assumes managed installs remain intact. To rebuild after changing external tools, move the old installation out of the way. Failed setup restores the prior installation, though external side effects remain.

## Discovering the plugin root

Use the returned root as the base directory for plugin files. For example, a consumer can read skills under `$root/skills` without knowing how Composer stores repositories.

```sh
apc install --json --dest ./plugins github.com/lumiqo/myplugin
# {"identity":"github.com/lumiqo/myplugin","root":"/work/plugins/github.com/lumiqo/myplugin"}
root=$(apc path --dest ./plugins github.com/lumiqo/myplugin) || exit 1
```

On success, `install --json` writes one JSON object to stdout, including when the installation is unchanged. Both `identity` (canonical repository ID) and `root` (absolute host path) are strings. Setup output and diagnostics go to stderr. The example assumes the working directory is `/work`.

Pass the identity to `apc path <repo>`, including for local installs. The same repository URL normalization and destination defaults apply. Use the same `--dest` if supplied during installation. Lookup checks the local installation marker without fetching, accessing the Git cache or running setup. Success prints only the absolute root followed by a newline. A missing or unmanaged installation returns a nonzero status with empty stdout.

For images, read the **container** path from the final image label. Composer sets `org.lumiqot.agent-plugin.root` to `/opt/plugin` for both Dockerfile and `docker.base` builds.

```sh
docker image inspect --format '{{index .Config.Labels "org.lumiqot.agent-plugin.root"}}' myplugin:dev
```

## Optional extension manifest

Standard plugins can omit `.lumiqo/apc.yaml`. When present it accepts the following fields. Only the integer schema version is required.

```yaml
version: 1
name: myplugin
dependencies:
  - repo: github.com/example/tools
    version: v1.3.0
  - repo: github.com/example/shared
harnesses: [codex, claude]
docker:
  base: python:3.13-slim
  harnesses: [codex, claude]
setup:
  - python -m venv .venv
  - .venv/bin/pip install -r requirements.txt
```

* `name` overrides the root plugin.json name. Otherwise Composer retains that name or generates one from the repository name. The standard manifest's release version is independent of the extension schema version.
* Each dependency has a repo and an optional Git tag, branch, full commit ID or default HEAD. Use exact Git spellings. Among compatible SemVer tags Composer takes the highest requested minimum in the same major, including major zero. It recomputes reachable requirements after upgrades. Different majors, distinct incomparable refs, cycles and unstable selections fail. There are no range expressions or searches for newer releases.
* The JSON lock records schema version, a digest of parsed root inputs and ordered repo/ref/commit pins. A local root uses WORKTREE without a commit because local changes are included. Its snapshot content participates in the installation digest. A dependency's own lock does not override the root graph.
* Precedence follows a stable topological order. Parents precede all their dependencies. Among ready repos, breadth-first discovery in declaration order wins. For root → A, B and both A and B → C, the order is root, A, B, C. A wins over B and both win over C. C appears once. Ancestor constraints take priority when a sibling is itself shared.
* Setup runs in reverse precedence order, each command in a fresh `/bin/sh -ec` in that source root. During setup, Composer prepends the composed bin directory to PATH with commands from repositories that have already finished initialization. Use ./bin/name for commands from the current repository. Provide tools such as uv, npm or Go in the target environment. Use relative paths. Generated environments may depend on the installation path or platform. Recreate them for a different target. Composer excludes `.venv`, `node_modules` and `__pycache__` from the payload.
* Only root `harnesses` applies. Omission means unrestricted. Consumers can read it in the installed extension manifest. Composer supplies no harness adapters.

## Mounting and compatibility

Mount the entire identity directory (shown here relative to the plugins directory).

```text
github.com/lumiqo/myplugin/
  .lumiqo/                  root metadata and apc.lock
  plugin.json
  mcp.json
  skills/review             -> ../repos/github.com/example/tools/skills/review
  bin/hello                 -> ../repos/github.com/lumiqo/myplugin/bin/hello
  repos/github.com/lumiqo/myplugin/
  repos/github.com/example/tools/
```

Sources keep independent language files and assets. Relative links expose whole skill directories and executable files directly under each repository’s `bin/`. After setup, Composer rebuilds the command links in precedence order, including generated executables such as `go build -o bin/hello .`. Removing a command or clearing its executable bits lets the next eligible repository provide it. Source links must be relative and resolve within their repo. A higher-priority skill replaces the entire lower-priority directory. Commands collide by filename. The standard has no CLI registration field. Consumers can add the composed bin directory to PATH. Other component types such as hooks stay in the source trees and are outside this MVP.

Composer validates its generated documents offline using the upstream Agent Plugins 1.1.0 [plugin schema](https://agent-plugins.org/schemas/1.1.0/plugin.schema.json) and [MCP schema](https://agent-plugins.org/schemas/1.1.0/mcp.schema.json). The unmodified schemas in `schemas/` come from [Agent Plugins](https://github.com/agentplugins/agent-plugins-spec) under [Apache 2.0](schemas/LICENSE). Root standard manifest metadata is retained. Unsupported properties can fail validation. Supply portable arguments and environment values. Schema validation cannot establish whether a target executable or service works.

For example, a source mcp.json can contain

```json
{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json",
  "mcpServers": {
    "review": {
      "type": "stdio",
      "command": "./bin/review",
      "cwd": "./app",
      "args": ["server.py", "${PLUGIN_ROOT}/config.json"]
    },
    "remote": {"type": "streamable-http", "url": "https://example.org/mcp"}
  }
}
```

For `github.com/example/tools`, the standard command becomes `./repos/github.com/example/tools/bin/review` and cwd becomes `./repos/github.com/example/tools/app`. Standard ./ commands resolve from the plugin root independently of cwd. Bare executable names use the client's search path. Omitted cwd becomes the contributing repo. Composer scopes `${PLUGIN_ROOT}` in args, env and cwd to that repo. Relative arguments stay unchanged. Standard commands cannot expand placeholders. SSE and streamable HTTP entries pass through unchanged.

For stdio servers, Composer rewrites every `${PLUGIN_DATA}` in arguments, environment values and data-rooted cwd to `${PLUGIN_DATA}/repos/<domain>/<owner>/<repo>`. For example, `${PLUGIN_DATA}/cache` becomes `${PLUGIN_DATA}/repos/github.com/example/tools/cache`. Servers from the same repository share this directory, including across version and dependency order changes. The root follows the same rule. Changing the normalized repository identity changes the directory. Composer does not migrate files from earlier shared locations.

The client supplies one persistent data root for the composed plugin and expands the placeholders at launch. Ensure the scoped directories exist before using them as cwd. Servers should create any other directories they need and use the rewritten arguments or environment values for storage. For example, set `"env": {"STATE_DIR": "${PLUGIN_DATA}"}` and read `STATE_DIR`. The schema forbids overriding `PLUGIN_DATA` itself, so processes reading it directly still see the shared root. This convention prevents accidental name collisions but provides no access control. Paths containing `..` in arguments or environment values can still reach other directories.

Server names are first-wins. Within a repo, mcp.json precedes .lumiqo/mcp.json. The latter also accepts a legacy schema-less mcpServers map with optional type (stdio for command, otherwise streamable-http), plain relative cwd and slash-containing relative commands resolved from that cwd. Legacy `${PLUGIN_ROOT}/...` commands explicitly select the repo root. A data-relative executable cannot be represented as a standard plugin-relative command.

## Docker

Select an image with `docker.base` or provide a root Dockerfile. Supplying both is an error. With neither, `apc build` starts from `ubuntu:24.04`. Composer ignores dependency Dockerfiles and dependency Docker settings.

### Harness installation

Set `docker.harnesses` to a list of names from `pi`, `claude` and `codex`. An empty or omitted list skips installation. The top-level `harnesses` field describes compatibility independently. Local `apc install` never installs harnesses.

Before copying the plugin or running setup, Composer invokes one command as root with each requested name as a separate argument, for example `install-harness pi claude codex`. It provides a temporary HOME and appends `/opt/apc/bin` to PATH for that command only. The image needs `/bin/sh`, `mktemp` and `rm` for this step. Setup and runtime retain the original user, HOME and PATH.

Composer includes an executable Bash fallback at `/opt/apc/bin/install-harness`. On modern Ubuntu/Debian images (amd64 or arm64), it skips commands already on PATH, installs a private Node.js 24 under `/opt/apc/node` and exposes missing CLIs through `/usr/local/bin`. Include that directory in the image PATH. Installation needs network access for apt, Node.js and npm. CLI versions follow the npm registry when the layer is rebuilt.

To override the fallback, put an executable named `install-harness` on the base image PATH, for example at `/usr/local/bin/install-harness`. This also supports bases without Bash or apt. Skip existing commands, install missing commands on the original PATH for all users, and exit nonzero on failure. Composer fails the build if the command fails or a requested name is missing from PATH afterward.

### Image assembly

Composer extends the final stage in a temporary Dockerfile, keeping the root as the original build context and copying Dockerfile.dockerignore alongside the temporary file when present. Normal context rules still apply to your own COPY instructions. In particular, exclude host environments from your own COPY commands. A separate named context `apc_payload` supplies the plugin including hidden metadata. Reserve the context names `apc_payload` and `apc_installer` and paths `/opt/plugin` and `/opt/apc` for Composer.

Setup runs as the final image user and leaves WORKDIR intact. Composer first builds and loads the original final stage under a temporary local tag, inspects its USER, then removes the tag. It uses that user for `COPY --chown` in the extended build. This handles users inherited through named stages and external images, including `docker.base`. Both passes use the same Buildx platform selection. Any temporary user change for installation is reversed before setup.

Build one platform at a time. The extra build and load can take time and disk space. Uncached Dockerfile commands may run twice. Keep inputs stable between passes and pin mutable bases by digest for reproducibility. Composer accepts numeric IDs or names containing ASCII letters, digits, underscores, dots and hyphens, with an optional `:group`. Named users and groups must resolve in the final stage. An unset USER uses Docker's default root ownership. Setup requires /bin/sh, ln and rm in the final stage.

Buildx uses its normal cache and loads the result locally as `apc/<lowercase-identity>:<16-digit-payload-hash>` unless overridden with `--tag`. The tag identifies plugin inputs, not mutable base layers. Temporary contexts are removed on return. The image requires no Composer binary.

## Tests

```sh
go test ./...
go vet ./...
APC_DOCKER_TEST=1 go test -count=1 ./...
APC_HARNESS_TEST=1 go test -count=1 -run TestDockerFreshHarnesses ./...
```

The default tests use local Git fixtures. The opt-in suite builds and runs both image variants using ubuntu:24.04 and removes its test tags.

The separate `APC_HARNESS_TEST` downloads all three CLIs and runs their version commands as a non-root user.

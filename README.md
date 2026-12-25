# Agent Plugin Composer

`apc` combines Git repositories into one [Agent Plugin](https://agent-plugins.org/specification) on Linux. It installs the plugin on the host and builds an image containing the same plugin. A separate client handles execution, harness selection and MCP connections.

**Use trusted repositories only.** Review transitive setup commands, Dockerfiles, lock changes and the files you package. Local setup runs with your permissions. The plugin payload intentionally bypasses Docker ignore rules. Keep secrets outside the source snapshot.

## Commands

Build with Go 1.26 or later. Composer uses Git, GNU cp and /bin/sh. Setup also uses ln and rm to refresh command links. Images require Docker with Buildx and named BuildKit contexts.

| command | root | result |
|---|---|---|
| `apc install [flags] domain/owner/repo` | the remote repository; the working directory is never read | `$XDG_DATA_HOME/apc/plugins/<identity>` and image `apc/<identity>:<hash>` |
| `apc build [flags] [directory]` | a local directory (default `.`) | `$XDG_DATA_HOME/apc/builds/<identity>` and image `apc-local/<identity>:<hash>` |
| `apc setup [flags] [directory]` | a local directory, used in place | `$XDG_DATA_HOME/apc/dev/<identity>`; setup runs in the directory |
| `apc link [directory]` | a local directory | runs `apc setup`, then uses the directory for its identity in every later build, install and setup |
| `apc unlink [domain/owner/repo]` | | removes a link (default: the identity of the current directory) |
| `apc list` | | prints `identity -> directory` for each link, marking missing directories |
| `apc path [--dest dir] [--build] domain/owner/repo` | | prints an installation or (`--build`) build root |
| `apc inspect [--version ref] [--no-links] domain/owner/repo` | the remote repository | prints JSON with `identity`, `commit` and `docker` without running setup |

```sh
go build -o /tmp/apc .
/tmp/apc install --version v1.2.0 github.com/lumiqo/myplugin
/tmp/apc install --no-image --dest ./plugins github.com/lumiqo/myplugin
cd ~/src/myplugin && /tmp/apc build
/tmp/apc link ~/src/tools      # later builds and installs use this checkout for its identity
/tmp/apc unlink github.com/lumiqo/tools
```

`install` and `build` install on the host and build the image by default. Pass `--no-image` to skip the image, `--no-host` to skip the host installation (for setup that only works inside the image, such as commands from `docker.harnesses`), or `--tag` to name the image. Without `--tag`, an existing image with the same inputs is reused. Diagnostics on stderr list selected repos (`LINK <directory>` for links) and the winner for each exposed name.

* **Identity.** Remote roots and dependencies use `domain/owner/repo`. HTTPS and `git@domain:owner/repo.git` spellings normalize to the same identity. Domains and GitHub paths are lowercased. A local directory takes its identity from `repo` in `.lumiqo/apc.yaml`, falling back to `local/workspace/<directory>`; Git remotes are not consulted. A fetched repository's own `repo` field is ignored (a mismatch is reported).
* **Sources.** Fetches use HTTPS with Git's configured authentication and URL rewrites. A local directory inside a Git work tree contributes tracked files with working edits and non-ignored untracked files; any other directory contributes every file except `.git`. Submodules are unsupported. `.venv`, `node_modules` and `__pycache__` are never copied.
* **Locks.** `--update` refreshes refs across the graph. Otherwise a matching root manifest reuses locked commits. `build` writes `.lumiqo/apc.lock` in the directory after success; commit it to share pins. A remote root uses its published lock on first resolution and keeps subsequent locks under `$XDG_CACHE_HOME/apc/locks`. Git objects are cached under `$XDG_CACHE_HOME/apc/git` (default cache home `~/.cache`). `setup` writes no lock.
* **Destinations.** `--dest` replaces the default directory of each command (data home defaults to `~/.local/share`). Unchanged payloads skip setup based on a stored digest; this assumes managed installs remain intact. To rebuild after changing external tools, move the old installation out of the way. Failed setup restores the prior installation, though external side effects remain. `setup` always reruns.

### Options for clients

A program that runs plugins on behalf of someone else can use these flags with `install` and `build`:

* `--no-links` ignores `apc link`, so unpublished work never replaces a published repository. `inspect` and `setup` accept it too.
* `--versioned` installs on the host under `<identity>@<hash>` instead of `<identity>`. Different contents never replace each other, so running processes keep their files. `apc path` does not look these up; read `root` from `--json`. Composer does not remove old versions.
* `--base IMAGE` builds a plugin that declares no image on top of `IMAGE`. It fails before setup for a plugin with its own image.
* `--user UID:GID` makes a numeric user own `/opt/plugin`, run setup and become the image user. Use it when the container later runs as that user. HOME during setup is `/opt/plugin/.home`, because the runtime may replace the home directory.

`apc inspect` reports `docker: true` when the root has `docker.base` or a Dockerfile. Pass its `commit` as `--version` to install exactly what was inspected.

## Links

A link replaces a repository everywhere for the current user. It is meant for developing several repositories together; ordinary builds never substitute local checkouts on their own.

* `apc link DIR` requires `repo` in `DIR/.lumiqo/apc.yaml`. It first runs `apc setup DIR`: dependencies are composed under `$XDG_DATA_HOME/apc/dev` and DIR's own setup runs **in DIR**. Run `apc link` again after changing setup inputs; `apc setup DIR` reruns setup without changing links.
* The link is a symlink `$XDG_DATA_HOME/apc/links/<identity> -> DIR`. Installations contain `repos/<identity> -> links/<identity>`, so edits in DIR, committed or not, are visible immediately, and relinking moves every installation at once. Adding or removing a skill or command needs another build or install. After `apc unlink` such installations no longer resolve the repository until they are rebuilt.
* Builds and installs never run a linked repository's setup on the host. Images cannot follow host links: each image receives a snapshot of DIR (same file rules as `build`) and runs its setup during the image build. Editing DIR changes the image tag, so the next build or install rebuilds it.
* A link wins over every requested version. The lock records the link's `tag` (or the requested version) without a commit and without checking the remote.
* Setup in place resolves `..` against DIR, not against the composed `repos/` tree. Every setup command receives `APC_PLUGIN_ROOT`, the composed plugin root, and PATH includes the composed `bin`; use those instead of sibling paths.

## Discovering the plugin root

Use the returned root as the base directory for plugin files. For example, a consumer can read skills under `$root/skills` without knowing how Composer stores repositories.

```sh
apc install --json --dest ./plugins github.com/lumiqo/myplugin
# {"commit":"…","identity":"github.com/lumiqo/myplugin","image":"apc/github.com/lumiqo/myplugin:0123456789abcdef","mcpServers":{},"root":"/work/plugins/github.com/lumiqo/myplugin","skills":["review"]}
root=$(apc path --dest ./plugins github.com/lumiqo/myplugin) || exit 1
```

On success, `--json` writes one JSON object to stdout, including when the installation is unchanged. `identity` (canonical repository ID) and `root` (absolute host path) are strings; `root` is omitted with `--no-host`, and `image` is present when an image was built or reused. `commit` is the root commit (omitted for local and linked roots), `skills` lists the exposed skill names, and `mcpServers` is the map from the composed mcp.json. Setup output, Docker output and diagnostics go to stderr. The example assumes the working directory is `/work`.

Lookup with `apc path` applies the same normalization and destination defaults; add `--build` for `apc build` results and use the same `--dest` if supplied. It checks the installation marker without fetching, accessing the Git cache or running setup. Success prints only the absolute root followed by a newline. A missing or unmanaged installation returns a nonzero status with empty stdout.

For images, read the **container** path from the final image label. Composer sets `org.lumiqot.agent-plugin.root` to `/opt/plugin` for both Dockerfile and `docker.base` builds.

```sh
docker image inspect --format '{{index .Config.Labels "org.lumiqot.agent-plugin.root"}}' myplugin:dev
```

## Optional extension manifest

Standard plugins can omit `.lumiqo/apc.yaml`. When present it accepts the following fields. Only the integer schema version is required.

```yaml
version: 1
repo: github.com/lumiqo/myplugin
tag: v1.2.0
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

* `repo` is the identity of a local checkout for `build`, `setup` and `link`. `tag` is the ref a lock records while the checkout is linked.
* `name` overrides the root plugin.json name. Otherwise Composer retains that name or generates one from the repository name. The standard manifest's release version is independent of the extension schema version.
* Each dependency has a repo and an optional Git tag, branch, full commit ID or default HEAD. Use exact Git spellings. Among compatible SemVer tags Composer takes the highest requested minimum in the same major, including major zero. It recomputes reachable requirements after upgrades. Different majors, distinct incomparable refs, cycles and unstable selections fail. There are no range expressions or searches for newer releases.
* The JSON lock records schema version, a digest of parsed root inputs and ordered repo/ref/commit pins. A local root uses WORKTREE without a commit because local changes are included; a linked repository uses its tag without a commit. Its snapshot content participates in the installation digest. A dependency's own lock does not override the root graph.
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

Declare an image only when the plugin **needs that environment**: set `docker.base` or provide a root Dockerfile. Supplying both is an error. A plugin without either is portable: it can be installed on a host or on top of any image selected with `--base` (default `ubuntu:24.04`) that provides the tools its setup needs. Composer ignores dependency Dockerfiles and dependency Docker settings.

### Harness installation

Set `docker.harnesses` to a list of names from `pi`, `claude` and `codex`. An empty or omitted list skips installation. The top-level `harnesses` field describes compatibility independently. Host installations never install harnesses.

Before copying the plugin or running setup, Composer invokes one command as root with each requested name as a separate argument, for example `install-harness pi claude codex`. It provides a temporary HOME and appends `/opt/apc/bin` to PATH for that command only. The image needs `/bin/sh`, `mktemp` and `rm` for this step. Setup and runtime retain the original user and HOME unless `--user` is given.

Composer includes an executable Bash fallback at `/opt/apc/bin/install-harness`. On modern Ubuntu/Debian images (amd64 or arm64), it skips commands already on PATH, installs a private Node.js 24 under `/opt/apc/node` and exposes missing CLIs through `/usr/local/bin`. Include that directory in the image PATH. Installation needs network access for apt, Node.js and npm. CLI versions follow the npm registry when the layer is rebuilt.

To override the fallback, put an executable named `install-harness` on the base image PATH, for example at `/usr/local/bin/install-harness`. This also supports bases without Bash or apt. Skip existing commands, install missing commands on the original PATH for all users, and exit nonzero on failure. Composer fails the build if the command fails or a requested name is missing from PATH afterward.

### Image assembly

Composer extends the final stage in a temporary Dockerfile, keeping the root as the original build context and copying Dockerfile.dockerignore alongside the temporary file when present. Normal context rules still apply to your own COPY instructions. In particular, exclude host environments from your own COPY commands. A separate named context `apc_payload` supplies the plugin including hidden metadata. Reserve the context names `apc_payload` and `apc_installer` and paths `/opt/plugin` and `/opt/apc` for Composer.

The composed commands are on PATH at runtime: Composer prepends `/opt/plugin/bin` to the image PATH.

Setup runs as the final image user, or as `--user`, and leaves WORKDIR intact. Without `--user`, Composer first builds and loads the original final stage under a temporary local tag, inspects its USER, then removes the tag. It uses that user for `COPY --chown` in the extended build. This handles users inherited through named stages and external images, including `docker.base`. Both passes use the same Buildx platform selection. Any temporary user change for installation is reversed before setup.

Build one platform at a time. The extra build and load can take time and disk space. Uncached Dockerfile commands may run twice. Keep inputs stable between passes and pin mutable bases by digest for reproducibility. Composer accepts numeric IDs or names containing ASCII letters, digits, underscores, dots and hyphens, with an optional `:group`. Named users and groups must resolve in the final stage. An unset USER uses Docker's default root ownership. Setup requires /bin/sh, ln and rm in the final stage.

Buildx uses its normal cache and loads the result locally as `apc/<lowercase-identity>:<16-digit-hash>` (`apc-local/...` for `apc build`) unless overridden with `--tag`. The hash covers the payload, `--user` and the local image ID of `docker.base` or `--base`, which is pulled first when missing. Updating the local base therefore produces a new image. Bases named in a Dockerfile are not tracked; rebuild those with an explicit `--tag` or remove the image. Temporary contexts are removed on return. The image requires no Composer binary.

## Tests

```sh
go test ./...
go vet ./...
APC_DOCKER_TEST=1 go test -count=1 ./...
APC_HARNESS_TEST=1 go test -count=1 -run TestDockerFreshHarnesses ./...
```

The default tests use local Git fixtures. The opt-in suite builds and runs both image variants and a linked repository using ubuntu:24.04 and removes its test tags.

The separate `APC_HARNESS_TEST` downloads all three CLIs and runs their version commands as a non-root user.

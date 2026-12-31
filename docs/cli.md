# The command line manual

`mcplogview` is one program with a few commands. This page starts with what you may want to do; [every
command](#every-command) with its flags comes after that. For the web pages of the hub see [Using the
hub](hub-guide.md).

## I want to ...

**Set up**

| I want to ... | Command |
|---------------|---------|
| set everything up with menus | `mcplogview configure` |
| add a log file | `mcplogview add local --id app --path logs/app.log` |
| add a log file on another server | `mcplogview add ssh --id web --host 10.0.0.5 --user logs --identity-file ~/.ssh/id_ed25519 --path /var/log/shop/web.log` |
| add the log of a container | `mcplogview add docker --id shop-api --container shop-api` |
| connect Claude Code | `mcplogview register --run`, in the folder of the project |
| see how to connect another agent | `mcplogview register` |

**Every day**

| I want to ... | Command |
|---------------|---------|
| see my logs | `mcplogview list` |
| test whether they can be read | `mcplogview check` |
| hide a log from agents for a while | `mcplogview disable web`, and later `mcplogview enable web` |
| change a log, for example its path or host | `mcplogview configure`, then **View or edit a source** |
| delete a log from the list (not the file) | `mcplogview remove web` |
| find out which config file is used | `mcplogview where` |
| use another config file | add `--config FILE` to the command |

**Share it, extend it**

| I want to ... | Command |
|---------------|---------|
| run one instance for several agents | `mcplogview transport --mode http`, then `mcplogview serve` |
| see the token of that instance | `mcplogview transport --show-token` |
| install the plugins of the config file | `mcplogview plugin sync` |
| get newer versions of them | `mcplogview plugin sync --update` |
| see whether they load | `mcplogview plugin list` |

If something does not work, see [Troubleshooting](troubleshooting.md).

## Every command

```text
mcplogview                       show help (when run in a terminal)
mcplogview serve                 run the MCP server
mcplogview configure             interactive setup
mcplogview add local|ssh|docker  add a source
mcplogview list                  show the effective sources
mcplogview enable|disable        switch sources or plugins on/off
mcplogview remove                delete a source
mcplogview check                 test sources
mcplogview transport             show/change stdio or HTTP mode
mcplogview register              show/run the agent registration
mcplogview plugin                sync | list | remove | test (Lua plugins)
mcplogview init                  write an example config
mcplogview where                 which config file is in effect
mcplogview version
```

![mcplogview help](screenshots/01-help.svg)

Run with **no arguments in a terminal** it prints this help. When an agent starts it (stdin is a pipe) the same
command starts the server. Use `serve` to start the server explicitly, e.g. for HTTP mode.

`mcplogview COMMAND -h` lists the flags of one command. `add` and `plugin` need the next word, too, as in
`mcplogview add ssh -h` or `mcplogview plugin sync -h`; `serve -h` prints this help, and `version -h` the version.

Some commands have a short name: `ls` for `list`, `on` and `off` for `enable` and `disable`, `rm` for `remove`, `mode`
for `transport`, `config` for `configure`.

Almost every command accepts `--config FILE` and then works on that file; otherwise the
[usual lookup](configuration.md#which-file-is-used) applies. Commands that **change** the config edit the file found by that
lookup, or create `./mcplogview.json` if there is none.

## `serve`

```text
mcplogview serve [--config FILE]
```

Starts the server using the transport from the config (stdio by default). Diagnostics go to stderr and to the
self-log, never to stdout in stdio mode.

![mcplogview serve in HTTP mode](screenshots/25-cli-serve.svg)

A running server re-reads sources every few seconds, so `enable`, `disable`, `add` and `remove` take effect without a
restart. Stop it with Ctrl+C or SIGTERM.

## `configure`

```text
mcplogview configure [--config FILE] [--plain]
```

The interactive editor: add, view, edit, switch, test and remove sources, choose the server mode, and sync and switch
plugins. [Interactive setup](interactive-setup.md) shows it screen by screen. It is the only command that changes a
source that exists; `add` refuses an id that is taken. `--plain` (or `MCPLOGVIEW_PLAIN=1`, or `TERM=dumb`, or a
non-terminal stdin) uses simple numbered prompts.

## `add`

```text
mcplogview add local  --id ID --path FILE
mcplogview add ssh    --id ID --host H --user U --identity-file KEY --path REMOTE_FILE
mcplogview add docker --id ID --container NAME [--host H [--user U] [--identity-file KEY]]
```

| Flag | Applies to | |
|------|------------|--|
| `--id` | all | required, unique |
| `--label` | all | default: the id |
| `--description`, `--hint` | all | optional text for the agent |
| `--path` | local, ssh | the log file |
| `--container` | docker | container name |
| `--host`, `--user`, `--identity-file`, `--port` | ssh, docker | SSH connection (required for ssh; optional for docker) |
| `--strict-host-key-checking` | ssh, docker | verify the host key |
| `--no-check` | all | save without testing first |
| `--config FILE` | all | file to edit |

`add` **tests the source before saving** and refuses to save one that is not reachable, unless `--no-check`.
Relative local paths (`--path` of a local source, `--identity-file`) are stored as absolute paths; `~/` is kept.

![adding a docker source](screenshots/22-cli-add-docker.svg)

## `list`

```text
mcplogview list [--config FILE]        (alias: ls)
```

Prints id, state (`on`/`off`), type, label and location of every source.

![mcplogview list](screenshots/20-cli-list.svg)

## `enable`, `disable`

```text
mcplogview enable  NAME... | --all [--config FILE]      (alias: on)
mcplogview disable NAME... | --all [--config FILE]      (alias: off)
```

Switches sources (by id) or plugins (by name) on or off without deleting them. Disabled sources are invisible to
agents; disabled plugins are not loaded (`"enabled": false` in the plugin entry). A name used by both a source and
a plugin is refused. `--all` switches every source, never plugins.

## `remove`

```text
mcplogview remove ID [--config FILE]                    (alias: rm)
```

## `check`

```text
mcplogview check [ID...] [--config FILE]
```

Tests that sources are reachable and readable. Without ids it checks every enabled source; naming an id tests it
even if it is switched off. Exit code 1 if any check fails.

![mcplogview check](screenshots/21-cli-check.svg)

## `transport`

```text
mcplogview transport [--mode stdio|http|https-dev] [--host H] [--port N] [--path P]
                     [--new-token | --no-token] [--allow-no-auth] [--show-token]
```

Without options it shows the current settings. With options it changes them. Switching to `http` or `https-dev`
generates a token if there is none; exposing a non-loopback address without a token is refused. Details and
security notes: [HTTP mode](http-mode.md).

![mcplogview transport](screenshots/23-cli-transport.svg)

## `register`

```text
mcplogview register [--run] [--config FILE]
```

Prints how to register this server with Claude Code and other MCP clients, for your current mode (stdio command
or HTTP URL with the token header). `--run` runs `claude mcp add` instead of printing it.

![mcplogview register in HTTP mode](screenshots/24-cli-register.svg)

## `plugin`

```text
mcplogview plugin sync [--update] [NAME...] [--config FILE]
mcplogview plugin list [--config FILE]
mcplogview plugin remove NAME [--config FILE]
mcplogview plugin test [-run REGEXP] DIR
```

`sync` installs the plugins with a [`git` URL](plugins.md#installing-plugins-from-git) or a
[`path`](plugins.md#installing-plugins-from-a-folder-or-a-zip-file), a folder or a zip file, and pins their commits or
digests in `plugins.lock.json` (`--update` moves to the latest of `ref`, or to what is in `path` now); `list` (alias
`ls`) shows install states and whether each plugin loads; `remove` (alias `rm`) deletes what `sync` installed but not
its config entry. A git address can have a `subdir`, the folder of the repository that has the plugin. `test` runs
`DIR/tests/*_test.lua` (see [Testing plugins](plugins.md#testing-plugins)) and needs no config; exit code 1 if a
case fails.

```text
$ mcplogview plugin sync
warning: plugins run code with your user's rights; review a plugin before enabling it
hello  installed  9131346
webservers  cloned  7f120bb
warning: plugin hello: "opts" has no value for: dir (required by its plugin.json)
```

The last line appears when a plugin says in its [`plugin.json`](plugins.md#pluginjson-what-a-plugin-needs) that it needs
an option which the config does not set. `list` prints it, too. It goes to standard error and does not change the exit
code. If the files in a `path` have changed since the last sync, `sync` keeps the installed ones and says so; `--update`
takes the new ones.

`remove` does not edit the config: take the plugin out of `plugins` as well, or the next `sync` installs it again.

## `init`, `where`, `version`

```text
mcplogview init [--force]      write an example ./mcplogview.json (it has placeholder sources: edit or `remove` them)
mcplogview where               which config file is in effect, and why
mcplogview version
```

## Environment variables

| Variable | Effect |
|----------|--------|
| `LOG_SOURCES_CONFIG` | config file path (after `--config`, before `./mcplogview.json`) |
| `MCPLOGVIEW_TOKEN` | HTTP auth token; overrides `transport.authToken` |
| `MCPLOGVIEW_BROWSE_DIR` | where the wizard's local file browser starts (default `/var/log`) |
| `MCPLOGVIEW_PLAIN` | any value: use plain numbered prompts in `configure` |
| `XDG_CONFIG_HOME` | base of the user-wide config (`$XDG_CONFIG_HOME/mcplogview/config.json`) |
| `XDG_STATE_HOME` | base of the default self-log (`$XDG_STATE_HOME/mcplogview/`) |

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | success, also when `plugin sync` or `plugin list` printed a warning |
| 1 | the operation failed: a source cannot be read, an id does not exist or is taken, a plugin could not be installed, a test failed, the config is invalid, the port is in use |
| 2 | wrong usage: unknown command, missing or invalid flags, or a network address without a token. Also after `COMMAND -h`, except for `help`, `serve` and `version`, which end with 0 |
| 130 | `configure` was aborted with Ctrl+C |

`plugin list` ends with 0 also when a plugin does not load: read the column `LOAD`.

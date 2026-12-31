# mcplogview

mcplogview lets AI agents such as Claude Code read your logs: **local files, files on other servers over SSH, and Docker
container logs**. It is an [MCP](https://modelcontextprotocol.io) server. Agents can only read, and only the logs that you
list.

![The menu of mcplogview configure, with which you choose the logs](docs/screenshots/03-wizard-menu-empty.svg)

## Two ways to use it

| | `mcplogview`, the local program | `mcplogview-hub`, a server for many |
|---|---|---|
| For whom | you, on your own machine | a team or company with several projects |
| What it is | one binary, set up in the terminal | a container with web pages |
| Who may read | whoever starts it | people with a role in the project, each with a token of their own |
| Sign-in | none; an optional token over HTTP | GitLab, Microsoft Entra ID or another OpenID Connect provider |
| SSH keys | yours | those of the project, kept on the server |
| Start here | [Getting started](docs/getting-started.md) | [Install the hub](docs/hub.md#quick-start), [use the hub](docs/hub-guide.md) |

## The local program

```bash
# Linux and macOS: download the release binary (checksum-verified) into ~/.local/bin
curl -fsSL https://raw.githubusercontent.com/skromesch/mcplogview-go/main/install.sh | sh

brew install --cask skromesch/tap/mcplogview      # or with Homebrew
go install github.com/skromesch/mcplogview-go/cmd/mcplogview@latest
```

Then choose a log and connect your agent, in the folder of your project:

```bash
cd ~/work/myproject
mcplogview configure                       # browse to a log file or pick a Docker container
claude mcp add mcplogview -- mcplogview
```

Ask your agent: *"List my logs and show me the recent errors."* What else it can do is in the [command line
manual](docs/cli.md).

## The hub

You need Docker with Compose v2.24 or later.

```bash
git clone https://github.com/skromesch/mcplogview-go && cd mcplogview-go/deploy/hub
cp .env.example .env && chmod 600 .env
$EDITOR .env                               # HUB_PUBLIC_URL (http://localhost:8080 for a trial) and a password
docker compose up -d --build
```

Open the address and sign in. [The reference](docs/hub.md#quick-start) has the settings, the company sign-in and TLS;
[Using the hub](docs/hub-guide.md) shows the pages step by step.

## Documentation

[docs/](docs/README.md) has the table of contents, by what you want to do. The most used pages:

- [Command line manual](docs/cli.md) and [Configuration reference](docs/configuration.md)
- [Using the hub](docs/hub-guide.md) and [Running the hub](docs/hub.md)
- [Using it with agents](docs/using-with-agents.md): the tools `list_logs`, `get_log_skill`, `read_log_chunk` and `follow_log`
- [Lua plugins](docs/plugins.md): add log sources and tools of your own
- [Troubleshooting](docs/troubleshooting.md)

## Development

```bash
go test -race ./...
go build -o mcplogview ./cmd/mcplogview
```

The documentation screenshots are generated from the real program: see [docs/screenshots](docs/screenshots/).

Releases: push a `v*` tag; GoReleaser builds the archives and updates the Homebrew tap
(needs the `HOMEBREW_TAP_TOKEN` repository secret).

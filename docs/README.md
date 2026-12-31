# mcplogview documentation

mcplogview lets AI agents read your logs over [MCP](https://modelcontextprotocol.io): local files, files on other
servers over SSH, and Docker container logs. There are two programs: `mcplogview` runs on your own machine, and
`mcplogview-hub` serves many projects and people from one server.

## I want my agent to read logs on my machine

| | |
|---|---|
| [Getting started](getting-started.md) | install it and give an agent its first log |
| **[Command line manual](cli.md)** | what to type for what you want, then every command, flag and exit code |
| [Interactive setup](interactive-setup.md) | `mcplogview configure`, screen by screen |
| [Log sources](sources.md) | local files, SSH hosts and Docker containers; switching them on and off |
| [Using it with agents](using-with-agents.md) | the tools that agents get, and how to explain a log to them |
| [Configuration reference](configuration.md) | every key of the config file |
| [Troubleshooting](troubleshooting.md) | common errors and what to do |

## Somebody gave me the address of a hub

| | |
|---|---|
| **[Using the hub](hub-guide.md)** | the web pages step by step, with pictures: [read logs](hub-guide.md#reading-logs-with-an-agent), [look after a project](hub-guide.md#looking-after-a-project), [manage projects, users and plugins](hub-guide.md#running-the-hub) |
| [Using it with agents](using-with-agents.md) | the tools that agents get, and how to write a skill |

## I run a server for others

| | |
|---|---|
| [mcplogview-hub](hub.md) | many projects and people: installation, company sign-in, roles, plugins, backup, security |
| [HTTP mode](http-mode.md) | one shared `mcplogview` with one token, for a few people who may all read the same |
| [Running in Docker](docker.md) | that shared instance with `docker compose` |

## I write plugins or change the program

| | |
|---|---|
| [Lua plugins](plugins.md) | your own log sources, tools and hooks; testing and installing them |
| [Design language](design-language.md) | how the pages of the hub look and speak |
| [Screenshots](screenshots/) | how the pictures here are made |

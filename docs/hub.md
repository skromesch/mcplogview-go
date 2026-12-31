# mcplogview-hub: one server for many projects

`mcplogview-hub` serves the logs of several projects from one place. People sign in with the company's GitLab,
Microsoft Entra ID or another OpenID Connect provider, get a role per project, and connect their AI agents with a
personal token. Projects, ssh keys, log sources and members are managed on web pages, in English or
Hungarian. English is the default; the choice is at the bottom of the menu and on the sign-in page, and the browser
keeps it for a year. This guide uses the English labels. The hub's logs, commands and answers to agents are always in
English.

**This page is the reference for whoever installs and runs the hub.** How to use its web pages, step by step and with
pictures, is in [Using the hub](hub-guide.md): reading logs with an agent, looking after a project, and installing
plugins.

It is a program of its own, shipped as a container image. The local program `mcplogview` works as before; for a
single central instance with one shared token see [Running in Docker](docker.md).

```text
  browser ──sign-in──▶ ┌───────────────────────┐ ──ssh──▶ servers of the projects
  agents ──token────▶  │ reverse proxy (TLS)   │
                       │   └▶ mcplogview-hub   │ ◀── /logs (read-only): log files of this server
                       │        └▶ /data       │ ──▶ docker-proxy ──▶ container logs (optional)
                       └───────────────────────┘
```

- [Quick start](#quick-start)
- [The first system administrator](#the-first-system-administrator)
- [Settings](#settings)
- [Sign-in with GitLab](#sign-in-with-gitlab), [with Microsoft Entra ID](#sign-in-with-microsoft-entra-id),
  [with another provider](#sign-in-with-another-provider)
- [Roles](#roles)
- [Reverse proxy with TLS](#reverse-proxy-with-tls)
- [Projects, keys and sources](#projects-keys-and-sources)
- [Connecting an agent](#connecting-an-agent)
- [Downloading a project for the local program](#downloading-a-project-for-the-local-program)
- [Importing an existing config](#importing-an-existing-config)
- [Plugins](#plugins)
- [Backup, restore and upgrade](#backup-restore-and-upgrade)
- [One hub per company or a shared one](#one-hub-per-company-or-a-shared-one)
- [Security](#security)
- [Troubleshooting](#troubleshooting)

## Quick start

You need Docker with Compose v2.24 or later.

```bash
git clone https://github.com/skromesch/mcplogview-go && cd mcplogview-go/deploy/hub
cp .env.example .env && chmod 600 .env
$EDITOR .env
docker compose up -d --build
docker compose ps            # the service hub should become "healthy"
```

To try it on your own machine, these lines in `.env` are enough:

```bash
HUB_PUBLIC_URL=http://localhost:8080
HUB_ADMIN_USER=admin
# at least 12 characters, e.g. from: openssl rand -base64 24
HUB_ADMIN_PASSWORD=
```

Open `http://localhost:8080` and sign in with that name and password. There is no default password: without one,
`docker compose up` stops and says which line is missing.

All `docker compose` commands in this guide are run in the folder `deploy/hub`.

For real use, set `HUB_PUBLIC_URL` to the address people will open, put a [reverse proxy with
TLS](#reverse-proxy-with-tls) in front, and add a sign-in provider.

## The first system administrator

Nobody who signs in through a provider has any rights at first. The local administrator hands them out:

1. Start the hub with `HUB_ADMIN_USER` and `HUB_ADMIN_PASSWORD` and with your provider.
2. Sign in once through the provider, as yourself. The hub now knows you. Sign out.
3. Sign in as the local administrator, open *Users*, choose yourself in the list, and press
   *Grant rights* under *System administrator rights*.
4. Sign in through the provider again. You can do everything now.

You may then remove both `HUB_ADMIN_…` lines from `.env` and run `docker compose up -d`; without them there is no
sign-in with a password at all. Keep them if you want a way in while the provider is down. When no system
administrator is left who can sign in, the hub writes a `WARNING` to its log at the start; set the two lines again to
get back in.

## Settings

The hub is configured with environment variables, which `compose.yaml` takes from `.env`. After a change run
`docker compose up -d`. Put a value with `$`, `#` or a space in single quotes.

| Variable | Default | Meaning |
|----------|---------|---------|
| `HUB_PUBLIC_URL` | required | the address people open, without a path, e.g. `https://hub.example` |
| `HUB_ALLOW_HTTP` | `false` | allow `http://` addresses other than localhost, for the hub and the providers. Passwords and tokens then travel unencrypted; for tests only |
| `HUB_ADMIN_USER`, `HUB_ADMIN_PASSWORD` | none | the local administrator; set both or neither. The password has at least 12 characters. After 5 wrong ones the sign-in is locked for 15 minutes |
| `HUB_OIDC_<ID>_…` | none | a sign-in provider, see below. You need a provider or the local administrator |
| `HUB_TRUSTED_PROXIES` | none | the addresses of your reverse proxies, each with its length as in `10.0.0.5/32`. **List only the proxies**, see [below](#reverse-proxy-with-tls) |
| `HUB_PLUGIN_GIT_HOSTS` | none | the only hosts that plugins may be [installed from](#install-from-git) with git, e.g. `gitlab.example`, with a port if it is not 443. Empty: every https host |
| `SSL_CERT_FILE` | none | [certificate authorities of your own](#a-certificate-authority-of-your-own) to trust, as a PEM file in the container |
| `HUB_PLUGIN_DIR` | none | a folder with plugins that can be [installed on the web](#plugins), as `<name>.zip` or `<name>/`. An absolute path outside `HUB_DATA`. Fixed to `/plugins` by `compose.yaml`; choose the folder with `HUB_PLUGINS` |
| `HUB_AUDIT_DAYS` | `365` | how long audit rows are kept |
| `TZ` | `UTC` | the time zone of the pages, e.g. `Europe/Budapest` |
| `HUB_DATA` | `/data` | the data folder. Fixed by `compose.yaml` |
| `HUB_LISTEN` | `0.0.0.0:8080` | the address the hub listens on. Fixed by `compose.yaml` |

A provider has these variables. `<ID>` is a name you choose, e.g. `GITLAB` in `HUB_OIDC_GITLAB_ISSUER`; in lower case,
and with `-` for `_`, it is the provider's id (`gitlab`).

| Variable | Meaning |
|----------|---------|
| `HUB_OIDC_<ID>_ISSUER` | required: the issuer address, exactly as the provider states it |
| `HUB_OIDC_<ID>_CLIENT_ID`, `HUB_OIDC_<ID>_CLIENT_SECRET` | required: from the application you register there |
| `HUB_OIDC_<ID>_LABEL` | the text on the sign-in button (default: the id) |
| `HUB_OIDC_<ID>_KIND` | `gitlab`, `entra` or `generic` (default) |
| `HUB_OIDC_<ID>_TRUST_EMAIL` | `true`: member rules may use e-mail addresses that the provider does not mark as verified, see [Entra](#sign-in-with-microsoft-entra-id) |

**Never change the id or the issuer of a provider once people have signed in.** They would all be new users without
their tokens and without the administrator right, the member rules of the old id would match nobody, and a person you
have disabled would come back as a new, enabled user. To shut somebody out for good, disable them *and* remove the
member rules that match them.

These variables are only for `compose.yaml`:

| Variable | Default | Meaning |
|----------|---------|---------|
| `HUB_BIND`, `HUB_PORT` | `127.0.0.1`, `8080` | where the port is published. Leave it on loopback and use a proxy |
| `HUB_LOGS` | `./logs` | the folder of this server that the hub sees as `/logs`, read-only |
| `HUB_PLUGINS` | `./plugins` | the folder of this server that the hub sees as `/plugins`, read-only: plugins to install |
| `HUB_UID` | `10001` | the user id the image is built with; it must be able to read `HUB_LOGS` and `HUB_PLUGINS`. Choose it before the first start: the data belongs to it |
| `HUB_MEMORY` | `1g` | the memory limit of the container |
| `HUB_IMAGE` | `mcplogview-hub:dev` | the name of the image, as built or [released](#backup-restore-and-upgrade) |
| `HUB_VERSION` | `dev` | the version that an image you build says it has, in the log and in `mcplogview-hub version`. It does not choose what is built |
| `HUB_ENV_FILE` | `.env` | the file whose variables the container gets, from the folder of `compose.yaml` or as a full path |

**Another file than `.env`** has to be named twice. `--env-file` tells only Compose, for the port, the image and the
like; the container would still get the providers and the local administrator of `.env`, or not start without one. So
put the name into the file itself, and use the option with every command:

```bash
echo "HUB_ENV_FILE=$PWD/globex.env" >> globex.env
docker compose --env-file globex.env up -d
```

**Memory.** Everything people and plugins do shares one process, so the container has a limit; at the limit Docker
ends and restarts it, and the server around it stays healthy. 1 GB is enough for a few dozen projects. Every plugin
instance and every open ssh connection adds to it, and so does what lies in `/tmp`. Raise `HUB_MEMORY` when
`docker stats` shows that the hub comes near it.

## Sign-in with GitLab

In GitLab add an application, for the whole instance (*Admin area > Applications*), a group or your own user:

- Redirect URI: `https://hub.example/auth/gitlab/callback`. That is `HUB_PUBLIC_URL`, `/auth/`, the provider's id and
  `/callback`.
- Confidential: yes.
- Scopes: `openid`, `profile`, `email`.

```bash
HUB_OIDC_GITLAB_KIND=gitlab
HUB_OIDC_GITLAB_LABEL=GitLab
HUB_OIDC_GITLAB_ISSUER=https://gitlab.example
HUB_OIDC_GITLAB_CLIENT_ID=…
HUB_OIDC_GITLAB_CLIENT_SECRET=…
```

In a member rule, the company group is the full path of the GitLab group, such as `acme/backend`. GitLab says itself
whether an e-mail address is verified, so `TRUST_EMAIL` is refused here.

## Sign-in with Microsoft Entra ID

Register an application in the Azure portal. You need the right to do so in your organisation's directory:

1. Open *Microsoft Entra ID > App registrations > New registration* and enter a name, such as `mcplogview hub`.
2. Under *Supported account types* choose the accounts of your own directory only (*single tenant*).
3. Under *Redirect URI* choose the platform *Web* and enter `https://hub.example/auth/entra/callback`, which is
   `HUB_PUBLIC_URL`, `/auth/`, the provider's id and `/callback`. Then press *Register*.
4. The page *Overview* shows the two ids: *Application (client) ID* is `CLIENT_ID` below, and *Directory (tenant) ID*
   goes into `ISSUER`.
5. Under *Certificates & secrets* make a *New client secret*. The hub needs its *Value*, not its *Secret ID*. Copy it at
   once, because the page does not show it again, and note when it expires.

```bash
HUB_OIDC_ENTRA_KIND=entra
HUB_OIDC_ENTRA_LABEL=Microsoft
HUB_OIDC_ENTRA_ISSUER=https://login.microsoftonline.com/<tenant id>/v2.0
HUB_OIDC_ENTRA_CLIENT_ID=…
HUB_OIDC_ENTRA_CLIENT_SECRET=…
#HUB_OIDC_ENTRA_TRUST_EMAIL=true
```

**On your own machine.** With `http`, Azure accepts only `localhost` in a redirect URI, not `127.0.0.1` or another name.
So `HUB_PUBLIC_URL` must be `http://localhost:8080`, with the port that you open in the browser, and the redirect URI
`http://localhost:8080/auth/entra/callback`. Open the hub at that same address.

This is enough for the first sign-in. A system administrator can then [give the person
rights](#the-first-system-administrator) on the page *Users*. Only member rules need more:

- For rules with company groups, *Token configuration*: add the groups claim to the ID token. Choose
  *Groups assigned to the application* and assign the groups you need. With all groups, the token of a person in more
  than 200 leaves them out, and no group rule matches; the hub writes a `WARNING` to its log then.
- For rules with e-mail addresses, add the optional claim `email` to the ID token, and see `TRUST_EMAIL` below.

In a member rule, the company group is the *Object ID* of the Entra group, not its name.

**When is `TRUST_EMAIL` right?** Entra usually does not say whether an address is verified, so rules with e-mail
addresses do not match by default. Turn it on only if the issuer is your own tenant and only your administrators can
set the addresses in it; think of guest accounts, too. The hub refuses it for issuers that are open to other tenants
(`common`, `organizations`, `consumers`), where anybody could claim any address. Rules with groups work without it and
are the better choice.

## Sign-in with another provider

`KIND=generic` works with providers that support the authorization code flow with PKCE (S256), such as Keycloak. The
hub asks for the scopes `openid profile email` and reads the groups from the claim `groups` of the ID token or of the
userinfo endpoint.

For all providers:

- An e-mail address counts only if it is in the **ID token**; one that only the userinfo endpoint reports is ignored.
- The ID token must also have `email_verified: true`, unless `TRUST_EMAIL` is on. An explicit `email_verified: false`
  always wins, also over `TRUST_EMAIL`.
- Addresses and groups count only within their provider: a rule names both.
- Groups are those of the last sign-in. Somebody who has left a group keeps its rights in the hub until they sign in
  again; after 30 days without a sign-in their tokens stop working. To end it at once, disable the person under
  *Users*.
- The hub starts also while a provider cannot be reached, and tries again at the next sign-in.

## Roles

A project belongs to a project group. A member rule gives a role to an e-mail address or a company group, in one
project or in all projects of a project group. The highest matching role counts; a project cannot take away what its
group gives.

| Role | May |
|------|-----|
| Reader | read the project's logs through an agent, see the list of its sources, manage their own tokens |
| Project administrator | also manage its ssh sources, ssh keys, host keys (of sources and of the servers its plugins reach), skills and members, read its audit log, and [download it](#downloading-a-project-for-the-local-program) without its plugins |
| Project administrator, added to the project group | the same in every project of the group; also make, rename and delete projects in it, and manage its members |
| System administrator | everything: project groups, moving projects, plugins, folders and containers of this server, users, all tokens, the whole audit log |

Without a role a project does not exist for a person: its pages and its MCP address answer 404. Changes count at once,
also for tokens and for requests that are still open (within 30 seconds).

**What a project administrator can reach.** A project administrator chooses the host, port, user and path of ssh
sources freely. They can make the hub connect to **any ssh server that this machine can reach**, and learn whether
something answers there. They can log in only where one of the project's own keys is accepted. If that is too much,
limit the outgoing connections of the machine with a firewall, and give the role only to people you trust that far.
Files and containers of the hub's own server are different: a system administrator has to allow each folder and
container.

## Reverse proxy with TLS

The hub speaks plain HTTP on `127.0.0.1:8080`. Let a proxy on the same machine add TLS. The hub needs a host name of
its own; a path below another site does not work.

```nginx
server {
    listen 443 ssl;
    server_name hub.example;
    ssl_certificate     /etc/ssl/hub.example.crt;
    ssl_certificate_key /etc/ssl/hub.example.key;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;         # answers to agents are streams
        proxy_read_timeout 300s;     # installing a plugin may take 2 minutes
    }
}
```

Two things matter with any proxy:

- **No buffering, and a read timeout above 2 minutes.** Otherwise following a log stalls, and installing a plugin
  ends with a proxy error although the hub goes on with it.
- **`HUB_TRUSTED_PROXIES`.** The hub locks the password sign-in and limits failed attempts by client address. Behind a
  proxy it does not know about, everybody has the address of the proxy: they share one limit, and one person's wrong
  passwords lock out all others. List the address the proxy has *as seen by the hub*. For a proxy on the same machine
  that is the gateway of the compose network:

  ```bash
  docker network inspect mcplogview-hub_default -f '{{(index .IPAM.Config 0).Gateway}}'
  ```

  Put it into `.env` with `/32`, for example `HUB_TRUSTED_PROXIES=172.18.0.1/32`, and run `docker compose up -d`. Check
  it again after `docker compose down`, which removes the network. **List only the proxies, never the network they are
  in**: whoever is on the list can write any client address into `X-Forwarded-For` and so get around the lock.

## Projects, keys and sources

The guide shows how to [create a project](hub-guide.md#create-a-project), [make a
key](hub-guide.md#1-make-an-ssh-key), [add a source](hub-guide.md#2-add-a-source), [approve its
server](hub-guide.md#3-check-it-and-approve-the-server) and [let people in](hub-guide.md#let-people-in). What matters
beyond that:

- The id of a project is part of its MCP address and can never change.
- Uploaded keys must have no passphrase. A private key is never shown again.
- The hub does not connect to a server with an unknown or changed key. Servers that a plugin reaches are approved
  [on another page](#plugins).

The list of sources can be filtered; the filter and the opened source are in the address of the page, so it can be sent
to a colleague with the same rights. The marks in the list show the settings only: the hub does not watch whether a log
can be read, *Check* looks at that moment.

**"The key of the server has changed" right after moving a `known_hosts` file.** The hub asks for the strongest key a
server has, usually ed25519. If the file you brought along knows only the server's RSA key, the page shows the new key
as a *changed* one, although nothing has happened. Compare the fingerprint with
`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the server, and accept it if it is the same.

**Files of this server.** Set `HUB_LOGS` to the folder with the logs; the hub sees it as `/logs`. A system
administrator then opens *System*, allows folders such as `/logs/shop` for a project, and adds sources of the type
*file on the hub's server*. The user of the container (`HUB_UID`) must be able to read the files.

**Containers of this server.** Start with the profile `docker`, which adds a read-only proxy in front of the Docker
socket, and allow the containers by their exact names in the same place:

```bash
docker compose --profile docker up -d --build
```

That proxy lets the hub read the logs and settings of **every** container of this server, also those of other
companies. It does not know the projects: only the list of allowed containers of each project keeps them apart, and the
hub enforces it. Leave the profile out if no project needs it.

The keys of a source are explained in the [configuration reference](configuration.md) and [Log sources](sources.md);
the skills of a project in [Using it with agents](using-with-agents.md).

## Connecting an agent

Everybody makes their own token under *Tokens*. It lives 30, 90, 180 or 365 days, works in all projects of
its owner with the role they have at that moment, and can only read logs. The page shows it once, with the finished
command for each project. The guide has [the steps](hub-guide.md#make-a-token), also for [a whole
team](hub-guide.md#one-setup-for-a-whole-team) and for [removing a project again](hub-guide.md#remove-it-again).

Any MCP client with Streamable HTTP works: the address is `https://hub.example/p/<project>/mcp`, the token goes into
the header `Authorization`. The hub speaks MCP 2026-07-28 and the older versions with a handshake. The tools are those
of [mcplogview](using-with-agents.md), plus those of the project's plugins.

Every call is written to the audit log with the user, the token and the arguments. A token that is lost can be revoked
on the same page: new requests with it are refused at once, and those still open end within 30 seconds.

`follow_log` asks a log server, a remote Docker or a plugin at most once per second here, also when an agent sets a
shorter `pollIntervalMs`.

## Downloading a project for the local program

A project administrator can take its settings along, to read the logs with the local program `mcplogview` or to move the
project to another hub. *Download* on the project's page explains what is in the zip and sends it:

| In the folder `<project>/` | Content | Who gets it |
|------|---------|-----|
| `mcplogview.json` | the sources on other servers, ready for `mcplogview` | project administrator |
| `log-skills/` | the skills of these sources | project administrator |
| `known_hosts` | the approved keys of servers, those that *SSH keys* lists | project administrator |
| `README.md` | what is left to do, with the commands, and what was left out; in Hungarian it is `OLVASSEL.md` | project administrator |
| the plugin blocks in `mcplogview.json`, and `plugins/` | settings and files of the plugins | only a system administrator |

Readers cannot download. A project administrator is told that the plugins were left out. **Plugin settings and files
are in the zip as they are, and may hold passwords**: a system administrator should pass such a zip on only to people
who may know them, or let a project administrator download the project.

What people wrote is in the zip as they wrote it, for a project administrator as well: labels, descriptions, tips and
skills. Whoever can download can read these on the web, too, but a password in them now leaves the hub.

**Keys stay in the hub.** The hub adds none of its private keys, tokens or paths to the zip. Each `identityFile` becomes
`~/.ssh/<key name>`, which `mcplogview` looks up in the home folder of whoever runs it. They put a key of their own
there, or change the line. In the same way `tokenFile` and `caFile` of a plugin become
`~/.config/mcplogview/secrets/<project>/<name>`; the token itself is in no zip, and they need one of their own. So the
download gives nobody access to a server: the server has to accept their key. The hub does not see what they read then,
and its audit log only has the download itself.

Before the download, the page tells how many sources, skills and plugins the zip will have, and of how many. The hub
builds at most four downloads at once, one per user; a download that fails is in the audit log as an error.

What the hub leaves out of the project's sources, plugins and their files, it names in the `README.md` of the zip:

- **Files and containers of the hub's own server.** Nobody else can reach them. For the same reason a plugin that reads
  folders (`fs`) comes without them and switched off.
- **Fields that the hub does not know.** They stay in the config file of the hub, but their values are never in a zip,
  because nobody has decided who may see them. A system administrator finds the names of the fields in `README.md`, a
  project administrator only how many places have some.
- **Entries and files in which the hub finds something of its own**: a private key, known by its first line, a token of
  the hub (`mlv_…`), or the path of its data folder. A short path such as `/data` is common on other servers, so it only
  counts together with what the hub keeps there, for example `/data/hub.db` or `/data/projects/shop`. The `path` of a
  source is on another server and never counts as one of the hub. The hub looks at plugin options as they are after
  decoding. It cannot recognise other secrets.
- **Links**, and files whose name does not work on every system: a device name of Windows such as `aux.lua`, a name with
  accents written as separate marks, or one that differs from another in case only. A `git` address with a user, a
  password or a query is left out, too.
- **Entries that are incomplete**, as one bad entry would keep `mcplogview` from starting, and plugins that do not fit
  into 64 MB and 5000 files with the rest. These limits are those of the import.
- **Lines of `known_hosts`** with hashed names, patterns or markers, unless one of the project's sources uses the
  server. Of servers that belong to no source a project administrator gets the first 200, as on the page, and a system
  administrator the first 2000. Only their number is in `README.md`.

That file does not name what belongs to none of these: skills without a source, plugin files without a plugin block,
`plugins.lock.json`, and what git and macOS keep beside the files (`.git`, `.DS_Store`, `._*`).

To move a project to another hub, unpack the zip and [import](#importing-an-existing-config) the folder there, with the
keys and with `--known-hosts <project>/known_hosts`. Keys of the old hub can only come from its data folder, or from
whoever uploaded them; a new key pair is better.

## Importing an existing config

`import` makes a new project from the folder of an `mcplogview.json`: its sources and plugins, the folders `log-skills`
and `plugins`, the ssh keys you name, and the trusted host keys. It works while the hub runs, which serves the project
a few seconds later. It never changes the folder it reads.

A server administrator runs it in the container. This copies the folder and the keys into the container's `/tmp`, which
is in memory only. The project group (here `acme`) must exist.

```bash
docker compose exec -T hub mkdir -m 700 /tmp/import /tmp/import-keys
tar -C /path/to/config  -cf - .                      | docker compose exec -T hub tar -C /tmp/import -xf -
tar -C ~/.ssh           -cf - deploy_key known_hosts | docker compose exec -T hub tar -C /tmp/import-keys -xf -

docker compose exec hub mcplogview-hub import --group acme --id shop --name "Web shop" \
    --key /tmp/import-keys/deploy_key --known-hosts /tmp/import-keys/known_hosts /tmp/import

docker compose exec -T hub rm -rf /tmp/import /tmp/import-keys
```

Do the last step also when the import has failed: the copies of the keys stay there until the container restarts.

**Links to shared folders.** The import refuses symbolic links, wherever they point. If the config folder has some, for
instance plugin folders that are links to one shared folder, use this line for the first copy. With `-h`, `tar` puts the
files into the copy instead of the links; your own folder stays as it is. It also follows links **inside** the linked
folders, wherever they lead, so look at the list of what would be copied first:

```bash
tar -C /path/to/config -h -cf - . | tar -tvf -       # only lists; copies nothing
tar -C /path/to/config -h -cf - .                    | docker compose exec -T hub tar -C /tmp/import -xf -
```

**Key files with other characters.** The name of a key has 1 to 64 letters without accents, digits, dots, hyphens and
underscores, and starts with a letter or digit. One such as `logs@web` has to be renamed in the copy, and every
`identityFile` that names it changed in the copied config. After the `tar` lines, before the import:

```bash
docker compose exec -T hub mv /tmp/import-keys/logs@web /tmp/import-keys/logs-web
docker compose exec -T hub sed -i 's#/logs@web"#/logs-web"#g' /tmp/import/mcplogview.json
docker compose exec -T hub grep identityFile /tmp/import/mcplogview.json      # check the result
```

Then name the new file: `--key /tmp/import-keys/logs-web`.

- The config must be called `mcplogview.json`; copy a file with another name first.
- `--key` can be repeated. A source or plugin gets the key whose **file name** is that of its `identityFile`, wherever
  that was: `~/.ssh/deploy_key` becomes `ssh/keys/deploy_key`.
- `--secret` is the same for the token or the PEM certificate of a plugin with the `http` capability: the plugin gets
  the one whose file name is that of its `tokenFile` or `caFile`, and it becomes `secrets/<name>`. The import never takes
  such a file unasked. When a token was not given, it warns and imports the plugin; set the token on the web then. A
  plugin whose `caFile` is missing is a problem like one without its key. Two different files with the same name, such as
  `~/acme/token` and `~/globex/token`, stop the import: rename one of them and change it in the config.
- The hub does not read anybody's `~/.ssh/config`. A source whose `host` is an alias from there needs the real `host`,
  `user`, `port` and `identityFile` in the config first. The import warns of names that look like an alias, but **not of
  one with a dot**, such as `web.prod`: it cannot tell it from a host name. Check those yourself; the source would fail
  later, or reach another server that has this name.
- An import that is killed, or cut off by a restart, leaves a hidden folder `projects/.import-…` with copies of the
  keys in the data folder. The hub removes it at its next start, and so does the next import; the folder of an import
  that is still running is kept. A backup made before that has the copies, too.
- Everything is checked before anything is made. If a key is missing or a source is not allowed, the import lists every
  problem with the id of the source, imports nothing and ends with exit code 1.
- Sources that read files or containers of the server itself, and plugins that read its folders, are not allowed in a
  new project. Import without them with `--skip-disallowed`, which lists what it leaves out; then allow the folders and
  containers on the web, and add the sources and plugins there.
- Symbolic links are refused; see above for copying what they point to.
- `transport`, `logging` and `pluginDirs` are not taken over, because the hub does not use them. Other keys it does not
  know stay in the file.
- A plugin whose `git` address the hub does not accept is imported with its files and without the address, with a
  warning. The `path` of a plugin is left out in the same way: the hub does not use it, and takes the files that are in
  the folder `plugins`.
- Access tokens for private git repositories cannot be imported. Enter them afterwards on the pages of the plugins.

## Plugins

Only system administrators add [Lua plugins](plugins.md) to a project. The settings of a plugin are the same JSON block
as in an `mcplogview.json`. Keys are named `ssh/keys/<name>`, and `fs.roots` must be folders that are allowed for the project.

**What a plugin does.** The block can have a `"description"`: one short paragraph of plain text, up to 500 characters. It
is shown on the plugin's page and, shortened, in the list. Without it the hub shows the description of the plugin's
`plugin.json`. The admins of the project see it too, unlike the rest of the
block. Changing it does not restart the plugin.

Below it, *What it does* lists the log sources and tools of the plugin with the texts that its author gave
them. The hub takes them from what the plugin registered when it was loaded, so the list is there only while the plugin
runs, and opening the page runs no code of it. It shows the first 200 of each. Keep secrets out of these texts: every
Reader gets them over MCP.

**Log sources from plugins** are also on the page *Sources*, in the group *From plugins*, for
Readers as well. They cannot be changed there. A plugin lists the logs below such a source when an MCP client asks for
them, so the page does not show those.

Every source id and tool name exists once in a project. The web does not save a source of the project with the id of a
source that a running plugin gives, as that plugin would not load any more. If an id is taken all the same, for example
because a plugin was added later, the plugin that comes later does not load, and its page and the log name the id and
what has it. A source of the project always comes first, also when it is switched off.

**The skills that plugins register** for their sources are on the page *Skills*, also in a group *From plugins*, for those
who may see that page. It is the text that `get_log_skill` gives, and it can only be read there: it comes with the plugin.
A file in `log-skills/` does not replace it. A source without one says so; then agents get general advice. The page of the
plugin links to the texts, and the result of *Try* names the sources that have one. If a skill has characters that do
not show on the page, such as zero-width ones, the page says so.

**A new plugin is switched off** until you switch it on. *New plugin* asks for its name and where its files come from:
a zip file, the server's folder or git; they can also be added later. Its page has the switch beside the name of the
plugin, with its state. While files or a required setting are missing, *Switch on* cannot be pressed, and the page
says why. The [guide](hub-guide.md#install-a-plugin) goes through it with pictures. Below, the page leads through the
steps and shows how far each one is; those that are done are folded:

1. *Files*: what is installed. As long as the plugin is off, new files are checked but not run, because most
   plugins do not load without their settings. `init.lua` must be Lua code without syntax errors.
2. *Settings*: what the plugin asks for, what it may reach, and the token if it reads a web API. A plugin with a
   [`plugin.json`](plugins.md#pluginjson-what-a-plugin-needs) gets a [form](#the-form-for-the-settings) for that. For one
   without it, edit the block: the options (`opts`) and `allow` with its blocks. Each plugin has its own names for its
   options; its description, for example its README, tells them. A block saved without the key `enabled` leaves a plugin
   that is off switched off.
3. *Try*: the hub loads the plugin with its files and settings, shows which sources, skills and tools it would give,
   or the error with file and line, and what it logged, and unloads it. Nobody gets anything from it over MCP, but its
   code really runs. A running plugin can be tried, too, and is not disturbed.

Then press *Switch on* at the top, also without a trial of your own: the hub tries the plugin before that. A plugin that
does not load stays off, and the page says why. The same goes for an edit of the block that switches the plugin on with `"enabled": true`.

If you have the block already, paste it under *Add with a finished JSON block* on the same
page. That plugin is off, too, unless the block says `"enabled": true`. Nothing changes for the plugins of an
[import](#importing-an-existing-config) or of an existing project: those that are on stay on.

### The form for the settings

The hub reads the `plugin.json` of a plugin without running its code and shows system administrators a form: the options
with their descriptions, examples and defaults, and what the plugin wants to reach. A plugin that runs has the
form too, in the part *Settings* of its page.

- **The file allows nothing.** The plugin reaches what you enter and save. Values that it suggests, such as an ssh user,
  are marked as suggestions.
- Saving changes only the values that you changed in the block; the form names the keys that it does not show. A field
  that you empty is taken out of the block. The block as JSON can still be edited.
- A capability is allowed as soon as its part is complete: networks, user and key for ssh, a folder for fs, an address for
  http. Until then the values are kept in the block without effect, so you can save, add an SSH key, and come back.
  Emptying the part takes the permission away again. If a block has all the values but does not allow them, a box in the
  form does.
- When you enter the address of an API that needs a token, the hub adds an unused name as `tokenFile`, and the page then
  has the part *API token*. If the address was there before, a box in the form does it.
- The step says what is missing, for example *2 required settings are missing: Servers (servers), SSH access (SSH key)*.
  While the plugin is off, you can save it unfinished. *Try* then names what is missing and
  runs nothing, and *Switch on* cannot be pressed.
  For a value that does not have the form that the file describes there is only a warning, because the file can be
  wrong: the trial decides. The form itself does not take a new value of this kind; the block as JSON does.
- A plugin that is on is never stopped or refused because of its `plugin.json`. The form does not empty what it needs
  while it is on; switch it off first, or edit the block. When a new version of it does not load, the refusal names the
  required settings that are missing.
- If the file cannot be used, the page says why, and the plugin works as one without it.

Project administrators see the description only. A `"description"` in the block comes before that of the file.

### The files of a plugin

**The files of a plugin** get to the hub in one of three ways. What the plugin may do comes from the block alone,
whichever way its files came.

- **Upload a zip file.** Choose it under *Files of the plugin* and press *Upload and install*.
  `init.lua` is at the top of the zip file or in the only folder there; up to 32 MB. For a plugin
  that is in a folder of a repository, git makes the file:

  ```bash
  git archive --format=zip -o shop.zip HEAD:path/to/plugin
  ```

- **From the server's folder** `HUB_PLUGINS`. Put `<name>.zip` or a folder `<name>/` there, with the name of the plugin,
  but not both. The page then shows the short digest of the installed files and of those in the folder, whether they
  are the same (*up to date*) or differ (*differs*), and the button *Install* or *Update from the server's folder*.
  The list marks the plugins that differ. **The hub never installs anything from
  there by itself**, and it installs what is there when you press the button. This is only for plugins without a `git`
  address. A build can put a new version there; it writes the file under another name first, so that the hub never
  sees half of it:

  ```bash
  git archive --format=zip -o shop.zip HEAD:path/to/plugin
  scp shop.zip deploy@10.0.0.5:/srv/hub-plugins/.shop.zip.new
  ssh deploy@10.0.0.5 mv /srv/hub-plugins/.shop.zip.new /srv/hub-plugins/shop.zip
  ```

- **From git**, see [below](#install-from-git). The next *Sync* also replaces what was uploaded for such a plugin.

### Install from git

Give the address of the repository, and the hub fetches the plugin; the guide has [the steps](hub-guide.md#1-add-it).
*Sync* fetches the latest version later; the hub never does so by itself, but it [shows when there is
one](#is-there-a-newer-version). For a private GitLab repository make an access token for the project (*Settings >
Access tokens*) with the role *Reporter* and the scope `read_repository` only.

In the block these are the keys `git`, `ref` and `subdir`:

```json
{ "name": "logs", "git": "https://gitlab.example/acme/tools.git", "ref": "v1.2.0", "subdir": "tools/logs" }
```

- **The address** starts with `https://` and has no user name or password: without https others on the network could
  change the plugin's code, and what is in the address would show in the block, in downloads and in logs. SSH addresses
  do not work. The address of the repository's page in the browser works, too: if the host
  redirects it, the hub tries the same address with `.git` once. It follows no redirect to another address.
- **Only the folder is installed**, without links and submodules in it. Files in Git LFS are not fetched. A fetch may
  take 2 minutes and 64 MB, which counts the whole repository at that commit; the installed files may be 2000 with
  32 MB.
- **To correct** the address, the branch or the folder, use *Change* beside *Git* on the page of the plugin, then *Sync*.
- **The access token** is entered on *New plugin* or on the page of the plugin, where it can be replaced and deleted. It
  is never shown again, and it is not the API token of the plugin. The hub keeps it for the host and port it was entered
  for: if the address changes to another host, the hub does not send it there, and the page asks for a new one. It is
  deleted with the plugin, and it is not in the block or in a download.
- **The user name** does not matter for most tokens: `oauth2` works for personal, project and group access tokens of
  GitLab and for tokens of GitHub. A GitLab *deploy token* has a user name of its own, for example
  `gitlab+deploy-token-1`: enter that. For GitHub, make a fine-grained token for this repository with the permission
  *Contents: Read-only*.
- **"The sign-in was refused, or there is no such repository"**: hosts give the same answer for both. Check the address,
  the scope and the end date of the token.
- **Which hosts?** System administrators can enter any https address, so they can make the hub's server connect to
  internal addresses, too; list the hosts in `HUB_PLUGIN_GIT_HOSTS` to narrow this down.

#### Is there a newer version?

*Version* on the page of the plugin has the installed commit and what the last look at the repository found:

| It says | Meaning |
|---------|---------|
| up to date | the branch or tag stands for the installed commit |
| a newer version | it stands for another commit; *Sync* fetches it. After a forced push that may also be an older one |
| the repository has a newer commit | the same for a plugin in a folder. The commit may have changed other folders only |
| could not be checked | with the reason, e.g. a branch that is gone, a token that is no longer valid, or a host that does not answer |
| not compared with the repository | somebody changed the files on the server after the sync. *Sync* replaces them |
| cannot be checked now | the hub could not read the plugin's files in time; reload the page a little later |
| fixed to this commit | `ref` is a full commit id, so there is nothing to look for |

- **When it looks**: when a system administrator opens the page of the plugin and the last look, also a failed one, is
  older than 15 minutes. The page does not wait for the host; reload it a little later. *Check now* asks at once and
  waits up to 20 seconds. The list of the plugins asks nobody; it marks the plugins of which a newer version is known.
  There is no timer: without somebody at the page the hub contacts no host.
- **How**: it asks the host only which commit the branch or tag stands for, with the rules and the access token of
  *Sync*. It downloads no files and changes nothing. At most 4 of these run at the same time.
- The results are in memory only: they are gone after a restart, and after a sync, a restore or a change of the address,
  ref, folder or access token. Project administrators do not see them.
- Files from a zip or copied by hand are not compared with the repository.
- To notice changes by hand, the hub keeps a checksum of the files of each sync. Where there is none, *Version* says that
  the hub cannot tell. That is so for plugins that were synced by an earlier version of the hub, until the next *Sync*, and
  for a repository with file names that the hub does not take in a zip file, such as `a\b.txt`; the hub's log then has a line.
- The audit log has every *Check now* (`plugin update check`), but not the looks that a page starts. Its result is
  `stopped` when a change ended the check, and `unknown` when the browser did not wait for it.

#### A certificate authority of your own

If the git host has a certificate from your company's own authority, mount that authority's certificate as a PEM file.
Put it beside `compose.yaml` as `ca.pem`, readable for everybody, and make a `compose.override.yaml` there:

```yaml
services:
  hub:
    volumes:
      - ./ca.pem:/etc/hub-ca.pem:ro
```

Add `SSL_CERT_FILE=/etc/hub-ca.pem` to `.env` and run `docker compose up -d`. The hub then trusts this authority besides
the public ones, for git, for the sign-in providers and for the APIs of plugins without a `caFile`. The check of
certificates cannot be switched off.

### Replacing, trying and running

**Before new files take the place of the old ones** the hub checks them (links, odd names, encrypted entries and too many
or too large files are refused, see [plugins](plugins.md#installing-plugins-from-a-folder-or-a-zip-file)) and, if
the plugin is on, loads it with them and its own block on trial. If it does not load, the old files stay and keep
running, and the page says why. When a new version needs a new setting, switch the plugin off, install the files, add the
setting, try it, and switch it on.

On trial, the top level of the plugin's file and its `setup` really run. A trial ends with the time limit of the plugin,
but a runaway text pattern cannot be interrupted: it keeps one processor busy until it is through, or until the hub is
restarted.

When the old files cannot be kept as the previous version, for example because the disk is full or their folder is
read-only, nothing is replaced; the hub's log has the reason. While older files wait to be put
back after an interrupted replacement, no new ones can be installed: try again, and if it stays so, settle it on the
server with the reason and the name of the folder in the hub's log.

**The previous version** is kept, once per plugin. *Restore previous version* swaps
the two, so pressing it again goes back. Removing a plugin's block leaves its files and the previous version on the
server; deleting the project deletes them. The audit log has every installation (`plugin install`, `plugin sync`) and
restore (`plugin restore`) with the short digest or the commit.

**Files copied by hand** work, too, here for the plugin `orders` of the project `shop`. The hub asks before it replaces
them with others:

```bash
docker compose exec -T hub mkdir -p /data/projects/shop/plugins/orders
tar -C ./orders --exclude .git -cf - . | docker compose exec -T hub tar -C /data/projects/shop/plugins/orders -xf -
```

Then add the plugin's block on the web. The hub does not notice when the files change later: after copying a new
version, switch the plugin off and on again (*Switch off*, *Switch on* beside its name).

**The log of a plugin** is at the bottom of its page, for system administrators only, the newest line first. It has what
the plugin wrote with `mcp.log`, whether it loaded, trials (marked *trial*), and the errors and timeouts of calls with
the name of the tool or source. *Errors only* shows only the errors; *Refresh* reads it again, the page does not do so
by itself.

- The hub keeps the last 500 lines or 256 KB of each plugin in memory, and 16 MB of all projects. **They are gone after a
  restart of the hub.** The container's log keeps whether a plugin loaded and which call failed, but not the texts, as
  they may quote logs.
- Tokens that are set for plugins of the project show as `***`, what the caller gave as `…`. The hub does not know other
  secrets, for example a password in `opts`: a plugin must not log them. An error text that the plugin makes itself can
  quote a log.
- A line is cut at 4 KB. A plugin that writes very much pushes out its own old lines, not those of others.

**Servers that a plugin reaches.** A plugin with an `ssh` block chooses a server during a call, within the
`allowedCIDRs` of its block. The keys of these servers are in the same list as those of the sources:

- With `"strictHostKeyChecking": true` in the block, the plugin connects only to servers whose key was approved. Without
  it, the first key a server shows is accepted and kept. A key that has changed is refused in both cases.
- When a call fails because of the key, the agent is told that a project administrator has to approve the server. They
  open the plugin under *Plugins*, enter the server's IPv4 address under *Approve a new server*,
  press *Fetch key*, compare the fingerprint with what the server's operator says, and press
  *I trust it*. For a changed key the page shows the old and the new one and asks once more.
- Only addresses that the plugin itself could reach are accepted, at the port of its block. A project administrator
  does not see the block; for an address outside the range they have to ask a system administrator.
- The hub only gets the key and does not log in. Whether the login works shows at the next call of the plugin.
- *SSH keys* lists the approved servers, also those of plugins. Names that are hashed in `known_hosts` and lines with
  patterns cannot be shown there; the page says how many there are.

**Plugins that read a web API.** A block can allow a plugin to read one API, see [`mcp.http`](plugins.md#mcphttp):

```json
{ "name": "orders", "allow": ["http"],
  "http": { "baseURL": "https://api.example/v1", "tokenFile": "secrets/orders-token" } }
```

- `tokenFile` is always `secrets/<name>`, with the rules for the names of keys. **Do not write the token into the
  block.** Save the block first; then the page of the plugin has the part *API token*, where a
  system administrator sets, replaces and deletes it. It is never shown again, only since when it is there. A new
  token counts from the plugin's next request.
- With an `http://` address the token travels unencrypted, and the page says so. Use `https://`.
- `caFile` is for an API whose certificate the system does not trust: also `secrets/<name>`, a PEM file. It cannot be
  uploaded on the web. Copy it into the project's folder, here for the project `shop`, before you save the block:

  ```bash
  docker compose exec -T hub sh -c 'umask 077; mkdir -p /data/projects/shop/secrets; cat > /data/projects/shop/secrets/ca.pem' < ca.pem
  ```

- Only system administrators see the address. The errors that Readers get name neither it nor the token.
- The hub asks the API from its own network. Name only one that every Reader of the project may read through the plugin,
  and make a token that can only read.
- A `tokenFile` cannot be the `caFile` of any plugin of the project, also if only upper and lower case differ.
- Two plugins with the same `tokenFile` send the same token. Removing a plugin leaves its token in the hub; delete it on
  the plugin's page before. Deleting the project removes all its tokens.

**Instances.** A plugin runs in several Lua instances, so that one slow call does not hold up everybody else: 4 in the
hub, or what `"instances"` in its block says (1 to 16). A call waits up to 30 seconds for a free one and then tells the
agent that the plugin is busy. More instances need more memory. They share nothing: a plugin that keeps state in global
variables must not rely on it across calls, or needs `"instances": 1`.

**What a plugin returns.** Everything a plugin returns, error texts included, reaches every Reader of the project, so it
must not return its options (`cfg`) or its range (`allowedCIDRs`).

## Backup, restore and upgrade

All data is in the volume `mcplogview-hub_hub-data`, mounted as `/data`:

| Path | Content |
|------|---------|
| `hub.db` | users, member rules, hashes of the tokens, audit log |
| `projects/<id>/` | `mcplogview.json`, `ssh/keys/`, `ssh/known_hosts`, `secrets/` (tokens of plugins), `plugins/`, `plugin-previous/` (the versions before the last installation), `log-skills/` |
| `hub.log`, `hub.log.*` | the hub's own log |

**Everything in it is unencrypted, also the private ssh keys and the tokens of plugins.** Whoever can read the volume or
a backup can log in to your log servers and read those APIs and private repositories. Only administrators of the server may have access to it, and
backups belong into encrypted storage.

Stop the hub for a backup, because the database and the folders must fit together:

```bash
docker compose stop hub
(umask 077; docker run --rm -v mcplogview-hub_hub-data:/data:ro alpine:3.22 tar -C /data -czf - . > hub-backup.tgz)
docker compose start hub
```

> **Read this before you restore. A backup brings back everything that was taken away after it was made:** tokens
> that were revoked work again, disabled users are enabled, people who left have their roles again, former system
> administrators have their right, and deleted ssh keys and allowed folders are back. The audit log of the time since
> then is gone, too.

To restore a backup, on this or another server, a system administrator follows these steps in order:

1. **Before the restore**, if the present hub still runs, open *Audit log* and note what was taken away since
   the backup: `token revoke`, `user disable`, `sysadmin revoke`, `member delete`, `key delete`, `grants change`,
   `source delete`, `plugin delete`, `plugin install`, `plugin sync`, `plugin restore`, `plugin token set`, `plugin token delete`, `plugin git token set`, `plugin git token delete`, `project delete`. Keep a backup of the
   present data as well. Without the log, ask the people who administer the projects.
2. Keep everybody else out. In the reverse proxy, allow only your own address, for nginx with
   `allow 10.0.0.9; deny all;` in `location /`, and reload it.
3. Restore into an empty volume:

   ```bash
   docker compose down
   docker volume rm mcplogview-hub_hub-data       # deletes the present data
   docker compose create hub
   docker run --rm -i -v mcplogview-hub_hub-data:/data alpine:3.22 tar -C /data -xzf - < hub-backup.tgz
   ```

4. While the hub is still stopped, make all tokens invalid and end all sessions. Everybody makes a new token
   afterwards. This is the safe way; with a complete list from step 1 you can instead revoke single tokens on the page
   *Tokens* in step 6.

   ```bash
   docker run --rm -v mcplogview-hub_hub-data:/data alpine:3.22 sh -c \
       "apk add -q sqlite && sqlite3 /data/hub.db 'UPDATE tokens SET revoked = 1; DELETE FROM sessions;'"
   ```

5. Start the hub: `docker compose up -d`.
6. Sign in and repeat what you noted: block users and take rights back (*Users*), remove member rules
   (*Members*, of projects and of groups), allowed folders and containers, sources, plugins and projects.
7. Delete the ssh keys that had been deleted (*SSH keys*), and remove their public halves from `authorized_keys` on
   the log servers. Only that makes a key useless that is also in the backup.
8. Set the tokens of plugins again that had been replaced or deleted (*Plugins*), and revoke the old ones where they
   were made.
9. Open the proxy again.

**Upgrade.** Make a backup first: a newer version may change the database, and an older one cannot read it then. After
`git pull`, run `docker compose up -d --build`. To use the released image instead of building one, set
`HUB_IMAGE=ghcr.io/skromesch/mcplogview-hub:1.2.3` in `.env`, with the version you want and without a `v` before it, and
run `docker compose pull hub && docker compose up -d --no-build`.

**From your own build to the released image.** That one has the user id 10001; `HUB_UID` has no effect on it. If you
have built yours with another `HUB_UID`, the data belongs to that user, and the released hub cannot open it. Change the
owner in between, and let the user 10001 read the folder `HUB_LOGS`:

```bash
docker compose stop hub
docker run --rm -v mcplogview-hub_hub-data:/data alpine:3.22 chown -R 10001:10001 /data
docker compose pull hub && docker compose up -d --no-build
```

The same goes for a backup that is restored for an image with another user id.

## One hub per company or a shared one

One hub can serve several companies: each has its own provider, projects are invisible without a role, and rules count
only within their provider. But they share one process, one data folder and one network. Whoever administers the server
or is a system administrator has access to all of it, a flaw in the hub concerns all of them, and the projects of one
company can use up the memory for everybody.

- **One hub per company** if the companies must not depend on each other, if their contracts ask for it, or if their
  servers are reached through different networks or VPNs. See [below](#several-hubs-on-one-server) for running them on
  one server.
- **A shared hub** if one team administers everything anyway. Make a project group per company, and be careful with
  the role *project administrator*: see [what a project administrator can reach](#roles), which includes the servers
  of the other companies.

### Several hubs on one server

Give each hub a copy of the folder `mcplogview-go` of its own, with its own `deploy/hub/.env`. These lines must differ:

```bash
COMPOSE_PROJECT_NAME=hub-globex          # else all hubs are the same one to Compose, with the same data
HUB_IMAGE=mcplogview-hub:globex          # else a build for one hub replaces the image of the others
HUB_PORT=8081
HUB_PUBLIC_URL=https://hub.globex.example
```

Set the name before the first start and never change it: it is part of the names of the volume, the network and the
containers, and another name means an empty hub. Hubs that all use the same released image may share `HUB_IMAGE`.

**The commands in this guide are written for the name `mcplogview-hub`.** Put yours in its place, above all in the
commands for the backup, the restore and the change of the owner, which would otherwise read or delete the data of
another hub: the volume is `hub-globex_hub-data`, and the network for `HUB_TRUSTED_PROXIES` is `hub-globex_default`.
`docker compose config --volumes` shows only the short name; `docker volume ls` lists the full ones.

Each hub with the profile `docker` has its own proxy, but every one of them sees all containers of the server.

## Security

- The container runs as a non-root user with a read-only file system and without capabilities. Only `/data` and `/tmp`
  can be written.
- The port is published on loopback only.
- Secrets in `.env` are also visible in `docker inspect`; whoever may use Docker on the server can read everything.
- Tokens and sessions are stored as hashes. Private keys, tokens, passwords and client secrets are never written to
  the log.
- `/healthz` needs no sign-in and says only whether the hub is up.
- A person who can write to an allowed log folder of the server, and may use a plugin that takes paths, can find out
  whether a file outside that folder exists. They cannot read it.
- Agents get what is in the logs. Do not add logs with secrets or personal data that their readers may not see.

## Troubleshooting

| Problem | Look at |
|---------|---------|
| The container restarts again and again | `docker compose logs hub`: a wrong setting is named there, never with its value |
| Something fails for one project | `docker compose exec hub tail -n 50 /data/hub.log`. The container's log has only errors, warnings, start and stop |
| Nobody can administer the hub | set `HUB_ADMIN_USER` and `HUB_ADMIN_PASSWORD` and run `docker compose up -d` |
| Sign-in fails with an error of the provider | the redirect URI must be `HUB_PUBLIC_URL` + `/auth/<id>/callback`, letter by letter |
| A rule with an e-mail address does not match | *Users* shows `not verified` at an address that is not verified |
| A rule with a group does not match | the person has to sign in again; GitLab needs the full path, Entra the Object ID |
| An agent gets 401 | the token has expired or was revoked, its owner is disabled, or has not signed in for 30 days |
| An agent gets 404 | the project's id is wrong, or the owner of the token has no role in it |
| "the database cannot be opened" after a change of the image | the data belongs to another user id, see [Upgrade](#backup-restore-and-upgrade) |
| The data folder is refused at the start | with a folder instead of the volume, it must belong to `HUB_UID`: `chown -R 10001 <folder>` |
| A log server answers this machine, but the hub reports `Operation timed out` | a Docker network whose range covers the server's address, see below |

**A Docker network in the way.** Docker gives each compose project a network of its own, with a range such as
`172.18.0.0/16` or `192.168.16.0/20`. If the address of a log server is in such a range, connections from containers go
into that network and never reach the server. The network of a **stopped** project counts, too; only
`docker compose down` removes it. List all of them with their ranges:

```bash
docker network ls
docker network inspect -f '{{.Name}}: {{range .IPAM.Config}}{{.Subnet}} {{end}}' $(docker network ls -q)
```

If one covers the server's address, give that compose project a range that nobody uses, in its `compose.yaml`:

```yaml
networks:
  default:
    ipam:
      config:
        - subnet: 10.99.0.0/24
```

Then run `docker compose down` and `docker compose up -d` in that project; `up` alone does not change an existing
network. `down` keeps the volumes, unless you add `-v`. If it is the hub's own network that covers the address, do the
same in `deploy/hub`, and check [`HUB_TRUSTED_PROXIES`](#reverse-proxy-with-tls) afterwards.

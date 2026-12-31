# Using the hub: the web pages step by step

This guide is for people who use a running [mcplogview-hub](hub.md) in the browser. How to install it, connect it to the
company's sign-in, back it up and keep it safe is in the [reference for operators](hub.md).

The hub reads the logs of several projects and gives them to AI agents such as Claude Code. You choose what an agent may
read; the logs themselves are not shown on the web pages.

**Find your part:**

| You want to... | Your role | Read |
|----------------|-----------|------|
| let your agent read the logs of a project | reader | [Reading logs with an agent](#reading-logs-with-an-agent) |
| add logs to a project and let people in | project administrator | [Looking after a project](#looking-after-a-project) |
| make projects, manage users, install plugins | system administrator | [Running the hub](#running-the-hub) |

**Quick answers:**

- [Where is the administrator's password?](#where-is-the-administrators-password)
- [How do I create a project?](#create-a-project)
- [I ran `claude mcp add` in some folder. Is that right?](#did-i-run-the-command-in-the-right-folder)
- [How do I remove the project from Claude Code?](#remove-it-again)
- [I did not copy the token. Can I see it again?](#make-a-token)
- [What does *Add the files later* mean?](#1-add-it)
- [Do I need to enter a branch?](#1-add-it)
- [The plugin asks for a subnet or servers. What goes into *Allowed networks*?](#2-fill-in-the-settings)
- [The trial succeeded. What now?](#4-switch-it-on)
- [Where do I switch a plugin on?](#4-switch-it-on)
- [Is there a newer version in git?](#a-newer-version)
- [Why does a project with a plugin have no sources or skills of its own?](#a-project-that-only-has-a-plugin)

The pages are in English or Hungarian. You choose the language at the bottom of the menu or on the sign-in page. This
guide uses the English names.

## Reading logs with an agent

### Sign in

Open the address of your hub. Press the button of your company's sign-in, here *GitLab*. *Local administrator* below
it is only for whoever runs the hub.

![The sign-in page: a button for the company's sign-in, and below it the form of the local administrator](screenshots/hub/01-sign-in.png)

If you then read *You do not have access to any project yet*, you have signed in, but nobody has given you a role. Ask
the administrator of the project for one, and tell them which sign-in you used and the e-mail address that the page
shows.

### Find the project

*Projects* lists the projects that you may see. Choose one. Its page shows whether the hub serves it (*Serving*), what
is in it, and under *Connect* how to connect an agent. *Sources* in the menu lists its logs with their descriptions.

![The page of a project for a reader, with the command for Claude Code, the MCP address and the shared setup of a repository](screenshots/hub/02-project.png)

### Make a token

The agent signs in with a token of yours.

1. Open *Tokens*.
2. Under *New token* enter a name that you will recognise later, such as `laptop`, and choose an *Expiry*.
3. Press *Create token*.
4. Copy the command under *Connect* for your project. The token is already in it. If you have several projects, open
   the line of the one you want.

![The new token, shown once, with the finished command for Claude Code below it](screenshots/hub/03-token.png)

> [!IMPORTANT]
> The hub shows the token only this once. If you did not copy it, press *Revoke* beside it and make a new one.

One token works for all your projects, with the role that you have at the time. It can only read logs. Treat it like a
password.

### Connect Claude Code

Go to the folder in which you work on the project, and run the command that you copied:

```bash
cd ~/work/shop
claude mcp add --transport http shop https://hub.example/p/shop/mcp \
    --header "Authorization: Bearer mlv_…"
```

Any other MCP client that speaks Streamable HTTP works too. Give it the *MCP address for other clients* from the page of
the project, and the header `Authorization: Bearer mlv_…`.

#### Did I run the command in the right folder?

Without more options, Claude Code keeps the entry for **the folder in which you ran the command**, and in a git
repository for the whole repository. Elsewhere the agent does not know the project. You have three choices:

| Where it should work | How |
|----------------------|-----|
| in this folder only | run the command there, as it is |
| in all your folders | add `--scope user`: `claude mcp add --scope user --transport http shop …` |
| for everybody who works in a repository | a file `.mcp.json` in the repository, [see below](#one-setup-for-a-whole-team) |

If you ran it in the wrong folder, go back to that folder, [remove the entry](#remove-it-again), and run the command
again in the right one. You can use the same token.

#### One setup for a whole team

1. On the page of the project, copy *Shared setup of a repository*.
2. Save it as `.mcp.json` in the root of the repository, and commit it. There is no token in it:

   ```json
   {
     "mcpServers": {
       "shop": {
         "type": "http",
         "url": "https://hub.example/p/shop/mcp",
         "headers": {
           "Authorization": "Bearer ${MCPLOGVIEW_TOKEN}"
         }
       }
     }
   }
   ```

3. Everybody makes a token of their own and sets it on their machine, for example in `~/.zshrc`:

   ```bash
   export MCPLOGVIEW_TOKEN=mlv_…
   ```

   The local program `mcplogview` uses a variable of the same name for its own token in [HTTP mode](http-mode.md). If
   you run that, too, set the variable only where you start Claude Code.

4. Open a new terminal and start Claude Code from there. It asks once whether you trust the servers of the repository.

**Never commit the token itself.** Whoever can read the repository could then read your logs.

### Check that it works

```bash
claude mcp get shop
```

Run it in the same folder. It should say that the server is connected. Then start Claude Code and ask, for example:

> List the logs of the shop project, then show me the latest errors of the web server.

The agent calls `list_logs`, reads the advice for the log with `get_log_skill`, and then the log.
[Using it with agents](using-with-agents.md) explains these tools.

If it does not connect:

| What you see | What to do |
|--------------|------------|
| `No MCP server named "shop"` | you are in [another folder](#did-i-run-the-command-in-the-right-folder) than the one with the entry |
| 401 | the token is wrong, has expired or was revoked, or you have not signed in to the hub for 30 days. Sign in, look at *Tokens*, and make a new one if necessary |
| 404 | the address has a wrong project ID, or you have no role in the project any more |

### Remove it again

In the folder in which you added it:

```bash
claude mcp remove shop
```

If the project is there twice, for the folder and for all your folders, the command says so. Then add `--scope local` or
`--scope user`.

**This does not end the token.** It stays valid until it expires or you revoke it. If you no longer need it, open
*Tokens* on the hub and press *Revoke*. Everything that uses this token stops working then.

## Looking after a project

A project administrator sees more pages in the menu of the project: *Sources*, *SSH keys*, *Plugins*, *Skills*,
*Members* and *Project audit log*. Whoever administers the whole group also has *Settings*, to rename or delete the
project.

A log on another server needs four steps: [a key](#1-make-an-ssh-key), [a source](#2-add-a-source),
[the server's own key](#3-check-it-and-approve-the-server), and [people who may read it](#let-people-in).

### 1. Make an SSH key

The hub logs in to your servers with a key of the project.

1. Open *SSH keys*.
2. Under *New key pair* enter a name, such as `shop-logs`, and press *Generate key pair*.
3. Copy the *Public key*.
4. On the log server, add it as one line to the file `~/.ssh/authorized_keys` of the user who may read the logs. Use a
   user who can do nothing else.

The private key stays in the hub, and nobody can view it. You can also bring a key along under *Upload an existing key*,
if it has no passphrase. A key that a source or plugin uses cannot be deleted.

### 2. Add a source

A source is one log. Open *Sources* and press *New source*.

![The form for a new source: a file on the server 10.0.0.5, read over SSH as the user logs](screenshots/hub/04-new-source.png)

Choose the *Type* first:

| Type | What it reads | What to fill in |
|------|---------------|-----------------|
| *file on a server, over SSH* | a log file on another server | *Host*, *User*, *SSH key* and *File*, the full path. *Port* if it is not 22 |
| *Docker container* | the log of a container | *Container name*. For a container on another server also *Host*, *User* and *SSH key*. For one on the hub's own server leave these empty |
| *file on the hub's server* | a log file on the machine of the hub | *File*, the full path as the hub sees it |

For the hub's own server, a system administrator first has to
[allow the folder or container](#allow-folders-and-containers-of-the-hubs-server).

These fields are the same for all types:

- *ID*: the name by which the agent asks for the log, such as `shop-web`.
- *Label*: the name for people.
- *Description*: what is in the log. Readers and agents see it.
- *Hint for the analysis*: where an agent should start, for example which word to look for.

*Browse* shows the folders and files, so that you need not type the path. On a new server, save the source and approve
the server first.

Do not write passwords into the description or the hint. Press *Save*.

### 3. Check it and approve the server

Choose the source in the list and press *Check*. At the first contact with a server the page says *Unknown server*:

![The page of an unknown server with its fingerprint, the command that prints it on the server, and the button I trust it](screenshots/hub/05-approve-server.png)

1. Compare the *Fingerprint* with the one that the server really has. Whoever runs the server can print it there with
   the command on the page.
2. Press *I trust it* only if the two are the same.

The hub then tries to read the log. *The log can be read* means that everything is in order.

If the page says *The server's key has changed*, find out why before you continue. After a new installation of the
server that is normal; otherwise another machine may be answering in its name. *Continue to accepting the new key*
leads to the page with the new fingerprint, which you compare as above.

The hub does not watch your logs. The marks in the list only show whether a source is switched on and its settings are
valid. *Check* looks at the log at that moment.

A source can be switched off without losing its settings, and *Duplicate* makes a second one like it. Deleting a source
does not touch the log file.

### Tell agents how to read a log

A skill is a text in which you explain a log to agents: what its lines look like, which errors matter, and which are
harmless.

1. Open *Skills* and choose the source.
2. Press *Write skill*, enter the text, and press *Save*.

Without a skill, agents get general advice. There is an example in
[Using it with agents](using-with-agents.md#skills-per-source-guidance).

### Let people in

Open *Members*. The list shows who has a role, also those who have it through the group.

![The members of a project: a person with the role reader, a company group with the role project administrator, and the form for a new one](screenshots/hub/06-members.png)

1. Under *Who you are adding* choose *a person, by e-mail address* or *a company group*.
2. Choose the *Provider*, which is the sign-in that they use.
3. Enter the address, or the group as the provider names it: for GitLab its path, such as `acme/backend`, for Microsoft
   Entra its Object ID.
4. Choose the *Role* and press *Add member*.

| Role | May |
|------|-----|
| *reader* | see the list of sources and read the logs with an agent |
| *project administrator* | also change what this part of the guide describes |

You can add people before they have signed in for the first time. Somebody whose company groups have changed has to sign
in again before the hub knows. With Microsoft Entra, groups are the better choice, because rules with e-mail addresses
[do not work there without a setting](hub.md#sign-in-with-microsoft-entra-id).

*inherited from the group* marks roles that come from the project group. They can only be removed there. The full list
of rights is under [Roles](hub.md#roles).

### See who did what

*Project audit log* has the calls of agents and the changes to the project, with the time and the person. Rows with a
token are calls of an agent. *Details* shows what it asked for.

### Take a project along

*Download* on the page of the project gives you a zip file. With it you can read the same logs on your own machine with
the [local program](getting-started.md). The page tells what is in it. Keys and tokens are not: you need an SSH key of
your own that the servers accept. More in [the reference](hub.md#downloading-a-project-for-the-local-program).

### Plugins in your project

A plugin is a small program that adds logs or tools to a project. Only a system administrator can add, change and switch
one. You see what it does under *Plugins*.

If an agent reports that a server has to be approved, choose the plugin, enter the IPv4 address of the server under
*Approve a new server*, press *Fetch key*, and compare the fingerprint as [above](#3-check-it-and-approve-the-server).

#### A project that only has a plugin

A plugin brings its own sources and skills. They come with its files, so there is nothing for you to add. You find them
on the pages *Sources* and *Skills*, in the group *From plugins*. You can read them there, but not change them. The logs
below such a source are not listed, because the plugin finds them when an agent asks.

If you see none, the plugin is probably switched off, or not working. Its page tells. A skill may also be missing
because the author of the plugin wrote none; then the page of the plugin says *no skill*. You can still add sources of
your own.

## Running the hub

System administrators have three more pages in the menu: *Users*, *Audit log* and *System*.

### Where is the administrator's password?

There is no default password. The name and password of the local administrator are in the file `.env` in the folder
`deploy/hub` on the server, in the lines `HUB_ADMIN_USER` and `HUB_ADMIN_PASSWORD`. Whoever installed the hub chose
them. To change them, edit the file and run `docker compose up -d` in that folder. If the lines are missing, the hub
has no local administrator; adding them makes one. See [Quick start](hub.md#quick-start).

Five wrong passwords lock this sign-in for 15 minutes.

### Give somebody full rights

1. The person signs in to the hub once. Before that they are not in the list. (For a role in a project they need not
   have: [add them under *Members*](#let-people-in).)
2. Open *Users* and choose them.
3. Under *System administrator rights* press *Grant rights*.

Do this for yourself first, and then use your own account instead of the local administrator. The steps are under
[The first system administrator](hub.md#the-first-system-administrator).

*Block* on the same page shuts somebody out at once and stops their tokens. You cannot block yourself.

### Create a project

A project always belongs to a project group, for example one per company or team. So the form for a new project is on
the page of its group.

1. **Only the first time: make a group.** Open *System*. Under *New group* enter an *ID* and a *Name*, and press
   *Create group*.

   ![The page System: the groups, the form for a new group, and the list of all projects](screenshots/hub/07-system.png)

2. Open *Projects* and press *New project* beside the name of the group. With only one group, it is a button at the
   top of the list.

   ![The list of projects, with the links New project and Manage beside the name of each group](screenshots/hub/08-projects.png)

3. The page of the group opens at *New project*. Enter an *ID* and a *Display name*, and press *Create project*.

   ![The page of the group Acme, with the form for a new project](screenshots/hub/09-new-project.png)

The ID becomes part of the address that agents use. You cannot change it later, but you can change the display name.

A member of the *group*, added at the bottom of this page, has their role in every project of the group. An
administrator of the group can make projects in it, too.

Next, [add logs](#looking-after-a-project) or [a plugin](#install-a-plugin) to the project.

### Other things on the page System

- *Move* puts a project into another group. The members of the old group lose their access, those of the new one get it.
- *Folders without a project* lists folders that are left on the server, for example from a project that could not be
  deleted completely. *Adopt as a project…* makes a project of one. They may hold keys, so do it only if you know whose
  folder it was.

#### Allow folders and containers of the hub's server

By default a project can read nothing from the hub's own server. To allow something, press *Permissions* in the row of
the project, enter one folder or container name per line, and press *Save*. Enter folders as the hub sees them,
usually below `/logs`. [The reference](hub.md#projects-keys-and-sources) tells how a folder of the server gets there,
and what containers need.

### Install a plugin

> [!WARNING]
> A plugin is a program that runs on the hub's server. Install only one whose contents you have reviewed.

A new plugin is switched off. You add it, fill in its settings, try it, and switch it on.

If the plugin logs in to servers over SSH, [make a key](#1-make-an-ssh-key) in the project first. You need it in step 2.

#### 1. Add it

Open *Plugins* in the project and press *New plugin*.

![The form for a new plugin, with its files from a git repository](screenshots/hub/10-new-plugin.png)

Enter a *Name of the plugin*, which cannot be changed later, and choose *Where its files come from*:

| Choice | When | What to enter |
|--------|------|---------------|
| *An uploaded zip* | you have the plugin as a zip file | the file. `init.lua` is at its top or in the only folder in it |
| *The server's folder* | somebody put it into the hub's plugin folder on the server. Only shown when there is one that the project does not have yet | nothing. The name must be that of the zip file or folder |
| *A git repository* | the plugin is in git, and you want to fetch new versions later | see below |
| *Add the files later* | you do not have the files yet | nothing. The hub only keeps the name; you upload the files on the page of the plugin |

For a git repository:

- *Address of the repository* starts with `https://`. SSH addresses do not work.
- *Branch, tag or commit* **can stay empty**. The hub then uses the default branch, usually `main`.
- *Folder in the repository* is the one with the file `init.lua`. Leave it empty if that file is at the top.
- *Access token, for a private repository* stays empty for a public one. In GitLab, make one with the scope
  `read_repository`. It is not the token of your agent, which starts with `mlv_`.
- *User name of the access token* can stay as it is, except for a GitLab deploy token.

Press *Add plugin*. The page of the plugin opens and leads through the rest under *Steps to switching it on*.

If fetching fails, the hub keeps the plugin without files and tells the reason. Correct the address with *Change* beside
*Git*, or the token under *Access token for the repository*, and press *Sync*.

#### 2. Fill in the settings

![The step Settings: the option Servers of the plugin, and its SSH access with the allowed networks, the user and the key](screenshots/hub/11-plugin-settings.png)

The upper frame has the options of this plugin. Their names and descriptions come from its author. Below it is what the
plugin wants to reach. The step names what is still missing.

**Two fields can ask for nearly the same thing.** In this example:

- *Servers* is an option of the plugin. It tells the plugin where to look, in the form that its author chose, here a
  list of addresses: `10.0.1.5, 10.0.1.6`. Another plugin may ask for a subnet, or for the beginning of the addresses.
- *Allowed networks* is the limit that the hub sets. The plugin cannot reach anything outside it. Enter the network **of
  the servers with the logs**, not that of the hub or of your own computer.

The two must fit together: here the network `10.0.1.0/24` contains both servers.

| You write | It allows |
|-----------|-----------|
| `10.0.1.0/24` | all addresses that begin with `10.0.1.` |
| `10.0.1.5` | this one server |

Write one per line, and no more than the plugin needs. If you do not know the network, ask whoever runs the servers. The
values on the page are only examples.

Then choose the *SSH key*, and add its public key on the servers as [described above](#1-make-an-ssh-key). Press *Save
settings*.

Not every plugin logs in to servers:

- For one that reads folders on the hub's server, enter them under *Folders that the plugin may read*. They must be
  [allowed for the project](#allow-folders-and-containers-of-the-hubs-server) first.
- For one that reads a web API, enter its address. If the API needs a token, tick *The API needs a token: add a place
  for it* where the page offers that. After saving, enter the token in the part *API token*.

A plugin without a form has no file that describes its settings. Its own documentation, usually a README file, names
them. Press *Edit the block* and enter them there. [The reference](hub.md#plugins) explains the block.

#### 3. Try it

Press *Try*. The hub loads the plugin with your settings, shows which sources, skills and tools it would give, and stops
it again. Agents do not notice.

![A successful trial: the button Switch on at the top of the page, and below the result with what comes next](screenshots/hub/12-plugin-tried.png)

> [!NOTE]
> The trial only shows that the plugin starts. It usually connects to no server. So a wrong network, a missing public
> key or a server that is not approved yet shows only when an agent reads a log.

If the trial fails, the page shows the error and what the plugin logged. Usually a setting is missing or wrong.

#### 4. Switch it on

After a successful trial the plugin is still off. **Press *Switch on* at the top of the page, beside the name of the
plugin.** The hub tries it once more and then starts it. The state beside the button changes to *running*.

If the button cannot be pressed, the line below the name says what is missing.

Then:

1. Under *Approve a new server* enter the IPv4 address of one of the servers, press *Fetch key*, compare the
   fingerprint, and press *I trust it*. Do this for each server if the plugin accepts only approved ones.
2. Ask an agent to read one of the plugin's logs. Only that shows that it reaches its servers.

### Look after a plugin

#### A newer version

*Version* on the page of the plugin shows the installed commit and whether the repository has another one:

![A running plugin whose repository has a newer commit, with the buttons Sync and Check now](screenshots/hub/13-plugin-newer.png)

- *up to date*: you have the latest one.
- *a newer version* or *the repository has a newer commit*: press *Sync* to fetch it. The second text appears for a
  plugin in a folder, because the new commit may have changed something else in the repository.

The hub never installs a version by itself. It looks when a system administrator opens the page, at most every 15
minutes; *Check now* looks at once. All the results are explained [in the reference](hub.md#is-there-a-newer-version).

A plugin from a zip file is updated with a new zip file, under *Files of the plugin* with *Upload and install*. For one
from the server's folder there is a button *Update from the server's folder* when the files differ.

If a running plugin does not start with its new files, the hub keeps the old ones and says why.

#### Go back

*Restore previous version*, under *Files of the plugin*, brings back the version before the last installation.
Pressing it again returns to the newer one. For a plugin from git the next *Sync* fetches the latest version again. To
stay with a certain version, enter its tag or commit with *Change*, then press *Sync*.

#### When something goes wrong

*Log* at the bottom of the page has what the plugin wrote and which calls failed, the newest line first. *Errors only*
hides the rest. The page does not update by itself; press *Refresh*. The log is empty after a restart of the hub.

#### Switch it off or remove it

*Switch off* stops the plugin and keeps everything. *Remove* at the bottom of the page deletes its settings; its files
stay on the server. If the plugin has an API token, delete that first with *Delete token*.

## More

- [mcplogview-hub](hub.md): installation, settings, sign-in, backup, security, and every rule in detail
- [Using it with agents](using-with-agents.md): the tools that agents get, and how to write a skill
- [Lua plugins](plugins.md): how to write one

{{define "list"}}{{range .}}
- {{.Name}}: {{.Why}}{{end}}
{{end -}}
# {{.ID}}: a project from the hub

mcplogview-hub made this folder so that you can read the project's logs on your own machine as well, with the local
program `mcplogview`. You then do not reach the logs through the hub: your machine logs in to the servers, with your key.

- `mcplogview.json`: the settings of {{.Sources}} source{{if ne .Sources 1}}s{{end}}{{if .System}} and {{len .Plugins}} plugin{{if ne (len .Plugins) 1}}s{{end}}{{end}}
{{- if .Skills}}
- `log-skills/`: {{.Skills}} skill{{if ne .Skills 1}}s{{end}}{{end}}
{{- if .Hosts}}
- `known_hosts`: the keys of the servers that were approved on the hub{{end}}
{{- if .System}}
- `plugins/`: the files of the plugins{{end}}

**The hub's private keys, tokens and passwords are not included.** Labels, descriptions, hints and skills, however, are
here as they were typed: if somebody wrote a password into them, it can be read here too.
{{- if .System}} The same goes for the settings (`opts`)
and files of the plugins, which often have a password in them. Guard this folder like a password, and do not put it into
a repository.{{end}}

Run the commands on macOS or Linux, in this folder.

## 1. SSH key
{{if .Keys}}
The hub does not give out its own key, so you need one that the servers accept. `mcplogview.json` looks for it here:
{{range .Keys}}
- `{{.Path}}`, for: {{.UsedBy}}{{end}}

If you already have a suitable key, change the `identityFile` lines in `mcplogview.json` to its place. If not, make one:

```bash
mkdir -p ~/.ssh && chmod 700 ~/.ssh
{{range .Keys}}ssh-keygen -t ed25519 -f {{.Path}}
{{end}}```

If the command asks whether to overwrite an existing file, answer no (`n`): that is another key of yours. Send the public
half of the key (`.pub`) to whoever operates the servers; they add it on the server to the file `~/.ssh/authorized_keys`
of the user given in the source. If your key has a passphrase, load it with `ssh-add` first, because `mcplogview` does
not ask for one.
{{else}}
This folder needs no key, because it has no remote source.
{{end}}
## 2. The keys of the servers
{{if .Hosts}}
Add the approved keys to your own:

```bash
mkdir -p ~/.ssh && chmod 700 ~/.ssh
(echo; cat known_hosts) >> ~/.ssh/known_hosts
```

Without this the sources are not available, because `mcplogview` only logs in to a server it knows.
{{else}}
No server key has been approved on the hub yet, so the folder has no `known_hosts` file.
{{end}}
{{- if .NewHosts}}
The keys of these servers have not been approved on the hub yet:
{{range .NewHosts}}
- {{.}}{{end}}

Log in to them once (`ssh -p PORT USER@SERVER`), and accept their key only if the fingerprint matches the one that the
operator of the server gives you.
{{end}}
{{- if .MoreHosts}}
Beside the servers of the sources, only {{.MoreHosts}} other server {{if eq .MoreHosts 1}}key was{{else}}keys were{{end}} included.
{{end}}
{{- if .HiddenHosts}}
{{.HiddenHosts}} more line{{if ne .HiddenHosts 1}}s{{end}} of the hub's `known_hosts` file {{if eq .HiddenHosts 1}}was left out, because it has{{else}}were left out, because they have{{end}} a hashed name, a pattern or a
marker.
{{end}}
## 3. Try it and connect

```bash
mcplogview check --config mcplogview.json
mcplogview register --config mcplogview.json
```

The first one logs in to the servers and looks whether the logs can be read. The second one prints how to connect the
folder to Claude Code or another client. Put the folder in its final place before that.

## Plugins
{{if .System}}{{if .Plugins}}
Included: {{range $i, $p := .Plugins}}{{if $i}}, {{end}}{{$p}}{{end}}. A plugin is program code: it runs on your machine with your rights, so review it
before you start `mcplogview`. This shows their status, and also loads them:

```bash
mcplogview plugin list --config mcplogview.json
```

`mcplogview plugin sync` does not update the files that came with this folder. If you need a newer version of a plugin,
delete its folder from the `plugins` folder first.
{{if .NoFiles}}
These have no files in the folder:
{{range .NoFiles}}
- {{.}}{{end}}
{{if .ToSync}}
Those with a `git` address in `mcplogview.json` can be installed like this:

```bash
mcplogview plugin sync --config mcplogview.json{{range .ToSync}} {{.}}{{end}}
```
{{end}}{{end}}{{if .Private}}
The hub fetches these from private repositories, and it does not give out the access tokens for that:
{{range .Private}}
- {{.}}{{end}}

For `mcplogview plugin sync` your own git needs access to them. In another hub, enter a token on the page of the plugin.
{{end}}{{if .Secrets}}
The hub does not give out the tokens of plugins that read a web API. `mcplogview.json` looks for these files here; ask
the operator of the API for a token of your own:
{{range .Secrets}}
- `{{.Path}}`, for: {{.UsedBy}}{{end}}

```bash
mkdir -p {{.SecretDir}} && chmod 700 {{.SecretDir}}
{{range .Secrets}}(umask 077; cat > {{.Path}})
{{end}}```

After each `cat` command paste the contents of the file, then press Enter and Ctrl+D.
{{if .PlainHTTP}}
The address of an API starts with `http://`: the token goes there unencrypted, and anybody on the network can read it.
{{end}}{{end}}{{if .NoFS}}
These read folders of the hub's server, so they are switched off:
{{range .NoFS}}
- {{.}}: if you have the files, write the field `"fs": {"roots": ["/your/own/folder"]}` into its block, add `"fs"` to the
  `allow` list, and set `enabled` to `true`{{end}}
{{end}}{{else}}
The project has no plugin that can be downloaded.
{{end}}{{else if .OtherPlugins}}
The plugins of the project were left out ({{.OtherPlugins}}), with their settings and files. Only a system administrator can
download these, because they may hold secrets.
{{else}}
The project has no plugins.
{{end}}
## What was left out
{{if .SourcesOut}}
Sources, together with their skills:
{{template "list" .SourcesOut}}{{end}}
{{- if .PluginsOut}}
Plugins:
{{template "list" .PluginsOut}}{{end}}
{{- if .FilesOut}}
Files:
{{template "list" .FilesOut}}{{end}}
{{- if .SkillsElsewhere}}
The project's settings file (`skillsDir`) gives another folder for the skills. The skills there are not included, only
those on the hub's Skills page.
{{end}}
{{- if .Unknown}}{{if .System}}
Fields that the hub does not use or does not give out, by their place:
{{template "list" .Unknown}}{{else}}
The settings file also has fields in {{len .Unknown}} place{{if ne (len .Unknown) 1}}s{{end}} that the hub does not use and does not show on the web either. They
were left out; a system administrator sees their names when they download the project.
{{end}}{{end}}
{{- if not (or .SourcesOut .PluginsOut .FilesOut .SkillsElsewhere .Unknown)}}
Every source{{if .System}} and plugin{{end}} of the project is included.
{{end}}
Not listed separately is what does not belong to the sources{{if .System}} and plugins{{end}} above in the hub's folder: skills without a source,
{{- if .System}}
plugin files without a plugin, the plugins' lock file (`plugins.lock.json`), the files of git and macOS themselves
(`.git`, `.DS_Store`, `._*`),{{else}} other files,{{end}} and the members and the audit log.

## To another hub

The folder can also be added to another hub, together with the key{{if .Secrets}} and the token{{end}}. The key must not have a passphrase
there. Put the ID of the project group in place of `GROUP`:

```bash
mcplogview-hub import --group GROUP --id {{.ID}}{{range .Keys}} \
    --key {{.Path}}{{end}}{{range .Secrets}} \
    --secret {{.Path}}{{end}}{{if .Hosts}} \
    --known-hosts known_hosts{{end}} .
```

If the hub runs in a container, copy the folder and the key into it first: the hub's guide (`docs/hub.md`, “Importing an
existing config”) shows how.

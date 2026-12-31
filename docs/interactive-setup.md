# Interactive setup (`mcplogview configure`)

`mcplogview configure` is a menu-driven editor for your config file. You never have to write JSON by hand.
Almost everything it does is also available as plain commands (see the [command line manual](cli.md)); only editing an
existing source is not.

**Keys:** arrow keys move, **Enter** chooses, lists filter **as you type**, **Ctrl+C** goes back to the menu
(from the menu it quits). Lists that need a choice always include a "back" entry as well.

If your terminal cannot show the interface, or input is piped, it falls back to simple numbered prompts
(force this with `--plain` or `MCPLOGVIEW_PLAIN=1`).

## The config file

If no config exists yet, the first question is where to put it:

![where should the config live](screenshots/02-wizard-first-run.svg)

- **This project**: `./mcplogview.json`. Agents started in that directory use it.
- **User-wide**: `~/.config/mcplogview/config.json`. Used everywhere that has no project file.

If a config is found, it is edited in place and the header says which file it is. Only the parts the wizard
manages change; other keys in the file are kept.

If another program changes the file while the wizard is open, the wizard does not overwrite it: it loads the new
content, says so and returns to the menu, where you repeat the last step.

## The main menu

![main menu](screenshots/03-wizard-menu-empty.svg)

Above the menu you see the file being edited and its sources: `[x]` means switched on, `[ ]` off. With more than
12 sources it shows only how many there are; **View or edit a source** has the full list.

## Adding a local file

Choose **Add a source**, then what you want to read:

![what do you want to read](screenshots/04-wizard-add-kind.svg)

For files the browser starts in `/var/log` (set `MCPLOGVIEW_BROWSE_DIR` to start elsewhere). Folders end with
`/`, **[..]** goes up, and you can type a path yourself:

![browsing files](screenshots/05-wizard-browse-files.svg)

Start typing to filter the list:

![filtering the file list](screenshots/06-wizard-browse-filter.svg)

Press Enter on a file. Then name the source. The id is what agents use; the label, description and hint
help the agent (and you) understand what the log is. The fields are pre-filled with a suggestion, so clear
them first if you want something different.

![naming the source](screenshots/07-wizard-details.svg)

Before saving, mcplogview checks that the source can really be read:

![checked and saved](screenshots/08-wizard-saved.svg)

If the check fails you are asked whether to save it anyway (the default is no).

## Adding a Docker container

Choose **A Docker container on this machine**. The wizard lists all containers (running or not) from
`docker ps -a`:

![choosing a container](screenshots/09-wizard-docker-picker.svg)

Type to filter by name, image or status. Containers on another machine work the same way over SSH.

## Remote hosts over SSH

Choosing a remote file or container asks which host. The list comes from your `~/.ssh/config`, and
selecting one asks `ssh -G` for the user, port and key so you do not retype them:

![choosing an ssh host](screenshots/10-wizard-ssh-host.svg)

"Enter host details manually" asks for host, user, port and key file instead. mcplogview connects
non-interactively (`BatchMode`), so the key must work without a password prompt: use an unencrypted key or load
it into `ssh-agent`.

Pressing **Ctrl+C** in any step returns to the menu without saving anything:

![back at the menu after Ctrl+C](screenshots/11-wizard-back-with-ctrl-c.svg)

## Viewing and editing a source

**View or edit a source** lists all sources; type to filter by id, host or path. Enter opens one and shows its
fields with their values:

![the fields of a source](screenshots/19-wizard-edit.svg)

Choose a field to change it. Nothing is written before **Save the changes**; Ctrl+C in a field keeps the other
changes, Ctrl+C in the list of fields drops them all. If the file, container or connection changed, the source is
read once before saving, as when adding it. Optional fields are emptied with `-`.

The type of a source cannot be changed: add a new one instead. A new id needs a new name for the source's
[skill file](sources.md), too.

## Switching sources on and off

**Switch sources on / off** shows every source with a checkbox. Space (or `x`) toggles, Enter confirms:

![switching sources](screenshots/12-wizard-toggle.svg)

![one source switched off](screenshots/13-wizard-toggle-off.svg)

The menu header then shows `[ ]` for the source that is off:

![saved: shop-api is off](screenshots/14-wizard-toggle-saved.svg)

Switched-off sources stay in the file but agents cannot see them. A running server notices the change within a
few seconds, with no restart.

## Server mode: stdio or HTTP

By default each agent starts its own mcplogview process (**stdio**). **Server mode** switches to **HTTP**: one
central instance that agents connect to over the network.

![choosing stdio or HTTP](screenshots/15-wizard-server-mode.svg)

![who may connect](screenshots/16-wizard-http-listen.svg)

A network-facing mode asks for a token. Generating one is recommended; running without is refused unless you
confirm:

![token choice](screenshots/17-wizard-http-token.svg)

When it saves, it prints the exact command to register the server with Claude Code:

![saved with registration instructions](screenshots/18-wizard-http-saved.svg)

More in [HTTP mode](http-mode.md).

## Testing and registering

- **Test all sources** reads each one and reports ok / FAIL with the reason (same as `mcplogview check`).
- **How to register with Claude Code / other agents** prints the registration command (same as
  `mcplogview register`).

## Plugins

**Plugins: list, sync, update, switch on / off** opens a sub-menu for the plugins in the config file
(see [Lua plugins](plugins.md)):

- **List** shows the same table as `mcplogview plugin list` (enabled, git@ref:subdir or path, locked and installed commit or digest, state, load status).
- **Sync** runs `mcplogview plugin sync` for all plugins; **Update** runs `sync --update` for all or one chosen
  plugin. Both also say when a plugin lacks a required option.
- **Switch plugins on / off** works like the source toggle and sets `"enabled"` in the plugin entry, keeping the rest of it.

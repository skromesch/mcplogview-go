# Design language of the web UI

The pages of mcplogview-hub use a small design language that other internal tools can reuse. It is plain CSS: no build
step, no framework, nothing loaded from outside. A tool that wants it copies two style sheets and the fonts.

| File (in `internal/hub/web/static/`) | What it holds | Reuse |
|---|---|---|
| `tokens.css` | fonts, colours of both schemes, type sizes, measures | copy as it is |
| `components.css` | the frame, rail, list, details, buttons, fields, notices, tables, code | copy as it is |
| `fonts/` | Instrument Sans and JetBrains Mono (latin, latin-ext) with their licences | copy as it is, licences included |
| `app.css` | what only the hub has | write your own |
| `app.js` | live filter, keeping the scroll position of a list, copy buttons, folder browser | take the parts you need |

## The idea

Most of these tools are about many things of one kind. So the page is a **split view**: a dark *rail* says where you
are, the *list* in the middle holds the things, and the wide pane shows the *details* of the selected one. The amber bar
on the selected item is the one strong colour, and it always answers the same question: which one am I looking at?

## Tokens

Components take every colour from a token. A test refuses literal colours in the other sheets.

| Token | Light | Dark | Use |
|---|---|---|---|
| `--rail`, `--rail-on` | `#22304a`, `#3d4960` | `#0c1322`, `#2a303d` | ground of the rail and of code; the current page in the rail |
| `--on-rail`, `--rail-ink`, `--rail-muted` | `#ffffff`, `#dbe3f2`, `#9fb0cd` | the same | text on it: current, normal, secondary |
| `--list`, `--surface`, `--field` | `#e9edf3`, `#fbfcfe`, `#ffffff` | `#141d30`, `#1a2439`, `#141d30` | grounds: list, details, fields and buttons |
| `--ink`, `--muted` | `#18233a`, `#5b6881` | `#e8edf7`, `#98a5bd` | text, secondary text |
| `--line`, `--edge` | `#d3dae6`, `#76839c` | `#2b3853`, `#6d7d9e` | dividers; borders of fields |
| `--select`, `--on-select` | `#ffc94d`, `#2a1f00` | the same | the selected item, nothing else |
| `--primary`, `--on-primary` | `#22304a`, `#ffffff` | `#ffc94d`, `#2a1f00` | the main button |
| `--ok`, `--warn`, `--bad` | `#15835a`, `#a86800`, `#c62d3f` | `#4fd09c`, `#f3b140`, `#ff7a8a` | marks of a state |
| `--ok-text`, `--warn-text` | `#117350`, `#8f5800` | as the marks | words of a state (`--bad` serves both) |

- **Contrast.** Text has at least 4.5:1 on every ground it is used on, marks and borders of fields 3:1, in both schemes.
  A test computes all pairs from `tokens.css`; run it after changing a colour. `--line` has less on purpose: it may
  divide, but never be the only sign of something.
- **Type.** Instrument Sans for everything; JetBrains Mono only for code, paths, addresses and fingerprints, without
  ligatures, because `--` and `://` must be readable as typed. Five sizes: 32 px title (weight 660, width 88 %), 17 px
  headings, 15 px text, 14 px secondary text, 13 px code (`--size-code`).
- **Measures.** Rail 200 px, list 380 px, corners 7 px (9 px for blocks of code). Text lines end at 70 characters.

## Frame

```html
<body>
<a class="skip" href="#detail">Skip to the content</a>
<div class="app">
  <header class="rail">
    <a class="brand" href="/">Tool</a>
    <details class="rail-menu"><summary>Menu</summary></details>
    <a class="rail-here" href="/projects/shop">Shop</a>
    <div class="rail-body">
      <nav aria-label="Main menu"><a href="/things" class="on" aria-current="page">Things</a> …</nav>
      <!-- on pages below a project also a second nav with its pages, titled by a.rail-title -->
      <div class="rail-user">…</div>
    </div>
  </header>
  <main class="split picked">
    <div class="list">…</div>
    <p class="back"><a href="/things">Back to the list</a></p>
    <div class="detail" id="detail" tabindex="-1">…</div>
  </main>
</div>
```

- `main` is `split` with a list and `page` without one. Add `picked` when an item (or the form for a new one) is open.
- The page scrolls the details. The rail and the list stay and scroll on their own.
- Up to 1100 px the list is narrower. Up to 800 px there is one column: the list, or with `picked` the details with the
  way back, and the rail folds into the `details` menu. All of this is CSS and works without a script.
- An open project has its own `nav` below the main menu. Its name, `rail-title`, is the largest text of the rail and
  leads to the list of projects with this one open; that is how one changes projects, there is no drop-down.
- `app alone` is for pages before the sign-in: a card without a rail.

## List

Use a list when people look for one of **many things of the same kind** and then do something with it: projects, sources,
plugins, users. Do not use it for a page with one form or a few settings, nor for rows that are compared with each other
(members, tokens, an audit log): those are a `table` on a `page`.

```html
<div class="list">
  <div class="list-head">
    <div class="list-title"><h2>Things</h2><a class="button" href="/things/new">New thing</a></div>
    <form class="filter" role="search" method="get" action="/things" data-filter data-base="/things">
      <label class="hide" for="q">Filter 2 things</label>
      <input id="q" name="q" type="search" value="" placeholder="Filter 2 things" autocomplete="off">
      <noscript><button type="submit">Filter</button></noscript>
    </form>
  </div>
  <div class="list-body">
    <div class="group">
      <p class="group-title"><span id="g1">north</span> <span data-count>2</span></p>
      <ul role="list" aria-labelledby="g1">
        <li class="on"><a class="item" href="/things?id=north-web" aria-current="true" data-text="north-web">
          <span class="dot ok"></span>
          <span class="item-name"><span class="pre">north-</span><b>web</b></span>
          <span class="item-note">switched off</span></a></li>
      </ul>
    </div>
    <p class="group-empty" data-none role="status" hidden>Nothing found.</p>
  </div>
</div>
```

What the script expects: the field of the filter is named `q`, as is the parameter in the address; `data-base` is the
address of the list, so that only links to the list and below it get the filter (`action` may differ, when the page of
an item has a path of its own); `data-none` marks the text for no match. An item without `data-text` is found by the
text it shows. Links to items elsewhere in the page follow the filter if they are in an element with `data-keep`. The
scroll position of each list is kept in the browser's session storage.

- **Every item has an address.** The server renders the list and the details together, so links, the back button and
  reloading work. The filter is a parameter of the same address.
- **The same permission check.** An address of an item goes through the check of its list, and an item the person may
  not see answers like one that does not exist. The filter only looks at what the person may see (`data-text` is on the
  page), and counts count only that.
- **Long lists.** Group by the part that the names have in common, shown muted (`pre`) so that the eye finds the rest.
  Without a common part group by another property, for example the server, and put what is left last.
- **The selected item is always in sight**: it sticks to the edge of the list without a script, and the script
  brings it to the middle when it would be out of sight.
- With nothing selected the details say what a click opens and give an overview. The title of the list is then the `h1`.

## Components

| Class | For | Notes |
|---|---|---|
| `head`, `actions` | title of the details with its buttons | the title is the only `h1` |
| `facts` | a `dl` of names and values | each pair in a `div`; stacks on a phone |
| `button`, `primary`, `danger`, `small` | links and buttons that do something | one `primary` per page; `danger` is red text, never a red ground |
| `fields`, `field`, `hint` | forms in one column, label above | a `hint` is tied to its field with `aria-describedby` |
| `field-row`, `with-button`, `inline` | short fields side by side, a field with its button, forms in a table | |
| `notice` + `ok`, `warn`, `bad` | message about the whole page | `role="status"` or `role="alert"` when it answers an action |
| `status` + `ok`, `off`, `warn`, `bad` | a state in words with its mark | |
| `dot` + the same | the mark alone, in a list | the word goes into `item-note` or into a `hide` text |
| `table`, `stack` | rows to compare | with `stack` each `td` has a `data-label` for phones |
| `copy`, `code` | text to copy, code | the button appears with the script only |
| `where` | group and project above the title | on every page below a project; `rail-here` says it in the top bar of a phone |
| `fold` | a `details` with the look of a section | for explanations that are rarely needed, never for a warning |
| `blank` | details without a selection, empty pages | say what to do next |
| `muted`, `text`, `hide`, `skip`, `pager` | secondary text, kept line breaks, text for screen readers, skip link, paging | |

A state is never shown by colour alone. The marks have shapes: a full circle is fine, a ring is off, a diamond is a
warning, a square is an error.

## Do

- Write sentences in sentence case, and name a button after what it does ("Delete the source").
- Say what is wrong and what to do about it. An empty page says how to fill it.
- Say only what the program knows. If it does not watch a server, do not show the server as "up".
- Put rare and dangerous actions at the end of the details, with a sentence about what they do.
- Look at each page at 1280 px in both schemes and at 360 px, with names of 64 characters and with 100 items.

## Don't

- Use amber for anything but the selection and, in the dark scheme, the main button.
- Use a second main button, capitals for labels, arrows in links, or cards within cards.
- Shorten a name with an ellipsis: let it wrap. People copy these names.
- Write a colour or a style into a template. The content security policy forbids inline styles and scripts.
- Load fonts, styles or scripts from another server.

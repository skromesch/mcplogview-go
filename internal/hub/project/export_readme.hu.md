{{define "list"}}{{range .}}
- {{.Name}}: {{.Why}}{{end}}
{{end -}}
# {{.ID}}: egy projekt a hubról

Ezt a mappát a mcplogview-hub készítette, hogy a projekt logjait a saját gépeden is olvashasd, a helyi `mcplogview`
programmal. A logokat így nem a hubon át éred el, hanem a géped lép be a szerverekre, a te kulcsoddal.

- `mcplogview.json`: {{.Sources}} forrás{{if .System}} és {{len .Plugins}} plugin{{end}} beállítása
{{- if .Skills}}
- `log-skills/`: {{.Skills}} skill{{end}}
{{- if .Hosts}}
- `known_hosts`: a szerverek kulcsai, amelyeket a hubon jóváhagytak{{end}}
{{- if .System}}
- `plugins/`: a pluginek fájljai{{end}}

**A hub privát kulcsai, tokenjei és jelszavai nincsenek benne.** A címkék, leírások, tippek és skillek viszont úgy
vannak itt, ahogy beírták őket: ha valaki jelszót írt beléjük, az itt is olvasható.
{{- if .System}} Ugyanez igaz a pluginek beállításaira
(`opts`) és fájljaira, ezekben gyakran van jelszó. Úgy vigyázz erre a mappára, mint egy jelszóra, és ne tedd repóba.{{end}}

A parancsokat macOS-en vagy Linuxon, ebben a mappában add ki.

## 1. SSH kulcs
{{if .Keys}}
A hub a saját kulcsát nem adja ki, ezért neked is kell egy, amelyet a szerverek elfogadnak. A `mcplogview.json` itt
keresi:
{{range .Keys}}
- `{{.Path}}`, ezekhez: {{.UsedBy}}{{end}}

Ha már van jó kulcsod, írd át a `mcplogview.json` fájlban az `identityFile` sorokat a helyére. Ha nincs, készíts egyet:

```bash
mkdir -p ~/.ssh && chmod 700 ~/.ssh
{{range .Keys}}ssh-keygen -t ed25519 -f {{.Path}}
{{end}}```

Ha a parancs azt kérdezi, felülírjon-e egy meglévő fájlt, válaszolj nemmel (`n`): az egy másik kulcsod. A kulcs
nyilvános felét (`.pub`) küldd el annak, aki a szervereket üzemelteti; ő veszi fel a szerveren a forrásnál megadott
felhasználó `~/.ssh/authorized_keys` fájljába. Ha a kulcsnak jelszót adtál, előbb töltsd be az `ssh-add` paranccsal, mert a
`mcplogview` nem kérdez jelszót.
{{else}}
Ehhez a mappához nem kell kulcs, mert nincs benne távoli forrás.
{{end}}
## 2. A szerverek kulcsai
{{if .Hosts}}
Fűzd hozzá a jóváhagyott kulcsokat a sajátjaidhoz:

```bash
mkdir -p ~/.ssh && chmod 700 ~/.ssh
(echo; cat known_hosts) >> ~/.ssh/known_hosts
```

Enélkül a források nem érhetők el, mert a `mcplogview` csak ismert szerverre lép be.
{{else}}
A hubon még nincs jóváhagyott szerverkulcs, ezért `known_hosts` fájl sincs a mappában.
{{end}}
{{- if .NewHosts}}
Ezeknek a szervereknek a kulcsát a hubon még nem hagyták jóvá:
{{range .NewHosts}}
- {{.}}{{end}}

Lépj be rájuk egyszer (`ssh -p PORT FELHASZNÁLÓ@SZERVER`), és csak akkor fogadd el a kulcsukat, ha az ujjlenyomat megegyezik azzal, amit
a szerver üzemeltetője ad meg.
{{end}}
{{- if .MoreHosts}}
A források szerverein kívül csak {{.MoreHosts}} további szerver kulcsa került bele.
{{end}}
{{- if .HiddenHosts}}
A hub `known_hosts` fájljának {{.HiddenHosts}} további sora kimaradt, mert kivonatolt nevet, mintát vagy külön jelölést
tartalmaz.
{{end}}
## 3. Kipróbálás és bekötés

```bash
mcplogview check --config mcplogview.json
mcplogview register --config mcplogview.json
```

Az első belép a szerverekre, és megnézi, olvashatók-e a logok. A második kiírja, hogyan kötheted be a mappát a Claude
Code-ba vagy más kliensbe. A mappát előtte tedd a végleges helyére.

## Pluginek
{{if .System}}{{if .Plugins}}
Benne vannak: {{range $i, $p := .Plugins}}{{if $i}}, {{end}}{{$p}}{{end}}. A plugin programkód: a te gépeden, a te jogaiddal fut, ezért nézd át, mielőtt
elindítod a `mcplogview` programot. Az állapotukat ez mutatja, ez is betölti őket:

```bash
mcplogview plugin list --config mcplogview.json
```

A mellékelt fájlokat a `mcplogview plugin sync` nem frissíti. Ha újabb változat kell egy pluginből, előbb töröld a
mappáját a `plugins` mappából.
{{if .NoFiles}}
Ezeknek egy fájlja sincs a mappában:
{{range .NoFiles}}
- {{.}}{{end}}
{{if .ToSync}}
Amelyiknek a `mcplogview.json` megadja a `git` címét, azt így telepítheted:

```bash
mcplogview plugin sync --config mcplogview.json{{range .ToSync}} {{.}}{{end}}
```
{{end}}{{end}}{{if .Private}}
Ezeket a hub privát repóból tölti le, és az ehhez tartozó hozzáférési tokeneket nem adja ki:
{{range .Private}}
- {{.}}{{end}}

Az `mcplogview plugin sync` parancshoz a saját gitednek kell hozzáférnie ezekhez. Másik hubban a plugin oldalán add meg a tokent.
{{end}}{{if .Secrets}}
A webes API-t olvasó pluginek tokenjeit a hub nem adja ki. A `mcplogview.json` itt keresi ezeket a fájlokat; a tokent
az API üzemeltetőjétől kérd, sajátot:
{{range .Secrets}}
- `{{.Path}}`, ehhez: {{.UsedBy}}{{end}}

```bash
mkdir -p {{.SecretDir}} && chmod 700 {{.SecretDir}}
{{range .Secrets}}(umask 077; cat > {{.Path}})
{{end}}```

Mindegyik `cat` parancs után illeszd be a fájl tartalmát, majd nyomj Entert és Ctrl+D-t.
{{if .PlainHTTP}}
Az egyik API címe `http://` kezdetű: oda a token titkosítatlanul megy, és a hálózaton bárki elolvashatja.
{{end}}{{end}}{{if .NoFS}}
Ezek a hub szerverének mappáit olvasták, ezért ki vannak kapcsolva:
{{range .NoFS}}
- {{.}}: ha megvannak nálad a fájlok, írd a blokkjába az `"fs": {"roots": ["/a/te/mappád"]}` mezőt, az `allow` listába az
  `"fs"` értéket, az `enabled` legyen `true`{{end}}
{{end}}{{else}}
A projektben nincs letölthető plugin.
{{end}}{{else if .OtherPlugins}}
A projekt pluginjei kimaradtak ({{.OtherPlugins}} darab), a beállításaikkal és a fájljaikkal együtt. Ezeket csak
rendszeradmin töltheti le, mert titkok lehetnek bennük.
{{else}}
A projektben nincs plugin.
{{end}}
## Ami kimaradt
{{if .SourcesOut}}
Források, a skilljükkel együtt:
{{template "list" .SourcesOut}}{{end}}
{{- if .PluginsOut}}
Pluginek:
{{template "list" .PluginsOut}}{{end}}
{{- if .FilesOut}}
Fájlok:
{{template "list" .FilesOut}}{{end}}
{{- if .SkillsElsewhere}}
A projekt beállításfájlja (`skillsDir`) másik mappát jelöl ki a skilleknek. Az ottani skillek nincsenek itt, csak azok,
amelyek a hub Skillek oldalán látszanak.
{{end}}
{{- if .Unknown}}{{if .System}}
Olyan mezők, amelyeket a hub nem használ vagy nem ad ki, a helyük szerint:
{{template "list" .Unknown}}{{else}}
A beállításfájlban {{len .Unknown}} helyen olyan mező is van, amelyet a hub nem használ, és a weben sem mutat. Az
ilyen mezők kimaradtak; a nevüket egy rendszeradmin látja, ha ő tölti le a projektet.
{{end}}{{end}}
{{- if not (or .SourcesOut .PluginsOut .FilesOut .SkillsElsewhere .Unknown)}}
A projekt minden forrása{{if .System}} és pluginje{{end}} benne van.
{{end}}
Nincs külön felsorolva, ami a hub mappájában nem tartozik {{if .System}}a fenti forrásokhoz és pluginekhez{{else}}a fenti forrásokhoz{{end}}: a gazdátlan skillek és
{{- if .System}}
pluginfájlok, a pluginek zárolófájlja (`plugins.lock.json`), a git és a macOS saját fájljai (`.git`, `.DS_Store`, `._*`),{{else}} más fájlok,{{end}} valamint
a tagok és a napló.

## Másik hubra

A mappa egy másik hubba is felvehető, a kulccsal{{if .Secrets}} és a tokennel{{end}} együtt. A kulcsnak itt nem lehet jelszava. A `CSOPORT` helyére a
projektcsoport azonosítója kerül:

```bash
mcplogview-hub import --group CSOPORT --id {{.ID}}{{range .Keys}} \
    --key {{.Path}}{{end}}{{range .Secrets}} \
    --secret {{.Path}}{{end}}{{if .Hosts}} \
    --known-hosts known_hosts{{end}} .
```

Ha a hub konténerben fut, a mappát és a kulcsot előbb oda kell másolni: ezt a hub leírása (`docs/hub.md`, „Importing an
existing config”) mutatja meg.

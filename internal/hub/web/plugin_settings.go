package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/hub/project"
	"github.com/skromesch/mcplogview-go/internal/hub/store"
	"github.com/skromesch/mcplogview-go/internal/manifest"
)

// A plugin can say in its plugin.json which settings it needs. The page makes a
// form of that, for system administrators only. What is saved are the values that
// were entered, into the block; the file itself allows nothing.

var (
	msgFormChanged = lang.T("The files of the plugin have changed in the meantime, and it may need other settings now. Check the form and save again.", "A plugin fájljai közben megváltoztak, és lehet, hogy most más beállítások kellenek neki. Nézd át az űrlapot, és mentsd újra.")
	msgAsJSON      = lang.T(" If the plugin takes it all the same, enter it with Edit, where the block can be changed as JSON.", " Ha a plugin mégis elfogadja, a Szerkesztés gombbal adhatod meg, ott a blokk JSON-ként módosítható.")
	msgWhileOn     = lang.T("This cannot be empty while the plugin is switched on. To save it unfinished, switch the plugin off first.", "Amíg a plugin be van kapcsolva, ez nem lehet üres. Ha félkészen mentenéd, előbb kapcsold ki a plugint.")
)

// settingsForm is what the page has of a plugin.json. Without a Digest there is
// no form.
type settingsForm struct {
	Refused bool   // it has what was entered and not saved
	Digest  string // of the file
	Broken  string // why the file cannot be used
	Blocked string // why the block cannot be changed with a form
	Fields  []settingField
	SSH     *sshNeed
	FS      *fsNeed
	HTTP    *httpNeed
	Beyond  []string // what else the block has
	Missing string   // settings, "" for none
	Unfit   string
}

// Any reports whether there is something to show.
func (f *settingsForm) Any() bool { return f != nil && (f.Digest != "" || f.Broken != "") }

type settingField struct {
	ID, Field   string // of the control
	Name        string // of the option
	Label       string
	Titled      bool // the label is not the name
	Description string
	Kind        string // "line", "lines", "choice", "list" or "object"
	Numeric     bool
	Required    bool
	Value       string
	Choices     []keyChoice
	Placeholder string
	Default     string
	Example     string
	Note        string // about the value that is there
	Error       string // about the one that was entered
}

// The examples of a network and of a server that the hints have. Nobody's servers
// are meant.
const (
	exampleNet    = "10.0.0.0/24"
	exampleServer = "10.0.0.5"
)

func (sshNeed) ExampleNet() string    { return exampleNet }
func (sshNeed) ExampleBegins() string { return strings.TrimSuffix(exampleNet, ".0/24") }
func (sshNeed) ExampleServer() string { return exampleServer }

// need is what the parts of the form for a capability have in common.
type need struct {
	Optional bool
	Asks     bool // the block has the values, but does not allow it
	Allow    bool // the box for that is ticked
}

type sshNeed struct {
	need
	Networks, User, Port         string
	UserHint, PortHint           string // suggestions
	Keys                         []keyChoice
	NoKeys                       bool
	OfExample                    bool // the networks are those of the hint
	NetworksError, UserError     string
	PortError, KeyError, KeysBad string
}

type fsNeed struct {
	need
	Roots, RootsError string
	Allowed           []string
}

type httpNeed struct {
	need
	URL, URLError string
	Token         bool // the API needs one
	AskToken      bool // the block has the address, but no place for the token
	AddToken      bool // the box for that is ticked
}

// typed is a text as a browser returns it from a field: without the characters
// that it, or parseForm, changes.
func typed(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(lang.Drop(strings.ToValidUTF8(s, "\uFFFD")), "\r\n", "\n"), "\r", "\n"), "\x00", "\uFFFD")
}

// keysOf decodes an object; nothing gives none.
func keysOf(raw json.RawMessage) (out map[string]json.RawMessage) {
	_ = json.Unmarshal(raw, &out)
	return out
}

// present is raw, or nil for a key without a value.
func present(raw json.RawMessage) json.RawMessage {
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil
	}
	return raw
}

// optionText is the value of an option as its control has it. ok is false when the
// control cannot have it.
func optionText(o manifest.Option, raw json.RawMessage) (text string, ok bool) {
	if raw = present(raw); raw == nil {
		return "", true
	}
	var v any
	if json.Unmarshal(raw, &v) != nil || !o.Holds(v) {
		return "", false
	}
	if o.Enum != nil {
		for _, e := range o.Enum {
			var w any
			if json.Unmarshal(e, &w) == nil && v == w {
				return enumText(e), true
			}
		}
	}
	if s, isText := v.(string); isText {
		return s, true
	}
	var b bytes.Buffer
	if json.Indent(&b, raw, "", "  ") != nil {
		return "", false
	}
	return b.String(), true
}

func enumText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func yesNo(raw json.RawMessage) string {
	if string(raw) == "true" {
		return lang.T("yes", "igen")
	}
	return lang.T("no", "nem")
}

func optionField(i int, o manifest.Option, raw json.RawMessage) settingField {
	f := settingField{ID: "opt-" + strconv.Itoa(i), Field: "opt." + o.Name, Name: o.Name, Label: project.Words(o.Title), Description: project.Words(o.Description), Required: o.Required, Kind: "line"}
	if f.Titled = f.Label != "" && f.Label != o.Name; !f.Titled {
		f.Label = o.Name
	}
	show := manifest.Show
	if o.Type == manifest.Boolean {
		show = yesNo
	}
	if o.Default != nil {
		f.Default = beginning(show(o.Default), 200)
	}
	if o.Example != nil {
		f.Example = show(o.Example)
	}
	var ok bool
	if f.Value, ok = optionText(o, raw); !ok {
		f.Note = lang.T("Its present value does not fit and stays until you enter another one: ", "Mostani értéke nem megfelelő, és addig marad, amíg mást nem adsz meg: ") + beginning(manifest.Show(raw), 200)
	} else if present(raw) != nil {
		var v any
		_ = json.Unmarshal(raw, &v)
		if p := o.Fits(v); p != nil && f.Value != "" {
			f.Note = sentence(errors.New(project.Words(manifest.Text(*p))))
		}
	}
	switch {
	case o.Type == manifest.Array || o.Type == manifest.Object:
		f.Kind = "object"
		if o.Type == manifest.Array {
			f.Kind = "list"
		}
		if o.Example != nil {
			f.Example = manifest.ShowLong(o.Example)
		}
	case o.Type == manifest.Boolean || o.Enum != nil:
		f.Kind = "choice"
		none := lang.T("– not set –", "– nincs megadva –")
		if o.Required {
			none = lang.T("– choose –", "– válassz –")
		} else if f.Default != "" {
			none = lang.T("– not set, so: ", "– nincs megadva, tehát: ") + f.Default + " –"
		}
		f.Choices = []keyChoice{{"", none, false}}
		if o.Type == manifest.Boolean {
			f.Choices = append(f.Choices, keyChoice{"true", yesNo(json.RawMessage("true")), false}, keyChoice{"false", yesNo(json.RawMessage("false")), false})
		}
		for _, e := range o.Enum {
			f.Choices = append(f.Choices, keyChoice{enumText(e), enumText(e), false})
		}
	case o.Type == manifest.String && (strings.ContainsAny(f.Value, "\r\n") || len(f.Value) > 200):
		f.Kind = "lines"
	default:
		f.Numeric, f.Placeholder = o.Type != manifest.String, f.Default
	}
	return f
}

func (f *settingField) choose() {
	for i := range f.Choices {
		f.Choices[i].Selected = f.Choices[i].Value == f.Value
	}
}

// settingsOf makes the form for a plugin. With sent it has the values of that, and
// raw is the block with them; errs tells what is wrong with them.
func (h *Handler) settingsOf(set pluginSet, e project.PluginEntry, m *manifest.Manifest, sent url.Values) (f *settingsForm, raw json.RawMessage, errs []string) {
	f = &settingsForm{Missing: project.MissingSettings(m, e.Ref), Unfit: project.UnfitSettings(m, e.Ref)}
	if m == nil || len(m.Options)+len(m.Needs) == 0 {
		return f, e.Raw, nil
	}
	f.Digest = m.Digest
	// Somebody else could read a block with repeated or misspelled keys in
	// another way.
	if _, _, err := project.ParsePluginBlock(string(e.Raw)); err != nil {
		f.Blocked = err.Error()
		return f, e.Raw, nil
	}
	c := &settingsChange{sent: sent, raw: e.Raw, on: e.Ref.IsEnabled(), ref: e.Ref}
	block := keysOf(e.Raw)
	opts := keysOf(block["opts"])
	known := map[string]bool{}
	for i, o := range m.Options {
		known[o.Name] = true
		field := optionField(i, o, opts[o.Name])
		if text, ok := c.entered(field.Field, field.Value); ok {
			field.Value = text
			if field.Kind == "line" || field.Kind == "choice" || strings.TrimSpace(text) == "" {
				text = strings.TrimSpace(text)
			}
			var val json.RawMessage
			var err error
			if text != "" {
				val, err = o.Value(text)
			}
			if p := (*manifest.Problem)(nil); errors.As(err, &p) {
				field.Error = sentence(errors.New(project.Words(manifest.Text(*p))))
				c.bad(project.OptionName(o), field.Error)
				if o.Type == manifest.String { // its form, which the file can have wrong
					field.Error += msgAsJSON
				}
			} else if was := present(opts[o.Name]); text == "" && c.on && o.Required && was != nil && string(was) != `""` {
				field.Error = msgWhileOn
				c.bad(project.OptionName(o), msgWhileOn)
			} else {
				field.Note = ""
				c.set("opts", o.Name, val)
			}
		}
		field.choose()
		f.Fields = append(f.Fields, field)
	}
	for _, name := range orderedKeys(block["opts"]) {
		if !known[name] {
			f.Beyond = append(f.Beyond, "opts."+name)
		}
	}
	needs := map[string]bool{}
	for _, n := range m.Needs {
		needs[n.Capability] = true
		switch n.Capability {
		case config.CapSSH:
			f.SSH = h.sshPart(c, n, set, block)
		case config.CapFS:
			f.FS = fsPart(c, n, set)
		case config.CapHTTP:
			f.HTTP = httpPart(c, n, set, e)
		}
	}
	f.Beyond = append(f.Beyond, beyond(block, needs)...)
	for i, name := range f.Beyond {
		f.Beyond[i] = beginning(project.ShowText(strings.Join(strings.Fields(name), " "), 100), 100)
	}
	const most = 50
	if n := len(f.Beyond) - most; n > 0 {
		f.Beyond = append(f.Beyond[:most], lang.T("and "+strconv.Itoa(n)+" more", "és még "+strconv.Itoa(n)))
	}
	if c.err != nil {
		h.d.Log.Error("the settings of a plugin could not be put into its block", project.Detail(c.err))
		c.errs = append(c.errs, lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
	}
	return f, c.raw, c.errs
}

func orderedKeys(raw json.RawMessage) (out []string) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	for dec.More() {
		t, err := dec.Token()
		var v json.RawMessage
		if err != nil || dec.Decode(&v) != nil {
			return out
		}
		out = append(out, t.(string))
	}
	return out
}

// beyond names what the block has besides what the form shows. What the page has
// elsewhere is left out.
func beyond(block map[string]json.RawMessage, needs map[string]bool) (out []string) {
	shown := map[string][]string{config.CapSSH: {"allowedCIDRs", "user", "port", "identityFile"}, config.CapFS: {"roots"}, config.CapHTTP: {"baseURL", "tokenFile"}}
	var allow []string
	_ = json.Unmarshal(block["allow"], &allow)
	for key, raw := range block {
		switch key {
		case "name", "enabled", "description", "opts", "git", "ref", "subdir":
		case "allow":
			for _, a := range allow {
				if !needs[a] && block[a] == nil {
					out = append(out, "allow: "+a)
				}
			}
		default:
			if !needs[key] {
				out = append(out, key)
				continue
			}
			for sub := range keysOf(raw) {
				if !slices.Contains(shown[key], sub) {
					out = append(out, key+"."+sub)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// settingsChange collects what a sent form changes in a block.
type settingsChange struct {
	sent url.Values // nil for a page that was only asked for
	raw  json.RawMessage
	ref  config.PluginRef // as the block is now
	on   bool
	errs []string
	err  error
}

// entered returns the text of a field that differs from the one it had.
func (c *settingsChange) entered(field, was string) (text string, ok bool) {
	if c.sent == nil || !c.sent.Has(field) {
		return "", false
	}
	text = typed(c.sent.Get(field))
	return text, text != typed(was)
}

// ticked reports whether a box of the form is.
func (c *settingsChange) ticked(field string) bool { return c.sent.Get(field) == "1" }

func (c *settingsChange) bad(label, why string) {
	c.errs = append(c.errs, label+": "+why)
}

// set puts a value into an object of the block; nil takes it out.
func (c *settingsChange) set(object, key string, val json.RawMessage) {
	if c.err != nil {
		return
	}
	in := present(keysOf(c.raw)[object])
	if in == nil && val == nil {
		return
	}
	if in, c.err = configure.SetKey(in, key, val); c.err == nil {
		c.raw, c.err = configure.SetKey(c.raw, object, in)
	}
}

func (c *settingsChange) setText(object, key, text string) {
	var val json.RawMessage
	if text != "" {
		val, c.err = configure.Encode(text)
	}
	c.set(object, key, val)
}

// allow adds a capability to those of the block, or takes it out.
func (c *settingsChange) allow(capability string, on bool) {
	var all []string
	_ = json.Unmarshal(keysOf(c.raw)["allow"], &all)
	if c.err != nil || slices.Contains(all, capability) == on {
		return
	}
	if on {
		all = append(all, capability)
	} else {
		all = slices.DeleteFunc(all, func(a string) bool { return a == capability })
	}
	val, err := configure.Encode(all)
	if c.err = err; err == nil {
		c.raw, c.err = configure.SetKey(c.raw, "allow", val)
	}
}

// settle decides about a capability after its fields: it is allowed as soon as
// everything is there, as nothing of it counts before, and no more when it was
// emptied. asks means that the block had everything but did not allow it; then only
// the box in the form does. A plugin that runs keeps the access that it has: false
// tells that the form leaves half of it, or nothing of one that is required.
func (c *settingsChange) settle(n manifest.Need, touched, asks, complete, empty bool) bool {
	capability := n.Capability
	was := c.ref.Allows(capability)
	switch {
	case c.sent == nil:
	case asks:
		if complete && c.ticked("need."+capability+".allow") {
			c.allow(capability, true)
		}
	case !touched:
	case complete:
		c.allow(capability, true)
	case was && c.on && !(empty && n.Optional):
		return false
	case was:
		c.allow(capability, false)
	}
	return true
}

func (h *Handler) sshPart(c *settingsChange, n manifest.Need, set pluginSet, block map[string]json.RawMessage) *sshNeed {
	now := config.PluginSSH{}
	if c.ref.SSH != nil {
		now = *c.ref.SSH
	}
	port := ""
	if now.Port != 0 {
		port = strconv.Itoa(now.Port)
	}
	key := now.IdentityFile
	p := &sshNeed{need: need{Optional: n.Optional}, Networks: strings.Join(now.AllowedCIDRs, "\n"), User: now.User, Port: port, UserHint: n.User}
	p.Allow = c.ticked("need.ssh.allow")
	p.Asks = len(now.AllowedCIDRs) > 0 && now.User != "" && key != "" && !c.ref.Allows(config.CapSSH)
	if n.Port != 0 {
		p.PortHint = strconv.Itoa(n.Port)
	}
	fresh := len(now.AllowedCIDRs) == 0 && key == ""
	networks, newNetworks := c.entered("need.ssh.networks", p.Networks)
	sentKey, newKey := c.entered("need.ssh.key", key)
	user, newUser := c.entered("need.ssh.user", now.User)
	sentPort, newPort := c.entered("need.ssh.port", port)
	user, sentPort = strings.TrimSpace(user), strings.TrimSpace(sentPort)
	// A suggestion that was left as it is counts once something was entered.
	untouched := !newNetworks && !newKey && fresh
	newUser = newUser && !(untouched && now.User == "" && user == n.User)
	newPort = newPort && !(untouched && port == "" && sentPort == p.PortHint)
	list, hadUser, hadNetworks := now.AllowedCIDRs, now.User != "", len(now.AllowedCIDRs) > 0
	if newNetworks {
		p.Networks, list = networks, nil
		for _, one := range strings.FieldsFunc(networks, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
			net, err := netip.ParsePrefix(one)
			if addr, err2 := netip.ParseAddr(one); err != nil && err2 == nil && addr.Zone() == "" {
				one, err = netip.PrefixFrom(addr, addr.BitLen()).String(), nil
			} else if err == nil {
				one = net.String()
			}
			if err != nil {
				p.NetworksError = lang.T("This is not written like a network. Only an example of the notation: "+exampleNet+". You entered: ", "Ez nem hálózat alakú. Csak példa a jelölésre: "+exampleNet+". Ezt írtad be: ") + beginning(project.ShowText(one, 60), 60)
				c.bad(lang.T("Allowed networks", "Engedélyezett hálózatok"), p.NetworksError)
				break
			}
			list = append(list, one)
		}
		var val json.RawMessage
		if len(list) > 0 {
			val, c.err = configure.Encode(list)
		}
		c.set("ssh", "allowedCIDRs", val)
	}
	if newUser {
		p.User = user
		if user != "" && config.ValidSSHTarget("localhost", user) != nil {
			p.UserError = lang.T("This is not a usable user name.", "Ez nem használható felhasználónév.")
			c.bad(lang.T("User", "Felhasználó"), p.UserError)
		}
		now.User = user
		c.setText("ssh", "user", user)
	} else if c.sent.Has("need.ssh.user") {
		p.User = user
	} else if now.User == "" && fresh {
		p.User = n.User // marked as a suggestion
	}
	if newPort {
		p.Port = sentPort
		number, ok := formPort(sentPort)
		if !ok {
			p.PortError = msgPort
			c.bad(lang.T("Port", "Port"), msgPort)
		}
		var val json.RawMessage
		if number != 0 {
			val = json.RawMessage(strconv.Itoa(number))
		}
		c.set("ssh", "port", val)
	} else if c.sent.Has("need.ssh.port") {
		p.Port = sentPort
	} else if port == "" && fresh {
		p.Port = p.PortHint
	}
	choices, err := keyChoices(set.paths, now.IdentityFile)
	if err != nil {
		p.KeysBad = sentence(err)
	}
	p.NoKeys = err == nil && len(choices) == 1
	if newKey {
		if !slices.ContainsFunc(choices, func(k keyChoice) bool { return k.Value == sentKey }) {
			p.KeyError = lang.T("The project has no such key. Choose one of the list.", "A projektnek nincs ilyen SSH kulcsa. Válassz egyet a listából.")
			c.bad(lang.T("SSH key", "SSH kulcs"), p.KeyError)
		}
		key = sentKey
		c.setText("ssh", "identityFile", key)
	}
	for i := range choices {
		choices[i].Selected = choices[i].Value == key
	}
	p.Keys = choices
	p.OfExample = p.NetworksError == "" && ofExample(list)
	complete := len(list) > 0 && now.User != "" && key != ""
	if !c.settle(n, newNetworks || newUser || newPort || newKey, p.Asks, complete, len(list) == 0 && key == "") {
		// What was not there before is not the fault of this form; the rules of the
		// block then have their say.
		for _, f := range []struct {
			emptied bool
			label   string
			err     *string
		}{
			{newNetworks && len(list) == 0 && hadNetworks, lang.T("Allowed networks", "Engedélyezett hálózatok"), &p.NetworksError},
			{newUser && now.User == "" && hadUser, lang.T("User", "Felhasználó"), &p.UserError},
			{newKey && key == "", lang.T("SSH key", "SSH kulcs"), &p.KeyError},
		} {
			if f.emptied && *f.err == "" {
				*f.err = msgWhileOn
				c.bad(f.label, msgWhileOn)
			}
		}
	}
	return p
}

// ofExample reports whether the networks are those that the hint at their field
// has as examples, and no others. Somebody may have taken them for the ones to
// enter; they can be right all the same.
func ofExample(networks []string) bool {
	for _, one := range networks {
		net, err := netip.ParsePrefix(one)
		if err != nil {
			return false
		}
		if s := net.Masked().String(); s != exampleNet && s != exampleServer+"/32" {
			return false
		}
	}
	return len(networks) > 0
}

func fsPart(c *settingsChange, n manifest.Need, set pluginSet) *fsNeed {
	var now []string
	if c.ref.FS != nil {
		now = c.ref.FS.Roots
	}
	p := &fsNeed{need: need{Optional: n.Optional, Asks: len(now) > 0 && !c.ref.Allows(config.CapFS), Allow: c.ticked("need.fs.allow")}, Roots: strings.Join(now, "\n"), Allowed: set.grants.Roots}
	text, touched := c.entered("need.fs.roots", p.Roots)
	if touched {
		p.Roots, now = text, nil
		for line := range strings.SplitSeq(text, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				now = append(now, line)
			}
		}
		var val json.RawMessage
		if len(now) > 0 {
			val, c.err = configure.Encode(now)
			// The rules see it only when the capability is allowed.
			off := false
			ref := config.PluginRef{Name: "x", Enabled: &off, Allow: []string{config.CapFS}, FS: &config.PluginFS{Roots: now}}
			if _, err := project.CheckPlugin(set.paths, set.grants, ref); err != nil {
				p.RootsError = lang.T("A folder is not in a folder that is allowed for the project, or does not exist.", "Az egyik mappa nincs a projekthez engedélyezett mappában, vagy nem létezik.")
				c.bad(lang.T("Folders", "Mappák"), p.RootsError)
			}
		}
		c.set("fs", "roots", val)
	}
	if !c.settle(n, touched, p.Asks, len(now) > 0, len(now) == 0) {
		p.RootsError = msgWhileOn
		c.bad(lang.T("Folders", "Mappák"), msgWhileOn)
	}
	return p
}

func httpPart(c *settingsChange, n manifest.Need, set pluginSet, e project.PluginEntry) *httpNeed {
	now := config.PluginHTTP{}
	if c.ref.HTTP != nil {
		now = *c.ref.HTTP
	}
	p := &httpNeed{need: need{Optional: n.Optional, Asks: now.BaseURL != "" && !c.ref.Allows(config.CapHTTP), Allow: c.ticked("need.http.allow")}, URL: now.BaseURL, Token: n.Token, AddToken: c.ticked("need.http.token")}
	p.AskToken = n.Token && now.BaseURL != "" && now.TokenFile == ""
	text, touched := c.entered("need.http.url", p.URL)
	if touched {
		p.URL = text
		now.BaseURL = strings.TrimSpace(text)
		if now.BaseURL != "" {
			if _, err := now.Base(); err != nil {
				p.URLError = lang.T("The address must start with http:// or https:// and have no user name, password, ? or #.", "A cím http:// vagy https:// kezdetű legyen, felhasználónév, jelszó, ? és # nélkül.")
				c.bad(lang.T("Address of the API", "Az API címe"), p.URLError)
			}
		}
		c.setText("http", "baseURL", now.BaseURL)
	}
	// A plugin that works without a token would stop working with a place for one.
	first := touched && n.Token && (c.ref.HTTP == nil || c.ref.HTTP.BaseURL == "")
	if (first || p.AskToken && p.AddToken) && now.BaseURL != "" && now.TokenFile == "" && c.err == nil {
		var file string
		if file, c.err = project.FreeToken(set.paths, e.Key, set.Entries); c.err == nil {
			c.setText("http", "tokenFile", file)
		}
	}
	if !c.settle(n, touched, p.Asks, now.BaseURL != "", now.BaseURL == "") {
		p.URLError = msgWhileOn
		c.bad(lang.T("Address of the API", "Az API címe"), msgWhileOn)
	}
	return p
}

// addSettings gives the row the form. After a refused one it has what was entered,
// unless the block or the plugin changed: then that could undo the change.
func (h *Handler) addSettings(row *pluginRow, r *http.Request, set pluginSet, e project.PluginEntry) {
	if e.Key == "" || !set.Editable {
		return
	}
	var sent url.Values
	if !safeMethod(r) && row.manifest != nil && r.PostForm.Get("form") == row.manifest.Digest && r.PostForm.Get("digest") == set.Digest && r.PostForm.Get("name") == e.Key {
		sent = r.PostForm
	}
	row.Settings, _, _ = h.settingsOf(set, e, row.manifest, sent)
	row.Settings.Refused = sent != nil // also when only the writing failed
	row.Settings.Broken = row.manifestError
}

// saveSettings writes what was entered in the form into the block.
func (h *Handler) saveSettings(w http.ResponseWriter, r *http.Request, p store.Project) {
	set, e := h.chosenPlugin(w, r, p)
	if e == nil {
		return
	}
	refuse := func(code int, msg string) { h.showPlugins(w, r, p, code, msg) }
	m, _ := project.PluginManifest(set.paths, e.Key)
	if m == nil || m.Digest != r.PostForm.Get("form") {
		if m != nil {
			if _, _, err := project.ParsePluginBlock(string(e.Raw)); err != nil {
				refuse(http.StatusBadRequest, err.Error())
				return
			}
		}
		refuse(http.StatusConflict, msgFormChanged)
		return
	}
	f, raw, errs := h.settingsOf(set, *e, m, r.PostForm)
	if f.Blocked != "" {
		refuse(http.StatusBadRequest, f.Blocked)
		return
	}
	if len(errs) > 0 {
		refuse(http.StatusBadRequest, lang.T("Nothing was saved yet. ", "Még semmi nem lett elmentve. ")+strings.Join(errs[:min(len(errs), 5)], " "))
		return
	}
	if !bytes.Equal(raw, e.Raw) {
		raw, ref, err := project.ParsePluginBlock(string(raw))
		if err == nil {
			err = h.checkBlock(set, pluginFormPage{Edit: true, Name: e.Key}, ref, e.Ref.Git)
		}
		if err != nil {
			refuse(http.StatusBadRequest, fmt.Sprint(lang.T("Nothing was saved yet. ", "Még semmi nem lett elmentve. "), err))
			return
		}
		if !h.editFile(set.paths, set.Digest, r.PostForm.Get("digest"), func(file *configure.File) error {
			if file.SetPlugin(e.Key, raw) != nil {
				return formError(lang.T("The plugin's block cannot be saved.", "A plugin blokkja nem menthető."))
			}
			return nil
		}, refuse) {
			return
		}
		h.auditPlugin(r, p, "plugin edit", e.Name, "", "ok")
		h.refresh(p.ID)
	}
	doneAt(w, r, "/projects/"+p.ID+"/plugins", "saved", "name", e.Name)
}

// lacks tells what keeps a plugin that is off from being tried with the block ref,
// "" for nothing. Its code need not run for that. A value that is not as the file
// describes it does not: the file can be wrong, so the trial decides.
func (h *Handler) lacks(p store.Project, name string, ref config.PluginRef) string {
	paths, err := h.d.Manager.Paths(p.ID)
	if err != nil {
		return ""
	}
	m, _ := project.PluginManifest(paths, name)
	if missing := project.MissingSettings(m, ref); missing != "" {
		return ended(missing)
	}
	return ""
}

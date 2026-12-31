package project

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/manifest"
)

// Words returns a text of a plugin.json for the pages.
func Words(t manifest.Text) string {
	if t.English == t.Hungarian {
		return t.English
	}
	return lang.T(t.English, t.Hungarian)
}

func manifestError(m *manifest.Manifest, err error) (*manifest.Manifest, error) {
	if p := (*manifest.Problem)(nil); errors.As(err, &p) {
		err = errors.New(Words(manifest.Text(*p)))
	}
	return m, err
}

// PluginManifest reads the plugin.json of an installed plugin, nil without one.
// name need not be checked. The error tells why the file cannot be used, and is
// safe to show; the plugin loads all the same.
func PluginManifest(p Paths, name string) (*manifest.Manifest, error) {
	if (config.PluginRef{Name: name}).Validate() != nil {
		return nil, nil
	}
	dir, err := p.openPlugins(false)
	if err != nil {
		return nil, nil // what is wrong with the folder is told elsewhere
	}
	defer dir.Close()
	if st, err := dir.Lstat(name + ".lua"); err == nil && st.Mode().IsRegular() {
		return nil, nil // it comes before the folder
	}
	folder, err := openDir(dir, name, false)
	if err != nil {
		return nil, nil
	}
	defer folder.Close()
	return manifestError(manifest.Read(folder))
}

// ManifestIn does the same for files that are not installed yet.
func ManifestIn(folder string) (*manifest.Manifest, error) {
	return manifestError(manifest.ReadDir(folder))
}

// NeedName is what a capability is called on the pages.
func NeedName(capability string) string {
	switch capability {
	case config.CapSSH:
		return lang.T("SSH access", "SSH hozzáférés")
	case config.CapFS:
		return lang.T("folders", "mappák")
	}
	return lang.T("the address of the API", "az API címe")
}

// maxNamed is how many settings a message names.
const maxNamed = 10

func named(names []string) string {
	more := ""
	if n := len(names) - maxNamed; n > 0 {
		names = names[:maxNamed]
		more = lang.T(" and "+strconv.Itoa(n)+" more", " és még "+strconv.Itoa(n))
	}
	return strings.Join(names, ", ") + more
}

// OptionName is what an option is called on the pages: its title, with the name
// that the block has for it.
func OptionName(o manifest.Option) string {
	const most = 60
	title := Words(manifest.Text{English: manifest.Clean(o.Title.English, most), Hungarian: manifest.Clean(o.Title.Hungarian, most)})
	if title == "" || title == o.Name {
		return o.Name
	}
	return title + " (" + o.Name + ")"
}

// lackOf names a capability that the block does not allow, with what it still needs
// for that.
func lackOf(capability string, r config.PluginRef) string {
	var parts []string
	there := false
	part := func(has bool, name string) {
		if there = there || has; !has {
			parts = append(parts, name)
		}
	}
	switch capability {
	case config.CapSSH:
		s := config.PluginSSH{}
		if r.SSH != nil {
			s = *r.SSH
		}
		part(len(s.AllowedCIDRs) > 0, lang.T("allowed networks", "engedélyezett hálózatok"))
		part(s.User != "", lang.T("user", "felhasználó"))
		part(s.IdentityFile != "", lang.T("SSH key", "SSH kulcs"))
	case config.CapFS:
		there = r.FS != nil && len(r.FS.Roots) > 0
	case config.CapHTTP:
		there = r.HTTP != nil && r.HTTP.BaseURL != ""
	}
	name := NeedName(capability)
	switch {
	case !there:
		return name
	case len(parts) == 0:
		return name + lang.T(" (not allowed)", " (nincs engedélyezve)")
	}
	return name + " (" + strings.Join(parts, ", ") + ")"
}

// MissingSettings tells which settings the block lacks that the plugin calls
// required, "" for none.
func MissingSettings(m *manifest.Manifest, r config.PluginRef) string {
	if m == nil {
		return ""
	}
	names := titled(m, m.Missing(r.Opts))
	for _, n := range m.Needs {
		if !n.Optional && !r.Allows(n.Capability) {
			names = append(names, lackOf(n.Capability, r))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return lang.Count(len(names), "required setting is missing: ", "required settings are missing: ", "kötelező beállítás hiányzik: ") + named(names)
}

// UnfitSettings tells which options of the block are not as the plugin describes
// them, "" for none.
func UnfitSettings(m *manifest.Manifest, r config.PluginRef) string {
	var names []string
	for _, u := range m.Unfit(r.Opts) {
		names = append(names, u.Name)
	}
	if len(names) == 0 {
		return ""
	}
	return lang.Count(len(names), "setting does not have a fitting value: ", "settings do not have a fitting value: ", "beállítás értéke nem megfelelő: ") + named(titled(m, names))
}

// titled turns names of options, in the order of the file, into those of the pages.
func titled(m *manifest.Manifest, names []string) (out []string) {
	for _, o := range m.Options {
		if slices.Contains(names, o.Name) {
			out = append(out, OptionName(o))
		}
	}
	return out
}

// FreeToken finds a name for the token of the plugin at which nothing is yet: a
// token that is there belongs to another plugin, or to one that is gone.
func FreeToken(p Paths, plugin string, entries []PluginEntry) (file string, err error) {
	base := plugin[:min(len(plugin), maxKeyName-3)]
	for i := 1; i < 100; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		if slices.ContainsFunc(entries, func(e PluginEntry) bool {
			return namesCA(e.Ref, name) || e.Ref.HTTP != nil && strings.EqualFold(e.Ref.HTTP.TokenFile, secretFolder+name)
		}) {
			continue
		}
		dir, err := p.openSecrets(false)
		if errors.Is(err, os.ErrNotExist) {
			return secretFolder + name, nil
		}
		if err != nil {
			return "", err
		}
		_, err = dir.Lstat(name)
		dir.Close()
		if errors.Is(err, os.ErrNotExist) {
			return secretFolder + name, nil
		}
	}
	return "", errSecretDir
}

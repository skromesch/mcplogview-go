package configure

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// field is one key of a JSON object, kept in file order.
type field struct {
	key string
	val json.RawMessage
}

// decodeObject reads a JSON object keeping its key order.
func decodeObject(raw json.RawMessage) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object")
	}
	var out []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, field{t.(string), v})
	}
	return out, nil
}

// Encode is json.Marshal, but leaves <, > and & as they are: people read the file.
func Encode(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func encodeObject(fields []field) json.RawMessage {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := Encode(f.key) // a string has no error
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(f.val)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// SetKey sets a key of a JSON object in its place, or adds it at the end. Without
// a val it takes the key out. The rest stays as it is, in its order; obj may be nil.
func SetKey(obj json.RawMessage, key string, val json.RawMessage) (json.RawMessage, error) {
	if obj == nil {
		obj = json.RawMessage("{}")
	}
	fields, err := decodeObject(obj)
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(fields, func(f field) bool { return f.key == key })
	switch {
	case val == nil:
		fields = slices.DeleteFunc(fields, func(f field) bool { return f.key == key })
	case at < 0:
		fields = append(fields, field{key, val})
	default:
		fields[at].val = val
	}
	return encodeObject(fields), nil
}

// pluginObjects returns the "plugins" array, each entry with its keys in order.
func (f *File) pluginObjects() ([][]field, error) {
	raw, ok := f.raw["plugins"]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("parse plugins in %s: %w", f.Path, err)
	}
	out := make([][]field, 0, len(items))
	for _, it := range items {
		obj, err := decodeObject(it)
		if err != nil {
			return nil, fmt.Errorf("parse plugins in %s: %w", f.Path, err)
		}
		out = append(out, obj)
	}
	return out, nil
}

// PluginState is a configured plugin's name and on/off switch.
type PluginState struct {
	Name    string
	Enabled bool
}

// Plugins lists the plugins configured in the file, in file order.
func (f *File) Plugins() ([]PluginState, error) {
	objs, err := f.pluginObjects()
	if err != nil {
		return nil, err
	}
	out := make([]PluginState, 0, len(objs))
	for _, obj := range objs {
		p := PluginState{Enabled: true}
		for _, fl := range obj {
			switch fl.key {
			case "name":
				_ = json.Unmarshal(fl.val, &p.Name)
			case "enabled":
				var b bool
				if json.Unmarshal(fl.val, &b) == nil {
					p.Enabled = b
				}
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// HasPlugin reports whether a plugin with that name is configured.
func (f *File) HasPlugin(name string) bool {
	ps, _ := f.Plugins()
	for _, p := range ps {
		if p.Name == name {
			return true
		}
	}
	return false
}

// SetPluginEnabled switches a plugin on or off. Every other key of the plugin
// entry stays as it is, in its order; an existing "enabled" key is updated in
// place, and a missing one is only added when switching off.
func (f *File) SetPluginEnabled(name string, enabled bool) error {
	objs, err := f.pluginObjects()
	if err != nil {
		return err
	}
	found := false
	for i, obj := range objs {
		var n string
		for _, fl := range obj {
			if fl.key == "name" {
				_ = json.Unmarshal(fl.val, &n)
			}
		}
		if n != name {
			continue
		}
		found = true
		val := json.RawMessage(fmt.Sprint(enabled))
		set := false
		for j := range obj {
			if obj[j].key == "enabled" {
				obj[j].val, set = val, true
			}
		}
		if !set && !enabled {
			objs[i] = append(obj, field{"enabled", val})
		}
	}
	if !found {
		return fmt.Errorf("no plugin named %q", name)
	}
	items := make([]json.RawMessage, len(objs))
	for i, obj := range objs {
		items[i] = encodeObject(obj)
	}
	b, err := Encode(items)
	if err != nil {
		return err
	}
	f.raw["plugins"] = b
	return nil
}

// pluginName returns the string value of the last "name" key of a plugin entry.
func pluginName(obj []field) (string, bool) {
	name, ok := "", false
	for _, fl := range obj {
		if fl.key == "name" {
			var n string
			ok = json.Unmarshal(fl.val, &n) == nil
			name = n
		}
	}
	return name, ok
}

// pluginItems returns the entries of the "plugins" array as written.
func (f *File) pluginItems() ([]json.RawMessage, error) {
	raw, ok := f.raw["plugins"]
	if !ok {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("parse plugins in %s: %w", f.Path, err)
	}
	return items, nil
}

func (f *File) storePluginItems(items []json.RawMessage) error {
	if items == nil {
		items = []json.RawMessage{}
	}
	b, err := Encode(items)
	if err != nil {
		return err
	}
	f.raw["plugins"] = b
	return nil
}

// SetPlugin adds a plugin entry or replaces the one with that name in place.
// block must be a JSON object whose "name" is name; the other entries keep
// their order and content.
func (f *File) SetPlugin(name string, block json.RawMessage) error {
	obj, err := decodeObject(block)
	if err != nil {
		return fmt.Errorf("plugin %q: %w", name, err)
	}
	if n, ok := pluginName(obj); !ok || n != name {
		return fmt.Errorf("plugin block must have the name %q", name)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, block); err != nil {
		return fmt.Errorf("plugin %q: %w", name, err)
	}
	items, err := f.pluginItems()
	if err != nil {
		return err
	}
	for i, it := range items {
		o, err := decodeObject(it)
		if err != nil {
			return fmt.Errorf("parse plugins in %s: %w", f.Path, err)
		}
		if n, _ := pluginName(o); n == name {
			items[i] = compact.Bytes()
			return f.storePluginItems(items)
		}
	}
	return f.storePluginItems(append(items, compact.Bytes()))
}

// SetPluginGit sets where the plugin with that name comes from. Its other keys
// stay as they are; an empty ref or subdir is left out.
func (f *File) SetPluginGit(name, git, ref, subdir string) error {
	items, err := f.pluginItems()
	if err != nil {
		return err
	}
	for i, it := range items {
		o, err := decodeObject(it)
		if err != nil {
			return fmt.Errorf("parse plugins in %s: %w", f.Path, err)
		}
		if n, _ := pluginName(o); n != name {
			continue
		}
		for _, c := range [][2]string{{"git", git}, {"ref", ref}, {"subdir", subdir}} {
			at := slices.IndexFunc(o, func(fl field) bool { return fl.key == c[0] })
			val, err := Encode(c[1])
			switch {
			case err != nil:
				return err
			case c[1] == "":
				o = slices.DeleteFunc(o, func(fl field) bool { return fl.key == c[0] })
			case at < 0:
				o = append(o, field{c[0], val})
			default:
				o[at].val = val
			}
		}
		items[i] = encodeObject(o)
		return f.storePluginItems(items)
	}
	return fmt.Errorf("no plugin named %q", name)
}

// RemovePlugin deletes the plugin entry with that name.
func (f *File) RemovePlugin(name string) error {
	items, err := f.pluginItems()
	if err != nil {
		return err
	}
	for i, it := range items {
		o, err := decodeObject(it)
		if err != nil {
			return fmt.Errorf("parse plugins in %s: %w", f.Path, err)
		}
		if n, _ := pluginName(o); n == name {
			return f.storePluginItems(append(items[:i], items[i+1:]...))
		}
	}
	return fmt.Errorf("no plugin named %q", name)
}

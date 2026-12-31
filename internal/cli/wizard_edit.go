package cli

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"charm.land/huh/v2"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/configure"
	"github.com/skromesch/mcplogview-go/internal/logs"
)

// maxMenuSources is how many sources the main menu lists one by one.
const maxMenuSources = 12

func sourceLine(s config.Source) string {
	return fmt.Sprintf("%s %-18s %-7s %s", map[bool]string{false: "[x]", true: "[ ]"}[s.Disabled], s.ID, s.Type, Describe(s))
}

// printSources shows the sources above the main menu, or only how many there
// are when the list would push the menu off the screen.
func (w *wizard) printSources() {
	n := len(w.file.Sources)
	switch {
	case n == 0:
		w.ui.printf("  (no sources yet)\n")
	case n <= maxMenuSources:
		for _, s := range w.file.Sources {
			w.ui.printf("  %s\n", sourceLine(s))
		}
	default:
		on, kinds := 0, map[string]int{}
		for _, s := range w.file.Sources {
			if !s.Disabled {
				on++
			}
			kinds[s.Type]++
		}
		var parts []string
		for _, k := range []string{config.SourceLocal, config.SourceSSH, config.SourceDocker} {
			if kinds[k] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", kinds[k], k))
			}
		}
		w.ui.printf("  %d sources (%s), %d on, %d off\n", n, strings.Join(parts, ", "), on, n-on)
	}
}

// pickSource asks for one of the configured sources; long lists can be filtered.
func (w *wizard) pickSource(title string) (string, error) {
	opts := make([]choice, 0, len(w.file.Sources)+1)
	for _, s := range w.file.Sources {
		opts = append(opts, choice{sourceLine(s), "id:" + s.ID})
	}
	opts = append(opts, choice{"« back to menu", "back"})
	v, err := w.ui.selectOne(title, "just type to filter (id, type, host, path); enter to choose", opts, true)
	if err != nil {
		return "", err
	}
	if v == "back" {
		return "", errBack
	}
	return strings.TrimPrefix(v, "id:"), nil
}

// editSource changes fields of a source on a copy until the user saves it.
func (w *wizard) editSource() error {
	id, err := w.pickSource("View or edit which source?")
	if err != nil {
		return err
	}
	old := w.file.Sources[w.file.Find(id)]
	src := old
	for {
		v, err := w.ui.selectOne(fmt.Sprintf("Source %q: what do you want to change?", id),
			"Nothing is saved before you choose save; Ctrl+C here drops the changes", editChoices(src, src != old), false)
		if err != nil {
			return err
		}
		switch v {
		case "back":
			if src != old {
				w.ui.printf("(changes dropped)\n")
			}
			return errBack
		case "save":
			done, err := w.saveEdited(old, src)
			if err != nil || done {
				return err
			}
		default:
			next := src
			err := w.editField(&next, v, id)
			switch {
			case errors.Is(err, errBack), errors.Is(err, huh.ErrUserAborted):
				// only this field: the other changes stay
			case err != nil:
				return err
			default:
				src = next
			}
		}
	}
}

// editChoices lists the fields that apply to the source with their values.
func editChoices(s config.Source, changed bool) []choice {
	var opts []choice
	field := func(name, value, key string) {
		if value == "" {
			value = "(empty)"
		}
		opts = append(opts, choice{fmt.Sprintf("%-14s %s", name, value), key})
	}
	if s.Type == config.SourceDocker {
		field("Container", s.Container, "container")
	} else {
		field("Log file", s.Path, "path")
	}
	if s.Remote() {
		port := ""
		if s.Port != 0 {
			port = strconv.Itoa(s.Port)
		}
		field("Host", s.Host, "host")
		field("User", s.User, "user")
		field("Port", port, "port")
		field("Key file", s.IdentityFile, "key")
		field("Verify host", map[bool]string{false: "no", true: "yes, the host key must be known"}[s.StrictHostKeyChecking], "strict")
	}
	field("Source id", s.ID, "id")
	field("Label", s.Label, "label")
	field("Description", s.Description, "description")
	field("Hint", s.Hint, "hint")
	field("Switched", map[bool]string{false: "on", true: "off"}[s.Disabled], "disabled")
	if changed {
		return append(opts, choice{"Save the changes", "save"}, choice{"« back to menu without saving", "back"})
	}
	return append(opts, choice{"« back to menu", "back"})
}

func (w *wizard) editField(s *config.Source, field, oldID string) (err error) {
	switch field {
	case "path":
		s.Path, err = w.editPath(*s)
	case "container":
		s.Container, err = w.pickContainer(expand(*s, w.baseDir()))
	case "host":
		s.Host, err = w.ui.input("Host (name, IP or alias from ~/.ssh/config)", s.Host, required("host"))
	case "user":
		if s.Type == config.SourceSSH {
			s.User, err = w.ui.input("User", s.User, required("user"))
		} else {
			s.User, err = w.optional("User", s.User)
		}
	case "port":
		s.Port, err = w.editPort(*s)
	case "key":
		if s.Type == config.SourceSSH {
			s.IdentityFile, err = w.ui.input("Private key file", s.IdentityFile, required("key file"))
		} else {
			s.IdentityFile, err = w.optional("Private key file", s.IdentityFile)
		}
	case "strict":
		s.StrictHostKeyChecking = !s.StrictHostKeyChecking
	case "id":
		s.ID, err = w.askID("Source id (used by agents)", s.ID, oldID)
	case "label":
		s.Label, err = w.ui.input("Label (human readable name)", s.Label, required("label"))
	case "description":
		s.Description, err = w.optional("Description", s.Description)
	case "hint":
		s.Hint, err = w.optional("Hint for the agent", s.Hint)
	case "disabled":
		s.Disabled = !s.Disabled
	}
	return err
}

// optional asks for a value that may be empty. Plain prompts take an empty
// answer as "keep it", so "-" clears the value in both modes.
func (w *wizard) optional(name, cur string) (string, error) {
	title := name + " (optional)"
	if cur != "" {
		title = name + ` (optional, "-" clears it)`
	}
	v, err := w.ui.input(title, cur, nil)
	if v == "-" {
		v = ""
	}
	return v, err
}

func (w *wizard) editPort(s config.Source) (int, error) {
	title, def := "Port", ""
	if s.Port != 0 {
		def = strconv.Itoa(s.Port)
	}
	if s.Type == config.SourceDocker {
		title = "Port (0 = let ssh decide)"
	}
	v, err := w.ui.input(title, def, func(v string) error {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err == nil && n == 0 && s.Type == config.SourceDocker {
			return nil
		}
		if err != nil || n < 1 || n > 65535 {
			return errors.New("port must be 1-65535")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

func (w *wizard) editPath(s config.Source) (string, error) {
	v, err := w.ui.selectOne("Log file: "+s.Path, "", []choice{
		{"Browse, starting in its folder", "browse"},
		{"Type the path", "type"},
		{"« back", "back"},
	}, false)
	if err != nil {
		return "", err
	}
	switch v {
	case "browse":
		loc := expand(s, w.baseDir())
		if s.Remote() {
			return w.browseFrom(loc, path.Dir(loc.Path))
		}
		return w.browseFrom(loc, filepath.Dir(loc.Path))
	case "type":
		return w.ui.input("Path of the log file", s.Path, required("path"))
	}
	return "", errBack
}

// saveEdited checks and writes the edited source; false means keep editing.
func (w *wizard) saveEdited(old, src config.Source) (bool, error) {
	src = configure.Normalize(src)
	if err := src.Validate(); err != nil {
		w.ui.printf("✗ %v\n", err)
		return false, nil
	}
	if reads(src) != reads(old) {
		ok, err := w.probe(src, "Save the changes anyway?")
		if err != nil || !ok {
			return false, err
		}
	}
	if err := w.file.Update(old.ID, src); err != nil {
		w.ui.printf("✗ %v\n", err)
		return false, nil
	}
	if err := w.save(); err != nil {
		return false, err
	}
	w.ui.printf("✓ saved %s to %s. A running mcplogview picks this up within a few seconds.\n", src.ID, w.file.Path)
	if src.ID != old.ID {
		w.ui.printf("  The id was %s: rename its skill file (%s.md), if there is one.\n", old.ID, old.ID)
	}
	return true, nil
}

// reads keeps the part of a source that decides what is read, and from where.
func reads(s config.Source) config.Source {
	s.ID, s.Label, s.Description, s.Hint, s.Disabled = "", "", "", "", false
	return s
}

// probe reads the source once and, when that fails, asks whether to go on.
func (w *wizard) probe(src config.Source, question string) (bool, error) {
	w.ui.printf("\nChecking %s ...\n", Describe(src))
	if err := logs.Probe(expand(src, w.baseDir())); err != nil {
		w.ui.printf("✗ %v\n", err)
		return w.ui.confirm(question, false)
	}
	w.ui.printf("✓ reachable and readable\n")
	return true, nil
}

// baseDir is what relative paths in the edited file refer to.
func (w *wizard) baseDir() string { return filepath.Dir(w.file.Path) }

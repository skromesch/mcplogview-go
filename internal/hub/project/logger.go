package project

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/plugin"
	"github.com/skromesch/mcplogview-go/internal/serverlog"
)

var (
	errFailed = errors.New("failed")
	errLoad   = errors.New("failed in the plugin's code or while reading it")
)

// pluginErrors are the load errors that never have a text of the plugin.
var pluginErrors = []struct {
	kind error
	msg  string // for Status
}{
	{plugin.ErrPluginMissing, lang.T("The plugin's file was not found in the plugins folder.", "A plugin fájlja nem található a plugins mappában.")},
	{plugin.ErrAPIVersion, lang.T("The plugin's api_version is not supported.", "A plugin api_version értéke nem támogatott.")},
	{plugin.ErrTimeout, lang.T("Loading the plugin took too long.", "A plugin betöltése túllépte az időkorlátot.")},
	{plugin.ErrInstances, lang.T("The instances of the plugin did not all register the same.", "A plugin példányai nem ugyanazt regisztrálták.")},
}

// loadFailure reduces a plugin's load error, which may quote its options or
// log content, to a fixed text for the log and one for Status.
func loadFailure(err error) (log error, status string) {
	for _, e := range pluginErrors {
		if errors.Is(err, e.kind) {
			return e.kind, e.msg
		}
	}
	if taken := (*plugin.TakenError)(nil); errors.As(err, &taken) {
		return takenID(taken)
	}
	return errLoad, lang.T("Loading the plugin stopped with an error.", "A plugin betöltése hibával leállt.")
}

// takenID tells which id is taken and by what. Neither text has anything of
// the plugin's code: only ids and names that the host checked.
func takenID(e *plugin.TakenError) (log error, status string) {
	what, name := "source id", lang.T("Source ID", "forrásazonosító")
	if e.What == "tool" {
		what, name = "tool name", lang.T("Tool name", "toolnév")
	}
	by, who := "a source of the project", lang.T("The project already has a source of its own with this ID, which holds the ID even when switched off.", "A projektnek már van ilyen azonosítójú saját forrása, és az kikapcsolva is foglalja.")
	switch e.By.Kind {
	case plugin.OwnerPlugin:
		by, who = "the plugin "+e.By.Name, lang.T("Another plugin already uses it: ", "Ezt már egy másik plugin használja: ")+e.By.Name+"."
	case plugin.OwnerBuiltin:
		by, who = "a built-in tool", lang.T("This is a built-in tool of the hub.", "Ez a hub egyik beépített toolja.")
	}
	return fmt.Errorf("the %s %q is taken by %s", what, e.ID, by), fmt.Sprintf(lang.T("%[1]s taken: %[2]s. %[3]s", "Foglalt %[1]s: %[2]s. %[3]s"), name, e.ID, who)
}

var (
	// callArgs is where the caller's input starts in a "tool=" message.
	callArgs = regexp.MustCompile(` (sourceId|parent)=(?s:.*)$`)
	// pluginLoaded is the plugin host's own info message; every other one
	// starting with "plugin " is text a plugin wrote with mcp.log.
	pluginLoaded = regexp.MustCompile(`^plugin [a-z0-9_-]+: loaded \(\d+ sources, \d+ tools\)$`)
)

// projectLogger writes one project's messages to the hub's log. Arguments of
// calls and log content never get there: they are cut from the messages about
// tool calls, together with the error texts and whatever plugins log, which
// may quote them.
type projectLogger struct {
	id  string
	log serverlog.Logger
}

func (l projectLogger) Info(msg string) {
	if strings.HasPrefix(msg, "plugin ") && !pluginLoaded.MatchString(msg) {
		return
	}
	l.log.Info(l.line(msg))
}

func (l projectLogger) Error(msg string, err error) {
	switch {
	case strings.HasPrefix(msg, "plugin ") && strings.HasSuffix(msg, ": load failed"):
		err, _ = loadFailure(err)
	case strings.HasPrefix(msg, "tool="), strings.HasPrefix(msg, "plugin "):
		err = errFailed
	case err == nil:
		err = errors.New("unknown")
	default:
		err = errors.New(oneLine(err.Error()))
	}
	l.log.Error(l.line(msg), err)
}

// Close does nothing: the log belongs to the hub.
func (l projectLogger) Close() {}

func (l projectLogger) line(msg string) string {
	if strings.HasPrefix(msg, "tool=") {
		msg = callArgs.ReplaceAllString(msg, "")
	}
	return "project=" + l.id + " " + oneLine(msg)
}

func oneLine(s string) string { return strings.Join(strings.FieldsFunc(s, isLineEnd), " ") }

func isLineEnd(r rune) bool { return r == '\n' || r == '\r' }

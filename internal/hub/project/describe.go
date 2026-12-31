package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skromesch/mcplogview-go/internal/config"
	"github.com/skromesch/mcplogview-go/internal/hub/lang"
	"github.com/skromesch/mcplogview-go/internal/manifest"
)

// MaxDescription is how many characters the description of a plugin may have.
const MaxDescription = 500

// keyDescription is a field of a plugin block that only the hub reads: a text
// for people about what the plugin does. It is not in config.PluginRef, so that
// a change of it restarts no plugin and a bad one stops none.
const keyDescription = "description"

// pluginKeys are the known keys of a plugin block.
var pluginKeys = slices.Insert(jsonKeys(config.PluginRef{}), 1, keyDescription)

// blockDescription returns the description as written. ok is false for one that
// is no text.
func blockDescription(block json.RawMessage) (text string, ok bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(block, &obj) != nil || obj[keyDescription] == nil {
		return "", true
	}
	if json.Unmarshal(obj[keyDescription], &text) != nil {
		return "", false
	}
	return text, true
}

// CheckDescription checks the description in a plugin block that somebody
// typed.
func CheckDescription(block json.RawMessage) error {
	text, ok := blockDescription(block)
	if !ok {
		return errors.New(lang.T("The field “description” has a value of the wrong type.", "A(z) „description” mező értéke nem megfelelő típusú."))
	}
	if utf8.RuneCountInString(text) > MaxDescription {
		return fmt.Errorf(lang.T("The description can have at most %[1]d characters.", "A leírás (description) legfeljebb %[1]d karakter lehet."), MaxDescription)
	}
	return nil
}

// ShowText makes a text safe to show that the author of a plugin wrote, with up
// to limit characters.
func ShowText(s string, limit int) string { return manifest.Clean(s, limit) }

// Hides tells whether s has characters that do not show in a browser.
func Hides(s string) bool { return manifest.Hides(s) }

// showDescription is ShowText for the one paragraph that a description is.
func showDescription(block json.RawMessage) string {
	text, _ := blockDescription(block)
	return ShowText(strings.Join(strings.Fields(text), " "), MaxDescription)
}

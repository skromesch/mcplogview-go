package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func httpPlugin(base string) PluginRef {
	return PluginRef{Name: "api", Allow: []string{CapHTTP}, HTTP: &PluginHTTP{BaseURL: base}}
}

func TestPluginHTTPValidation(t *testing.T) {
	for _, base := range []string{"https://api.example", "https://api.example/", "http://10.0.0.5:8080/v1", "https://api.example/a%20b/v1/", "http://[::1]:80/x"} {
		if err := httpPlugin(base).Validate(); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	for _, base := range []string{
		"", "api.example/v1", "//api.example", "ftp://api.example", "file:///etc/passwd", "https://", "https:///v1", "https://:443/v1", "https:api.example",
		"https://me:SECRET@api.example", "https://SECRET@api.example/v1", "https://@api.example", "https://api.example?x=SECRET", "https://api.example/v1?", "https://api.example/#", "https://api.example/v1#SECRET",
		"https://api.example/v1/../SECRET", "https://api.example/%2e%2e/x", "https://api.example/./x", `https://api.example/a\b`, "https://api.example/a%5cb", "https://api.example/a%00", "https://api.example/a\nb",
		"https://api.example:0", "https://api.example:70000", "https://api.example:SECRET", "https://api.example/%zzSECRET", " https://api.example",
	} {
		err := httpPlugin(base).Validate()
		if err == nil {
			t.Errorf("%q was accepted", base)
		} else if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "api.example") {
			t.Errorf("%q: the error quotes it: %v", base, err)
		}
	}
	p := httpPlugin("https://api.example")
	p.HTTP = nil
	if p.Validate() == nil {
		t.Error("allowed without a block")
	}
}

func TestPluginHTTPPaths(t *testing.T) {
	base := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	cfg := Defaults()
	p := httpPlugin("https://api.example")
	p.HTTP.TokenFile, p.HTTP.CAFile = "secrets/token", "~/ca.pem"
	cfg.Plugins = []PluginRef{p, httpPlugin("https://api.example")}
	cfg.Plugins[1].Name = "open"
	if err := cfg.Finalize(base); err != nil {
		t.Fatal(err)
	}
	if h := cfg.Plugins[0].HTTP; h.TokenFile != filepath.Join(base, "secrets", "token") || h.CAFile != filepath.Join(home, "ca.pem") {
		t.Errorf("%+v", h)
	}
	if h := cfg.Plugins[1].HTTP; h.TokenFile != "" || h.CAFile != "" {
		t.Errorf("%+v", h)
	}
}

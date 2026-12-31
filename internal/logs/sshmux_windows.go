//go:build windows

package logs

// PrepareMuxDir never multiplexes on Windows.
func PrepareMuxDir(string) string { return "" }

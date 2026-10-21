// Package capsolverext resolves the unpacked CapSolver browser extension
// dir (~/.autoApiKeys/extensions/capsolver) for the --load-extension
// failover path. The extension itself is downloaded once out-of-band
// (Chrome Web Store, id pgojnojmmhpofjgdmaebadhbmmhndpbb); this package
// only resolves + validates the dir. Absent dir = API-only, never fatal.
package capsolverext

import (
	"fmt"
	"os"
	"path/filepath"
)

// Dir returns the unpacked extension dir if present and valid (has a
// manifest.json), else an error explaining how to install it.
func Dir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".autoApiKeys", "extensions", "capsolver")
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("not installed at %s (download the CapSolver extension from the Chrome Web Store and unpack it there)", dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		return "", fmt.Errorf("no manifest.json in %s (unpack the extension zip there)", dir)
	}
	return dir, nil
}

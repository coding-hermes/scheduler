package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// resolveFederationConfigPath returns the root TOML path the federation boot
// arm should read. An explicit --config always wins; on a bare first run the
// historical fleet config location is the fallback, so the boot diagnostic
// names a real candidate instead of the empty string that produced the
// doubled "stat : stat :" fragment (SCHED-GAP-17015).
func resolveFederationConfigPath(configFile string) (path string, explicit bool) {
	if configFile != "" {
		return configFile, true
	}
	return filepath.Join(os.Getenv("HOME"), ".hermes", "fleet.toml"), false
}

// federationConfigUnavailableLine formats the federation boot diagnostic when
// the root config could not be loaded. A missing default is normal on a fresh
// host: report it at ordinary INFO level and name the path. A missing explicit
// --config is an operator mistake and stays a DENY-ALL error, but still names
// the path exactly once (the loader returns the os.PathError unwrapped).
func federationConfigUnavailableLine(path string, explicit bool, err error) string {
	if !explicit && errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("FEDERATION: no config file at %s; federation deny-all by default", path)
	}
	return fmt.Sprintf("FEDERATION: read policy DENY-ALL (%v)", err)
}

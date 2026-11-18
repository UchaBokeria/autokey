package stealth

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BuildMaster builds a trimmed, secret-free profile master from a live
// Chrome profile for automation runs. Keeps the trust signals a fresh
// temp profile lacks (and that risk engines score): History, HSTS
// transport state, extension install records (CapSolver ONLY — all other
// extensions are stripped, see slimExtensions), the Variations/field-trial
// seed in Local State, GPU/WebGL residue, first-run/completed-onboarding
// markers, favicons/bookmarks.
//
// Drops: all cookies/sessions (top-level + Default), Singleton locks,
// cache blobs (Cache, Code Cache, GPUCache, Dawn*), crash dumps,
// Service Worker caches. Secrets stay out: the solver extension's
// LevelDB storage is reset (any stored key wiped); per-run offline
// seeding (SeedExtensionKeys) provides the key into the RUN COPY.
//
// The master is read-only: runs pass it as -profile with -profile-copy.
func BuildMaster(src, dst, solverExtID string) error {
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return fmt.Errorf("source profile %s: not a dir", src)
	}
	_ = os.RemoveAll(dst)
	if err := copyDirFiltered(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return fmt.Errorf("copy: %w", err)
	}
	// Singleton locks (stale = Chrome refuses to boot the copy).
	for _, n := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		_ = os.Remove(filepath.Join(dst, n))
		_ = os.Remove(filepath.Join(dst, "Default", n))
	}
	// Cookies/sessions: the copy must never resume the user's logins.
	for _, n := range []string{"Cookies", "Cookies-journal", "Extension Cookies", "Extension Cookies-journal"} {
		_ = os.Remove(filepath.Join(dst, n))
		_ = os.Remove(filepath.Join(dst, "Default", n))
	}
	// Crash/serviceworker residue that bloats or wedges copies.
	for _, n := range []string{"Crashpad", "Service Worker", "Session Storage", "SessionStorage", "SessionStorage-wal"} {
		_ = os.RemoveAll(filepath.Join(dst, "Default", n))
	}
	// Slim extensions: CapSolver ONLY. User extensions (Claude, ChatGPT,
	// ZeroOmega, Plasma, etc.) eat RAM per run-copy and add fingerprint
	// surface; verified live the flow needs only the solver. Chrome
	// built-ins (component extensions under /opt) are prefs-only and stay
	// untouched — only Default/Extensions dirs + their prefs records go.
	if err := slimExtensions(dst, solverExtID); err != nil {
		_ = os.RemoveAll(dst)
		return fmt.Errorf("slim extensions: %w", err)
	}
	// Solver extension storage: wipe any stored key (secret-free
	// master). The install record in Preferences + files in
	// Default/Extensions stay — the extension still loads keyless and
	// the run copy gets the key via offline seed.
	if solverExtID != "" {
		stDir := filepath.Join(dst, "Default", "Local Extension Settings", solverExtID)
		_ = os.RemoveAll(stDir)
		if err := os.MkdirAll(stDir, 0o700); err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("reset ext storage: %w", err)
		}
	}
	// CapSolver must be present + enabled in the master's Preferences,
	// or the copy boots extensionless (verified failure mode). Repair
	// a missing/disabled record instead of failing: location 7 =
	// files-on-disk (no CRX download), path mirrors a policy install.
	if solverExtID != "" {
		if err := ensureExtRecord(dst, solverExtID); err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("ext record: %w", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "Default", "Preferences")); err != nil {
		_ = os.RemoveAll(dst)
		return fmt.Errorf("master incomplete (no Default/Preferences): %w", err)
	}
	return nil
}

// copyDirFiltered copies a live profile minus cache/lock blobs. Skips:
// Singleton*, *-journal (rebuilt), Cache dirs (GBs, no trust value),
// Crashpad, safebrowsing cookies. Everything else (History, HSTS,
// Preferences, Local State, Extensions + state, GPUCache residue kept
// small) carries trust or install state.
func copyDirFiltered(src, dst string) error {
	skipDir := map[string]bool{
		"Cache": true, "Code Cache": true, "GPUCache": true,
		"Crashpad": true, "Crash Reports": true, "DawnGraphiteCache": true,
		"DawnWebGPUCache": true, "Service Worker": true,
		"Session Storage": true, "logs": true,
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // live profile: locked DBs etc. — best effort
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return nil
		}
		base := info.Name()
		if strings.HasPrefix(base, "Singleton") || strings.HasSuffix(base, "-journal") {
			if !info.IsDir() {
				return nil
			}
		}
		if info.IsDir() && skipDir[base] && rel != "." {
			return filepath.SkipDir
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			if err := os.MkdirAll(target, info.Mode()); err != nil {
				return nil
			}
			return os.Chmod(target, info.Mode())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		// Skip giant media/cache files that carry no trust.
		if info.Size() > 200<<20 {
			return nil
		}
		_ = copyFile(path, target, info.Mode())
		return nil
	})
}

// slimExtensions removes every extension install except keepID from the
// master copy: Default/Extensions/<id> dirs, their Preferences records,
// and their Local Extension Settings. Chrome component extensions (paths
// under /opt, no dir in Default/Extensions) are left alone — removing
// their prefs records breaks internal features. Returns the removed ids.
func slimExtensions(master, keepID string) error {
	extDir := filepath.Join(master, "Default", "Extensions")
	ents, err := os.ReadDir(extDir)
	if err != nil {
		return nil // no extensions dir — nothing to slim
	}
	prefsPath := filepath.Join(master, "Default", "Preferences")
	raw, err := os.ReadFile(prefsPath)
	if err != nil {
		return err
	}
	var prefs map[string]any
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return err
	}
	settings, _ := prefs["extensions"].(map[string]any)
	var set map[string]any
	if settings != nil {
		set, _ = settings["settings"].(map[string]any)
	}
	for _, e := range ents {
		id := e.Name()
		if id == keepID || id == "Temp" {
			continue
		}
		_ = os.RemoveAll(filepath.Join(extDir, id))
		_ = os.RemoveAll(filepath.Join(master, "Default", "Local Extension Settings", id))
		if set != nil {
			delete(set, id)
		}
	}
	out, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	return os.WriteFile(prefsPath, out, 0o600)
}

// ensureExtRecord guarantees the solver extension loads in copies: an
// install record with files-on-disk location (7) + versioned path.
// Mirrors registerExtensionPrefs but targets the MASTER (run copies
// inherit it; per-run SeedExtensionKeys only appends the key record).
func ensureExtRecord(master, extID string) error {
	prefsPath := filepath.Join(master, "Default", "Preferences")
	raw, err := os.ReadFile(prefsPath)
	if err != nil {
		return err
	}
	var prefs map[string]any
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return err
	}
	ext, _ := prefs["extensions"].(map[string]any)
	if ext == nil {
		ext = map[string]any{}
		prefs["extensions"] = ext
	}
	settings, _ := ext["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
		ext["settings"] = settings
	}
	rec, _ := settings[extID].(map[string]any)
	if rec == nil {
		rec = map[string]any{}
		settings[extID] = rec
	}
	// Resolve installed version from the master's Extensions dir.
	ver := ""
	if ents, err := os.ReadDir(filepath.Join(master, "Default", "Extensions", extID)); err == nil {
		for _, e := range ents {
			if e.IsDir() {
				ver = e.Name()
			}
		}
	}
	if ver == "" {
		return fmt.Errorf("extension %s not installed in source profile", extID)
	}
	rec["active_bit"] = true
	rec["ack_external"] = true
	rec["from_webstore"] = true
	rec["creation_flags"] = 9
	rec["location"] = 7
	rec["path"] = extID + "/" + ver
	out, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	return os.WriteFile(prefsPath, out, 0o600)
}

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zmievsa/universal-clipboard/internal/desktop"
	"github.com/zmievsa/universal-clipboard/internal/hub"
)

type configPaths struct {
	root          string
	iphoneDir     string
	desktopDir    string
	legacyPhone   string
	legacyDesktop string
	statusFile    string
}

func resolvePaths() (configPaths, error) {
	cfgRoot, err := os.UserConfigDir()
	if err != nil {
		return configPaths{}, err
	}
	return pathsFromRoot(cfgRoot, os.Getenv("XDG_RUNTIME_DIR")), nil
}

func pathsFromRoot(cfgRoot, runtimeDir string) configPaths {
	statusFile := ""
	if runtimeDir != "" {
		statusFile = filepath.Join(runtimeDir, "uclip", "status.json")
	}
	return configPaths{
		root:          filepath.Join(cfgRoot, "uclip"),
		iphoneDir:     filepath.Join(cfgRoot, "uclip", "iphone"),
		desktopDir:    filepath.Join(cfgRoot, "uclip", "desktop"),
		legacyPhone:   filepath.Join(cfgRoot, "phoneclip"),
		legacyDesktop: filepath.Join(cfgRoot, "deskclip"),
		statusFile:    statusFile,
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func copyIfMissing(src, dst string, perm os.FileMode) (bool, error) {
	if fileExists(dst) || !fileExists(src) {
		return false, nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return false, err
	}
	if err := desktop.WriteFileAtomic(dst, data, perm); err != nil {
		return false, err
	}
	return true, nil
}

func migrateLegacy(paths configPaths) (bool, error) {
	migrated := false
	if !fileExists(filepath.Join(paths.iphoneDir, "device")) && fileExists(filepath.Join(paths.legacyPhone, "device")) {
		if ok, err := copyIfMissing(filepath.Join(paths.legacyPhone, "device"), filepath.Join(paths.iphoneDir, "device"), 0600); err != nil {
			return false, err
		} else if ok {
			migrated = true
		}
		if ok, err := copyIfMissing(filepath.Join(paths.legacyPhone, "wireless.json"), filepath.Join(paths.iphoneDir, "wireless.json"), 0600); err != nil {
			return false, err
		} else if ok {
			migrated = true
		}
	}
	if !fileExists(filepath.Join(paths.desktopDir, "cert.pem")) && fileExists(filepath.Join(paths.legacyDesktop, "cert.pem")) {
		files := []struct {
			name string
			perm os.FileMode
		}{
			{"cert.pem", 0644},
			{"key.pem", 0600},
			{"peer.pem", 0644},
			{"connection", 0600},
		}
		for _, f := range files {
			if ok, err := copyIfMissing(filepath.Join(paths.legacyDesktop, f.name), filepath.Join(paths.desktopDir, f.name), f.perm); err != nil {
				return false, err
			} else if ok {
				migrated = true
			}
		}
	}
	return migrated, nil
}

func writeStatusSnapshot(path string, snap hub.Snapshot) {
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	_ = desktop.WriteFileAtomic(path, append(data, '\n'), 0600)
}

func readLiveStatus(path string) (*hub.Snapshot, bool) {
	if path == "" {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var snap hub.Snapshot
	if err := json.Unmarshal(data, &snap); err != nil || snap.PID <= 0 {
		return nil, false
	}
	if err := syscall.Kill(snap.PID, 0); err != nil {
		return nil, false
	}
	return &snap, true
}

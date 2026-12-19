// Package memauth loads memd bearer credentials without weakening an explicitly
// configured token file into an anonymous client.
package memauth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxTokenBytes = 4096

// LoadFromEnv returns MEMD_TOKEN when present, otherwise reads MEMD_TOKEN_FILE.
// Only a missing default ~/.config/memd/token is anonymous. Explicit file
// errors, unsafe file types/permissions, and malformed contents are errors.
// Token contents are never included in returned errors.
func LoadFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		return "", fmt.Errorf("memd credentials: environment reader is nil")
	}
	if token := strings.TrimSpace(getenv("MEMD_TOKEN")); token != "" {
		return token, nil
	}

	path := strings.TrimSpace(getenv("MEMD_TOKEN_FILE"))
	explicit := path != ""
	if !explicit {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("memd credentials: locate default token file: %w", err)
		}
		path = filepath.Join(home, ".config", "memd", "token")
	}
	token, err := readTokenFile(path)
	if err != nil {
		if !explicit && errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return token, nil
}

func readTokenFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}
	if err := validateFileInfo(info); err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}
	// Reject a path replaced between Lstat and Open instead of silently reading
	// a different file. The opened file must independently satisfy the policy.
	if !os.SameFile(info, openedInfo) {
		return "", fmt.Errorf("memd token file %q changed while being opened", path)
	}
	if err := validateFileInfo(openedInfo); err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return "", fmt.Errorf("memd token file %q: %w", path, err)
	}
	if len(data) > maxTokenBytes {
		return "", fmt.Errorf("memd token file %q exceeds %d bytes", path, maxTokenBytes)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("memd token file %q must contain one non-empty token line", path)
	}
	return token, nil
}

func validateFileInfo(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("must be a regular, non-symlink file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("must be owner-only (recommended mode 0600)")
	}
	return nil
}

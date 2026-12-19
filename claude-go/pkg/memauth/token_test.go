package memauth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFromEnvDirectTokenTakesPriority(t *testing.T) {
	t.Setenv("MEMD_TOKEN", "  test-only-token  ")
	t.Setenv("MEMD_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	token, err := LoadFromEnv(os.Getenv)
	if err != nil || token != "test-only-token" {
		t.Fatalf("LoadFromEnv token/error = %q/%v", token, err)
	}
}

func TestLoadFromEnvTokenFiles(t *testing.T) {
	tests := []struct {
		name        string
		defaultPath bool
		mode        os.FileMode
		contents    string
		directory   bool
		symlink     bool
		skipCreate  bool
		wantToken   string
		wantErr     bool
	}{
		{name: "explicit valid", mode: 0o600, contents: " test-only-token\n", wantToken: "test-only-token"},
		{name: "default valid read only", defaultPath: true, mode: 0o400, contents: "test-only-token", wantToken: "test-only-token"},
		{name: "default missing is anonymous", defaultPath: true, skipCreate: true},
		{name: "explicit missing fails", skipCreate: true, wantErr: true},
		{name: "group readable fails", mode: 0o640, contents: "test-only-token", wantErr: true},
		{name: "symlink fails", mode: 0o600, contents: "test-only-token", symlink: true, wantErr: true},
		{name: "directory fails", directory: true, wantErr: true},
		{name: "empty fails", mode: 0o600, contents: " \n", wantErr: true},
		{name: "multiple lines fail", mode: 0o600, contents: "test-only-token\nsecond-token", wantErr: true},
		{name: "oversize fails", mode: 0o600, contents: strings.Repeat("x", maxTokenBytes+1), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("MEMD_TOKEN", "")
			path := filepath.Join(home, "token")
			if tc.defaultPath {
				path = filepath.Join(home, ".config", "memd", "token")
				t.Setenv("MEMD_TOKEN_FILE", "")
			} else {
				t.Setenv("MEMD_TOKEN_FILE", path)
			}
			if !tc.skipCreate {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				switch {
				case tc.directory:
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				case tc.symlink:
					target := filepath.Join(home, "target")
					if err := os.WriteFile(target, []byte(tc.contents), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.WriteFile(path, []byte(tc.contents), tc.mode); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, tc.mode); err != nil {
						t.Fatal(err)
					}
				}
			}
			token, err := LoadFromEnv(os.Getenv)
			if (err != nil) != tc.wantErr {
				t.Fatalf("LoadFromEnv error = %v, wantErr=%v", err, tc.wantErr)
			}
			if token != tc.wantToken {
				t.Fatalf("LoadFromEnv token = %q, want %q", token, tc.wantToken)
			}
			if err != nil && (strings.Contains(err.Error(), "test-only-token") || strings.Contains(err.Error(), "second-token")) {
				t.Fatalf("error leaked token contents: %v", err)
			}
		})
	}
}

package config

import "testing"

// The vault reads its key from the file REYA_BROWSER_VAULT_KEY_FILE names (container secrets,
// systemd credentials); that variable is not a setting, but it is not unknown either.
func TestVaultKeyFileEnvIsKnown(t *testing.T) {
	env := []string{"REYA_BROWSER_VAULT_KEY_FILE=/run/secrets/reya_vault_key", "REYA_BROWSER_VAULT_KEY=k"}
	l, err := Load(Options{Dirs: testDirs(t), Getenv: envMap(nil), Environ: func() []string { return env }})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Warnings) != 0 {
		t.Fatalf("warnings %q", l.Warnings)
	}
}

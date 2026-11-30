package secrets

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// The test uses a throwaway keychain file, never the login keychain.
func TestKeychainSetRoundTripsWithoutArguments(t *testing.T) {
	if _, err := exec.LookPath("security"); err != nil {
		t.Skip("security CLI not available")
	}
	file := filepath.Join(t.TempDir(), "test.keychain-db")
	if out, err := exec.Command("security", "create-keychain", "-p", "test", file).CombinedOutput(); err != nil {
		t.Skipf("cannot create test keychain: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("security", "delete-keychain", file).Run() })
	if err := exec.Command("security", "unlock-keychain", "-p", "test", file).Run(); err != nil {
		t.Fatal(err)
	}
	k := Keychain{Service: "mom-test", File: file}
	for _, value := range []string{
		`{"token":{"refresh_token":"a \"quoted\" \\ value"},"x":"it's"}`,
		"  spaced  ",
		"",
		"replaced",
	} {
		if err := k.Set("item", value); err != nil {
			t.Fatalf("Set(%q): %v", value, err)
		}
		if got, err := k.Get("item"); err != nil || got != value {
			t.Fatalf("Get = %q, %v; want %q", got, err, value)
		}
	}
	if err := k.Set("item", "line\nbreak"); err == nil {
		t.Fatal("accepted a value the CLI would split")
	}
	if err := (Keychain{Service: "mom-test", File: filepath.Join(t.TempDir(), "missing.keychain-db")}).Set("item", "v"); err == nil {
		t.Fatal("reported success for a write that failed")
	}
}

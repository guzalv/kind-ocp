package stackrox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The values overrides are the proof's contract with the example's
// two -f flags: their bytes are pinned so a pin bump or a shape drift
// fails here, not at a live run.

func TestWriteCentralValuesOverrideRendersThePinnedFamily(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteCentralValuesOverride(dir)
	if err != nil {
		t.Fatalf("WriteCentralValuesOverride: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "central:\n" +
		"    db:\n" +
		"        image:\n" +
		"            fullRef: " + CentralDBImage + "\n" +
		"    image:\n" +
		"        fullRef: " + MainImage + "\n"
	if string(b) != want {
		t.Errorf("the Central values override =\n%s\nwant\n%s", b, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the Central values override's mode = %v, want 0600 (%v)", info.Mode().Perm(), err)
	}
}

func TestWriteSensorValuesOverrideRendersThePinnedFamilyAndTheGate(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteSensorValuesOverride(dir)
	if err != nil {
		t.Fatalf("WriteSensorValuesOverride: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "customize:\n" +
		"    sensor:\n" +
		"        envVars:\n" +
		"            " + discoveryEnvVar + ": \"true\"\n" +
		"image:\n" +
		"    main:\n" +
		"        fullRef: " + MainImage + "\n"
	if string(b) != want {
		t.Errorf("the Sensor values override =\n%s\nwant\n%s", b, want)
	}
}

// The admin-password path derivation mirrors the example's documented
// work directory: the state root's own sibling named
// <state-root-base>-stackrox-example, then the prefix, then the file.
// The derivation resolves the state root the way the example does, so
// an aliased spelling (macOS /var against /private/var) names the
// same file the example wrote.
func TestAdminPasswordPathMirrorsTheExampleWorkDir(t *testing.T) {
	dir := t.TempDir()
	stateRoot := filepath.Join(dir, "kind-ocp")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	path, err := AdminPasswordPath(stateRoot, "p")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolved, "kind-ocp"+workDirSuffix, "p", adminPasswordFile)
	if path != want {
		t.Errorf("AdminPasswordPath = %q, want %q", path, want)
	}
}

func TestLoadAdminPasswordTrimsWhatTheExampleTrims(t *testing.T) {
	dir := t.TempDir()
	stateRoot := filepath.Join(dir, "kind-ocp")
	work := filepath.Join(dir, "kind-ocp"+workDirSuffix, "p")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, adminPasswordFile), []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	password, err := LoadAdminPassword(stateRoot, "p")
	if err != nil {
		t.Fatalf("LoadAdminPassword: %v", err)
	}
	if password != "s3cret" {
		t.Errorf("password = %q, want the newline the example writes trimmed", password)
	}
}

// A password file other local users could read is refused, not read —
// the same discipline the example applies to the same file.
func TestLoadAdminPasswordRefusesASharedFile(t *testing.T) {
	dir := t.TempDir()
	stateRoot := filepath.Join(dir, "kind-ocp")
	work := filepath.Join(dir, "kind-ocp"+workDirSuffix, "p")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, adminPasswordFile), []byte("s3cret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadAdminPassword(stateRoot, "p")
	if err == nil || !strings.Contains(err.Error(), "group and other access must be off") {
		t.Errorf("LoadAdminPassword on a 0644 file = %v, want the private-file refusal", err)
	}
}

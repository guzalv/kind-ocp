package stackrox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/stackrox/kind-ocp/internal/fscheck"
)

// The proof's values overrides and its read of the example's one
// credential. The example is package main by design, so nothing can
// import its rendering or its work-directory code; the derivations
// here mirror the example's documented surfaces (the README's work
// directory and the charts' values structure) and are pinned by
// tests.

// The names the example's README documents for its work directory and
// the admin password inside it (examples/stackrox: openWorkDir,
// loadOrCreateAdminPassword). The proof reads only this one file from
// the tree the example owns, after the example has succeeded.
const (
	workDirSuffix     = "-stackrox-example"
	adminPasswordFile = "admin-password"
)

// AdminPasswordPath derives the path of the example's admin-password
// file for one state root and prefix: the work directory the example
// creates beside the state root (its README documents both the
// location and the file). The derivation resolves the state root the
// way the example does, so an aliased spelling of the state root
// names the same file the example wrote.
func AdminPasswordPath(stateRoot, prefix string) (string, error) {
	base, err := fscheck.ResolveDir(stateRoot)
	if err != nil {
		return "", fmt.Errorf("resolving the state root %s: %w", stateRoot, err)
	}
	return filepath.Join(filepath.Dir(base), filepath.Base(base)+workDirSuffix, prefix, adminPasswordFile), nil
}

// LoadAdminPassword reads the example's admin password, verifying the
// file is a private, caller-owned regular file first — the same
// discipline the example applies before it reads the same file.
func LoadAdminPassword(stateRoot, prefix string) (string, error) {
	path, err := AdminPasswordPath(stateRoot, prefix)
	if err != nil {
		return "", err
	}
	if err := fscheck.CheckPrivateFile(path); err != nil {
		return "", fmt.Errorf("the example's admin password file: %w", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the example's admin password: %w", err)
	}
	// The example interprets the file with TrimSpace when it reuses
	// the password (loadOrCreateAdminPassword); the proof reads the
	// same file the same way, so one file cannot mean two passwords.
	password := strings.TrimSpace(string(b))
	if password == "" {
		return "", fmt.Errorf("the example's admin password file %s is empty", path)
	}
	return password, nil
}

// WriteCentralValuesOverride renders the Central values override into
// dir and returns its path: both of the Central chart's images pinned
// to the proof's master-build family. The file carries no secrets
// (image references only) but is written 0600 — the example refuses a
// values file other local users could read, so the proof writes what
// it will pass.
func WriteCentralValuesOverride(dir string) (string, error) {
	values := map[string]any{
		"central": map[string]any{
			"image": map[string]any{"fullRef": MainImage},
			"db":    map[string]any{"image": map[string]any{"fullRef": CentralDBImage}},
		},
	}
	return writeOverride(dir, "values-central-override.yaml", values)
}

// WriteSensorValuesOverride renders the Sensor values override into
// dir and returns its path: the secured-cluster chart's main image
// (Sensor, Admission Control, and the compliance container all run
// it) pinned to the same family, plus the discovery feature's gate
// turned on through the chart's customize.sensor.envVars — the knob
// the merged feature reads, default off.
func WriteSensorValuesOverride(dir string) (string, error) {
	values := map[string]any{
		"image": map[string]any{
			"main": map[string]any{"fullRef": MainImage},
		},
		"customize": map[string]any{
			"sensor": map[string]any{
				"envVars": map[string]any{
					discoveryEnvVar: "true",
				},
			},
		},
	}
	return writeOverride(dir, "values-sensor-override.yaml", values)
}

// discoveryEnvVar is the Sensor-side gate of the compliance
// node-role discovery: ROX_COMPLIANCE_CUSTOM_NODE_ROLES, default off,
// read by the sensor process from its environment.
const discoveryEnvVar = "ROX_COMPLIANCE_CUSTOM_NODE_ROLES"

func writeOverride(dir, name string, values map[string]any) (string, error) {
	b, err := yaml.Marshal(values)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	// WriteFile does not tighten an existing file's mode; the example
	// refuses a group-readable values file, so verify what stands.
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm() != 0o600 {
		return "", fmt.Errorf("the values override %s has mode %v, want 0600", path, info.Mode().Perm())
	}
	return path, nil
}

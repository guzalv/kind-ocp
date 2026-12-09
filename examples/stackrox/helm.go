package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/guzalv/kind-ocp/config"
	"github.com/guzalv/kind-ocp/internal/centralapi"
	"github.com/guzalv/kind-ocp/internal/fscheck"
)

// adminPasswordFile and the values file names, all under the work
// directory. The values files carry secrets: written 0600, passed to
// helm with -f, never through argv.
const (
	adminPasswordFile = "admin-password"
	centralValuesFile = "values-central.yaml"
	sensorValuesFile  = "values-sensor-%s.yaml"
)

// helmRunner installs charts through the helm CLI — the one host tool
// added beyond kind-ocp's Docker requirement (hand-rendered manifests
// would duplicate the charts and drift).
type helmRunner struct {
	binary string
}

func newHelmRunner() (helmRunner, error) {
	binary, err := exec.LookPath("helm")
	if err != nil {
		return helmRunner{}, errors.New("the helm CLI is required (https://helm.sh): " + err.Error())
	}
	return helmRunner{binary: binary}, nil
}

// valuesOverrides carries the optional user-supplied helm values files,
// one for the Central release and one for every Sensor release.
type valuesOverrides struct {
	central string
	sensor  string
}

// checkValuesOverrides validates the optional values files before
// anything runs. A helm values file can carry secrets (image pull
// credentials, proxy passwords), so one must be a private,
// caller-owned regular file before helm is pointed at it. A resolved
// path inside either tree the run rewrites — the work directory, the
// prefix's kind-ocp state directory — is refused (see
// refuseValuesOverrideInTree), as is a multiply-linked file (see
// checkIndependentValuesFile). Only the paths, never the contents,
// reach argv or the log.
func checkValuesOverrides(central, sensor, stateRoot, prefix string) (valuesOverrides, error) {
	workspace := workspaceBase(stateRoot)
	stateTree := stateTreePath(stateRoot, prefix)
	check := func(flag, path string) (string, error) {
		p, err := resolveValuesPath(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", flag, err)
		}
		if err := refuseValuesOverrideInTree(p, workspace,
			"the example's work directory (generated values files, extracted charts)"); err != nil {
			return "", fmt.Errorf("%s: %w", flag, err)
		}
		if err := refuseValuesOverrideInTree(p, stateTree,
			"this prefix's kind-ocp state directory (the expected cluster count, cluster records, kubeconfigs; kind-ocp delete removes the whole tree)"); err != nil {
			return "", fmt.Errorf("%s: %w", flag, err)
		}
		return p, nil
	}
	var o valuesOverrides
	if central != "" {
		p, err := check("--central-values", central)
		if err != nil {
			return o, err
		}
		o.central = p
	}
	if sensor != "" {
		p, err := check("--sensor-values", sensor)
		if err != nil {
			return o, err
		}
		o.sensor = p
	}
	return o, nil
}

// resolveValuesPath turns one user-supplied values path into the
// absolute, checked path helm is handed.
//
// The parent directory is resolved with fscheck.ResolveDir — every
// component, aliases included, must pass the ancestor policy — because
// a private leaf check alone does not protect a path through a
// writable ancestor: whoever can write the parent can swap the entry
// between the check and the moment helm opens it.
//
// The leaf is then checked private and that it is one independent
// file. Only the absolute path crosses into argv: a relative operand
// — or a bare "-", which helm v4.3.1 reads as stdin — would make helm
// open whatever its own resolution picks, not the file that was
// checked. Last, the path must be one helm loads as exactly that file
// (see checkHelmValuesPath).
func resolveValuesPath(path string) (string, error) {
	parent, err := fscheck.ResolveDir(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	resolved := filepath.Join(parent, filepath.Base(path))
	if err := checkHelmValuesPath(resolved); err != nil {
		return "", err
	}
	if err := fscheck.CheckPrivateFile(resolved); err != nil {
		return "", err
	}
	if err := checkIndependentValuesFile(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// checkIndependentValuesFile refuses a values file with more than one
// name: a hard link makes the checked file and an in-place write
// target of this run one inode, and the other names cannot be
// enumerated. See checkValuesLinkCount for the remedy.
func checkIndependentValuesFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return checkValuesLinkCount(path, info)
}

// checkHelmValuesPath refuses a values path that helm would not load
// as exactly the one checked file: helm v4.3.1 parses each -f operand
// as a CSV record, so a comma splits it into several file names
// (verified: "a,b" loads the two files a and b), a double quote breaks
// the CSV field parsing, and a newline or carriage return ends the
// record early — leaving helm reading a shorter path than the one that
// was checked.
func checkHelmValuesPath(path string) error {
	for _, bad := range ",\"\n\r" {
		if strings.ContainsRune(path, bad) {
			return fmt.Errorf("the path %q contains %q, which helm's -f parsing treats specially (it splits -f operands on commas and parses them as CSV fields) — "+
				"move or rename the file (or a directory in its path) so the path carries none", path, bad)
		}
	}
	return nil
}

// upgradeInstall runs `helm upgrade --install` for one release against
// one cluster's kubeconfig. It is idempotent: re-running the example
// converges the releases. helm merges the later values file over the
// earlier one, so the override (already resolved to its absolute
// checked path) wins where it disagrees with the generated values;
// each is passed as its own -f so one flag always means one checked
// file, and only the paths cross into argv.
//
// helm's stdout and stderr are discarded, never forwarded: its
// diagnostics quote values-file content verbatim, and the values files
// carry the admin password and the cluster registration secret. A
// failure reports the exit status and the full command line — every
// argument and the helm binary itself shell-quoted, so a pasted re-run
// reproduces the run even across paths containing spaces or shell
// metacharacters (and prints that content to your terminal only).
func (h helmRunner) upgradeInstall(ctx context.Context, chartDir, kubeconfigPath, generatedValues, overrideValues string, timeout time.Duration) error {
	args := []string{
		"upgrade", "--install", releaseName(chartDir), chartDir,
		"--namespace", centralapi.Namespace, "--create-namespace",
		"--kubeconfig", kubeconfigPath,
	}
	values := []string{generatedValues}
	if overrideValues != "" {
		values = append(values, overrideValues)
	}
	for _, p := range values {
		if err := checkHelmValuesPath(p); err != nil {
			return err
		}
		args = append(args, "-f", p)
	}
	args = append(args, "--wait", "--timeout", timeout.String())
	// Stdout and stderr left unset: exec connects them to /dev/null.
	cmd := exec.CommandContext(ctx, h.binary, args...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("helm failed: %w — its output is suppressed here (it can quote the values files, which carry secrets); for helm's own diagnostics re-run by hand: %s %s",
			err, shellQuote(h.binary), joinQuoted(args))
	}
	return nil
}

// releaseName maps a chart directory to the release name the chart
// mandates (the charts refuse nonstandard release names).
func releaseName(chartDir string) string {
	if filepath.Base(chartDir) == "stackrox-secured-cluster-services" {
		return "stackrox-secured-cluster-services"
	}
	return "stackrox-central-services"
}

// loadOrCreateAdminPassword returns the Central admin password,
// generating and persisting one on first use. The password is reused
// across runs so a re-run never invalidates the credentials the
// example and the user already have. An existing password file is a
// credential: it must verify as a private, caller-owned regular file
// before it is read — a symlinked or shared file is refused, not
// followed.
func loadOrCreateAdminPassword(work string) (string, error) {
	path := filepath.Join(work, adminPasswordFile)
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return "", fmt.Errorf("the admin password file: %w", err)
	}
	if b, err := os.ReadFile(path); err == nil {
		if password := strings.TrimSpace(string(b)); password != "" {
			return password, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating the admin password: %w", err)
	}
	password := base64.RawURLEncoding.EncodeToString(raw)
	if err := writeSecretFile(path, []byte(password+"\n")); err != nil {
		return "", err
	}
	return password, nil
}

// writeCentralValues renders the Central values document: NodePort
// exposure, no scanner, OpenShift monitoring, no telemetry, and
// resource requests shrunk so Central, Central DB, and its sidecars
// co-schedule on a single kind node.
func writeCentralValues(work, adminPassword string) (string, error) {
	values := map[string]any{
		// OpenShift mode: the profile's layers serve the platform APIs
		// the charts' OpenShift mode consumes (SCCs, Routes,
		// ServiceMonitors), and the service-ca layer mints the
		// *-ocp-tls/monitoring-tls serving-cert secrets its pods mount.
		"env": map[string]any{"openshift": true},
		"imagePullSecrets": map[string]any{
			"allowNone": true,
		},
		// The service-ca layer proves exactly the half this gates that
		// the pods consume (the annotated Services' minted secrets);
		// the ServiceMonitor TLS scrape the monitors add assumes the
		// platform's cluster-monitoring client certs, which this
		// substrate does not mint — recorded as unsupported, not
		// claimed (the README's OpenShift-mode section).
		"monitoring": map[string]any{
			"openshift": map[string]any{"enabled": true},
		},
		"central": map[string]any{
			"telemetry":     map[string]any{"enabled": false},
			"adminPassword": map[string]any{"value": adminPassword},
			"exposure": map[string]any{
				"nodePort": map[string]any{"enabled": true},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
			},
			"db": map[string]any{
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "500m", "memory": "1Gi"},
				},
			},
		},
		"centralWorker": map[string]any{
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "50m", "memory": "128Mi"},
			},
		},
		"configController": map[string]any{
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "50m", "memory": "128Mi"},
			},
		},
		"scannerV4": map[string]any{"disable": true},
	}
	return writeValuesFile(work, centralValuesFile, values)
}

// writeSensorValues renders one secured cluster's values document: the
// cluster's own name, the shared Central endpoint, the collector off
// (the compliance container stays), admission control scaled to one
// replica, and the cluster registration secret that bootstraps the
// cluster's identity.
func writeSensorValues(work, clusterName, endpoint, crsManifest string) (string, error) {
	values := map[string]any{
		"clusterName":     clusterName,
		"centralEndpoint": endpoint,
		// OpenShift mode, the Central values' own reasoning: the
		// service-ca layer mints the sensor-monitoring-tls secret the
		// sensor pod mounts.
		"env": map[string]any{"openshift": true},
		"imagePullSecrets": map[string]any{
			"allowNone": true,
		},
		"monitoring": map[string]any{
			"openshift": map[string]any{"enabled": true},
		},
		"scannerV4": map[string]any{"disable": true},
		"collector": map[string]any{
			"collectionMethod": "NO_COLLECTION",
		},
		"admissionControl": map[string]any{
			"replicas": 1,
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "50m", "memory": "128Mi"},
			},
		},
		"sensor": map[string]any{
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "200m", "memory": "512Mi"},
			},
		},
		// crs.file is the generated secret manifest, embedded
		// verbatim; the chart creates the secret from it.
		"crs": map[string]any{"file": crsManifest},
	}
	return writeValuesFile(work, fmt.Sprintf(sensorValuesFile, clusterName), values)
}

// writeValuesFile marshals a values document to a 0600 file under the
// work directory and returns its path.
func writeValuesFile(work, name string, values map[string]any) (string, error) {
	b, err := yaml.Marshal(values)
	if err != nil {
		return "", err
	}
	path := filepath.Join(work, name)
	return path, writeSecretFile(path, b)
}

// writeSecretFile writes bytes to a 0600 file, refusing an existing
// file that is not a private, caller-owned regular file. What passes
// the preflight is then replaced, never written through: the bytes go
// to a private staging file in the same directory, and a rename
// publishes them over the target. A rename replaces the directory
// entry itself, so a symlink parked at the target is replaced, not
// followed, and a hard link to the target keeps its bytes when the
// run regenerates the file.
func writeSecretFile(path string, b []byte) error {
	if err := fscheck.CheckWriteTarget(path); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	// Unconditional and deferred: after a successful rename it is a
	// no-op, and any failure never leaves the staging file behind.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// shellQuote renders one argument for POSIX shells: wrap in single
// quotes, escaping embedded quotes. Re-implemented (not imported from
// kind-ocp's internals) because an example shows the public surface.
func shellQuote(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// joinQuoted renders a short list for a summary line.
func joinQuoted(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, item := range items {
		quoted = append(quoted, shellQuote(item))
	}
	return strings.Join(quoted, " ")
}

// deleteCommand renders the cleanup command for the run's prefix and
// state root, shell-quoted so a copy-paste survives spaces. The empty
// --config pins it against an ambient KIND_OCP_CONFIG.
func deleteCommand(cfg *config.Config) string {
	return fmt.Sprintf("kind-ocp delete --config '' --prefix %s --state-root %s",
		shellQuote(cfg.Prefix), shellQuote(cfg.StateRoot))
}

package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stackrox/kind-ocp/config"
	"github.com/stackrox/kind-ocp/internal/shell"
	"github.com/stackrox/kind-ocp/kindocp"
	"github.com/stackrox/kind-ocp/layers"
	"github.com/stackrox/kind-ocp/provider"
)

// cliFakeProvisioner is the in-memory provisioner behind CLI tests; with
// api set, the full create path runs without Docker.
type cliFakeProvisioner struct {
	clusters      map[string]bool
	createErr     string // non-empty: every Create fails with this message
	api           *fakeAPIServer
	lists         int // List calls, to pin what a command run touched
	exports       int // ExportKubeconfig calls
	containerIDs  map[string]string
	containerHits int
}

func (f *cliFakeProvisioner) Create(_ context.Context, opts provider.CreateOptions) (bool, error) {
	if f.createErr != "" {
		return false, errString(f.createErr)
	}
	if f.clusters[opts.Name] {
		return false, nil
	}
	f.clusters[opts.Name] = true
	if f.containerIDs == nil {
		f.containerIDs = map[string]string{}
	}
	f.containerIDs[opts.Name] = "container-" + opts.Name
	if f.api != nil {
		if err := os.MkdirAll(filepath.Dir(opts.KubeconfigPath), 0o700); err != nil {
			return false, err
		}
		if err := os.WriteFile(opts.KubeconfigPath, []byte(f.api.kubeconfig()), 0o600); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (f *cliFakeProvisioner) ControlPlaneContainerID(_ context.Context, cluster string) (string, error) {
	f.containerHits++
	id, ok := f.containerIDs[cluster]
	if !ok {
		return "", fmt.Errorf("no control-plane container found for cluster %q", cluster)
	}
	return id, nil
}

func (f *cliFakeProvisioner) Delete(_ context.Context, name string, _ string, expectedContainerID string) error {
	// The provider's verified removal contract: a non-empty expected
	// container must be what the daemon reports for the cluster.
	if expectedContainerID != "" && f.containerIDs[name] != expectedContainerID {
		return fmt.Errorf("the control-plane container of %s is not the verified one: %w", name, provider.ErrTargetReplaced)
	}
	delete(f.clusters, name)
	return nil
}

func (f *cliFakeProvisioner) List(_ context.Context) ([]string, error) {
	f.lists++
	var out []string
	for n := range f.clusters {
		out = append(out, n)
	}
	return out, nil
}

func (f *cliFakeProvisioner) ExportKubeconfig(_ context.Context, name string, path string) error {
	f.exports++
	if !f.clusters[name] {
		return errors.New("cluster does not exist")
	}
	if f.api == nil {
		return errors.New("no fake API server to export a kubeconfig from")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(f.api.kubeconfig()), 0o600)
}

func (f *cliFakeProvisioner) LoadImage(_ context.Context, _ string, _ string) error {
	return nil
}

type errString string

func (e errString) Error() string { return string(e) }

// fakeAPIServer serves the two endpoints the create path needs (node
// readiness and cluster identity) over TLS, and hands out the kubeconfig
// shape kind's export writes — an https server, the embedded CA, and
// the embedded client pair — so the delete proof's restricted reader
// accepts its export the way it accepts a real kind cluster's.
type fakeAPIServer struct {
	server  *httptest.Server
	caPEM   []byte
	certPEM []byte
	keyPEM  []byte
}

func newFakeAPIServer(t *testing.T, nodesReady bool) *fakeAPIServer {
	t.Helper()
	nodeStatus := "False"
	if nodesReady {
		nodeStatus = "True"
	}
	api := &fakeAPIServer{}
	api.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/nodes":
			_, _ = w.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","metadata":{},"items":[` +
				`{"metadata":{"name":"t-1-control-plane"},"status":{"conditions":[{"type":"Ready","status":"` + nodeStatus + `"}]}}]}`))
		case "/api/v1/namespaces/kube-system":
			_, _ = w.Write([]byte(`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"kube-system","uid":"cli-test-instance"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.server.Close)
	api.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.server.Certificate().Raw})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kind-ocp-cli-test"}}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	api.certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	api.keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return api
}

func (a *fakeAPIServer) kubeconfig() string {
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cli-test
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: cli-test
  context:
    cluster: cli-test
    user: cli-test
current-context: cli-test
users:
- name: cli-test
  user:
    client-certificate-data: %s
    client-key-data: %s
`, a.server.URL, b64(a.caPEM), b64(a.certPEM), b64(a.keyPEM))
}

// fakeClientBuilder builds clients on the in-memory provisioner, for
// tests that drive the real command tree themselves.
func fakeClientBuilder(prov *cliFakeProvisioner) clientBuilder {
	return func(cfg *config.Config, log *slog.Logger) (*kindocp.Client, error) {
		return kindocp.New(kindocp.Options{
			Config:      cfg,
			Registry:    layers.NewRegistry(),
			Provisioner: prov,
			Log:         log,
		})
	}
}

// runCommand executes the root command against a fake provisioner and
// returns the captured stdout, stderr, and execution error.
func runCommand(t *testing.T, prov *cliFakeProvisioner, args ...string) (string, string, error) {
	t.Helper()
	return runCommandEnv(t, prov, nil, args...)
}

func runCommandEnv(t *testing.T, prov *cliFakeProvisioner, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	for _, k := range []string{"KIND_OCP_CONFIG", "KIND_OCP_PREFIX", "KIND_OCP_COUNT", "KIND_OCP_PROFILE"} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}

	var out, errOut bytes.Buffer
	root := newRootCmd(fakeClientBuilder(prov))
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

// Regression: scope-only commands must not reject create-only selections
// (--count, cluster overrides, a malformed KIND_OCP_COUNT) — delete is
// prefix-scoped and ignores create inputs.
func TestDeleteAcceptsCreateOnlySelections(t *testing.T) {
	t.Run("count flag beyond the current count", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		out, _, err := runCommand(t, prov, "delete", "--prefix", "t", "--count", "3",
			"--state-root", filepath.Join(t.TempDir(), "state"))
		if err != nil {
			t.Fatalf("delete --count 3 failed: %v", err)
		}
		if !strings.Contains(out, "no clusters to delete") {
			t.Errorf("stdout = %q, want the empty-delete message", out)
		}
	})

	t.Run("count flag zero", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		if _, _, err := runCommand(t, prov, "delete", "--prefix", "t", "--count", "0",
			"--state-root", filepath.Join(t.TempDir(), "state")); err != nil {
			t.Fatalf("delete --count 0 failed: %v", err)
		}
	})

	t.Run("malformed count environment", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		if _, _, err := runCommandEnv(t, prov, map[string]string{"KIND_OCP_COUNT": "bad"},
			"delete", "--prefix", "t", "--state-root", filepath.Join(t.TempDir(), "state")); err != nil {
			t.Fatalf("KIND_OCP_COUNT=bad kind-ocp delete failed: %v", err)
		}
	})

	t.Run("config with a count and override beyond it", func(t *testing.T) {
		cfgFile := filepath.Join(t.TempDir(), "cfg.yaml")
		content := `
count: 2
clusters:
  t-3:
    profile: minimal
`
		if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		out, _, err := runCommand(t, prov, "delete", "--config", cfgFile, "--prefix", "t",
			"--state-root", filepath.Join(t.TempDir(), "state"))
		if err != nil {
			t.Fatalf("delete with a cluster-3 override failed: %v", err)
		}
		if !strings.Contains(out, "no clusters to delete") {
			t.Errorf("stdout = %q, want the empty-delete message", out)
		}
	})

	// The same selections must still be rejected where they matter.
	t.Run("create still rejects count zero", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		_, _, err := runCommand(t, prov, "create", "--prefix", "t", "--count", "0",
			"--state-root", filepath.Join(t.TempDir(), "state"))
		if err == nil {
			t.Fatal("create --count 0 must fail")
		}
		if len(prov.clusters) != 0 {
			t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.clusters)
		}
	})

	t.Run("create still rejects a malformed count environment", func(t *testing.T) {
		prov := &cliFakeProvisioner{clusters: map[string]bool{}}
		if _, _, err := runCommandEnv(t, prov, map[string]string{"KIND_OCP_COUNT": "bad"},
			"create", "--prefix", "t", "--state-root", filepath.Join(t.TempDir(), "state")); err == nil {
			t.Fatal("KIND_OCP_COUNT=bad kind-ocp create must fail")
		}
	})
}

// A typo'd layer name in an unselected profile is a create-only
// failure: create fails fast on it; the scope commands run their
// normal course with the same config file.
func TestUnselectedProfileTypoIsCreateOnly(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	cfgFile := filepath.Join(t.TempDir(), "cfg.yaml")
	content := `
prefix: t
count: 1
profile: minimal
stateRoot: ` + stateRoot + `
profiles:
  typoed:
    layers: [nope]
`
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, true)}

	_, errOut, err := runCommand(t, prov, "create", "--config", cfgFile)
	if err == nil {
		t.Fatal("create must fail on the unselected profile's unknown layer")
	}
	if !strings.Contains(errOut, "typoed") || !strings.Contains(errOut, "nope") {
		t.Errorf("stderr = %q, want the profile and unknown layer named", errOut)
	}
	if len(prov.clusters) != 0 {
		t.Errorf("provisioned = %v, want nothing (validation precedes provisioning)", prov.clusters)
	}

	// Build the cluster the scope commands below operate on.
	if _, _, err := runCommand(t, prov, "create", "--prefix", "t", "--count", "1",
		"--profile", "minimal", "--state-root", stateRoot); err != nil {
		t.Fatalf("clean create failed: %v", err)
	}

	out, _, err := runCommand(t, prov, "list", "--config", cfgFile)
	if err != nil {
		t.Fatalf("list with the typo'd config failed: %v", err)
	}
	if !strings.Contains(out, "t-1") {
		t.Errorf("stdout = %q, want cluster t-1 listed", out)
	}
	if _, _, err := runCommand(t, prov, "kubeconfig", "t-1", "--config", cfgFile); err != nil {
		t.Fatalf("kubeconfig with the typo'd config failed: %v", err)
	}
	out, _, err = runCommand(t, prov, "verify", "--config", cfgFile)
	if err != nil {
		t.Fatalf("verify with the typo'd config failed: %v", err)
	}
	if !strings.Contains(out, "PASS") {
		t.Errorf("stdout = %q, want verify's normal check output", out)
	}
	if _, _, err := runCommand(t, prov, "delete", "--config", cfgFile); err != nil {
		t.Fatalf("delete with the typo'd config failed: %v", err)
	}
}

// A malformed cached kubeconfig must not block the delete: kind is
// handed a scratch kubeconfig path and never touches the package-owned
// cache, so its content cannot gate the run — the delete completes,
// the cluster goes, and the whole state tree is removed with it.
func TestDeleteOverAMalformedCacheCompletes(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, true)}
	if _, _, err := runCommand(t, prov, "create", "--prefix", "t", "--count", "1",
		"--profile", "minimal", "--state-root", stateRoot); err != nil {
		t.Fatalf("clean create failed: %v", err)
	}
	cache := filepath.Join(stateRoot, "t", "clusters", "t-1", "kubeconfig")
	if err := os.WriteFile(cache, []byte("not: [a kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := runCommand(t, prov, "delete", "--prefix", "t", "--state-root", stateRoot)
	if err != nil {
		t.Fatalf("delete over a malformed cached kubeconfig failed: %v (%s)", err, errOut)
	}
	if !strings.Contains(out, "deleted t-1") {
		t.Errorf("stdout = %q, want the cluster reported deleted", out)
	}
	if !strings.Contains(out, "state cleared") {
		t.Errorf("stdout = %q, want the state-cleared line", out)
	}
	if strings.Contains(errOut, "--recover") {
		t.Errorf("stderr = %q, want no --recover hint on a successful run", errOut)
	}
	if prov.clusters["t-1"] {
		t.Error("the cluster must be deleted")
	}
	if _, serr := os.Stat(filepath.Join(stateRoot, "t")); !os.IsNotExist(serr) {
		t.Error("the state tree must be removed")
	}
}

// The cleanup hint must appear after every failed create, including
// failures before any record is written (records must not gate the
// hint).
func TestCreateFailureAlwaysPrintsCleanupCommand(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, createErr: "docker exploded"}

	_, errOut, err := runCommand(t, prov, "create", "--prefix", "t", "--state-root", stateRoot)
	if err == nil {
		t.Fatal("expected create to fail")
	}
	want := "kind-ocp delete --config '' --prefix t --state-root " + stateRoot
	if !strings.Contains(errOut, want) {
		t.Errorf("stderr = %q, want it to contain the executable cleanup command %q", errOut, want)
	}
	if !strings.Contains(errOut, "docker exploded") {
		t.Errorf("stderr = %q, want the failure cause", errOut)
	}
}

// The printed cleanup command must survive a copy-paste into a real
// shell when the state root contains spaces and a single quote.
func TestCreateFailureCleanupCommandIsShellSafe(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no POSIX sh available")
	}
	stateRoot := filepath.Join(t.TempDir(), "my state'root")
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, createErr: "docker exploded"}

	_, errOut, err := runCommand(t, prov, "create", "--prefix", "t", "--state-root", stateRoot)
	if err == nil {
		t.Fatal("expected create to fail")
	}
	var line string
	for _, l := range strings.Split(errOut, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "kind-ocp delete ") {
			line = strings.TrimSpace(l)
		}
	}
	if line == "" {
		t.Fatalf("stderr = %q, want a kind-ocp delete line", errOut)
	}

	// A stub kind-ocp that records its arguments, reachable through PATH.
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "argv")
	stub := filepath.Join(dir, "kind-ocp")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shell.Quote(argsFile) + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("sh", "-c", line)
	run.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin")
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("the printed command does not run verbatim: %v (%s)", err, out)
	}

	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	want := []string{"delete", "--config", "", "--prefix", "t", "--state-root", stateRoot}
	if !slices.Equal(got, want) {
		t.Errorf("the pasted command delivered %q, want %q", got, want)
	}
}

// The printed cleanup command must not depend on the config-file lookup
// it does not carry: pasted into the same shell whose KIND_OCP_CONFIG
// lost to --config, it must still delete only the printed prefix's
// clusters.
func TestCreateFailureCleanupCommandIgnoresLosingConfigEnv(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no POSIX sh available")
	}
	stateRoot := filepath.Join(t.TempDir(), "state")
	// The config file's count fails create validation after resolution
	// (the flag still beats the env path).
	cfgFile := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfgFile, []byte("count: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	losingEnv := "/nonexistent/kind-ocp-config.yaml"

	prov := &cliFakeProvisioner{clusters: map[string]bool{}}
	_, errOut, err := runCommandEnv(t, prov,
		map[string]string{"KIND_OCP_CONFIG": losingEnv},
		"create", "--config", cfgFile, "--prefix", "t", "--state-root", stateRoot)
	if err == nil {
		t.Fatal("expected create to fail on the config file's count")
	}
	var line string
	for _, l := range strings.Split(errOut, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "kind-ocp delete ") {
			line = strings.TrimSpace(l)
		}
	}
	if line == "" {
		t.Fatalf("stderr = %q, want a kind-ocp delete line", errOut)
	}

	// Split the pasted line the way a real shell would.
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "argv")
	stub := filepath.Join(dir, "kind-ocp")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shell.Quote(argsFile) + "\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("sh", "-c", line)
	run.Env = pasteEnv(dir, losingEnv)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("the printed command does not run verbatim: %v (%s)", err, out)
	}
	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	want := []string{"delete", "--config", "", "--prefix", "t", "--state-root", stateRoot}
	if !slices.Equal(args, want) {
		t.Fatalf("the pasted command delivered %q, want %q", args, want)
	}

	// The shell-delivered words, run through the real command tree in
	// the same losing environment: the pasted delete must stay scoped.
	// It refuses — create never provisioned, so no record proves
	// t-1/t-2 — and prints the --recover command, which is the paste
	// that completes the cleanup.
	scoped := &cliFakeProvisioner{clusters: map[string]bool{"t-1": true, "t-2": true, "other-1": true}}
	_, errOut, err = runCommandEnv(t, scoped, map[string]string{"KIND_OCP_CONFIG": losingEnv}, args...)
	if err == nil {
		t.Fatal("the pasted delete must refuse: no state record proves these clusters (create never provisioned)")
	}
	if !strings.Contains(errOut, "--recover") {
		t.Errorf("stderr = %q, want the recovery path named", errOut)
	}
	var recoverLine string
	for _, l := range strings.Split(errOut, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "kind-ocp delete --recover ") {
			recoverLine = strings.TrimSpace(l)
		}
	}
	if recoverLine == "" {
		t.Fatalf("stderr = %q, want a kind-ocp delete --recover line", errOut)
	}
	if len(scoped.clusters) != 3 {
		t.Errorf("the refused delete left clusters behind: %v", scoped.clusters)
	}

	// The recovery command runs verbatim in the same losing
	// environment and delivers exactly its own words.
	recoverDir := t.TempDir()
	recoverArgsFile := filepath.Join(recoverDir, "argv")
	recoverStub := filepath.Join(recoverDir, "kind-ocp")
	recoverScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shell.Quote(recoverArgsFile) + "\n"
	if err := os.WriteFile(recoverStub, []byte(recoverScript), 0o755); err != nil {
		t.Fatal(err)
	}
	recoverRun := exec.Command("sh", "-c", recoverLine)
	recoverRun.Env = pasteEnv(recoverDir, losingEnv)
	if recOut, err := recoverRun.CombinedOutput(); err != nil {
		t.Fatalf("the recovery command does not run verbatim: %v (%s)", err, recOut)
	}
	recoverBytes, err := os.ReadFile(recoverArgsFile)
	if err != nil {
		t.Fatal(err)
	}
	recoverArgs := strings.Split(strings.TrimSuffix(string(recoverBytes), "\n"), "\n")
	wantRecover := []string{"delete", "--recover", "--config", "", "--prefix", "t", "--state-root", stateRoot}
	if !slices.Equal(recoverArgs, wantRecover) {
		t.Fatalf("the recovery command delivered %q, want %q", recoverArgs, wantRecover)
	}

	// The recovery delete still deletes only the printed prefix's
	// clusters.
	scopedAfter := &cliFakeProvisioner{clusters: map[string]bool{"t-1": true, "t-2": true, "other-1": true}}
	out, _, err := runCommandEnv(t, scopedAfter, map[string]string{"KIND_OCP_CONFIG": losingEnv}, recoverArgs...)
	if err != nil {
		t.Fatalf("the pasted recovery delete failed under the original environment: %v", err)
	}
	for _, want := range []string{"deleted t-1", "deleted t-2"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout = %q, want %q", out, want)
		}
	}
	if strings.Contains(out, "other-1") || !scopedAfter.clusters["other-1"] {
		t.Error("the pasted recovery delete must not touch clusters of other prefixes")
	}
}

// pasteEnv builds the environment a pasted command runs in: the test's
// own environment minus KIND_OCP_* and PATH, the stub directory first on
// PATH, and the given (losing) KIND_OCP_CONFIG.
func pasteEnv(stubDir, configEnv string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KIND_OCP_") || strings.HasPrefix(kv, "PATH=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "PATH="+stubDir+":/usr/bin:/bin", "KIND_OCP_CONFIG="+configEnv)
}

// The readiness gate must bite through the CLI: a cluster whose nodes
// never report Ready fails create (kind's wait reports timeouts as
// success).
func TestCreateFailsWhenNodesNeverReady(t *testing.T) {
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, false)}
	cfgFile := filepath.Join(t.TempDir(), "cfg.yaml")
	// A short nodeReady timeout keeps the test fast.
	content := "timeouts:\n  nodeReady: 10ms\n"
	if err := os.WriteFile(cfgFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	_, errOut, err := runCommand(t, prov, "create", "--prefix", "t", "--config", cfgFile,
		"--state-root", filepath.Join(t.TempDir(), "state"))
	if err == nil {
		t.Fatal("expected create to fail when nodes never become Ready")
	}
	if !strings.Contains(errOut, "waiting for nodes Ready") {
		t.Errorf("stderr = %q, want the readiness failure", errOut)
	}
	if !strings.Contains(errOut, "kind-ocp delete --config '' --prefix t") {
		t.Errorf("stderr = %q, want the cleanup command after a readiness failure", errOut)
	}
}

// The successful create hints at the kubeconfig command including the
// effective prefix and state root, shell-quoted.
func TestCreateSuccessPrintsQuotedKubeconfigHint(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "my state")
	prov := &cliFakeProvisioner{clusters: map[string]bool{}, api: newFakeAPIServer(t, true)}

	out, _, err := runCommand(t, prov, "create", "--prefix", "t", "--state-root", stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	want := "kubeconfig: kind-ocp kubeconfig <name> --config '' --prefix t --state-root " + shell.Quote(stateRoot)
	if !strings.Contains(out, want) {
		t.Errorf("stdout = %q, want the kubeconfig hint %q", out, want)
	}
}

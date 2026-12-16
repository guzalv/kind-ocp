package kindocp

// The delete proof loads the candidate's exported kubeconfig as
// untrusted data: kind preserves the user fields of the admin.conf
// inside the candidate's control-plane node, so the export can carry
// an exec credential plugin, a host file reference, or a proxy or TLS
// override. Every such field refuses the run before any credential
// resolution or request — a candidate on the wrong daemon cannot
// execute, read, or route on this machine before the ownership
// comparison refuses the delete.

import (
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
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stackrox/kind-ocp/layers"
)

// liveInstanceID is the kube-system UID the proof apiserver double
// serves: the recorded identity a proven candidate must match.
const liveInstanceID = "uid-live-instance"

// proofFixtures starts an https apiserver double answering the
// kube-system namespace read and returns the good-shape kubeconfig
// content pointing at it, a counter of requests that reached it, and a
// path the exec-plugin rows use as their run sentinel.
func proofFixtures(t *testing.T) (goodContent string, originHits *atomic.Int32, sentinel string) {
	t.Helper()
	originHits = &atomic.Int32{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"kube-system","uid":"` + liveInstanceID + `"}}`))
	}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kind-ocp-delete-proof-test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	goodContent = fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: kind-p-1
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: kind-p-1
  context:
    cluster: kind-p-1
    user: kind-p-1
current-context: kind-p-1
users:
- name: kind-p-1
  user:
    client-certificate-data: %s
    client-key-data: %s
`,
		srv.URL, b64(ca), b64(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		b64(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})))
	return goodContent, originHits, filepath.Join(t.TempDir(), "exec-ran")
}

// addUserField inserts a YAML fragment as another field of the user
// section; addClusterField the same for the cluster section.
func addUserField(base, extra string) string {
	return strings.Replace(base, "    client-key-data: ", "    "+extra+"    client-key-data: ", 1)
}

func addClusterField(base, extra string) string {
	return strings.Replace(base, "    certificate-authority-data: ", "    "+extra+"    certificate-authority-data: ", 1)
}

// refuseUntrustedExport runs one Delete whose candidate exports the
// given hostile kubeconfig content and asserts the security bar: the
// refusal wraps ErrUnproven, names the refused field, deletes nothing,
// and leaves the record and the tree intact.
func refuseUntrustedExport(t *testing.T, hostile string, wantField string) {
	t.Helper()
	cfg := testConfig(t, 1, "minimal")
	prov := newFakeProvisioner("p-1")
	prov.exportContent = hostile
	client := newTestClient(t, cfg, layers.NewRegistry(), prov)
	seedManagedRecord(t, client, "p-1", liveInstanceID)
	// No faked proofClientset: the production restricted reader runs.

	_, err := client.Delete(context.Background())
	if err == nil || !errors.Is(err, ErrUnproven) {
		t.Fatalf("Delete over an untrusted export = %v, want the unproven refusal", err)
	}
	for _, want := range []string{"reading the identity of p-1", "not the shape kind's export writes", wantField} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must name %q", err, want)
		}
	}
	if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
		t.Error("the candidate must survive the refusal, nothing deleted")
	}
	rec, found, rerr := client.store.Record("p-1")
	if rerr != nil || !found || rec.InstanceID != liveInstanceID {
		t.Errorf("record = (%v, %v, %v); the refusal must leave it intact", rec, found, rerr)
	}
	if _, serr := os.Stat(client.StateRoot()); serr != nil {
		t.Errorf("state tree must survive the refusal: %v", serr)
	}
}

func TestDeleteProofLoadsTheExportAsUntrustedData(t *testing.T) {
	good, originHits, sentinel := proofFixtures(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("candidate-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	execPlugin := `exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /usr/bin/touch
      interactiveMode: Never
      args:
      - ` + sentinel + "\n"

	// The good shape — exactly what kind's export writes — is the
	// ordinary proof, and it keeps working: the restricted reader
	// reads the candidate's identity through the live endpoint and
	// the delete proceeds.
	t.Run("the kind shape proves and deletes", func(t *testing.T) {
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.exportContent = good
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", liveInstanceID)

		deleted, err := client.Delete(context.Background())
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("Delete over the kind shape = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if n := originHits.Load(); n != 1 {
			t.Errorf("requests to the apiserver double = %d, want exactly 1 (the identity read)", n)
		}
		if _, serr := os.Stat(client.StateRoot()); !os.IsNotExist(serr) {
			t.Error("state dir must be removed by the delete")
		}
	})

	t.Run("an exec credential plugin refuses before anything runs", func(t *testing.T) {
		originHits.Store(0)
		refuseUntrustedExport(t, addUserField(good, execPlugin), "exec credential plugin")
		// The refusal preceded any credential resolution: the plugin
		// never ran on this machine.
		if _, serr := os.Stat(sentinel); serr == nil {
			t.Error("the exec credential plugin ran (its sentinel exists); the refusal must precede any credential resolution")
		}
		if n := originHits.Load(); n != 0 {
			t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
		}
	})

	t.Run("a tokenFile reference refuses before anything is read", func(t *testing.T) {
		originHits.Store(0)
		refuseUntrustedExport(t, addUserField(good, "tokenFile: "+tokenFile+"\n"), "tokenFile")
		if n := originHits.Load(); n != 0 {
			t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
		}
	})

	t.Run("a proxy-url refuses before any request", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxyHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		t.Cleanup(proxy.Close)
		originHits.Store(0)
		refuseUntrustedExport(t, addClusterField(good, "proxy-url: "+proxy.URL+"\n"), "proxy-url")
		if n := proxyHits.Load(); n != 0 {
			t.Errorf("requests to the candidate's proxy = %d, want 0 (the refusal precedes any request or dial)", n)
		}
		if n := originHits.Load(); n != 0 {
			t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
		}
	})

	t.Run("an insecure TLS override refuses", func(t *testing.T) {
		originHits.Store(0)
		refuseUntrustedExport(t, addClusterField(good, "insecure-skip-tls-verify: true\n"), "insecure-skip-tls-verify")
		if n := originHits.Load(); n != 0 {
			t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
		}
	})

	t.Run("a malformed export refuses without quoting its content", func(t *testing.T) {
		// A duplicate-name export fails at load, and client-go's
		// conversion error prints every colliding entry — credentials
		// included. The refusal must still fire (ErrUnproven, nothing
		// deleted, records intact) while quoting none of it: the CLI
		// prints this error.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.exportContent = strings.Replace(good, "users:\n- name: kind-p-1\n", "users:\n- name: kind-p-1\n- name: kind-p-1\n  user:\n    token: candidate-secret-token-value\n", 1)
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", liveInstanceID)
		// No faked proofClientset: the production restricted reader runs.

		_, err := client.Delete(context.Background())
		if err == nil || !errors.Is(err, ErrUnproven) {
			t.Fatalf("Delete over a duplicate-name export = %v, want the unproven refusal", err)
		}
		if !strings.Contains(err.Error(), "does not parse as a kubeconfig") {
			t.Errorf("error %q must carry the fixed load diagnostic", err)
		}
		if strings.Contains(err.Error(), "candidate-secret-token-value") {
			t.Errorf("error = %v, must not quote the export's content", err)
		}
		if !prov.clusters["p-1"] || len(prov.deleted) != 0 {
			t.Error("the candidate must survive the refusal, nothing deleted")
		}
		if rec, found, rerr := client.store.Record("p-1"); rerr != nil || !found || rec.InstanceID != liveInstanceID {
			t.Errorf("record = (%v, %v, %v); the refusal must leave it intact", rec, found, rerr)
		}
		if n := originHits.Load(); n != 0 {
			t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
		}
	})

	t.Run("recover deletes without loading the export", func(t *testing.T) {
		// --recover waives the proof, so the hostile export is never
		// even requested: the recovery path keeps its contract and
		// gains no new way to run foreign data.
		cfg := testConfig(t, 1, "minimal")
		prov := newFakeProvisioner("p-1")
		prov.exportContent = addUserField(good, execPlugin)
		client := newTestClient(t, cfg, layers.NewRegistry(), prov)
		seedManagedRecord(t, client, "p-1", liveInstanceID)

		deleted, err := client.Delete(context.Background(), DeleteOptions{Recover: true})
		if err != nil || !slices.Equal(deleted, []string{"p-1"}) {
			t.Fatalf("recover Delete over a hostile export = (%v, %v), want ([p-1], nil)", deleted, err)
		}
		if len(prov.exported) != 0 {
			t.Errorf("exports during recover = %v, want none (recover never loads the candidate's kubeconfig)", prov.exported)
		}
		if _, serr := os.Stat(sentinel); serr == nil {
			t.Error("the exec credential plugin ran during recover; the export must never be loaded")
		}
	})
}

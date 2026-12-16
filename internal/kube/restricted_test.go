package kube

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// kindShape builds the kubeconfig shape kind's export writes: an https
// server, the embedded CA, and the embedded client certificate pair.
// clusterExtra and userExtra add lines inside those sections; the
// removal cases rewrite the base instead.
func kindShape(server, caB64, certB64, keyB64, clusterExtra, userExtra string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: kind-p-1
  cluster:
    server: %s
    certificate-authority-data: %s
%scontexts:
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
%s`, server, caB64, clusterExtra, certB64, keyB64, userExtra)
}

// clientPair generates a self-signed client certificate pair, standing
// in for the pair kubeadm embeds in admin.conf.
func clientPair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kind-ocp-restricted-reader-test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// restrictedFixupre starts an https apiserver double answering the
// kube-system namespace read, and returns the good-shape kubeconfig
// content pointing at it plus a counter of the requests that reached
// it. The double requires no client certificate; the embedded pair is
// presented only if the double asks, so a throwaway self-signed pair
// exercises the exact shape kind writes.
func restrictedFixtures(t *testing.T) (content string, hits *atomic.Int32, sentinel string) {
	t.Helper()
	hits = &atomic.Int32{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/v1/namespaces/kube-system" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"kube-system","uid":"uid-live-instance"}}`))
	}))
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	certPEM, keyPEM := clientPair(t)
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	content = kindShape(srv.URL, b64(ca), b64(certPEM), b64(keyPEM), "", "")
	sentinel = filepath.Join(t.TempDir(), "exec-ran")
	return content, hits, sentinel
}

func writeRestrictedKubeconfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The restricted reader accepts the exact shape kind's export writes
// and reads the cluster identity through it: the ordinary kind proof
// keeps working, hermetically, against the https endpoint with the
// embedded CA and client pair.
func TestNewRestrictedClientsetAcceptsTheKindShape(t *testing.T) {
	content, hits, _ := restrictedFixtures(t)
	cs, err := NewRestrictedClientset(writeRestrictedKubeconfig(t, content))
	if err != nil {
		t.Fatalf("NewRestrictedClientset over the kind shape = %v, want success", err)
	}
	uid, err := ClusterInstanceID(context.Background(), cs)
	if err != nil {
		t.Fatalf("ClusterInstanceID through the restricted clientset = %v", err)
	}
	if uid != "uid-live-instance" {
		t.Errorf("ClusterInstanceID = %q, want the double's kube-system UID", uid)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("requests to the apiserver double = %d, want exactly 1", n)
	}
}

// The restricted reader applies the same privacy bar as every other
// kubeconfig load: the exported file is a cluster-admin credential.
func TestNewRestrictedClientsetRequiresPrivateKubeconfig(t *testing.T) {
	content, _, _ := restrictedFixtures(t)
	path := writeRestrictedKubeconfig(t, content)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRestrictedClientset(path); err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("NewRestrictedClientset(0644) = %v, want a mode rejection", err)
	}
}

// A file that does not parse refuses with a fixed diagnostic: the
// decoder's own error embeds the file's entries verbatim — client-go's
// duplicate-name conversion error prints them whole, credentials
// included — so the untrusted file's content is never quoted back.
func TestNewRestrictedClientsetLoadFailureQuotesNothing(t *testing.T) {
	// duplicateUsers: two users entries sharing one name, one carrying
	// a planted credential. client-go's list-to-map conversion fails on
	// the collision and its error prints every colliding entry.
	duplicateUsers := `apiVersion: v1
kind: Config
clusters:
- name: kind-p-1
  cluster:
    server: https://127.0.0.1:6443
    certificate-authority-data: aGVsbG8=
contexts:
- name: kind-p-1
  context:
    cluster: kind-p-1
    user: kind-p-1
current-context: kind-p-1
users:
- name: kind-p-1
  user:
    client-certificate-data: aGVsbG8=
    client-key-data: aGVsbG8=
- name: kind-p-1
  user:
    token: super-secret-duplicate-token
`
	binaryGarbage := "\x00\x01\x02not a kubeconfig at all\xff"
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"a duplicate-name export with a credential", duplicateUsers},
		{"binary garbage", binaryGarbage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeRestrictedKubeconfig(t, tc.content)
			cs, err := NewRestrictedClientset(path)
			if err == nil || cs != nil {
				t.Fatalf("NewRestrictedClientset = (%v, %v), want a refusal", cs, err)
			}
			for _, want := range []string{"does not parse as a kubeconfig", filepath.Base(path)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, must carry %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "super-secret-duplicate-token") {
				t.Errorf("error = %v, must not quote the file's content", err)
			}
		})
	}
}

// The restricted reader refuses every field outside the kind shape
// before any credential resolution or request: a candidate cannot
// execute an exec plugin, read a host file, or route through its own
// proxy while the proof is loading the export. The refused field is
// named; its value is not disclosed — a refused field can carry a
// credential.
func TestNewRestrictedClientsetRefusesForeignFields(t *testing.T) {
	base, hits, sentinel := restrictedFixtures(t)

	inCluster := func(extra string) string {
		return strings.Replace(base, "    certificate-authority-data: ", "    "+strings.TrimSpace(extra)+"\n    certificate-authority-data: ", 1)
	}
	inUser := func(extra string) string {
		return strings.Replace(base, "    client-key-data: ", "    "+strings.TrimSpace(extra)+"\n    client-key-data: ", 1)
	}
	const (
		secretToken  = "secret-token-value"
		secretUser   = "secret-basic-user"
		secretPass   = "secret-basic-pass"
		secretProxy  = "http://secret-user:secret-pass@proxy.example:3128"
		secretSNI    = "secret-tls-server-name"
		secretCAFile = "/etc/secret/ca.crt"
	)

	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "exec credential plugin",
			content: inUser(`exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /usr/bin/touch
      interactiveMode: Never
      args:
      - ` + sentinel),
			wantErr: "exec credential plugin",
		},
		{
			name:    "auth-provider",
			content: inUser("auth-provider:\n      name: gcp"),
			wantErr: "auth-provider",
		},
		{
			name:    "embedded token",
			content: inUser("token: " + secretToken),
			wantErr: "token",
		},
		{
			name:    "tokenFile reference",
			content: inUser("tokenFile: /var/run/secrets/token"),
			wantErr: "tokenFile",
		},
		{
			name:    "client-certificate file reference",
			content: inUser("client-certificate: " + secretCAFile),
			wantErr: "client-certificate",
		},
		{
			name:    "client-key file reference",
			content: inUser("client-key: " + secretCAFile),
			wantErr: "client-key",
		},
		{
			name:    "missing client certificate pair",
			content: strings.Replace(base, "    client-certificate-data: ", "    removed-data: ", 1),
			wantErr: "client-certificate-data",
		},
		{
			name:    "basic-auth credentials",
			content: inUser("username: " + secretUser + "\n    password: " + secretPass),
			wantErr: "basic-auth",
		},
		{
			name:    "impersonation fields",
			content: inUser("as: someone"),
			wantErr: "impersonation",
		},
		{
			name:    "user extensions",
			content: inUser("extensions:\n      - name: x"),
			wantErr: "",
		},
		{
			name:    "insecure-skip-tls-verify",
			content: inCluster("insecure-skip-tls-verify: true"),
			wantErr: "insecure-skip-tls-verify",
		},
		{
			name:    "certificate-authority file reference",
			content: inCluster("certificate-authority: " + secretCAFile),
			wantErr: "certificate-authority",
		},
		{
			name:    "missing certificate-authority-data",
			content: strings.Replace(base, "    certificate-authority-data: ", "    removed-data: ", 1),
			wantErr: "certificate-authority-data",
		},
		{
			name:    "proxy-url",
			content: inCluster("proxy-url: " + secretProxy),
			wantErr: "proxy-url",
		},
		{
			name:    "tls-server-name",
			content: inCluster("tls-server-name: " + secretSNI),
			wantErr: "tls-server-name",
		},
		{
			name:    "disable-compression",
			content: inCluster("disable-compression: true"),
			wantErr: "disable-compression",
		},
		{
			name:    "cluster extensions",
			content: inCluster("extensions:\n      - name: x"),
			wantErr: "",
		},
		{
			name:    "context namespace",
			content: strings.Replace(base, "    user: kind-p-1\n", "    user: kind-p-1\n    namespace: default\n", 1),
			wantErr: "namespace",
		},
		{
			name:    "no current context",
			content: strings.Replace(base, "current-context: kind-p-1\n", "", 1),
			wantErr: "current context",
		},
		{
			name:    "current context does not exist",
			content: strings.Replace(base, "current-context: kind-p-1", "current-context: kind-other", 1),
			wantErr: "current context",
		},
		{
			name:    "context names a missing cluster",
			content: strings.Replace(base, "    cluster: kind-p-1", "    cluster: kind-other", 1),
			wantErr: "cluster",
		},
		{
			name:    "context names a missing user",
			content: strings.Replace(base, "    user: kind-p-1", "    user: kind-other", 1),
			wantErr: "user",
		},
		{
			name:    "plain-http server",
			content: strings.Replace(base, "server: https://", "server: http://", 1),
			wantErr: "https",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, err := NewRestrictedClientset(writeRestrictedKubeconfig(t, tc.content))
			if err == nil || cs != nil {
				t.Fatalf("NewRestrictedClientset over %s = (%v, %v), want a refusal", tc.name, cs, err)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %v, want the refused field %q named", err, tc.wantErr)
			}
			for _, secret := range []string{secretToken, secretUser, secretPass, secretProxy, secretSNI, secretCAFile, sentinel} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error = %v, must not disclose the refused field's value (%q found)", err, secret)
				}
			}
			// The refusal happened before any request: the apiserver
			// double behind the good server URL saw nothing.
			if n := hits.Load(); n != 0 {
				t.Errorf("requests to the apiserver double = %d, want 0 (the refusal precedes any request)", n)
			}
		})
	}
	// The exec plugin's command never ran: refusal preceded any
	// credential resolution.
	if _, serr := os.Stat(sentinel); serr == nil {
		t.Error("the exec credential plugin ran (its sentinel exists); the refusal must precede any credential resolution")
	}
}

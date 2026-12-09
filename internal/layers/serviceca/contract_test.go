package serviceca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"testing"
	"time"
)

// The contract checks verified hermetically: the verification logic
// the layer's live probe runs is tested against certificates the test
// itself mints — a self-signed CA and a leaf shaped the way the
// operand shapes them — so a broken check fails here, not at a verify
// run.

// fixtureService and fixtureNamespace name the test's fixture the way
// the probe names its own: any service in any namespace, with the SAN
// contract derived from the pair.
const (
	fixtureService   = "proof"
	fixtureNamespace = "service-ca-proof"
)

// testSigner is a throwaway CA the tests mint leaves with: one key,
// one self-signed certificate, and the PEM bundle serving as a
// published CA.
type testSigner struct {
	key    *ecdsa.PrivateKey
	caCert *x509.Certificate
	caPEM  []byte
}

// newTestSigner mints a self-signed CA valid for the window the
// operand's signer uses.
func newTestSigner(t *testing.T) *testSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-service-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(26 * 30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testSigner{key: key, caCert: cert, caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// mintLeaf signs one leaf with the signer's CA, carrying exactly the
// given SANs, and returns tls.crt (leaf followed by the issuing CA,
// the operand's chain-writing) and tls.key. It panics on the key
// generation errors no test meaningfully handles.
func (s *testSigner) mintLeaf(sans []string) (crtPEM, keyPEM []byte) {
	return s.mintLeafWithWindow(sans, time.Now().Add(-time.Hour), time.Now().Add(2*365*24*time.Hour))
}

// mintLeafWithWindow is mintLeaf with an explicit validity window: the
// expiry regression mints a window that has already closed.
func (s *testSigner) mintLeafWithWindow(sans []string, notBefore, notAfter time.Time) (crtPEM, keyPEM []byte) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "proof.service-ca-proof.svc"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     sans,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, s.caCert, &key.PublicKey, s.key)
	if err != nil {
		panic(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	leaf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return append(leaf, s.caPEM...), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// testCA is a throwaway CA and the leaf it signed, PEM-encoded the
// way the operand encodes serving secrets: tls.crt carries the leaf
// followed by the issuing CA.
type testCA struct {
	caPEM       []byte
	leafPEM     []byte
	leafOnlyPEM []byte
	leafKey     []byte
}

// mintTestCA mints a self-signed CA and a leaf certificate carrying
// exactly the SANs the operand's issuer would put on the named
// Service, signed by that CA, with tls.crt shaped as leaf-plus-CA.
func mintTestCA(t *testing.T, sans []string) testCA {
	t.Helper()
	signer := newTestSigner(t)
	crt, key := signer.mintLeaf(sans)
	return testCA{
		caPEM:       signer.caPEM,
		leafPEM:     crt,
		leafOnlyPEM: crt[:len(crt)-len(signer.caPEM)],
		leafKey:     key,
	}
}

// mintTestCABundle mints a CA and a leaf signed by it, with the leaf
// additionally allowed to carry IP, email, and URI SANs and CA
// constraints — the shapes the strict-SAN and CA-as-leaf refusal
// tests need. It returns the CA bundle PEM, the leaf-only PEM, and
// the leaf's private key PEM.
func mintTestCABundle(t *testing.T, sans []string, ips []net.IP, emails []string, uris []*url.URL, leafIsCA bool) (caPEM, leafPEM, leafKeyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-service-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(26 * 30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "proof.service-ca-proof.svc"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(2 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              sans,
		IPAddresses:           ips,
		EmailAddresses:        emails,
		URIs:                  uris,
		BasicConstraintsValid: leafIsCA,
		IsCA:                  leafIsCA,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestVerifyServingSecretAcceptsWellFormedPair(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM, fixtureService, fixtureNamespace); err != nil {
		t.Errorf("a certificate chained to the CA with the exact SANs and its own key was refused: %v", err)
	}
}

// TestVerifyServingSecretRefusesWrongCA pins the path-verification
// half: tls.crt carries the leaf alone (no appended chain, so the
// cert-set comparison has nothing to compare) and the bundle is a CA
// that did not sign it — the refusal must come from x509 signature
// and path verification, not from an earlier set comparison.
func TestVerifyServingSecretRefusesWrongCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyServingSecret(ca.leafOnlyPEM, ca.leafKey, other.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate verified against a CA that did not sign it was accepted")
	}
}

func TestVerifyServingSecretRefusesWrongSANs(t *testing.T) {
	wrong := []string{"elsewhere.other-ns.svc", "elsewhere.other-ns.svc.cluster.local"}
	ca := mintTestCA(t, wrong)
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate whose SANs name another service was accepted")
	}
}

func TestVerifyServingSecretRefusesExtraSANs(t *testing.T) {
	extra := append(expectedSANs(fixtureService, fixtureNamespace), "extra.name.svc")
	ca := mintTestCA(t, extra)
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate carrying SANs beyond the two service DNS names was accepted")
	}
}

// TestVerifyServingSecretRefusesNonDNSSANs pins the security round's
// tightening: the issuer writes DNS names only, so only DNS names are
// constrained — a leaf carrying IP, email, or URI SANs alongside the
// right DNS names is refused rather than trusted on the names the
// check does constrain.
func TestVerifyServingSecretRefusesNonDNSSANs(t *testing.T) {
	caPEM, leafPEM, leafKey := mintTestCABundle(t, expectedSANs(fixtureService, fixtureNamespace),
		[]net.IP{net.ParseIP("10.0.0.1")}, nil, nil, false)
	if err := verifyServingSecret(leafPEM, leafKey, caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate carrying an IP SAN was accepted")
	}
	_, leafPEM, leafKey = mintTestCABundle(t, expectedSANs(fixtureService, fixtureNamespace),
		nil, []string{"someone@example.com"}, nil, false)
	if err := verifyServingSecret(leafPEM, leafKey, caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate carrying an email SAN was accepted")
	}
	uri, _ := url.Parse("https://example.com")
	_, leafPEM, leafKey = mintTestCABundle(t, expectedSANs(fixtureService, fixtureNamespace),
		nil, nil, []*url.URL{uri}, false)
	if err := verifyServingSecret(leafPEM, leafKey, caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate carrying a URI SAN was accepted")
	}
}

// TestVerifyServingSecretRefusesCACertificateAsLeaf pins the security
// round's tightening: a CA certificate — which would chain to the
// bundle that signed it, with the right DNS names and its own key —
// offered as the serving leaf is refused by name, not trusted because
// it verifies.
func TestVerifyServingSecretRefusesCACertificateAsLeaf(t *testing.T) {
	caPEM, caLeafPEM, caLeafKey := mintTestCABundle(t, expectedSANs(fixtureService, fixtureNamespace), nil, nil, nil, true)
	if err := verifyServingSecret(caLeafPEM, caLeafKey, caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a CA certificate offered as the serving leaf was accepted")
	}
}

func TestVerifyServingSecretRefusesMismatchedKey(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyServingSecret(ca.leafPEM, other.leafKey, ca.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a private key from another certificate was accepted as the certificate's pair")
	}
}

// TestVerifyServingSecretRefusesCertificateAsKey pins the key-pairing
// check's refusal of a non-key PEM: a certificate block where the
// private key belongs is not a private key.
func TestVerifyServingSecretRefusesCertificateAsKey(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafOnlyPEM, ca.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a certificate PEM was accepted as the private key")
	}
}

// TestVerifyRefusesLeafAsItsOwnCA is the regression test for the
// review-round false positive: the serving leaf itself, with its real
// key and no appended chain, used as the bundle. Go's x509
// verification accepts a one-certificate path when the leaf sits in
// the trust pool, so before the distinct-CA requirement both checks
// accepted this fixture. A CA bundle must anchor the serving
// certificate, not be it.
func TestVerifyServingSecretRefusesLeafAsItsOwnCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyServingSecret(ca.leafOnlyPEM, ca.leafKey, ca.leafOnlyPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("the serving certificate was accepted as its own CA bundle")
	}
}

func TestVerifyInjectedBundleRefusesLeafAsItsOwnCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyInjectedBundle(ca.leafOnlyPEM, ca.leafOnlyPEM, ca.leafOnlyPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("the serving certificate was accepted as its own injected CA bundle")
	}
}

func TestVerifyInjectedBundleAcceptsPublishedBundle(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyInjectedBundle(ca.caPEM, ca.caPEM, ca.leafPEM, fixtureService, fixtureNamespace); err != nil {
		t.Errorf("the published CA bundle injected verbatim and verifying the leaf was refused: %v", err)
	}
}

func TestVerifyInjectedBundleRefusesForeignBundle(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := verifyInjectedBundle(other.caPEM, ca.caPEM, ca.leafPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a bundle that is not the published CA was accepted")
	}
}

// TestVerifyKeypairChainAcceptsAMintedPair pins the chain-only entry
// point the compliance proof validates the operator's serving-cert
// secret through: a keypair whose leaf the bundle's CA signed, paired
// with its own key, validates with no service name checked — a leaf
// carrying other SANs validates too, the one deliberate difference
// from the layer's own check (the proof requires the chain; the
// operator's metrics Service owns the name).
func TestVerifyKeypairChainAcceptsAMintedPair(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := VerifyKeypairChain(ca.leafPEM, ca.leafKey, ca.caPEM); err != nil {
		t.Errorf("a keypair chained to the bundle with its own key was refused: %v", err)
	}
	elsewhere := mintTestCA(t, []string{"elsewhere.other-ns.svc", "elsewhere.other-ns.svc.cluster.local"})
	if err := VerifyKeypairChain(elsewhere.leafPEM, elsewhere.leafKey, elsewhere.caPEM); err != nil {
		t.Errorf("a keypair with other SANs was refused: %v — the entry point is chain-only", err)
	}
}

// TestVerifyKeypairChainRefusesAForeignCA pins the entry point's chain
// requirement: a pair that parses and pairs but chains to a CA the
// bundle never carried is refused.
func TestVerifyKeypairChainRefusesAForeignCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := VerifyKeypairChain(ca.leafPEM, ca.leafKey, other.caPEM); err == nil {
		t.Error("a keypair chaining to a CA the bundle never carried was accepted")
	}
}

// TestVerifyKeypairChainRefusesASelfAnchor pins the distinct-CA
// requirement on the chain-only path: the serving leaf offered as its
// own bundle is refused, the load-bearing Go behavior (a one-certificate
// path verifies when the leaf itself sits in the trust pool).
func TestVerifyKeypairChainRefusesASelfAnchor(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := VerifyKeypairChain(ca.leafOnlyPEM, ca.leafKey, ca.leafOnlyPEM); err == nil {
		t.Error("the serving leaf was accepted as its own CA bundle")
	}
}

func TestVerifyKeypairChainRefusesAMismatchedKey(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := VerifyKeypairChain(ca.leafPEM, other.leafKey, ca.caPEM); err == nil {
		t.Error("a private key from another certificate was accepted as the certificate's pair")
	}
}

func TestVerifyKeypairChainRefusesGarbageInputs(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	if err := VerifyKeypairChain(ca.leafPEM, ca.leafKey, []byte("not pem at all")); err == nil {
		t.Error("a non-PEM CA bundle was accepted")
	}
	if err := VerifyKeypairChain([]byte("not pem at all"), ca.leafKey, ca.caPEM); err == nil {
		t.Error("a non-PEM certificate was accepted")
	}
}

// TestVerifyKeypairChainRefusesAnExpiredLeaf pins the validity window
// on the chain-only path: it has no window check of its own, so the
// window is x509.Verify's CurrentTime — a leaf whose window closed,
// signed by the bundle's own CA, is refused, not trusted on its chain.
func TestVerifyKeypairChainRefusesAnExpiredLeaf(t *testing.T) {
	signer := newTestSigner(t)
	crt, key := signer.mintLeafWithWindow(expectedSANs(fixtureService, fixtureNamespace),
		time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour))
	if err := VerifyKeypairChain(crt, key, signer.caPEM); err == nil {
		t.Error("an expired leaf signed by the bundle's own CA was accepted")
	}
}

func TestParseCertsRefusesNonCertificatePEM(t *testing.T) {
	key := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte{1}})
	if _, err := parseCerts(key, "the test key"); err == nil {
		t.Error("a PEM block that is not a certificate was accepted as a certificate bundle")
	}
	if _, err := parseCerts([]byte("not pem at all"), "the test body"); err == nil {
		t.Error("non-PEM bytes were accepted as a certificate bundle")
	}
}

// TestVerifyServingSecretRefusesForeignChain pins the cert-set
// comparison: tls.crt whose appended chain cert is not the published
// CA.
func TestVerifyServingSecretRefusesForeignChain(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	other := mintTestCA(t, expectedSANs(fixtureService, fixtureNamespace))
	// tls.crt whose chain cert is not the published CA: refused.
	foreignChain := append(ca.leafPEM, other.caPEM...)
	if err := verifyServingSecret(foreignChain, ca.leafKey, ca.caPEM, fixtureService, fixtureNamespace); err == nil {
		t.Error("a tls.crt whose chain certificate is not the published CA was accepted")
	}
}

// TestSANShape pins the SAN contract's shape against the operand's
// own construction (certSubjectsForService, dnsSuffix cluster.local):
// exactly the two names, no wildcards for a ClusterIP service. The
// second case is the operator's own metrics Service — the one other
// annotated Service the render set carries, whose secret the operand
// signs the same way.
func TestSANShape(t *testing.T) {
	got := expectedSANs(fixtureService, fixtureNamespace)
	want := []string{"proof.service-ca-proof.svc", "proof.service-ca-proof.svc.cluster.local"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("expectedSANs = %v, want %v", got, want)
	}
	got = expectedSANs("metrics", OperatorNamespace)
	want = []string{"metrics." + OperatorNamespace + ".svc", "metrics." + OperatorNamespace + ".svc.cluster.local"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("expectedSANs(metrics) = %v, want %v", got, want)
	}
}

package serviceca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

// The contract checks verified hermetically: the verification logic
// the live proof runs is tested against certificates the test itself
// mints — a self-signed CA and a leaf shaped the way the operand
// shapes them — so a broken check fails here, not at the proof.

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
// exactly the SANs the operand's issuer would put on the proof
// Service, signed by that CA, with tls.crt shaped as leaf-plus-CA.
func mintTestCA(t *testing.T, sans []string) testCA {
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
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "proof.service-ca-proof.svc"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(2 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     sans,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leafOnlyPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	return testCA{
		caPEM:       caPEM,
		leafPEM:     append(leafOnlyPEM, caPEM...),
		leafOnlyPEM: leafOnlyPEM,
		leafKey:     pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

func TestVerifyServingSecretAcceptsWellFormedPair(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM); err != nil {
		t.Errorf("a certificate chained to the CA with the exact SANs and its own key was refused: %v", err)
	}
}

// TestVerifyServingSecretRefusesWrongCA pins the path-verification
// half: tls.crt carries the leaf alone (no appended chain, so the
// cert-set comparison has nothing to compare) and the bundle is a CA
// that did not sign it — the refusal must come from x509 signature
// and path verification, not from an earlier set comparison.
func TestVerifyServingSecretRefusesWrongCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	other := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafOnlyPEM, ca.leafKey, other.caPEM); err == nil {
		t.Error("a certificate verified against a CA that did not sign it was accepted")
	}
}

func TestVerifyServingSecretRefusesWrongSANs(t *testing.T) {
	wrong := []string{"elsewhere.other-ns.svc", "elsewhere.other-ns.svc.cluster.local"}
	ca := mintTestCA(t, wrong)
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM); err == nil {
		t.Error("a certificate whose SANs name another service was accepted")
	}
}

func TestVerifyServingSecretRefusesExtraSANs(t *testing.T) {
	extra := append(expectedSANs(ProofService, ProofNamespace), "extra.name.svc")
	ca := mintTestCA(t, extra)
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM); err == nil {
		t.Error("a certificate carrying SANs beyond the two service DNS names was accepted")
	}
}

func TestVerifyServingSecretRefusesMismatchedKey(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	other := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafPEM, other.leafKey, ca.caPEM); err == nil {
		t.Error("a private key from another certificate was accepted as the certificate's pair")
	}
}

// TestVerifyServingSecretRefusesCertificateAsKey pins the key-pairing
// check's refusal of a non-key PEM: a certificate block where the
// private key belongs is not a private key.
func TestVerifyServingSecretRefusesCertificateAsKey(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafOnlyPEM, ca.caPEM); err == nil {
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
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafOnlyPEM, ca.leafKey, ca.leafOnlyPEM); err == nil {
		t.Error("the serving certificate was accepted as its own CA bundle")
	}
}

func TestVerifyInjectedBundleRefusesLeafAsItsOwnCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyInjectedBundle(ca.leafOnlyPEM, ca.leafOnlyPEM, ca.leafOnlyPEM); err == nil {
		t.Error("the serving certificate was accepted as its own injected CA bundle")
	}
}

func TestVerifyInjectedBundleAcceptsPublishedBundle(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyInjectedBundle(ca.caPEM, ca.caPEM, ca.leafPEM); err != nil {
		t.Errorf("the published CA bundle injected verbatim and verifying the leaf was refused: %v", err)
	}
}

func TestVerifyInjectedBundleRefusesForeignBundle(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	other := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyInjectedBundle(other.caPEM, ca.caPEM, ca.leafPEM); err == nil {
		t.Error("a bundle that is not the published CA was accepted")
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
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	other := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	// tls.crt whose chain cert is not the published CA: refused.
	foreignChain := append(ca.leafPEM, other.caPEM...)
	if err := verifyServingSecret(foreignChain, ca.leafKey, ca.caPEM); err == nil {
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
	got := expectedSANs(ProofService, ProofNamespace)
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

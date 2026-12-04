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
	caPEM   []byte
	leafPEM []byte
	leafKey []byte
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
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	return testCA{
		caPEM:   caPEM,
		leafPEM: append(leafPEM, caPEM...),
		leafKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

func TestVerifyServingSecretAcceptsWellFormedPair(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, ca.caPEM); err != nil {
		t.Errorf("a certificate chained to the CA with the exact SANs and its own key was refused: %v", err)
	}
}

func TestVerifyServingSecretRefusesWrongCA(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	other := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	if err := verifyServingSecret(ca.leafPEM, ca.leafKey, other.caPEM); err == nil {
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

func TestKeyPairsRefusesNonKeyPEM(t *testing.T) {
	ca := mintTestCA(t, expectedSANs(ProofService, ProofNamespace))
	certs, err := parseCerts(ca.leafPEM, "the test chain")
	if err != nil || len(certs) == 0 {
		t.Fatalf("the test chain does not parse: %v", err)
	}
	if err := keyPairs(ca.leafPEM, certs[0], "tls.crt as key"); err == nil {
		t.Error("a certificate PEM was accepted as a private key")
	}
}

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

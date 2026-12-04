package serviceca

// The contract checks: everything the proof asserts about the bytes
// the service-ca mints, verified cryptographically — a certificate
// that chains to the published CA, SANs that are exactly the two
// service DNS names, a key that pairs with the certificate, and an
// injected CA bundle that is the published CA. Existence checks alone
// would prove nothing about who signed what.

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// servingCertSecretAnnotation and cabundleInjectionAnnotation are the
// two halves of the annotation contract, named here for the checks
// that read them.
const (
	servingCertSecretAnnotation = "service.beta.openshift.io/serving-cert-secret-name"
	cabundleInjectionAnnotation = "service.beta.openshift.io/inject-cabundle"
)

// expectedSANs returns the DNS names the operand's issuer puts on a
// ClusterIP service's certificate: the two service DNS names, short
// and cluster-local (the operand's certSubjectsForService with the
// dnsSuffix it is started with, "cluster.local"). A headless service
// would add the pod wildcards; the proof's Service is ClusterIP.
func expectedSANs(service, namespace string) []string {
	return []string{
		fmt.Sprintf("%s.%s.svc", service, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", service, namespace),
	}
}

// verifyServingSecret checks one minted serving secret against the
// published CA: the certificate parses as a chain whose first cert is
// the serving certificate and whose remaining certs are the published
// CA (the issuer writes the leaf followed by its issuing CA, so
// clients with a stale bundle still trust it), the leaf's SAN set is
// exactly the two expected service DNS names, it is inside its
// validity window and usable for server auth, it chains to the
// published CA (verified with x509 verification against the bundle as
// the trust roots, matching one of the SANs — not mere byte
// existence), and the private key pairs with the leaf's public key.
func verifyServingSecret(crtPEM, keyPEM, caBundlePEM []byte) error {
	chain, err := parseCerts(crtPEM, "tls.crt")
	if err != nil {
		return err
	}
	leaf := chain[0]
	published, err := parseCerts(caBundlePEM, "the published CA bundle")
	if err != nil {
		return err
	}
	if len(chain) > 1 && !sameCertSet(chain[1:], published) {
		return errors.New("tls.crt carries chain certificates that are not the published CA bundle (the issuer writes the leaf followed by its issuing CA)")
	}
	want := expectedSANs(ProofService, ProofNamespace)
	if !sameNames(leaf.DNSNames, want) {
		return fmt.Errorf("the certificate's SANs are %v, want exactly %v", leaf.DNSNames, want)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("the certificate is outside its validity window (%s to %s)", leaf.NotBefore, leaf.NotAfter)
	}
	roots := x509.NewCertPool()
	for _, cert := range published {
		roots.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName:     want[0],
		Roots:       roots,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		CurrentTime: now,
	}); err != nil {
		return fmt.Errorf("the certificate does not chain to the published CA (x509 verification): %w", err)
	}
	if err := keyPairs(keyPEM, leaf, "tls.key"); err != nil {
		return err
	}
	return nil
}

// verifyInjectedBundle checks the bundle the injector wrote into the
// annotated ConfigMap: it parses as a certificate bundle, it is the
// published CA (the same certificate set, compared by DER), and it
// verifies the serving certificate — the two halves of the contract
// meeting, the injected bundle actually anchoring the minted cert.
func verifyInjectedBundle(injectedPEM, publishedPEM, crtPEM []byte) error {
	injected, err := parseCerts(injectedPEM, "the injected service-ca.crt bundle")
	if err != nil {
		return err
	}
	published, err := parseCerts(publishedPEM, "the published CA bundle")
	if err != nil {
		return err
	}
	if !sameCertSet(injected, published) {
		return errors.New("the injected bundle is not the published CA bundle (the certificate sets differ)")
	}
	pool := x509.NewCertPool()
	for _, cert := range injected {
		pool.AddCert(cert)
	}
	chain, err := parseCerts(crtPEM, "tls.crt")
	if err != nil {
		return err
	}
	if _, err := chain[0].Verify(x509.VerifyOptions{
		DNSName:   expectedSANs(ProofService, ProofNamespace)[0],
		Roots:     pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("the injected bundle does not verify the minted serving certificate: %w", err)
	}
	return nil
}

// parseCerts parses every PEM certificate in body.
func parseCerts(body []byte, what string) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := body
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%s carries a PEM block of type %q, want CERTIFICATE", what, block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s carries an unparseable certificate: %w", what, err)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, fmt.Errorf("%s carries no PEM certificate", what)
	}
	return certs, nil
}

// keyPairs checks that keyPEM is the private key of cert: parsed as
// one of the key forms the operand writes, and equal in public key to
// the certificate's.
func keyPairs(keyPEM []byte, cert *x509.Certificate, what string) error {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return fmt.Errorf("%s carries no PEM block", what)
	}
	var public any
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		public = key.Public()
	} else if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		public = key.Public()
	} else if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		public = key
	} else {
		return fmt.Errorf("%s is neither an ECDSA nor an RSA private key", what)
	}
	if !publicKeysEqual(public, cert.PublicKey) {
		return fmt.Errorf("%s does not pair with the certificate's public key", what)
	}
	return nil
}

// publicKeysEqual compares two public keys through their encoded
// forms: the crypto interfaces carry no equality.
func publicKeysEqual(a, b any) bool {
	aDER, errA := x509.MarshalPKIXPublicKey(a)
	bDER, errB := x509.MarshalPKIXPublicKey(b)
	return errA == nil && errB == nil && string(aDER) == string(bDER)
}

// sameNames reports whether got is exactly want as a set.
func sameNames(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// sameCertSet reports whether two certificate lists carry the same
// certificates, compared by DER — order-insensitive, because nothing
// in the contract pins the bundle's order.
func sameCertSet(a, b []*x509.Certificate) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(certs []*x509.Certificate) []string {
		out := make([]string, 0, len(certs))
		for _, cert := range certs {
			out = append(out, string(cert.Raw))
		}
		sort.Strings(out)
		return out
	}
	g, w := key(a), key(b)
	for i := range g {
		if g[i] != w[i] {
			return false
		}
	}
	return true
}

// subjectLine renders one certificate's subject for the proof's log
// record.
func subjectLine(cert *x509.Certificate) string {
	return cert.Subject.String() + " valid " + cert.NotAfter.Format(time.RFC3339)
}

// renderSubjects renders a bundle's subjects for logs.
func renderSubjects(certs []*x509.Certificate) string {
	var parts []string
	for _, cert := range certs {
		parts = append(parts, subjectLine(cert))
	}
	return strings.Join(parts, "; ")
}

package serviceca

// The contract checks: everything the layer asserts about the bytes
// the service-ca mints, verified cryptographically — a certificate
// that chains to the published CA, SANs that are exactly the two
// service DNS names, a key that pairs with the certificate, and an
// injected CA bundle that is the published CA. Existence checks alone
// would prove nothing about who signed what.

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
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
// would add the pod wildcards; the check's Service is ClusterIP.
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
// exactly the two expected service DNS names and nothing else (no IP,
// email, or URI SANs, and not a CA certificate itself — a CA offered
// as the serving leaf is refused, not trusted because it verifies),
// it is inside its validity window and usable for server auth, it
// chains to the published CA (a verified x509 path to a CA in the
// bundle that is distinct from the leaf — not mere byte existence,
// and not the leaf anchoring itself), and the private key pairs with
// the leaf's public key.
func verifyServingSecret(crtPEM, keyPEM, caBundlePEM []byte, service, namespace string) error {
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
	want := expectedSANs(service, namespace)
	if !sameNames(leaf.DNSNames, want) {
		return fmt.Errorf("the certificate's SANs are %v, want exactly %v", leaf.DNSNames, want)
	}
	if len(leaf.IPAddresses) > 0 || len(leaf.EmailAddresses) > 0 || len(leaf.URIs) > 0 {
		return fmt.Errorf("the certificate carries SANs beyond the DNS names (IPs: %d, emails: %d, URIs: %d): the issuer writes DNS names only, so only DNS names are constrained", len(leaf.IPAddresses), len(leaf.EmailAddresses), len(leaf.URIs))
	}
	if leaf.IsCA {
		return errors.New("the serving certificate is itself a CA — a CA offered as the serving leaf is refused, not trusted because it verifies")
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("the certificate is outside its validity window (%s to %s)", leaf.NotBefore, leaf.NotAfter)
	}
	if err := verifyServingPath(leaf, published, now, expectedSANs(service, namespace)[0]); err != nil {
		return fmt.Errorf("the certificate does not chain to the published CA: %w", err)
	}
	// tls.X509KeyPair pairs tls.key with tls.crt's first certificate
	// (the leaf), in every key form the operand writes, without this
	// package owning key parsing.
	if _, err := tls.X509KeyPair(crtPEM, keyPEM); err != nil {
		return fmt.Errorf("tls.key does not pair with the certificate: %w", err)
	}
	return nil
}

// verifyInjectedBundle checks the bundle the injector wrote into the
// annotated ConfigMap: it parses as a certificate bundle, it is the
// published CA (the same certificate set, compared by DER), and it
// anchors the serving certificate through a verified x509 path to a
// CA distinct from the leaf — the two halves of the contract meeting.
func verifyInjectedBundle(injectedPEM, publishedPEM, crtPEM []byte, service, namespace string) error {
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
	chain, err := parseCerts(crtPEM, "tls.crt")
	if err != nil {
		return err
	}
	if err := verifyServingPath(chain[0], injected, time.Now(), expectedSANs(service, namespace)[0]); err != nil {
		return fmt.Errorf("the injected bundle does not anchor the minted serving certificate: %w", err)
	}
	return nil
}

// VerifyKeypairChain checks a TLS keypair against the CA bundle its
// signer published — the chain-only form of the path policy below,
// for consumers that hold a minted secret and its signer's bundle but
// verify no service name: tls.X509KeyPair pairs tls.key with tls.crt's
// leaf (in every key form the operand writes, without the caller
// owning key parsing), and the leaf must chain through a verified x509
// path to a CA in the bundle distinct from it. The compliance proof is
// the consumer; the layer's own contract check verifies the service
// name too and uses verifyServingSecret.
func VerifyKeypairChain(crtPEM, keyPEM, caBundlePEM []byte) error {
	pair, err := tls.X509KeyPair(crtPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("the keypair does not parse, or the key does not pair with the certificate: %w", err)
	}
	bundle, err := parseCerts(caBundlePEM, "the CA bundle")
	if err != nil {
		return err
	}
	return verifyServingPath(pair.Leaf, bundle, time.Now(), "")
}

// verifyServingPath runs the x509 path verification of the serving
// leaf against a bundle and requires the verified path to end at a CA
// in the bundle that is distinct from the leaf. A non-empty dnsName is
// verified against the leaf's SANs as part of the path verification;
// an empty one is chain-only. The distinct-CA requirement is
// load-bearing: Go accepts a one-certificate path when the leaf itself
// sits in the trust pool — no signature check, the pool cert is the
// anchor — so a bundle whose certificate is the serving leaf would
// otherwise anchor itself. The signer the operand mints is a real CA
// (IsCA, BasicConstraintsValid — library-go's CA template), so
// requiring a CA root costs the genuine bundle nothing.
func verifyServingPath(leaf *x509.Certificate, bundle []*x509.Certificate, now time.Time, dnsName string) error {
	for _, cert := range bundle {
		if cert.Equal(leaf) {
			return errors.New("the bundle carries the serving certificate itself — a CA bundle must anchor the serving certificate, not be it")
		}
	}
	pool := x509.NewCertPool()
	for _, cert := range bundle {
		pool.AddCert(cert)
	}
	chains, err := leaf.Verify(x509.VerifyOptions{
		DNSName:     dnsName,
		Roots:       pool,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		CurrentTime: now,
	})
	if err != nil {
		return err
	}
	root := chains[0][len(chains[0])-1]
	if len(chains[0]) < 2 || !root.IsCA || !root.BasicConstraintsValid {
		return errors.New("no verified path from the serving certificate to a CA in the bundle that is distinct from it")
	}
	return nil
}

// parseCerts parses every PEM certificate in body, in order. What
// names the body in errors; a body carrying PEM blocks that are not
// certificates, or certificates that do not parse, is refused.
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

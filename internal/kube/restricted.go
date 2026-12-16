package kube

import (
	"fmt"
	"net/url"

	"github.com/stackrox/kind-ocp/internal/fscheck"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// NewRestrictedClientset builds a clientset for a kubeconfig that is
// foreign data: the delete proof's export from a candidate cluster this
// run has not identified as its own. The file is never handed to
// client-go's config resolution — kind's export path preserves the user
// fields of the admin.conf inside the control-plane node, so an exec
// credential plugin, a host file reference, or a proxy URL in that file
// would otherwise execute, read, or route on this machine before the
// proof's comparison refuses the delete. The file is parsed as raw
// data, every field outside the shape kind's export writes is refused,
// and the client config is built by hand from the accepted fields
// alone. Refusal happens before any credential resolution or transport
// exists; the transport refuses redirects like every clientset here.
func NewRestrictedClientset(kubeconfigPath string) (kubernetes.Interface, error) {
	cfg, err := restrictedRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	httpClient, err := noRedirectHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("building clientset: %w", err)
	}
	return cs, nil
}

// restrictedRESTConfig loads a kubeconfig as untrusted data and builds
// a client config from only the fields kind's export writes: the HTTPS
// server endpoint, the embedded certificate-authority-data, and the
// embedded client-certificate-data and client-key-data. Loading a file
// through restrictedRESTConfig never resolves credentials, so nothing
// in it can execute or read on this machine.
func restrictedRESTConfig(kubeconfigPath string) (*rest.Config, error) {
	if err := fscheck.CheckPrivateFile(kubeconfigPath); err != nil {
		return nil, fmt.Errorf("using kubeconfig %s: %w", kubeconfigPath, err)
	}
	raw, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		// The decode error's text embeds the file's own entries —
		// client-go's duplicate-name conversion error prints them
		// whole, credentials included — so a load failure surfaces a
		// fixed diagnostic; the foreign file's contents are never
		// quoted back.
		return nil, fmt.Errorf("loading kubeconfig %s: the file does not parse as a kubeconfig; its content is untrusted and is not quoted", kubeconfigPath)
	}
	return restrictedConfigFrom(raw)
}

// restrictedConfigFrom validates the current context's cluster and user
// entries and builds the client config from them. Only the current
// context is resolved: entries the context does not name are inert
// bytes and are never read, so they are not validated either.
func restrictedConfigFrom(raw *clientcmdapi.Config) (*rest.Config, error) {
	if raw.CurrentContext == "" {
		return nil, refused("it carries no current context")
	}
	ctx, ok := raw.Contexts[raw.CurrentContext]
	if !ok {
		return nil, refused("its current context does not exist")
	}
	if ctx.Namespace != "" {
		return nil, refused("its context carries a namespace")
	}
	if len(ctx.Extensions) != 0 {
		return nil, refused("its context carries extensions")
	}
	cluster, ok := raw.Clusters[ctx.Cluster]
	if !ok {
		return nil, refused("its context names a cluster that does not exist")
	}
	if u, err := url.Parse(cluster.Server); err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, refused("its cluster's server is not an https endpoint")
	}
	if cluster.InsecureSkipTLSVerify {
		return nil, refused("its cluster sets insecure-skip-tls-verify")
	}
	if cluster.CertificateAuthority != "" {
		return nil, refused("its cluster carries a certificate-authority file reference, which is never read; only the embedded certificate-authority-data kind writes is accepted")
	}
	if len(cluster.CertificateAuthorityData) == 0 {
		return nil, refused("its cluster carries no embedded certificate-authority-data")
	}
	if cluster.TLSServerName != "" {
		return nil, refused("its cluster carries a tls-server-name")
	}
	if cluster.ProxyURL != "" {
		return nil, refused("its cluster carries a proxy-url, which is never honored")
	}
	if cluster.DisableCompression {
		return nil, refused("its cluster sets disable-compression")
	}
	if len(cluster.Extensions) != 0 {
		return nil, refused("its cluster carries extensions")
	}
	auth, ok := raw.AuthInfos[ctx.AuthInfo]
	if !ok {
		return nil, refused("its context names a user that does not exist")
	}
	if auth.Exec != nil {
		return nil, refused("its user carries an exec credential plugin, which is never run")
	}
	if auth.AuthProvider != nil {
		return nil, refused("its user carries an auth-provider, which is never run")
	}
	if auth.Token != "" {
		return nil, refused("its user carries a token")
	}
	if auth.TokenFile != "" {
		return nil, refused("its user carries a tokenFile reference, which is never read")
	}
	if auth.ClientCertificate != "" {
		return nil, refused("its user carries a client-certificate file reference, which is never read; only the embedded client-certificate-data kind writes is accepted")
	}
	if auth.ClientKey != "" {
		return nil, refused("its user carries a client-key file reference, which is never read; only the embedded client-key-data kind writes is accepted")
	}
	if len(auth.ClientCertificateData) == 0 || len(auth.ClientKeyData) == 0 {
		return nil, refused("its user carries no embedded client-certificate-data and client-key-data pair")
	}
	if auth.Username != "" || auth.Password != "" {
		return nil, refused("its user carries basic-auth credentials")
	}
	if auth.Impersonate != "" || auth.ImpersonateUID != "" || len(auth.ImpersonateGroups) != 0 || len(auth.ImpersonateUserExtra) != 0 {
		return nil, refused("its user carries impersonation fields")
	}
	if len(auth.Extensions) != 0 {
		return nil, refused("its user carries extensions")
	}
	cfg := &rest.Config{
		Host: cluster.Server,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   cluster.CertificateAuthorityData,
			CertData: auth.ClientCertificateData,
			KeyData:  auth.ClientKeyData,
		},
		QPS:         clientQPS,
		Burst:       clientBurst,
		ContentType: "application/json",
	}
	return cfg, nil
}

// refused builds the restricted reader's refusal: the field is named,
// its value is not — a refused field can carry a credential (a token, a
// proxy URL's userinfo) or a path its writer wanted read.
func refused(detail string) error {
	return fmt.Errorf("the kubeconfig is not the shape kind's export writes: %s", detail)
}

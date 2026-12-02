// Package assets embeds the manifest assets the builtin layers apply.
// Each layer's manifests live under a directory named for the layer;
// the owning layer decodes and validates them. Everything here is
// either hand-authored placeholder content or upstream-derived content
// guarded by regeneration markers and SHA pins (tools/regenerate).
package assets

import _ "embed"

// ConfigOpenshiftCRDs is the config-openshift layer's placeholder CRD
// manifest: 13 schema-less config.openshift.io CustomResourceDefinitions
// with the status subresource enabled.
//
//go:embed config-openshift/crds.yaml
var ConfigOpenshiftCRDs string

// ConfigOpenshiftObjects is the config-openshift layer's singleton
// manifest: APIServer/cluster, Infrastructure/cluster, and
// ClusterVersion/version, spec-only.
//
//go:embed config-openshift/objects.yaml
var ConfigOpenshiftObjects string

// PlatformObjectsObjects is the platform-objects layer's object
// manifest: the namespaces, config.openshift.io and
// operator.openshift.io singletons, the misc objects some ocp4-cis
// rules probe, and the four control-plane ConfigMaps that drive most
// ocp4-cis results. Two fields inside it are upstream content between
// BEGIN/END UPSTREAM markers; tools/regenerate rewrites exactly those.
//
//go:embed platform-objects/objects.yaml
var PlatformObjectsObjects string

// PlatformObjectsSCCs is the platform-objects layer's
// SecurityContextConstraints manifest: the standard SCC set the pinned
// upstream commit ships (13 manifests, nonroot-v2 and restricted-v2
// included), verbatim; tools/regenerate rewrites the whole file.
//
//go:embed platform-objects/sccs.yaml
var PlatformObjectsSCCs string

// SCCAdmissionWebhookMain is the scc-admission layer's webhook server,
// one of the two source files of the image the layer builds at create
// time. In place a normal, tested package of this repo; copied into
// the build context, a standalone stdlib-only module, so the image
// carries exactly the reviewed source.
//
//go:embed scc-admission/main.go
var SCCAdmissionWebhookMain string

// SCCAdmissionWebhookPatch is the webhook's admission patch logic, the
// second source file of the layer's image. See SCCAdmissionWebhookMain.
//
//go:embed scc-admission/patch.go
var SCCAdmissionWebhookPatch string

// RouteShimControllerMain is the route-shim layer's controller, one of
// the four source files of the image the layer builds at create time.
// In place a normal, tested package of this repo; copied into the
// build context, a standalone stdlib-only module, so the image carries
// exactly the reviewed source.
//
//go:embed route-shim/main.go
var RouteShimControllerMain string

// RouteShimControllerKubehttp is the controller's apiserver client.
// See RouteShimControllerMain.
//
//go:embed route-shim/kubehttp.go
var RouteShimControllerKubehttp string

// RouteShimControllerReconcile is the controller's decision core: the
// pure reconcile, status, and Service logic. See RouteShimControllerMain.
//
//go:embed route-shim/reconcile.go
var RouteShimControllerReconcile string

// RouteShimControllerLoop is the controller's poll loop and I/O. See
// RouteShimControllerMain.
//
//go:embed route-shim/loop.go
var RouteShimControllerLoop string

// MonitoringProofExporterMain is the monitoring layer's proof
// exporter, the source file of the image the layer builds at create
// time. In place a normal, tested package of this repo; copied into
// the build context, a standalone stdlib-only module, so the image
// carries exactly the reviewed source.
//
//go:embed monitoring-exporter/main.go
var MonitoringProofExporterMain string

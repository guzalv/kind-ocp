// Package builtin registers every builtin layer, in dependency-safe
// apply order — the only file that changes when a layer is added or
// removed. Order rationale: node-labels precedes its consumers for
// label-before-consumer order, though OLM itself schedules without
// the master label (the olm-only integration profile proves that
// live — verified for review must-3); the real openshift/api CRDs
// supersede the config-openshift placeholders; SCCs validate only
// against the real SCC CRD (openshift-api-crds before
// platform-objects); scc-admission depends on nothing; route-shim
// needs the Route CRD (openshift-api-crds before route-shim);
// service-ca needs the servicecas and config CRDs
// (openshift-api-crds before service-ca) and its operand's pods need
// the SCC UID injection at admission (scc-admission before
// service-ca: a webhook that arrives after the operand pod was
// created unmutated cannot help it); machine-config needs the config
// and machineconfiguration CRDs plus the master node label
// (openshift-api-crds and node-labels before machine-config) and its
// operand pods mount serving-cert secrets the service-ca signer mints
// (service-ca before machine-config); monitoring installs through
// OLM (olm before monitoring). The same "needs" edges are enforced
// per-composition by each layer's Prerequisites (see
// layers.PrerequisiteLayer).
package builtin

import (
	"github.com/stackrox/kind-ocp/internal/layers/configopenshift"
	"github.com/stackrox/kind-ocp/internal/layers/machineconfig"
	"github.com/stackrox/kind-ocp/internal/layers/monitoring"
	"github.com/stackrox/kind-ocp/internal/layers/nodelabels"
	"github.com/stackrox/kind-ocp/internal/layers/olm"
	"github.com/stackrox/kind-ocp/internal/layers/openshiftapicrds"
	"github.com/stackrox/kind-ocp/internal/layers/platformobjects"
	"github.com/stackrox/kind-ocp/internal/layers/routeshim"
	"github.com/stackrox/kind-ocp/internal/layers/sccadmission"
	"github.com/stackrox/kind-ocp/internal/layers/serviceca"
	"github.com/stackrox/kind-ocp/layers"
)

// NewRegistry returns a registry with every builtin layer registered, in
// registration order.
func NewRegistry() *layers.Registry {
	reg := layers.NewRegistry()
	mustRegister(reg, configopenshift.Layer{})
	mustRegister(reg, nodelabels.Layer{})
	mustRegister(reg, olm.Layer{})
	mustRegister(reg, openshiftapicrds.Layer{})
	mustRegister(reg, platformobjects.Layer{})
	mustRegister(reg, sccadmission.Layer{})
	mustRegister(reg, serviceca.Layer{})
	mustRegister(reg, machineconfig.Layer{})
	mustRegister(reg, routeshim.Layer{})
	mustRegister(reg, monitoring.Layer{})
	return reg
}

// mustRegister registers a builtin layer; it panics only on a duplicate
// name among the static registrations above — a programming error.
func mustRegister(reg *layers.Registry, l layers.Layer) {
	if err := reg.Register(l); err != nil {
		panic(err)
	}
}

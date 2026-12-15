package main

// This file is the shim's decision core: everything here is pure —
// Routes, Services, and domains in; verdicts, Service shapes, and
// status shapes out. The loop (loop.go) does the I/O. Keeping the two
// apart is what lets the reconcile, status, and Service logic be
// driven by hermetic tests, and what keeps a bad Route from ever
// reaching the apiserver without a named refusal.

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The fixed wiring of the shim's own objects. The Service name is
// derived from the Route's name, so the 63-byte DNS-label limit binds
// the two: a Route name too long for the derivation is refused, not
// truncated (a truncated name could collide with another Route's).
const (
	// routerName is the IngressController the domain is read from:
	// "default", the one the platform-objects layer applies.
	routerName = "default"
	// serviceSuffix builds the owned Service's name from the Route's.
	serviceSuffix = "-route-shim"
	// routeAPIVersion and routeKind build the ownerReference that
	// makes the apiserver's garbage collector own the Service's
	// removal.
	routeAPIVersion = "route.openshift.io/v1"
	routeKind       = "Route"
	// conditionAdmitted is the one condition type the shim writes.
	conditionAdmitted = "Admitted"
)

// The refusal reasons. Every reason names a cause the Route's author
// can act on; the message under it says exactly what the shim lacks.
const (
	reasonNoDomainSource    = "NoDomainSource"
	reasonDomainReadFailed  = "DomainSourceReadFailed"
	reasonUnsupportedTLS    = "UnsupportedTermination"
	reasonUnsupportedName   = "UnsupportedRouteName"
	reasonBackendMissing    = "BackendNotFound"
	reasonBackendShape      = "UnsupportedBackend"
	reasonAlternateBackends = "UnsupportedAlternateBackends"
	reasonPortUnresolved    = "UnresolvedTargetPort"
	reasonUnsupportedProto  = "UnsupportedProtocol"
	reasonCollision         = "ServiceNameCollision"
	reasonStaleOwned        = "StaleOwnedService"
)

// intOrString is the API's string-or-number port shape.
type intOrString struct {
	IsString bool
	Str      string
	Int      int64
}

func (v intOrString) MarshalJSON() ([]byte, error) {
	if v.IsString {
		return json.Marshal(v.Str)
	}
	return json.Marshal(v.Int)
}

func (v *intOrString) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		v.IsString = true
		return json.Unmarshal(b, &v.Str)
	}
	v.IsString = false
	return json.Unmarshal(b, &v.Int)
}

// objectMeta carries only the metadata fields the shim reads or
// writes. A Service's unknown fields are preserved by the raw
// read-modify-write (below), never by re-marshaling this struct.
type objectMeta struct {
	Name            string            `json:"name,omitempty"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// route is the slice of route.openshift.io/v1 the shim consumes. The
// TLS key material a Route can carry inline (spec.tls.certificate,
// spec.tls.key) is deliberately absent: the shim reads only the
// termination mode, and what it never decodes it can never log. The
// backend weight is a pointer so omitted (the CRD's default, 100) and
// explicit zero (the API's "send no traffic to this backend") decode
// distinctly — collapsing them would admit a disabled backend.
type route struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		Host           string          `json:"host,omitempty"`
		WildcardPolicy string          `json:"wildcardPolicy,omitempty"`
		To             routeBackendRef `json:"to"`
		// AlternateBackends is the Route CRD's traffic-split backends
		// beside spec.to. The shim decodes the entries only to count
		// them: the whole feature is refused on the Route's face
		// (below), so no entry's value is ever resolved or fetched.
		AlternateBackends []routeBackendRef `json:"alternateBackends,omitempty"`
		Port              *struct {
			TargetPort intOrString `json:"targetPort"`
		} `json:"port,omitempty"`
		TLS *struct {
			Termination string `json:"termination"`
		} `json:"tls,omitempty"`
	} `json:"spec"`
	Status struct {
		Ingress []routeIngress `json:"ingress,omitempty"`
	} `json:"status"`
}

// routeBackendRef is one backend reference under spec: spec.to, or an
// entry of spec.alternateBackends. The weight is a pointer for the
// same reason spec.to's is: an unset weight is the CRD's default 100,
// a present zero is the API's "send no traffic here", and collapsing
// them would admit a disabled backend.
type routeBackendRef struct {
	Kind   string `json:"kind,omitempty"`
	Name   string `json:"name"`
	Weight *int64 `json:"weight,omitempty"`
}

// routeIngress is the status shape the real router writes and the shim
// mirrors: host, routerName, wildcardPolicy, and the Admitted
// condition.
type routeIngress struct {
	Host           string      `json:"host,omitempty"`
	RouterName     string      `json:"routerName,omitempty"`
	WildcardPolicy string      `json:"wildcardPolicy,omitempty"`
	Conditions     []routeCond `json:"conditions,omitempty"`
}

type routeCond struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// serviceSummary is the slice of a target Service the decision needs.
type serviceSummary struct {
	Name     string
	Selector map[string]string
	Ports    []servicePort
}

type servicePort struct {
	Name       string      `json:"name,omitempty"`
	Port       int64       `json:"port"`
	TargetPort intOrString `json:"targetPort"`
	NodePort   int64       `json:"nodePort,omitempty"`
	Protocol   string      `json:"protocol,omitempty"`
}

// backend is the resolved exposure a Route's NodePort Service carries:
// the target Service's pod selector and the one backend port the
// Route's contract names.
type backend struct {
	selector   map[string]string
	port       int64
	targetPort intOrString
}

// verdict is the shim's decision for one Route. admitted means the
// Route gets a NodePort; every other verdict is a named refusal that
// leaves no owned Service behind.
type verdict struct {
	admitted bool
	reason   string
	message  string
	host     string
	backend  backend
}

// refuse builds a refusal verdict.
func refuse(reason, message string) verdict {
	return verdict{admitted: false, reason: reason, message: message}
}

// domain is where a hostless Route's host comes from: the
// IngressController default the platform-objects layer applies. An
// empty string means the source is missing — the shim never invents a
// domain.
type domain string

// routeOnlyRefusal returns the refusal the Route's own fields name —
// every check that needs no cluster input — and refused=false when the
// Route is not refused on its face. decide runs these same checks as
// its head, so the loop can resolve a face refusal before it reads
// anything: no lookup failure can then leave standing an exposure the
// Route itself already refuses.
func routeOnlyRefusal(r route) (verdict, bool) {
	if name := r.Metadata.Name; !validDNS1123Label(name + serviceSuffix) {
		return refuse(reasonUnsupportedName,
			fmt.Sprintf("the Route's name %q leaves no room for the owned Service's %q suffix within the 63-byte DNS-label limit: the shim derives the Service name as <route-name>%s and never truncates it, which could collide with another Route", name, serviceSuffix, serviceSuffix)), true
	}
	if kind := r.Spec.To.Kind; kind != "" && kind != "Service" {
		return refuse(reasonBackendShape,
			fmt.Sprintf("spec.to.kind %q is not Service: the shim resolves only same-namespace Service backends", kind)), true
	}
	// The CRD requires only that spec.to.name be nonempty — it is the
	// one Route field that can carry path metacharacters into the
	// backend lookup's request URL, so a name that cannot be a Service
	// name is refused before any request is built.
	if name := r.Spec.To.Name; !validDNS1123Label(name) {
		return refuse(reasonBackendShape,
			fmt.Sprintf("spec.to.name %q is not a Service name (at most 63 bytes of lowercase alphanumeric or '-'): the Route CRD requires only that it be nonempty, and the shim resolves the backend by interpolating that name into its Service lookup — a name that is not a Service name is refused, never fetched", name)), true
	}
	if w := r.Spec.To.Weight; w != nil && *w == 0 {
		return refuse(reasonBackendShape,
			fmt.Sprintf("spec.to.weight is 0: the Route's contract sends no traffic to the backend %q (the CRD defaults an unset weight to 100), so the shim exposes nothing for it — refusing rather than exposing a backend the Route disabled", r.Spec.To.Name)), true
	}
	// Weighted splitting across backends is router behavior: a
	// NodePort forwards everything to one backend, so admitting this
	// Route would silently drop the split its spec promises.
	if n := len(r.Spec.AlternateBackends); n > 0 {
		return refuse(reasonAlternateBackends,
			fmt.Sprintf("spec.alternateBackends names %d backend(s) beside spec.to: splitting traffic between backends by weight is router behavior the NodePort shim cannot provide, and admitting this Route would expose spec.to's backend alone, silently dropping the split the Route's contract promises — remove spec.alternateBackends to expose the primary backend", n)), true
	}
	if tls := r.Spec.TLS; tls != nil && tls.Termination == "edge" {
		return refuse(reasonUnsupportedTLS,
			fmt.Sprintf("spec.tls.termination %q asks the router to terminate TLS at the edge and speak plain HTTP to the backend, which the shim does not do: it forwards the backend's own bytes, so the Route's HTTPS contract could not be served — refusing rather than forwarding a broken path (passthrough and reencrypt carry the backend's own TLS and are admitted)", tls.Termination)), true
	}
	return verdict{}, false
}

// backendRefusal returns the refusal the Route's backend names — every
// check that needs the backend read but not the domain — and, when the
// backend settles nothing, the resolved backend the admit path
// exposes. decide runs these same checks as its middle, so the loop
// can resolve a backend refusal once the backend is read and before
// the domain read: no domain value can change a verdict the backend's
// own state already settles (every refusal's status carries no host),
// so a domain read that fails for its own reasons cannot leave
// standing an exposure the backend refuses. The caller has already
// resolved routeOnlyRefusal.
func backendRefusal(r route, svc *serviceSummary) (verdict, backend, bool) {
	if svc == nil {
		return refuse(reasonBackendMissing,
			fmt.Sprintf("the target Service %s/%s does not exist", r.Metadata.Namespace, r.Spec.To.Name)), backend{}, true
	}
	if len(svc.Selector) == 0 {
		return refuse(reasonBackendShape,
			fmt.Sprintf("the target Service %s/%s carries no pod selector: the shim routes by the Service's selector, not by Endpoints (a manually managed Endpoints Service cannot be served)", r.Metadata.Namespace, svc.Name)), backend{}, true
	}
	port, err := resolvePort(r, svc)
	if err != nil {
		return refuse(reasonPortUnresolved, err.Error()), backend{}, true
	}
	if proto := port.Protocol; proto != "" && proto != "TCP" {
		return refuse(reasonUnsupportedProto, fmt.Sprintf(
			"the Route's port resolves to port %d of the target Service %s/%s, which speaks %s: the shim forwards TCP only, the transport the real router forwards, so this backend cannot be served through its NodePort — point spec.port.targetPort at a TCP port instead",
			port.Port, svc.Name, r.Metadata.Namespace, proto)), backend{}, true
	}
	return verdict{}, backend{selector: copySelector(svc.Selector), port: port.Port, targetPort: port.TargetPort}, false
}

// decide is the shim's whole routing decision for one Route, given the
// target Service (nil when it does not exist) and the domain read. It
// touches nothing else: no I/O, no clock, so every refusal is
// reproducible in a test. The refusals are ordered the way the loop
// resolves them — the Route's face, then the backend, then the domain
// source — so each is settled by inputs the ones before it already
// read, and no read failure can hold hostage a refusal the inputs
// already in hand settle.
func decide(r route, svc *serviceSummary, dom domain) verdict {
	if v, refused := routeOnlyRefusal(r); refused {
		return v
	}
	v, b, refused := backendRefusal(r, svc)
	if refused {
		return v
	}
	if r.Spec.Host == "" && dom == "" {
		return refuse(reasonNoDomainSource,
			"spec.host is unset and the domain source is missing: the IngressController default in openshift-ingress-operator (applied by the platform-objects layer) does not exist or carries no spec.domain — the shim never invents a domain")
	}
	return verdict{
		admitted: true,
		host:     routeHost(r, dom),
		backend:  b,
	}
}

// resolvePort maps the Route's spec.port.targetPort onto the target
// Service's ports and returns the matched port. A name matches a
// Service port's name; a number matches the pod port a Service port
// targets, then the Service port itself. An unset spec.port takes the
// Service's only port — several ports with no spec.port is ambiguous
// for a one-NodePort-per-Route shim and is refused, not guessed.
func resolvePort(r route, svc *serviceSummary) (servicePort, error) {
	if r.Spec.Port == nil {
		if len(svc.Ports) != 1 {
			return servicePort{}, fmt.Errorf("spec.port is unset and the target Service %s/%s carries %d ports: name the backend port via spec.port.targetPort (the shim serves one port per Route)", svc.Name, r.Metadata.Namespace, len(svc.Ports))
		}
		return svc.Ports[0], nil
	}
	wanted := r.Spec.Port.TargetPort
	if wanted.IsString {
		for _, p := range svc.Ports {
			if p.Name == wanted.Str {
				return p, nil
			}
		}
		return servicePort{}, fmt.Errorf("spec.port.targetPort %q matches no port of the target Service %s/%s (its ports are named %v)", wanted.Str, svc.Name, r.Metadata.Namespace, portNames(svc))
	}
	for _, p := range svc.Ports {
		if p.TargetPort.Int == wanted.Int && !p.TargetPort.IsString {
			return p, nil
		}
	}
	for _, p := range svc.Ports {
		if p.Port == wanted.Int {
			return p, nil
		}
	}
	return servicePort{}, fmt.Errorf("spec.port.targetPort %d matches no pod port or Service port of the target Service %s/%s", wanted.Int, svc.Name, r.Metadata.Namespace)
}

func portNames(svc *serviceSummary) []string {
	names := make([]string, 0, len(svc.Ports))
	for _, p := range svc.Ports {
		if p.Name == "" {
			names = append(names, fmt.Sprintf("%d", p.Port))
		} else {
			names = append(names, p.Name)
		}
	}
	return names
}

// routeHost is the host the status publishes: spec.host when set, else
// <name>-<namespace>.<domain> — the real router's shape.
func routeHost(r route, dom domain) string {
	if r.Spec.Host != "" {
		return r.Spec.Host
	}
	return fmt.Sprintf("%s-%s.%s", r.Metadata.Name, r.Metadata.Namespace, string(dom))
}

// copySelector returns a private copy of a selector, so the rendered
// Service never shares a map with a parsed one.
func copySelector(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// shimServiceName is the owned Service's name for one Route.
func shimServiceName(routeName string) string {
	return routeName + serviceSuffix
}

// ownsService reports whether the stored Service belongs to this
// Route: an ownerReference naming this Route's UID. A Service owned by
// another Route UID is stale (a same-name predecessor; the garbage
// collector owns its removal), and anything else is a foreign object
// the shim must never touch.
type serviceOwnership int

const (
	ownedByThisRoute serviceOwnership = iota
	ownedByStaleRoute
	foreignService
)

func ownershipOf(stored serviceObject, r route) serviceOwnership {
	metadata, _ := stored.raw["metadata"].(map[string]any)
	refs, _ := metadata["ownerReferences"].([]any)
	for _, entry := range refs {
		ref, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		apiVersion, _ := ref["apiVersion"].(string)
		kind, _ := ref["kind"].(string)
		if apiVersion == routeAPIVersion && kind == routeKind {
			uid, _ := ref["uid"].(string)
			if uid == r.Metadata.UID {
				return ownedByThisRoute
			}
			return ownedByStaleRoute
		}
	}
	return foreignService
}

// serviceObject is the raw Service the loop reads and writes. It keeps
// the whole stored JSON so an update can carry every field the
// apiserver owns (clusterIP, allocated nodePort) instead of dropping
// them.
type serviceObject struct {
	raw map[string]any
}

func parseService(body []byte) (serviceObject, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return serviceObject{}, fmt.Errorf("parsing the Service: %w", err)
	}
	return serviceObject{raw: raw}, nil
}

// summary extracts the decision's view of one stored Service.
func (s serviceObject) summary(name string) *serviceSummary {
	spec, _ := s.raw["spec"].(map[string]any)
	if spec == nil {
		return &serviceSummary{Name: name}
	}
	selector, _ := spec["selector"].(map[string]any)
	sel := make(map[string]string, len(selector))
	for k, v := range selector {
		if str, ok := v.(string); ok {
			sel[k] = str
		}
	}
	var ports []servicePort
	if list, ok := spec["ports"].([]any); ok {
		for _, entry := range list {
			p, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			port := servicePort{}
			if v, ok := p["name"].(string); ok {
				port.Name = v
			}
			if v, ok := asInt64(p["port"]); ok {
				port.Port = v
			}
			if v, ok := asInt64(p["nodePort"]); ok {
				port.NodePort = v
			}
			if v, ok := p["protocol"].(string); ok {
				port.Protocol = v
			}
			port.TargetPort = parseIntOrString(p["targetPort"])
			ports = append(ports, port)
		}
	}
	return &serviceSummary{Name: name, Selector: sel, Ports: ports}
}

// asInt64 reads one JSON number in either form it reaches this code:
// float64 from encoding/json, int when a test builds the map in Go.
func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case int:
		return int64(t), true
	case int64:
		return t, true
	}
	return 0, false
}

func parseIntOrString(v any) intOrString {
	switch t := v.(type) {
	case string:
		return intOrString{IsString: true, Str: t}
	default:
		if n, ok := asInt64(v); ok {
			return intOrString{Int: n}
		}
	}
	return intOrString{}
}

// desiredServiceJSON renders the owned Service for creation: type
// NodePort, the target Service's selector, the resolved backend port.
func desiredServiceJSON(r route, b backend) ([]byte, error) {
	controller := true
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":      shimServiceName(r.Metadata.Name),
			"namespace": r.Metadata.Namespace,
			"ownerReferences": []any{map[string]any{
				"apiVersion": routeAPIVersion,
				"kind":       routeKind,
				"name":       r.Metadata.Name,
				"uid":        r.Metadata.UID,
				"controller": controller,
			}},
		},
		"spec": map[string]any{
			"type":     "NodePort",
			"selector": b.selector,
			"ports": []any{map[string]any{
				"port":       b.port,
				"targetPort": b.targetPort,
				"protocol":   "TCP",
			}},
		},
	}
	return json.Marshal(obj)
}

// serviceMatches reports whether the stored Service already carries
// exactly what the verdict resolved: the shim's fields only — type,
// selector, the one port's numbers, and its TCP protocol (the
// transport the shim writes; anything else under the shim's own
// Service is drift the next update repairs). Everything else is the
// apiserver's and stays untouched.
func (s serviceObject) serviceMatches(b backend) bool {
	spec, _ := s.raw["spec"].(map[string]any)
	if spec == nil {
		return false
	}
	if t, _ := spec["type"].(string); t != "NodePort" {
		return false
	}
	sel, _ := spec["selector"].(map[string]any)
	if !sameSelector(sel, b.selector) {
		return false
	}
	ports, _ := spec["ports"].([]any)
	if len(ports) != 1 {
		return false
	}
	port, ok := ports[0].(map[string]any)
	if !ok {
		return false
	}
	if p, ok := asInt64(port["port"]); !ok || p != b.port {
		return false
	}
	if proto, _ := port["protocol"].(string); proto != "TCP" {
		return false
	}
	return sameTargetPort(port["targetPort"], b.targetPort)
}

func sameSelector(stored map[string]any, want map[string]string) bool {
	if len(stored) != len(want) {
		return false
	}
	for k, v := range want {
		s, ok := stored[k].(string)
		if !ok || s != v {
			return false
		}
	}
	return true
}

func sameTargetPort(stored any, want intOrString) bool {
	got := parseIntOrString(stored)
	if got.IsString != want.IsString {
		return false
	}
	if got.IsString {
		return got.Str == want.Str
	}
	return got.Int == want.Int
}

// updateServiceJSON merges the verdict's fields into the stored raw
// object, carrying every apiserver-owned field (clusterIP, the
// allocated nodePort) unchanged. The stored resourceVersion makes the
// PUT conflict rather than clobber on a concurrent writer.
func (s serviceObject) updateServiceJSON(b backend) ([]byte, error) {
	out := deepCopyMap(s.raw)
	spec, _ := out["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
		out["spec"] = spec
	}
	spec["type"] = "NodePort"
	spec["selector"] = copySelector(b.selector)
	var nodePort any
	if ports, ok := spec["ports"].([]any); ok && len(ports) == 1 {
		if p, ok := ports[0].(map[string]any); ok {
			if v, ok := p["nodePort"]; ok {
				nodePort = v
			}
		}
	}
	port := map[string]any{
		"port":       b.port,
		"targetPort": b.targetPort,
		"protocol":   "TCP",
	}
	if nodePort != nil {
		// Keep the allocated nodePort: an update without it would
		// allocate a fresh one and churn the exposure.
		port["nodePort"] = nodePort
	}
	spec["ports"] = []any{port}
	return json.Marshal(out)
}

// desiredIngress computes the one ingress entry the verdict writes:
// host, router name, wildcard policy, and the Admitted condition, with
// the condition's transition time preserved while its status is
// unchanged — the way the real router treats transitions. The status
// write and the idempotence check both read this one shape, so the
// two can never disagree about what "already settled" means.
func desiredIngress(r route, v verdict, now string) routeIngress {
	cond := routeCond{Type: conditionAdmitted, Status: "False", Reason: v.reason, Message: v.message}
	if v.admitted {
		cond.Status = "True"
	}
	if existing := findAdmitted(r); existing != nil && existing.Status == cond.Status && existing.LastTransitionTime != "" {
		cond.LastTransitionTime = existing.LastTransitionTime
	} else {
		cond.LastTransitionTime = now
	}
	return routeIngress{
		Host:           v.host,
		RouterName:     routerName,
		WildcardPolicy: wildcardPolicy(r),
		Conditions:     []routeCond{cond},
	}
}

// statusJSON renders the status-subresource body: exactly one ingress
// entry, the shim's own.
func statusJSON(r route, v verdict, now string) ([]byte, error) {
	body := map[string]any{
		"apiVersion": routeAPIVersion,
		"kind":       routeKind,
		"metadata": map[string]any{
			"name":            r.Metadata.Name,
			"namespace":       r.Metadata.Namespace,
			"resourceVersion": r.Metadata.ResourceVersion,
		},
		"status": map[string]any{"ingress": []any{desiredIngress(r, v, now)}},
	}
	return json.Marshal(body)
}

// statusMatches reports whether the Route's stored status already says
// exactly what the verdict would write, transition time included — the
// poll loop's idempotence gate, so a settled cluster costs no writes.
func statusMatches(r route, v verdict, now string) bool {
	if len(r.Status.Ingress) != 1 {
		return false
	}
	got := r.Status.Ingress[0]
	want := desiredIngress(r, v, now)
	if got.Host != want.Host || got.RouterName != want.RouterName || got.WildcardPolicy != want.WildcardPolicy {
		return false
	}
	if len(got.Conditions) != 1 || len(want.Conditions) != 1 {
		return false
	}
	return got.Conditions[0] == want.Conditions[0]
}

// findAdmitted returns the existing Admitted condition, if any.
func findAdmitted(r route) *routeCond {
	for i := range r.Status.Ingress {
		for j := range r.Status.Ingress[i].Conditions {
			if r.Status.Ingress[i].Conditions[j].Type == conditionAdmitted {
				return &r.Status.Ingress[i].Conditions[j]
			}
		}
	}
	return nil
}

// statusReportsAdmission reports whether the Route's stored status
// still claims an admitted exposure — the claim no owned NodePort may
// be left backing, because the pass that revoked the exposure can
// lose its status write to a conflict and defer the claim's
// correction to a pass that must re-derive it from current state.
func statusReportsAdmission(r route) bool {
	cond := findAdmitted(r)
	return cond != nil && cond.Status == "True"
}

// wildcardPolicy mirrors the spec's value, defaulting the way the CRD
// does: None.
func wildcardPolicy(r route) string {
	if r.Spec.WildcardPolicy == "" {
		return "None"
	}
	return r.Spec.WildcardPolicy
}

func deepCopyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopyValue(e)
		}
		return out
	default:
		return v
	}
}

// validDNS1123Label checks the name rule the Service name must meet:
// at most 63 bytes, lowercase alphanumerics, '-' and start/end
// alphanumeric. The Route CRD already enforces a subdomain rule on the
// Route's own name; this checks the derived name, and spec.to.name
// before that field is interpolated into the Service lookup's request
// path — every real Service name passes it (the apiserver requires a
// stricter DNS label), and everything it rejects could never name the
// one Service the lookup means.
func validDNS1123Label(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-':
			if i == 0 || i == len(name)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// splitAndTrim splits a comma-separated wiring value.
func splitAndTrim(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

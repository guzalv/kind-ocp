package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The decision core's tests: every refusal, the host derivation, the
// port resolution, and the rendered shapes — no I/O anywhere.

func testRoute(name string, mutate func(*route)) route {
	r := route{}
	r.Metadata.Name = name
	r.Metadata.Namespace = testNamespace
	r.Metadata.UID = "route-uid-" + name
	r.Metadata.ResourceVersion = "1"
	r.Spec.To.Name = "web"
	r.Spec.Port = &struct {
		TargetPort intOrString `json:"targetPort"`
	}{TargetPort: intOrString{IsString: true, Str: "http"}}
	if mutate != nil {
		mutate(&r)
	}
	return r
}

func testService() *serviceSummary {
	return &serviceSummary{
		Name:     "web",
		Selector: map[string]string{"app": "web"},
		Ports: []servicePort{
			{Name: "http", Port: 80, TargetPort: intOrString{IsString: true, Str: "webhttp"}},
			{Name: "https", Port: 443, TargetPort: intOrString{Int: 8443}},
		},
	}
}

// int64Ptr builds the pointer the weight decodes through, so omitted
// and explicit zero stay distinct in the tests exactly as they do on
// the wire.
func int64Ptr(v int64) *int64 { return &v }

func TestDecide(t *testing.T) {
	cases := []struct {
		name       string
		route      route
		svc        *serviceSummary
		domain     domain
		wantAdmit  bool
		wantReason string
		wantHost   string
		wantPort   int64
		wantTarget intOrString
	}{
		{
			name: "passthrough with an explicit host is admitted",
			route: testRoute("central", func(r *route) {
				r.Spec.Host = "central.example.com"
				r.Spec.TLS = &struct {
					Termination string `json:"termination"`
				}{Termination: "passthrough"}
			}),
			svc: testService(), wantAdmit: true, wantHost: "central.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			name: "a named targetPort resolves against the Service's port names",
			route: testRoute("central", func(r *route) {
				r.Spec.Host = "central.example.com"
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
			}),
			svc: testService(), wantAdmit: true, wantHost: "central.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			name: "a hostless Route takes its host from the IngressController domain",
			route: testRoute("central", func(r *route) {
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "https"}
			}),
			svc: testService(), domain: "apps.kind-platform.example.com",
			wantAdmit: true, wantHost: "central-stackrox.apps.kind-platform.example.com",
			wantPort: 443, wantTarget: intOrString{Int: 8443},
		},
		{
			name: "reencrypt is admitted with passthrough semantics",
			route: testRoute("central-reencrypt", func(r *route) {
				r.Spec.Host = "reencrypt.example.com"
				r.Spec.TLS = &struct {
					Termination string `json:"termination"`
				}{Termination: "reencrypt"}
			}),
			svc: testService(), wantAdmit: true, wantHost: "reencrypt.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			name:      "a Route with no TLS is admitted",
			route:     testRoute("plain", func(r *route) { r.Spec.Host = "plain.example.com" }),
			svc:       testService(),
			wantAdmit: true, wantHost: "plain.example.com", wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			name: "a numeric targetPort matches the pod port a Service port targets",
			route: testRoute("bynumber", func(r *route) {
				r.Spec.Host = "n.example.com"
				r.Spec.Port.TargetPort = intOrString{Int: 8443}
			}),
			svc: testService(), wantAdmit: true, wantHost: "n.example.com",
			wantPort: 443, wantTarget: intOrString{Int: 8443},
		},
		{
			name: "an unset spec.port takes the Service's only port",
			route: testRoute("single", func(r *route) {
				r.Spec.Host = "s.example.com"
				r.Spec.Port = nil
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
				Ports: []servicePort{{Name: "only", Port: 8080, TargetPort: intOrString{Int: 8080}}}},
			wantAdmit: true, wantHost: "s.example.com", wantPort: 8080, wantTarget: intOrString{Int: 8080},
		},
		{
			name: "edge termination is refused, not silently forwarded",
			route: testRoute("edge", func(r *route) {
				r.Spec.Host = "edge.example.com"
				r.Spec.TLS = &struct {
					Termination string `json:"termination"`
				}{Termination: "edge"}
			}),
			svc: testService(), wantReason: reasonUnsupportedTLS,
		},
		{
			name: "a hostless Route with no domain source is refused naming the source",
			route: testRoute("hostless", func(r *route) {
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "https"}
			}),
			svc: testService(), wantReason: reasonNoDomainSource,
		},
		{
			name: "a missing backend Service is a named refusal",
			route: testRoute("nobackend", func(r *route) {
				r.Spec.Host = "nb.example.com"
			}),
			svc: nil, wantReason: reasonBackendMissing,
		},
		{
			name: "a selectorless backend is refused: the shim routes by selector",
			route: testRoute("eps", func(r *route) {
				r.Spec.Host = "eps.example.com"
			}),
			svc:        &serviceSummary{Name: "web", Ports: []servicePort{{Port: 80}}},
			wantReason: reasonBackendShape,
		},
		{
			name: "an unresolved named targetPort is refused naming it",
			route: testRoute("badport", func(r *route) {
				r.Spec.Host = "bp.example.com"
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "grpc"}
			}),
			svc: testService(), wantReason: reasonPortUnresolved,
		},
		{
			name: "an unset spec.port over several Service ports is refused, not guessed",
			route: testRoute("multi", func(r *route) {
				r.Spec.Host = "m.example.com"
				r.Spec.Port = nil
			}),
			svc: testService(), wantReason: reasonPortUnresolved,
		},
		{
			name: "an unresolved numeric targetPort is refused",
			route: testRoute("badnum", func(r *route) {
				r.Spec.Host = "bn.example.com"
				r.Spec.Port.TargetPort = intOrString{Int: 9999}
			}),
			svc: testService(), wantReason: reasonPortUnresolved,
		},
		{
			name: "a UDP backend port is refused naming the transport",
			route: testRoute("udp", func(r *route) {
				r.Spec.Host = "udp.example.com"
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "dns"}
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
				Ports: []servicePort{{Name: "dns", Port: 53, TargetPort: intOrString{Int: 5353}, Protocol: "UDP"}}},
			wantReason: reasonUnsupportedProto,
		},
		{
			name: "an SCTP backend port is refused the same way",
			route: testRoute("sctp", func(r *route) {
				r.Spec.Host = "sctp.example.com"
				r.Spec.Port = nil
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
				Ports: []servicePort{{Port: 80, TargetPort: intOrString{Int: 8080}, Protocol: "SCTP"}}},
			wantReason: reasonUnsupportedProto,
		},
		{
			name: "the TCP port of a mixed-protocol Service is admitted when the Route names it",
			route: testRoute("mixed", func(r *route) {
				r.Spec.Host = "mixed.example.com"
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "http"}
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"}, Ports: []servicePort{
				{Name: "dns", Port: 53, TargetPort: intOrString{Int: 5353}, Protocol: "UDP"},
				{Name: "http", Port: 80, TargetPort: intOrString{Int: 8080}, Protocol: "TCP"},
			}},
			wantAdmit: true, wantHost: "mixed.example.com", wantPort: 80, wantTarget: intOrString{Int: 8080},
		},
		{
			name: "the UDP port of a mixed-protocol Service is refused when the Route names it",
			route: testRoute("mixedudp", func(r *route) {
				r.Spec.Host = "mixedudp.example.com"
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "dns"}
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"}, Ports: []servicePort{
				{Name: "dns", Port: 53, TargetPort: intOrString{Int: 5353}, Protocol: "UDP"},
				{Name: "http", Port: 80, TargetPort: intOrString{Int: 8080}, Protocol: "TCP"},
			}},
			wantReason: reasonUnsupportedProto,
		},
		{
			name: "an unset protocol is the API's TCP default and is admitted",
			route: testRoute("defaults", func(r *route) {
				r.Spec.Host = "defaults.example.com"
				r.Spec.Port = nil
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
				Ports: []servicePort{{Port: 80, TargetPort: intOrString{Int: 8080}}}},
			wantAdmit: true, wantHost: "defaults.example.com", wantPort: 80, wantTarget: intOrString{Int: 8080},
		},
		{
			name: "a Route name too long for the derived Service name is refused",
			route: testRoute("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", func(r *route) {
				r.Spec.Host = "long.example.com"
			}),
			svc: testService(), wantReason: reasonUnsupportedName,
		},
		{
			name: "a non-Service target kind is refused",
			route: testRoute("kind", func(r *route) {
				r.Spec.Host = "k.example.com"
				r.Spec.To.Kind = "Deployment"
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			// The CRD requires only that spec.to.name be nonempty; a
			// traversal-shaped name must never reach the backend
			// lookup's request path.
			name: "a backend name with path separators is refused, never fetched",
			route: testRoute("badname", func(r *route) {
				r.Spec.Host = "bn.example.com"
				r.Spec.To.Name = "../../secrets/kube-system"
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			name: "a dotted backend name is refused: Service names are DNS labels",
			route: testRoute("dotname", func(r *route) {
				r.Spec.Host = "dn.example.com"
				r.Spec.To.Name = "web.other-namespace"
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			name: "an over-long backend name is refused",
			route: testRoute("longname", func(r *route) {
				r.Spec.Host = "ln.example.com"
				r.Spec.To.Name = strings.Repeat("a", 64)
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			name: "an explicit zero weight is refused: no traffic reaches that backend",
			route: testRoute("off", func(r *route) {
				r.Spec.Host = "off.example.com"
				r.Spec.To.Weight = int64Ptr(0)
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			// The Route's own refusal outranks the input-dependent one:
			// a disabled backend is refused on the Route's face, before
			// the domain read the loop no longer needs — which is what
			// lets the loop revoke it without that read.
			name: "a zero weight outranks a missing domain source",
			route: testRoute("offhostless", func(r *route) {
				r.Spec.To.Weight = int64Ptr(0)
			}),
			svc: testService(), wantReason: reasonBackendShape,
		},
		{
			// The apiserver stores the CRD's default (100) on every
			// Route created without a weight; a present nonzero weight
			// must not refuse.
			name: "a stored default weight of 100 is admitted",
			route: testRoute("defaulted", func(r *route) {
				r.Spec.Host = "d.example.com"
				r.Spec.To.Weight = int64Ptr(100)
			}),
			svc: testService(), wantAdmit: true, wantHost: "d.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			// The zero-weight entry's mirror one level down: a verdict
			// the backend's own state settles needs no domain read,
			// which is what lets the loop revoke it without that read.
			name:       "a missing backend outranks a missing domain source",
			route:      testRoute("nobackendhostless", nil),
			svc:        nil,
			wantReason: reasonBackendMissing,
		},
		{
			name: "the smallest enabled weight is admitted",
			route: testRoute("w1", func(r *route) {
				r.Spec.Host = "w1.example.com"
				r.Spec.To.Weight = int64Ptr(1)
			}),
			svc: testService(), wantAdmit: true, wantHost: "w1.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
		{
			// The review's 50/50 shape: a primary weighted against an
			// alternate. The split is router behavior the shim cannot
			// provide, so the Route is refused rather than admitted
			// primary-only with the split silently dropped.
			name: "a 50/50 Route is refused: weighted splitting is router behavior",
			route: testRoute("split", func(r *route) {
				r.Spec.Host = "split.example.com"
				r.Spec.To.Weight = int64Ptr(50)
				r.Spec.AlternateBackends = []routeBackendRef{{Kind: "Service", Name: "web2", Weight: int64Ptr(50)}}
			}),
			svc: testService(), wantReason: reasonAlternateBackends,
		},
		{
			// The refusal is presence-based: an alternate without a
			// weight still splits (the CRD defaults both to 100).
			name: "an unweighted alternate backend is refused the same way",
			route: testRoute("splitdefaulted", func(r *route) {
				r.Spec.Host = "sd.example.com"
				r.Spec.AlternateBackends = []routeBackendRef{{Name: "web2"}}
			}),
			svc: testService(), wantReason: reasonAlternateBackends,
		},
		{
			// An explicitly empty list is the API's "no alternates":
			// the CRD round-trips it, so it must not refuse.
			name: "an explicitly empty alternateBackends list is admitted",
			route: testRoute("emptyalt", func(r *route) {
				r.Spec.Host = "ea.example.com"
				r.Spec.AlternateBackends = []routeBackendRef{}
			}),
			svc: testService(), wantAdmit: true, wantHost: "ea.example.com",
			wantPort: 80, wantTarget: intOrString{IsString: true, Str: "webhttp"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := decide(tc.route, tc.svc, tc.domain)
			if v.admitted != tc.wantAdmit {
				t.Fatalf("admitted = %v (reason %q, message %q), want %v", v.admitted, v.reason, v.message, tc.wantAdmit)
			}
			if tc.wantReason != "" && v.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q (message %q)", v.reason, tc.wantReason, v.message)
			}
			if tc.wantAdmit {
				if v.host != tc.wantHost {
					t.Errorf("host = %q, want %q", v.host, tc.wantHost)
				}
				if v.backend.port != tc.wantPort {
					t.Errorf("backend port = %d, want %d", v.backend.port, tc.wantPort)
				}
				if v.backend.targetPort != tc.wantTarget {
					t.Errorf("backend targetPort = %+v, want %+v", v.backend.targetPort, tc.wantTarget)
				}
				if len(v.backend.selector) != 1 || v.backend.selector["app"] != "web" {
					t.Errorf("backend selector = %v, want the target Service's", v.backend.selector)
				}
			}
		})
	}
}

// The no-domain message must name the missing source: it is the one
// refusal whose cause lives outside the Route's own namespace.
func TestNoDomainRefusalNamesTheDomainSource(t *testing.T) {
	v := decide(testRoute("hostless", nil), testService(), "")
	if v.admitted {
		t.Fatal("a hostless Route with no domain was admitted")
	}
	for _, want := range []string{"IngressController", "openshift-ingress-operator", "platform-objects"} {
		if !strings.Contains(v.message, want) {
			t.Errorf("message %q does not name %q", v.message, want)
		}
	}
}

// The edge refusal must name the termination mode it refuses, and never
// mention anything else under spec.tls.
func TestEdgeRefusalNamesTheTermination(t *testing.T) {
	v := decide(testRoute("edge", func(r *route) {
		r.Spec.TLS = &struct {
			Termination string `json:"termination"`
		}{Termination: "edge"}
	}), testService(), "domain.example.com")
	if v.admitted || v.reason != reasonUnsupportedTLS {
		t.Fatalf("verdict = %+v, want the unsupported-termination refusal", v)
	}
	if !strings.Contains(v.message, "edge") {
		t.Errorf("message %q does not name the termination mode", v.message)
	}
}

// The protocol refusal must name the transport and the way out: a
// Route author can point spec.port.targetPort at a TCP port.
func TestProtocolRefusalNamesTheTransport(t *testing.T) {
	r := testRoute("udp", func(r *route) {
		r.Spec.Host = "udp.example.com"
		r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "dns"}
	})
	svc := &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
		Ports: []servicePort{{Name: "dns", Port: 53, TargetPort: intOrString{Int: 5353}, Protocol: "UDP"}}}
	v := decide(r, svc, "domain.example.com")
	if v.admitted || v.reason != reasonUnsupportedProto {
		t.Fatalf("verdict = %+v, want the unsupported-protocol refusal", v)
	}
	for _, want := range []string{"UDP", "53", "spec.port.targetPort"} {
		if !strings.Contains(v.message, want) {
			t.Errorf("message %q does not name %q", v.message, want)
		}
	}
}

// The two backend-reference refusals must name their cause: the weight
// refusal names the field and the no-traffic contract, and the name
// refusal names the field and the rule the name broke — a Route author
// can act on either.
func TestBackendShapeRefusalsNameTheirCause(t *testing.T) {
	zero := decide(testRoute("off", func(r *route) {
		r.Spec.Host = "off.example.com"
		r.Spec.To.Weight = int64Ptr(0)
	}), testService(), "domain.example.com")
	if zero.admitted || zero.reason != reasonBackendShape {
		t.Fatalf("verdict = %+v, want the backend-shape refusal for the zero weight", zero)
	}
	for _, want := range []string{"spec.to.weight", "no traffic"} {
		if !strings.Contains(zero.message, want) {
			t.Errorf("message %q does not name %q", zero.message, want)
		}
	}

	bad := decide(testRoute("badname", func(r *route) {
		r.Spec.Host = "bn.example.com"
		r.Spec.To.Name = "../secrets"
	}), testService(), "domain.example.com")
	if bad.admitted || bad.reason != reasonBackendShape {
		t.Fatalf("verdict = %+v, want the backend-shape refusal for the malformed name", bad)
	}
	for _, want := range []string{"spec.to.name", "not a Service name"} {
		if !strings.Contains(bad.message, want) {
			t.Errorf("message %q does not name %q", bad.message, want)
		}
	}
}

// The alternateBackends refusal must name the field and the behavior
// it cannot provide, so a Route author can act on it: remove the
// field, or split traffic elsewhere.
func TestAlternateBackendsRefusalNamesTheCause(t *testing.T) {
	v := decide(testRoute("split", func(r *route) {
		r.Spec.Host = "split.example.com"
		r.Spec.To.Weight = int64Ptr(50)
		r.Spec.AlternateBackends = []routeBackendRef{{Kind: "Service", Name: "web2", Weight: int64Ptr(50)}}
	}), testService(), "domain.example.com")
	if v.admitted || v.reason != reasonAlternateBackends {
		t.Fatalf("verdict = %+v, want the alternate-backends refusal", v)
	}
	for _, want := range []string{"spec.alternateBackends", "weight", "remove spec.alternateBackends"} {
		if !strings.Contains(v.message, want) {
			t.Errorf("message %q does not name %q", v.message, want)
		}
	}
}

// routeOnlyRefusal is decide's head: exactly the refusals the Route's
// own fields name, nothing that needs a cluster input. The loop
// resolves these before any read, so the boundary itself is a pinned
// contract — an input-dependent refusal (the missing domain source, a
// missing or shapeless backend) must not become a face refusal, or the
// loop would refuse without reading the inputs that could yet heal; a
// face refusal must not become input-dependent, or a failed read could
// leave its exposure standing.
func TestRouteOnlyRefusal(t *testing.T) {
	cases := []struct {
		name       string
		route      route
		wantReason string // empty: not refused on its face
	}{
		{
			name:       "a Route name too long for the derived Service name",
			route:      testRoute(strings.Repeat("a", 64), nil),
			wantReason: reasonUnsupportedName,
		},
		{
			name: "a non-Service target kind",
			route: testRoute("kind", func(r *route) {
				r.Spec.To.Kind = "Deployment"
			}),
			wantReason: reasonBackendShape,
		},
		{
			name: "a traversal-shaped backend name",
			route: testRoute("badname", func(r *route) {
				r.Spec.To.Name = "../../secrets/kube-system"
			}),
			wantReason: reasonBackendShape,
		},
		{
			name: "an explicit zero weight",
			route: testRoute("off", func(r *route) {
				r.Spec.To.Weight = int64Ptr(0)
			}),
			wantReason: reasonBackendShape,
		},
		{
			// alternateBackends is the Route's own face: the refusal
			// needs no cluster input, so the loop revokes a standing
			// exposure without the backend or domain reads.
			name: "alternate backends beside the primary",
			route: testRoute("split", func(r *route) {
				r.Spec.AlternateBackends = []routeBackendRef{{Name: "web2", Weight: int64Ptr(50)}}
			}),
			wantReason: reasonAlternateBackends,
		},
		{
			// An empty list names no backend: the Route is primary-only
			// on its face, like one that never carried the field.
			name: "an explicitly empty alternateBackends list",
			route: testRoute("emptyalt", func(r *route) {
				r.Spec.AlternateBackends = []routeBackendRef{}
			}),
		},
		{
			name: "edge termination",
			route: testRoute("edge", func(r *route) {
				r.Spec.TLS = &struct {
					Termination string `json:"termination"`
				}{Termination: "edge"}
			}),
			wantReason: reasonUnsupportedTLS,
		},
		{
			// The domain-source refusal needs the domain read; a
			// hostless Route with no read yet is not refused on its
			// face.
			name:  "a hostless Route with no domain read",
			route: testRoute("hostless", nil),
		},
		{
			// Backend existence and shape are reads, not the Route's
			// face.
			name:  "a plain Route whose backend has yet to be read",
			route: testRoute("plain", nil),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, refused := routeOnlyRefusal(tc.route)
			if tc.wantReason == "" {
				if refused {
					t.Fatalf("refused on its face with %q (%q), want no face refusal: the verdict needs a cluster input", v.reason, v.message)
				}
				return
			}
			if !refused {
				t.Fatalf("not refused on its face, want the %s refusal", tc.wantReason)
			}
			if v.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q (message %q)", v.reason, tc.wantReason, v.message)
			}
		})
	}
}

// backendRefusal is decide's middle: exactly the refusals the Route's
// backend names, nothing that needs the domain read. The loop resolves
// these before that read, so the boundary itself is a pinned contract
// — the no-domain refusal must not become a backend refusal, or the
// loop would refuse a Route whose backend is fine without reading the
// domain that could yet admit it; a backend refusal must never depend
// on the domain, or a failing domain read could leave its exposure
// standing.
func TestBackendRefusal(t *testing.T) {
	cases := []struct {
		name       string
		route      route
		svc        *serviceSummary
		wantReason string // empty: not refused by the backend
	}{
		{
			name:       "a missing backend Service",
			route:      testRoute("nobackend", nil),
			svc:        nil,
			wantReason: reasonBackendMissing,
		},
		{
			name:       "a selectorless backend",
			route:      testRoute("eps", nil),
			svc:        &serviceSummary{Name: "web", Ports: []servicePort{{Port: 80}}},
			wantReason: reasonBackendShape,
		},
		{
			name: "an unresolved targetPort",
			route: testRoute("badport", func(r *route) {
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "grpc"}
			}),
			svc:        testService(),
			wantReason: reasonPortUnresolved,
		},
		{
			name: "a non-TCP backend port",
			route: testRoute("udp", func(r *route) {
				r.Spec.Port.TargetPort = intOrString{IsString: true, Str: "dns"}
			}),
			svc: &serviceSummary{Name: "web", Selector: map[string]string{"app": "web"},
				Ports: []servicePort{{Name: "dns", Port: 53, TargetPort: intOrString{Int: 5353}, Protocol: "UDP"}}},
			wantReason: reasonUnsupportedProto,
		},
		{
			// The boundary: a healthy backend is never backend-refused,
			// hostless or not — the domain read alone settles those.
			name:  "a healthy backend on a hostless Route",
			route: testRoute("hostless", nil),
			svc:   testService(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, _, refused := backendRefusal(tc.route, tc.svc)
			if tc.wantReason == "" {
				if refused {
					t.Fatalf("refused by the backend with %q (%q), want no backend refusal: the verdict needs the domain read", v.reason, v.message)
				}
				return
			}
			if !refused {
				t.Fatalf("not refused by the backend, want the %s refusal", tc.wantReason)
			}
			if v.reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q (message %q)", v.reason, tc.wantReason, v.message)
			}
		})
	}
}

func TestDesiredServiceJSON(t *testing.T) {
	r := testRoute("central", nil)
	v := decide(r, testService(), "apps.example.com")
	body, err := desiredServiceJSON(r, v.backend)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	if obj["kind"] != "Service" || obj["apiVersion"] != "v1" {
		t.Fatalf("object = %v", obj)
	}
	metadata := obj["metadata"].(map[string]any)
	if metadata["name"] != "central-route-shim" || metadata["namespace"] != "stackrox" {
		t.Errorf("metadata = %v, want the derived name in the Route's namespace", metadata)
	}
	refs := metadata["ownerReferences"].([]any)
	if len(refs) != 1 {
		t.Fatalf("ownerReferences = %v, want exactly one", refs)
	}
	ref := refs[0].(map[string]any)
	if ref["apiVersion"] != routeAPIVersion || ref["kind"] != routeKind || ref["uid"] != r.Metadata.UID {
		t.Errorf("ownerReference = %v, want it to name this Route", ref)
	}
	if ref["controller"] != true {
		t.Errorf("controller = %v, want true (the controlling owner)", ref["controller"])
	}
	spec := obj["spec"].(map[string]any)
	if spec["type"] != "NodePort" {
		t.Errorf("type = %v, want NodePort", spec["type"])
	}
	sel := spec["selector"].(map[string]any)
	if sel["app"] != "web" || len(sel) != 1 {
		t.Errorf("selector = %v, want the target Service's", sel)
	}
	ports := spec["ports"].([]any)
	if len(ports) != 1 {
		t.Fatalf("ports = %v, want exactly one", ports)
	}
	port := ports[0].(map[string]any)
	if port["port"].(float64) != 80 {
		t.Errorf("port = %v, want the resolved Service port 80", port["port"])
	}
	if port["targetPort"] != "webhttp" {
		t.Errorf("targetPort = %v, want the resolved pod port name", port["targetPort"])
	}
}

func TestOwnership(t *testing.T) {
	r := testRoute("central", nil)
	stored := func(ownerUID string) serviceObject {
		metadata := map[string]any{"name": "central-route-shim", "uid": "svc-uid"}
		if ownerUID != "" {
			metadata["ownerReferences"] = []any{map[string]any{
				"apiVersion": routeAPIVersion, "kind": routeKind, "uid": ownerUID,
			}}
		}
		return serviceObject{raw: map[string]any{"metadata": metadata}}
	}
	if got := ownershipOf(stored(r.Metadata.UID), r); got != ownedByThisRoute {
		t.Errorf("ownership(this Route) = %v, want ownedByThisRoute", got)
	}
	if got := ownershipOf(stored("an-older-route-uid"), r); got != ownedByStaleRoute {
		t.Errorf("ownership(stale Route) = %v, want ownedByStaleRoute", got)
	}
	if got := ownershipOf(stored(""), r); got != foreignService {
		t.Errorf("ownership(no owner) = %v, want foreignService", got)
	}
}

// The update path must carry the apiserver-owned fields: an update
// that dropped the allocated nodePort would churn the exposure, and
// one that dropped clusterIP would be rejected.
func TestUpdateServiceJSONCarriesApIServerFields(t *testing.T) {
	stored := serviceObject{raw: map[string]any{
		"metadata": map[string]any{"name": "central-route-shim", "uid": "svc-uid", "resourceVersion": "42"},
		"spec": map[string]any{
			"type":      "NodePort",
			"clusterIP": "10.96.0.17",
			"selector":  map[string]any{"app": "old"},
			"ports":     []any{map[string]any{"port": 8080, "targetPort": "old", "nodePort": 31234}},
		},
	}}
	b := backend{selector: map[string]string{"app": "web"}, port: 80, targetPort: intOrString{IsString: true, Str: "webhttp"}}
	body, err := stored.updateServiceJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	spec := obj["spec"].(map[string]any)
	if spec["clusterIP"] != "10.96.0.17" {
		t.Errorf("clusterIP = %v, want the stored one carried", spec["clusterIP"])
	}
	port := spec["ports"].([]any)[0].(map[string]any)
	if port["nodePort"].(float64) != 31234 {
		t.Errorf("nodePort = %v, want the allocated one carried", port["nodePort"])
	}
	if port["port"].(float64) != 80 || port["targetPort"] != "webhttp" {
		t.Errorf("port = %v, want the resolved backend", port)
	}
	if spec["selector"].(map[string]any)["app"] != "web" {
		t.Errorf("selector = %v, want the updated one", spec["selector"])
	}
	metadata := obj["metadata"].(map[string]any)
	if metadata["resourceVersion"] != "42" {
		t.Errorf("resourceVersion = %v, want the stored one carried (conflict, not clobber)", metadata["resourceVersion"])
	}
}

func TestServiceMatches(t *testing.T) {
	b := backend{selector: map[string]string{"app": "web"}, port: 80, targetPort: intOrString{IsString: true, Str: "webhttp"}}
	matching := serviceObject{raw: map[string]any{
		"spec": map[string]any{
			"type":     "NodePort",
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"port": 80, "targetPort": "webhttp", "protocol": "TCP", "nodePort": 31000}},
		},
	}}
	if !matching.serviceMatches(b) {
		t.Error("a Service carrying exactly the resolved backend should match")
	}
	drifted := []serviceObject{
		{raw: map[string]any{"spec": map[string]any{"type": "ClusterIP", "selector": map[string]any{"app": "web"}, "ports": []any{map[string]any{"port": 80, "targetPort": "webhttp", "protocol": "TCP"}}}}},
		{raw: map[string]any{"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "other"}, "ports": []any{map[string]any{"port": 80, "targetPort": "webhttp", "protocol": "TCP"}}}}},
		{raw: map[string]any{"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"}, "ports": []any{map[string]any{"port": 8080, "targetPort": "webhttp", "protocol": "TCP"}}}}},
		{raw: map[string]any{"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"}, "ports": []any{map[string]any{"port": 80, "targetPort": "other", "protocol": "TCP"}}}}},
		// The transport is part of the match: a stored non-TCP port
		// under the shim's own Service is drift the update repairs,
		// not a settled exposure.
		{raw: map[string]any{"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"}, "ports": []any{map[string]any{"port": 80, "targetPort": "webhttp", "protocol": "UDP"}}}}},
		{raw: map[string]any{"spec": map[string]any{"type": "NodePort", "selector": map[string]any{"app": "web"}, "ports": []any{
			map[string]any{"port": 80, "targetPort": "webhttp", "protocol": "TCP"}, map[string]any{"port": 443, "targetPort": 8443}}}}},
	}
	for i, s := range drifted {
		if s.serviceMatches(b) {
			t.Errorf("drifted Service %d matched the backend; only the shim's own fields decide a match", i)
		}
	}
}

func TestStatusJSONAndMatches(t *testing.T) {
	r := testRoute("central", func(r *route) { r.Spec.Host = "central.example.com" })
	admitted := decide(r, testService(), "")
	body, err := statusJSON(r, admitted, "2026-12-01T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	var rendered route
	if err := json.Unmarshal(body, &rendered); err != nil {
		t.Fatal(err)
	}
	ing := rendered.Status.Ingress
	if len(ing) != 1 {
		t.Fatalf("ingress = %+v, want exactly one entry (one shim, one routerName)", ing)
	}
	if ing[0].Host != "central.example.com" || ing[0].RouterName != "default" || ing[0].WildcardPolicy != "None" {
		t.Errorf("ingress = %+v, want the host, the default router name, and the defaulted wildcard policy", ing[0])
	}
	cond := ing[0].Conditions[0]
	if cond.Type != "Admitted" || cond.Status != "True" || cond.LastTransitionTime != "2026-12-01T10:00:00Z" {
		t.Errorf("condition = %+v, want Admitted/True with the fresh time", cond)
	}

	// The same verdict against a Route already carrying that status
	// must be a no-op, and a status flip must refresh the time.
	var live route
	if err := json.Unmarshal(body, &live); err != nil {
		t.Fatal(err)
	}
	live.Metadata = r.Metadata
	if !statusMatches(live, admitted, "2026-12-01T10:00:05Z") {
		t.Error("a settled status should match and cost no write")
	}
	refused := refuse(reasonNoDomainSource, "no domain")
	if statusMatches(live, refused, "2026-12-01T10:00:05Z") {
		t.Error("a refusal must not match an admitted status")
	}
	refusedBody, err := statusJSON(live, refused, "2026-12-01T10:00:05Z")
	if err != nil {
		t.Fatal(err)
	}
	var flipped route
	if err := json.Unmarshal(refusedBody, &flipped); err != nil {
		t.Fatal(err)
	}
	cond = flipped.Status.Ingress[0].Conditions[0]
	if cond.Status != "False" || cond.Reason != reasonNoDomainSource || cond.LastTransitionTime != "2026-12-01T10:00:05Z" {
		t.Errorf("flipped condition = %+v, want False, the reason, and a fresh time", cond)
	}

	// A status flip that does not change the condition's status keeps
	// the recorded transition time.
	steady, err := statusJSON(flipped, refused, "2026-12-01T11:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	var steadyRendered route
	if err := json.Unmarshal(steady, &steadyRendered); err != nil {
		t.Fatal(err)
	}
	if got := steadyRendered.Status.Ingress[0].Conditions[0].LastTransitionTime; got != "2026-12-01T10:00:05Z" {
		t.Errorf("lastTransitionTime = %q, want preserved while the condition's status is unchanged", got)
	}
}

func TestRouteHost(t *testing.T) {
	if got := routeHost(testRoute("central", nil), "apps.example.com"); got != "central-stackrox.apps.example.com" {
		t.Errorf("host = %q, want name-namespace.domain", got)
	}
	if got := routeHost(testRoute("central", func(r *route) { r.Spec.Host = "set.example.com" }), "apps.example.com"); got != "set.example.com" {
		t.Errorf("host = %q, want spec.host to win", got)
	}
}

func TestValidDNS1123Label(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"central-route-shim", true},
		{"a", true},
		{"0-9-a", true},
		{"-leading", false},
		{"trailing-", false},
		{"Upper", false},
		{"under_score", false},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
	}
	for _, tc := range cases {
		if got := validDNS1123Label(tc.name); got != tc.want {
			t.Errorf("validDNS1123Label(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

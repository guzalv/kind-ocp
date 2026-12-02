package catalog

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/guzalv/kind-ocp/internal/layers/monitoring/monitoringpins"
)

// The committed catalog's own facts, resolved once so every case reads
// the same values a bundle bump would move.
var (
	assembledOnce = mustAssemble()
	manifestCount = mustManifestCount()
)

func mustAssemble() *Assembled {
	assembled, err := Assemble()
	if err != nil {
		panic(err)
	}
	return assembled
}

func mustManifestCount() int {
	names, _, err := committedManifests()
	if err != nil {
		panic(err)
	}
	return len(names)
}

// The committed content must assemble, stay inside its ConfigMap with
// headroom, and validate against the pins — the facts every other
// case and the live install depend on.
func TestAssembleCommittedCatalog(t *testing.T) {
	a := assembledOnce
	if a.CSV.Name == "" || a.CSV.Version != monitoringpins.OperatorVersion {
		t.Fatalf("the validated CSV is %s version %s, want version %s", a.CSV.Name, a.CSV.Version, monitoringpins.OperatorVersion)
	}
	if len(a.CSV.OwnedCRDs) != 10 {
		t.Errorf("the CSV owns %d CRDs, want the 10 monitoring.coreos.com kinds the charts' OpenShift mode applies", len(a.CSV.OwnedCRDs))
	}
	if len(a.CSV.Deployments) != 1 || a.CSV.Deployments[0].Name != "prometheus-operator" {
		t.Errorf("the CSV declares deployments %+v, want exactly the prometheus-operator Deployment", a.CSV.Deployments)
	}
	if len(a.StreamSHA256) != 64 {
		t.Errorf("the stream identity is %q, want a sha256 hex digest", a.StreamSHA256)
	}
	if len(a.Stream) >= catalogConfigMapLimit-catalogSizeHeadroom {
		t.Errorf("the stream is %d bytes, inside the %d-byte headroom margin of the ConfigMap cap", len(a.Stream), catalogSizeHeadroom)
	}
}

// The validated CSV's images are exactly the two named pins, each in
// its own slot — the operator image in the container, the reloader
// behind its argument.
func TestCommittedImagesAreThePinnedDigests(t *testing.T) {
	want := []string{monitoringpins.OperatorImagePin.DigestRef(), monitoringpins.ReloaderImagePin.DigestRef()}
	if !slices.Equal(assembledOnce.CSV.Images, want) {
		t.Errorf("the committed CSV carries the images %q, want exactly the two named pins %q", assembledOnce.CSV.Images, want)
	}
}

// The stream is the three file-based-catalog documents, the channel
// names the committed CSV, and the bundle embeds every manifest
// inline — the shape OLM resolves against.
func TestStreamShape(t *testing.T) {
	var docs []map[string]any
	dec := json.NewDecoder(strings.NewReader(assembledOnce.Stream))
	for dec.More() {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("decoding the stream: %v", err)
		}
		docs = append(docs, doc)
	}
	if len(docs) != 3 {
		t.Fatalf("the stream carries %d documents, want 3 (olm.package, olm.channel, olm.bundle)", len(docs))
	}
	if docs[0]["schema"] != "olm.package" || docs[0]["name"] != Package || docs[0]["defaultChannel"] != DefaultChannel {
		t.Errorf("the package document is %+v", docs[0])
	}
	channel, _ := docs[1]["entries"].([]any)
	if docs[1]["schema"] != "olm.channel" || len(channel) != 1 ||
		channel[0].(map[string]any)["name"] != assembledOnce.CSV.Name {
		t.Errorf("the channel document is %+v, want one entry naming the committed CSV", docs[1])
	}
	bundle := docs[2]
	if bundle["schema"] != "olm.bundle" || bundle["name"] != assembledOnce.CSV.Name || bundle["package"] != Package {
		t.Errorf("the bundle document is %+v", bundle)
	}
	// One inline object per committed manifest, plus the package and
	// GVK properties.
	properties, _ := bundle["properties"].([]any)
	wantProperties := manifestCount + 1 + len(assembledOnce.CSV.OwnedCRDs)
	if len(properties) != wantProperties {
		t.Errorf("the bundle carries %d properties, want %d (one per manifest, the package, one per owned GVK)", len(properties), wantProperties)
	}
	inline := 0
	for _, raw := range properties {
		property := raw.(map[string]any)
		if property["type"] != "olm.bundle.object" {
			continue
		}
		inline++
		encoded := property["value"].(map[string]any)["data"].(string)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("an inline object is not base64: %v", err)
		}
		var obj unstructured.Unstructured
		if err := k8syaml.Unmarshal(decoded, &obj); err != nil {
			t.Fatalf("an inline object does not parse as an object: %v", err)
		}
		if obj.GetKind() == "" || obj.GetName() == "" {
			t.Errorf("an inline object carries no kind or name: %s", decoded)
		}
	}
	if inline != manifestCount {
		t.Errorf("the bundle embeds %d inline objects, want one per committed manifest (%d)", inline, manifestCount)
	}
	// The related images are all digest references, the bundle pin
	// among them.
	related, _ := bundle["relatedImages"].([]any)
	foundBundle := false
	for _, raw := range related {
		image := raw.(map[string]any)["image"].(string)
		if !strings.Contains(image, "@sha256:") {
			t.Errorf("the bundle records the non-digest related image %q", image)
		}
		if image == monitoringpins.BundleImage {
			foundBundle = true
		}
	}
	if !foundBundle {
		t.Errorf("the bundle's related images do not name the pinned bundle image %s", monitoringpins.BundleImage)
	}
}

// The validator refuses every drift between the committed content and
// the pin table, before anything reaches a cluster.
func TestValidateRefusals(t *testing.T) {
	_, raw := mustCommittedRaw()
	mutate := func(f func(map[string][]byte)) map[string][]byte {
		copied := map[string][]byte{}
		for k, v := range raw {
			copied[k] = v
		}
		f(copied)
		return copied
	}
	cases := []struct {
		name string
		in   map[string][]byte
		want string
	}{
		{
			name: "a floating container image",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					containers[0].(map[string]any)["image"] = "quay.io/prometheus-operator/prometheus-operator:v0.70.0"
				})
			}),
			want: "want exactly the pinned operator image",
		},
		{
			// The reloader value floating in place: the argument shape
			// passes (the prefix is present, three arguments), so the
			// refusal is the slot's own pin.
			name: "a floating reloader argument",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					args[1] = ReloaderArgPrefix + "quay.io/prometheus-operator/prometheus-config-reloader:v0.70.0"
				})
			}),
			want: "want exactly the pinned config-reloader",
		},
		{
			name: "a version the pin table does not record",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					csv["spec"].(map[string]any)["version"] = "0.71.0"
				})
			}),
			want: "the pins package records",
		},
		{
			name: "an image outside the rewrite table",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					containers[0].(map[string]any)["image"] = "quay.io/example/unreviewed@sha256:0000000000000000000000000000000000000000000000000000000000000000"
				})
			}),
			want: "want exactly the pinned operator image",
		},
		{
			// The review's probe: the reloader argument carrying the
			// operator digest. Both digests are in the rewrite table,
			// so a membership check passes it — the slot's own pin is
			// the check.
			name: "the reloader argument carrying the operator image",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					args[1] = ReloaderArgPrefix + monitoringpins.OperatorImagePin.DigestRef()
				})
			}),
			want: "want exactly the pinned config-reloader",
		},
		{
			name: "the operator container running the reloader image",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					containers[0].(map[string]any)["image"] = monitoringpins.ReloaderImagePin.DigestRef()
				})
			}),
			want: "want exactly the pinned operator image",
		},
		{
			// The review's second probe: both image roles swapped. The
			// want is the clause both slot findings carry, not one
			// slot's name: either arm alone refuses the swap, so the
			// case fails only when both slot checks are gone, and each
			// single-slot drift is staged alone above.
			name: "both image roles swapped",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					containers[0].(map[string]any)["image"] = monitoringpins.ReloaderImagePin.DigestRef()
					args := containers[0].(map[string]any)["args"].([]any)
					args[1] = ReloaderArgPrefix + monitoringpins.OperatorImagePin.DigestRef()
				})
			}),
			want: "not any digest the rewrite table records",
		},
		{
			name: "no ClusterServiceVersion",
			in: mutate(func(m map[string][]byte) {
				for name := range m {
					if strings.Contains(name, "clusterserviceversion") {
						delete(m, name)
					}
				}
			}),
			want: "carries no ClusterServiceVersion",
		},
		{
			name: "a CSV with no install deployments",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					delete(csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any), "deployments")
				})
			}),
			want: "no install deployments",
		},
		{
			name: "an operator Deployment without the watch scope",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					scoped := make([]any, 0, len(args))
					for _, arg := range args {
						if strings.HasPrefix(fmt.Sprint(arg), "--namespaces=") {
							continue
						}
						scoped = append(scoped, arg)
					}
					containers[0].(map[string]any)["args"] = scoped
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			name: "an operator Deployment scoped to another namespace",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					for i, arg := range args {
						if strings.HasPrefix(fmt.Sprint(arg), "--namespaces=") {
							args[i] = "--namespaces=somewhere-else"
						}
					}
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			// The exact-shape predicate is order-sensitive: the same
			// three arguments reordered is as much a shape change as
			// a missing or extra one.
			name: "an operator Deployment with the arguments reordered",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					args[0], args[1] = args[1], args[0]
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			name: "an operator Deployment carrying the deny list",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					containers[0].(map[string]any)["args"] = append(args, "--deny-namespaces=default")
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			name: "an operator Deployment carrying the scope twice",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					containers[0].(map[string]any)["args"] = append(args, WatchScopeArg)
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			// The refusal is the exact-shape predicate's — the same
			// finding every argument beyond the pinned three gets —
			// and the finding itself carries why: the override takes
			// precedence over the allow list for its operand's
			// custom resources.
			name: "an operator Deployment carrying an operand-specific namespace override",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					args := containers[0].(map[string]any)["args"].([]any)
					containers[0].(map[string]any)["args"] = append(args, "--prometheus-instance-namespaces=default")
				})
			}),
			want: "want exactly the pinned bundle's three",
		},
		{
			// The restartable shape the review staged: an init
			// container with restartPolicy Always runs beside the
			// operator as a native sidecar, so the pinned image makes
			// every image check pass and the refusal is the init
			// container alone.
			name: "a restartable init container beside the operator",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					pod := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
					operator := pod["containers"].([]any)[0].(map[string]any)
					pod["initContainers"] = []any{map[string]any{
						"name":          "a-sidecar",
						"image":         operator["image"],
						"restartPolicy": "Always",
					}}
				})
			}),
			want: "want none",
		},
		{
			name: "an explicit command on the operator container",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					containers := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)
					containers[0].(map[string]any)["command"] = []any{"/operator"}
				})
			}),
			want: "want the pinned image's own entrypoint",
		},
		{
			name: "a second container beside the operator",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					pod := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
					containers := pod["containers"].([]any)
					operator := containers[0].(map[string]any)
					// The pinned operator image again, so the image-slot
					// binding passes and the refusal is the second
					// container alone.
					pod["containers"] = append(containers, map[string]any{
						"name":  "a-sidecar",
						"image": operator["image"],
					})
				})
			}),
			want: "want exactly the one operator container",
		},
		{
			// The count check's other side, staged last: the slot
			// reads index the one container the shape check pins, so
			// this case also guards the call order — a refactor that
			// reads the slots before the shape fails here, loudly.
			name: "a deployment with no containers",
			in: mutate(func(m map[string][]byte) {
				replaceCSV(m, func(csv map[string]any) {
					pod := csv["spec"].(map[string]any)["install"].(map[string]any)["spec"].(map[string]any)["deployments"].([]any)[0].(map[string]any)["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
					pod["containers"] = []any{}
				})
			}),
			want: "want exactly the one operator container",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateManifests(tc.in)
			if err == nil {
				t.Fatal("validation passed, want a refusal")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("refusal = %q, want it to name %q", err, tc.want)
			}
		})
	}
}

func mustCommittedRaw() ([]string, map[string][]byte) {
	names, raw, err := committedManifests()
	if err != nil {
		panic(err)
	}
	return names, raw
}

// replaceCSV rewrites the manifest set's CSV through one mutation on
// its decoded form.
func replaceCSV(manifests map[string][]byte, mutate func(csv map[string]any)) {
	for name, content := range manifests {
		if !strings.Contains(name, "clusterserviceversion") {
			continue
		}
		var csv map[string]any
		if err := k8syaml.Unmarshal(content, &csv); err != nil {
			panic(err)
		}
		mutate(csv)
		encoded, err := k8syaml.Marshal(csv)
		if err != nil {
			panic(err)
		}
		manifests[name] = encoded
		return
	}
	panic("no CSV in the manifest set")
}

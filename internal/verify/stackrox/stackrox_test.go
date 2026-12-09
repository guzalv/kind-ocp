package stackrox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
)

// The proof's import boundary: like the compliance proof it composes,
// this package deploys third-party software and mutates clusters, so
// it must never be imported by anything that ships in the binary. The
// allowed consumers are the tagged integration test under
// test/integration and the pins-staleness tool under tools/check-pins
// (which reads only the proof's pins). A new legitimate consumer would
// have to change this test — the boundary is a decision, and decisions
// get reviewed.
func TestNothingImportsTheProofOutsideItsConsumers(t *testing.T) {
	const self = "github.com/guzalv/kind-ocp/internal/verify/stackrox"
	const repoRoot = "../../.."

	var violations []string
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "bin", "docs", ".opencode":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			imported := strings.Trim(imp.Path.Value, `"`)
			if imported != self {
				continue
			}
			switch {
			case strings.HasPrefix(rel, "internal"+string(filepath.Separator)+"verify"+string(filepath.Separator)+"stackrox"+string(filepath.Separator)):
				// The proof itself.
			case strings.HasPrefix(rel, "tools"+string(filepath.Separator)+"check-pins"+string(filepath.Separator)):
				// The pins-staleness tool, reading the proof's pins.
			case strings.HasSuffix(path, "_test.go") && strings.HasPrefix(rel, "test"+string(filepath.Separator)+"integration"+string(filepath.Separator)):
				// The tagged integration test, the proof's consumer.
			case strings.HasSuffix(path, "_test.go"):
				violations = append(violations, rel+" (test file outside test/integration)")
			default:
				violations = append(violations, rel+" (shipped code)")
			}
			return nil
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
	if len(violations) > 0 {
		t.Errorf("the stackrox proof is imported outside its consumers:\n  %s\nthe proof deploys third-party software and mutates clusters: it belongs behind the create path's boundary, with only the tagged integration test as its consumer", strings.Join(violations, "\n  "))
	}
}

// The scan configuration request is Central's public API shape, pinned
// here so a field rename fails the hermetic suite, not a live run.
func TestScanConfigRequestShape(t *testing.T) {
	req := scanConfigRequest{
		ScanName: "kind-ocp-3b-abcdef01",
		ScanConfig: scanConfigBody{
			Profiles:     []string{scanProfile},
			ScanSchedule: scanSchedule{IntervalType: "DAILY", Hour: 2, Minute: 0},
			Description:  "proof",
		},
		Clusters: []string{"cluster-id"},
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"scanName":"kind-ocp-3b-abcdef01","scanConfig":{"oneTimeScan":false,` +
		`"profiles":["ocp4-cis-node"],"scanSchedule":{"intervalType":"DAILY","hour":2,"minute":0},` +
		`"description":"proof"},"clusters":["cluster-id"]}`
	if string(b) != want {
		t.Errorf("the scan configuration request =\n%s\nwant\n%s", b, want)
	}
}

// The Central client sends the admin credentials only to the verified
// peer and reports non-200 answers with their bodies: the calls the
// proof composes branch on those errors.
func TestCentralAPISurfacesNonOKAnswers(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"profiles conflict with external ScanSettingBinding"}`)
	}))
	defer server.Close()
	api := &centralAPI{base: server.URL, password: "pw", client: server.Client()}
	var out map[string]any
	err := api.do(context.Background(), http.MethodPost, "/v2/compliance/scan/configurations", scanConfigRequest{}, &out)
	if err == nil {
		t.Fatal("the non-200 answer was not an error")
	}
	if !strings.Contains(err.Error(), "external ScanSettingBinding") || !strings.Contains(err.Error(), "409") {
		t.Errorf("the error = %v, want the status and the body excerpt", err)
	}
}

package mco

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// The proof's import boundary: this package deploys an operator, which
// is a deployment proof's job, not a layer's or the CLI's — so it must
// never be imported by anything that ships in the binary. The allowed
// consumers are the proof itself and the tagged integration test under
// test/integration. A new legitimate consumer (the layer increment,
// which absorbs this proof the way the service-ca layer absorbed its
// probe) would have to change this test — the boundary is a decision,
// and decisions get reviewed.
func TestNothingImportsTheProofOutsideItsConsumers(t *testing.T) {
	const self = "github.com/guzalv/kind-ocp/internal/verify/mco"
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
			case strings.HasPrefix(rel, "internal"+string(filepath.Separator)+"verify"+string(filepath.Separator)+"mco"+string(filepath.Separator)):
				// The proof itself.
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
		t.Errorf("the machine-config proof is imported outside its consumers:\n  %s\nthe proof deploys an operator: it belongs behind the create path's boundary, with only the tagged integration test as its consumer", strings.Join(violations, "\n  "))
	}
}

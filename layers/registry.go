package layers

import (
	"fmt"

	"github.com/stackrox/kind-ocp/internal/safename"
)

// Registry holds layer implementations in registration order, which is
// the apply order (layers register in dependency-safe order).
type Registry struct {
	order  []string
	byName map[string]Layer
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byName: map[string]Layer{}}
}

// Register adds a layer; not safe for concurrent use. The name must be
// a safe state-tree name (internal/safename): it becomes the layer's
// cache directory, and on a case-insensitive filesystem (macOS) two
// names differing only by case are one directory, so two layers would
// silently share cache files. Checking here fails a bad name before
// any layer runs.
func (r *Registry) Register(l Layer) error {
	name := l.Name()
	if err := safename.Name(name); err != nil {
		return fmt.Errorf("layer name: %w", err)
	}
	if _, exists := r.byName[name]; exists {
		return fmt.Errorf("layer %q registered twice", name)
	}
	r.byName[name] = l
	r.order = append(r.order, name)
	return nil
}

// Get returns the layer registered under name.
func (r *Registry) Get(name string) (Layer, bool) {
	l, ok := r.byName[name]
	return l, ok
}

// Names returns all registered layer names in registration order.
func (r *Registry) Names() []string {
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

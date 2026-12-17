package cli

import (
	"testing"
	"testing/fstest"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/testutil"
)

// Exercise the installed structural schemas independently of the catalog compilers.
func TestManifestSchemas(t *testing.T) {
	for _, tc := range []struct {
		kind, spec string
		valid      bool
	}{
		{"ClientConfig", "units: {bytes: [{from: 0, unit: B, decimals: 0}]}\nviews: {byResource: {core/pod: [usage]}}", true},
		{"ClientConfig", "units: {bytes: [{from: 0, unit: B, decimals: 19}]}", false},
		{"Resource", "resource: {apiVersion: v1, kind: Pod}", true},
		{"Resource", "resource: {apiVersion: apps/v1, kind: Deployment}\nrender: '{{.Resource.kind}} {{.Resource.metadata.name}}'", true},
		{"Resource", "apiVersion: v1\nkind: Pod", false},
		{"Resource", "resource: {kind: Pod}", false},
		{"Resource", "resource: {apiVersion: v1, kind: Pod}\nrender: [name]", false},
		{"View", "resourceRef: {apiVersion: v1, kind: Pod}\nname: phase\ncolumns: [{header: PHASE, path: .status.phase}]", true},
		{"View", "resourceRef: {apiVersion: v1, kind: Pod}\nname: phase\ncolumns: [{ref: phase}]", true},
		{"View", "resourceRefs: [{apiVersion: v1, kind: Pod}, {apiVersion: v1, kind: Node}]\nname: state\ncolumns: [{ref: status}]", true},
		{"View", "resourceRefs: []\nname: state\ncolumns: [{ref: status}]", false},
		{"View", "resourceRef: {apiVersion: v1, kind: Pod}\nresourceRefs: [{apiVersion: v1, kind: Node}]\nname: state\ncolumns: [{ref: status}]", false},
		{"View", "resourceRef: {apiVersion: v1, kind: Pod}\nname: phase\ncolumns: [{ref: phase, header: OTHER}]", false},
		{"Column", "resourceRefs: [{apiVersion: v1, kind: Pod}]\nname: phase\ncolumn: {header: PHASE, path: .status.phase}", true},
		{"Column", "resourceRef: {apiVersion: v1, kind: Pod}\nname: phase\ncolumn: {header: PHASE, path: .status.phase}", true},
		{"Column", "name: phase\ncolumn: {header: PHASE, path: .status.phase}", false},
		{"Column", "resourceRefs: []\nname: phase\ncolumn: {ref: phase}", false},
		{"View", "resourceRef: {apiVersion: v1, kind: Pod}\nname: broken\ncolumns: [{header: MISSING}]", false},
		{"Unit", "types: [{id: B, factor: 1}]", true},
		{"Unit", "types:\n  - id: B\n    fromBase: value", true},
		{"Unit", "types:\n  - factor: 1", false},
		{"Target", "provider: metricsServer", true},
		{"Target", "provider: prometheus\nconnection: {mode: serviceProxy, service: {namespace: demo, name: http}, tls: {}}", false},
	} {
		docs, err := manifest.ReadFS(fstest.MapFS{"object.yaml": {Data: []byte(testutil.Manifest(tc.kind, "example", tc.spec))}}, ".", "", nil)
		if err != nil || len(docs) != 1 {
			t.Fatalf("%s: %v", tc.kind, err)
		}
		if err := docs[0].Validate(); (err == nil) != tc.valid {
			t.Errorf("%s %s: %v, want valid=%v", tc.kind, tc.spec, err, tc.valid)
		}
	}
}

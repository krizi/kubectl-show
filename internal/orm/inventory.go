package orm

import (
	"encoding/csv"
	"fmt"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/runtime/schema"

	_ "embed"
)

//go:embed inventory/kubernetes-v1.37.0.tsv
var kubernetesInventory string

//go:embed inventory/extensions.tsv
var extensionInventory string

// The immutable discovery snapshot supplies API metadata before the first cluster connection.
var offlineInventory = sync.OnceValues(func() (map[schema.GroupVersionKind]ResourceInfo, error) {
	reader := csv.NewReader(strings.NewReader(kubernetesInventory + "\n" + extensionInventory))
	reader.Comment, reader.Comma, reader.FieldsPerRecord = '#', '\t', 7
	rows, err := reader.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("read embedded API inventory: %w", err)
	}
	resources := make(map[schema.GroupVersionKind]ResourceInfo)
	for _, row := range rows {
		gk := schema.GroupKind{Group: row[0], Kind: row[1]}
		if gk.Group == "core" {
			gk.Group = ""
		}
		info := ResourceInfo{
			Plural: row[2], Singular: strings.ToLower(gk.Kind),
			Namespaced: row[3] == "Namespaced", ScopeKnown: row[3] != "Parent",
		}
		if row[5] != "-" {
			info.ShortNames = strings.Split(row[5], ",")
		}
		if row[6] != "-" {
			info.Subresources = strings.Split(row[6], ",")
		}
		for version := range strings.SplitSeq(row[4], ",") {
			resources[gk.WithVersion(version)] = info
		}
	}
	return resources, nil
})

package orm

import (
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
)

// Discover merges API metadata into the offline catalog without listing resource instances.
// A partial discovery error accompanies the groups that the server could return.
func (c *Catalog) Discover(client discovery.DiscoveryInterface) error {
	groups, lists, err := client.ServerGroupsAndResources()
	if err != nil && (!discovery.IsGroupDiscoveryFailedError(err) || len(lists) == 0) {
		return fmt.Errorf("discover API resources: %w", err)
	}
	if c.Resources == nil {
		c.Resources = make(map[schema.GroupVersionKind]ResourceInfo)
	}
	if c.RelationsByKind == nil {
		c.RelationsByKind = make(RelationCatalog)
	}
	c.Preferred = make(map[schema.GroupKind]schema.GroupVersionKind)
	priority := make(map[string]string)
	for _, group := range groups {
		priority[group.Name] = group.PreferredVersion.Version
	}
	served := make(map[schema.GroupVersionKind]metav1.APIResource)
	subresources := make(map[schema.GroupVersionResource][]string)
	for _, list := range lists {
		gv, parseErr := schema.ParseGroupVersion(list.GroupVersion)
		if parseErr != nil {
			return fmt.Errorf("discover API group/version %q: %w", list.GroupVersion, parseErr)
		}
		for _, api := range list.APIResources {
			if parent, sub, ok := strings.Cut(api.Name, "/"); ok {
				gvr := gv.WithResource(parent)
				subresources[gvr] = append(subresources[gvr], sub)
				continue
			}
			if api.Name == "" || api.Kind == "" ||
				!slices.Contains(api.Verbs, "get") && !slices.Contains(api.Verbs, "list") {
				continue
			}
			kind := gv.WithKind(api.Kind)
			served[kind] = api
			gk := kind.GroupKind()
			best, exists := c.Preferred[gk]
			if !exists || kind.Version == priority[gv.Group] ||
				best.Version != priority[gv.Group] && version.CompareKubeAwareVersionStrings(kind.Version, best.Version) > 0 {
				c.Preferred[gk] = kind
			}
		}
	}
	for kind, api := range served {
		info, configured := c.Resources[kind]
		if !configured {
			// Unconfigured versions share one catalog entry. A YAML definition
			// declares exactly which additional versions share its field paths.
			info.Definition = c.Preferred[kind.GroupKind()]
			if _, hasRules := c.RelationsByKind[info.Definition]; hasRules {
				info.Definition = kind
			}
		}
		info.Plural, info.Singular, info.Namespaced = api.Name, api.SingularName, api.Namespaced
		info.ScopeKnown = true
		info.listable = slices.Contains(api.Verbs, "list")
		info.Subresources = subresources[kind.GroupVersion().WithResource(api.Name)]
		info.ShortNames = api.ShortNames
		c.Resources[kind] = info
	}
	for kind := range served {
		if _, exists := c.RelationsByKind[kind]; !exists {
			c.RelationsByKind[kind] = nil
		}
	}
	c.BindVersions()
	return err
}

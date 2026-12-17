package show

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/krizi/kubectl-orm/internal/manifest"
	"github.com/krizi/kubectl-orm/internal/orm"
)

// Keep one deployable object per effective definition. An explicit input is
// exported verbatim and never goes through this overlay step.
func (c *Catalog) effectiveDocuments(layers []catalogLayer) ([]manifest.Document, error) {
	var result []manifest.Document
	positions := make(map[catalogKey]int)
	seen := make(map[displayMatch]bool)
	tied := make(map[catalogKey]bool)
	type partialMatch struct {
		key  catalogKey
		refs []orm.KindSpec
	}
	partial := make(map[int]partialMatch)
	for _, layer := range layers {
		for _, doc := range layer {
			if doc.Kind == manifest.ClientConfig {
				continue
			}
			key, kinds, err := keyFor(doc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", doc.Location(), err)
			}
			if len(kinds) > 0 {
				files := c.kindViews
				if doc.Kind == manifest.Column {
					files = c.kindColumns
				}
				var active []orm.KindSpec
				for _, kind := range kinds {
					if files[kind][key.name].Location() == doc.Location() {
						active = append(active, orm.KindSpec{APIVersion: kind.GroupVersion().String(), Kind: kind.Kind})
					}
				}
				if len(active) == 0 {
					continue
				}
				// An export is a single layer. Only overlapping ties need their catalog order materialized.
				for _, kind := range kinds {
					match := key.match(kind, len(kinds))
					if seen[match] {
						tied[key] = true
					}
					seen[match] = true
				}
				if len(active) != len(kinds) {
					partial[len(result)] = partialMatch{key, active}
				}
				result = append(result, doc)
				continue
			}
			i, ok := positions[key]
			if !ok {
				positions[key] = len(result)
				result = append(result, doc)
				continue
			}
			if doc.Kind == manifest.Unit || doc.Kind == manifest.Resource {
				doc, err = mergeDefinition(result[i], doc)
				if err != nil {
					return nil, err
				}
			}
			result[i] = doc
		}
	}
	for i, p := range partial {
		if !tied[p.key] {
			continue
		}
		var spec map[string]json.RawMessage
		if err := json.Unmarshal(result[i].Spec, &spec); err != nil {
			return nil, err
		}
		var err error
		spec["resourceRefs"], err = json.Marshal(p.refs)
		if err == nil {
			result[i], err = replaceSpec(result[i], spec)
		}
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

type rawDefinition = map[string]json.RawMessage

// Units inherit individual variant fields. Resource associations and scopes
// replace entries by name. Compatible versions accumulate across layers.
func mergeDefinition(base, overlay manifest.Document) (manifest.Document, error) {
	var inherited, updates rawDefinition
	for _, field := range []struct {
		data json.RawMessage
		dst  *rawDefinition
	}{
		{base.Spec, &inherited}, {overlay.Spec, &updates},
	} {
		if err := json.Unmarshal(field.data, field.dst); err != nil {
			return overlay, err
		}
	}
	if base.Kind == manifest.Unit {
		if before, after := inherited["types"], updates["types"]; before != nil && after != nil {
			types, err := mergeNamedEntries(before, after, "id", nil, applyUnitOverlay)
			if err != nil {
				return overlay, err
			}
			updates["types"] = types
		}
		applyUnitOverlay(inherited, updates)
		return replaceSpec(overlay, inherited)
	}
	entity := base.Kind == manifest.Resource && (inherited["entity"] != nil || updates["entity"] != nil)
	if entity {
		var err error
		inherited, err = exportEntity(inherited)
		if err != nil {
			return overlay, err
		}
		updates, err = exportEntity(updates)
		if err != nil {
			return overlay, err
		}
	}
	for field, value := range updates {
		previous := inherited[field]
		if previous == nil {
			inherited[field] = value
			continue
		}
		var merged any
		switch field {
		case "versions":
			var before, after []string
			if err := json.Unmarshal(previous, &before); err != nil {
				return overlay, err
			}
			if err := json.Unmarshal(value, &after); err != nil {
				return overlay, err
			}
			for _, v := range after {
				if !slices.Contains(before, v) {
					before = append(before, v)
				}
			}
			merged = before
		case "relations", "associations":
			key := "id"
			if field == "associations" {
				key = "name"
			}
			entries, err := mergeNamedEntries(previous, value, key, orm.AssociationKey, nil)
			if err != nil {
				return overlay, err
			}
			inherited[field] = entries
			continue
		case "scopes", "properties":
			var before, after rawDefinition
			if err := json.Unmarshal(previous, &before); err != nil {
				return overlay, err
			}
			if err := json.Unmarshal(value, &after); err != nil {
				return overlay, err
			}
			maps.Copy(before, after)
			merged = before
		default:
			inherited[field] = value
			continue
		}
		encoded, err := json.Marshal(merged)
		if err != nil {
			return overlay, err
		}
		inherited[field] = encoded
	}
	if entity {
		data, err := json.Marshal(inherited)
		if err != nil {
			return overlay, err
		}
		inherited = rawDefinition{"entity": data}
	}
	return replaceSpec(overlay, inherited)
}

func mergeNamedEntries(base, overlay json.RawMessage, key string, normalize func(string) string, mergeFields func(rawDefinition, rawDefinition)) (json.RawMessage, error) {
	var before, after []rawDefinition
	if err := json.Unmarshal(base, &before); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(overlay, &after); err != nil {
		return nil, err
	}
	entryKey := func(entry rawDefinition) (string, error) {
		if normalize == nil {
			return string(entry[key]), nil
		}
		var id string
		if err := json.Unmarshal(entry[key], &id); err != nil {
			return "", err
		}
		return normalize(id), nil
	}
	positions := make(map[string]int, len(after))
	for i, entry := range after {
		id, err := entryKey(entry)
		if err != nil {
			return nil, err
		}
		positions[id] = i
	}
	for _, entry := range before {
		id, err := entryKey(entry)
		if err != nil {
			return nil, err
		}
		i, replaced := positions[id]
		if !replaced {
			after = append(after, entry)
		} else if mergeFields != nil {
			mergeFields(entry, after[i])
			after[i] = entry
		} else {
			after[i][key] = entry[key]
		}
	}
	return json.Marshal(after)
}

func applyUnitOverlay(base, overlay rawDefinition) {
	for name, value := range overlay {
		if string(value) == "null" || string(value) == `""` {
			delete(overlay, name)
		}
	}
	// A replacement conversion declares its own optional inverse.
	if overlay["fromBase"] != nil {
		delete(base, "toBase")
	}
	// Ranges replace both bounds together, including open bounds.
	maps.Copy(base, overlay)
}

func replaceSpec(doc manifest.Document, specFields map[string]json.RawMessage) (manifest.Document, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(doc.JSON, &object); err != nil {
		return doc, err
	}
	spec, err := json.Marshal(specFields)
	if err != nil {
		return doc, err
	}
	object["spec"] = spec
	doc.Spec = spec
	doc.JSON, err = json.Marshal(object)
	return doc, err
}

// Promote a legacy overlay into its entity before merging. Reuse the original
// JSON for resolver and producer settings so an exported catalog is deployable.
func exportEntity(spec map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	if data := spec["entity"]; data != nil {
		var fields map[string]json.RawMessage
		err := json.Unmarshal(data, &fields)
		return fields, err
	}
	spec["source"] = spec["resource"]
	delete(spec, "resource")
	if data := spec["relations"]; data != nil {
		var relations []map[string]json.RawMessage
		if err := json.Unmarshal(data, &relations); err != nil {
			return nil, err
		}
		var associations []map[string]json.RawMessage
		for _, rel := range relations {
			card := "many-to-many"
			if value := rel["cardinality"]; value != nil {
				if err := json.Unmarshal(value, &card); err != nil {
					return nil, err
				}
			}
			a := map[string]json.RawMessage{card: rel["to"], "name": rel["id"]}
			for _, k := range []string{"produces", "inverse", "reciprocal"} {
				if rel[k] != nil {
					a[k] = rel[k]
					delete(rel, k)
				}
			}
			delete(rel, "id")
			delete(rel, "to")
			delete(rel, "cardinality")
			var err error
			if a["join"], err = json.Marshal(rel); err != nil {
				return nil, err
			}
			associations = append(associations, a)
		}
		var err error
		if spec["associations"], err = json.Marshal(associations); err != nil {
			return nil, err
		}
		delete(spec, "relations")
	}
	return spec, nil
}

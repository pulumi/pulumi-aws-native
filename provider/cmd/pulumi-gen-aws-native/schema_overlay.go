// Copyright 2026, Pulumi Corporation.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// CloudFormationSchemaOverlay represents `meta/schema-overlay.json`, which fills in
// metadata omitted from upstream CloudFormation resource schemas (such as naming
// length bounds or `insertionOrder: false` on unordered collections).
//
// Overlays are applied to raw CloudFormation JSON before `jsschema.Read` using
// fill-if-absent semantics: existing upstream keys are never overwritten, so when
// AWS updates a schema upstream it takes precedence automatically.
type CloudFormationSchemaOverlay struct {
	// Resources maps CloudFormation type names (e.g. "AWS::CloudFront::OriginRequestPolicy")
	// to a map of RFC 6901 JSON Pointers -> overlay entries.
	Resources map[string]ResourceSchemaOverlay `json:"resources"`
}

// ResourceSchemaOverlay maps RFC 6901 JSON Pointers within a single CloudFormation
// resource schema to the fields to merge into that object node.
type ResourceSchemaOverlay map[string]SchemaNodeOverlay

// SchemaNodeOverlay defines the fill-if-absent fields to merge into a single
// CloudFormation schema node, along with optional upstream tracking metadata.
type SchemaNodeOverlay struct {
	Fields        map[string]any `json:"fields"`
	UpstreamIssue string         `json:"upstreamIssue,omitempty"`
}

func readSchemaOverlay(file string) (map[string]ResourceSchemaOverlay, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}

	var overlay CloudFormationSchemaOverlay
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&overlay); err != nil {
		return nil, fmt.Errorf("decoding schema overlay %s: %w", file, err)
	}
	if err := validateSchemaOverlay(overlay.Resources); err != nil {
		return nil, fmt.Errorf("validating schema overlay %s: %w", file, err)
	}
	return overlay.Resources, nil
}

func validateSchemaOverlay(resources map[string]ResourceSchemaOverlay) error {
	for cfType := range resources {
		if cfType == "" {
			return fmt.Errorf("overlay contains empty resource type name")
		}
		entries := resources[cfType]
		if len(entries) == 0 {
			return fmt.Errorf("overlay for %s has no pointer entries", cfType)
		}
		for pointer, entry := range entries {
			if pointer != "" && !strings.HasPrefix(pointer, "/") {
				return fmt.Errorf("overlay pointer %q for %s must start with '/'", pointer, cfType)
			}
			if len(entry.Fields) == 0 {
				return fmt.Errorf("overlay entry %s %q has no fields", cfType, pointer)
			}
		}
	}
	return nil
}

// applySchemaOverlay merges any matching fill-if-absent overlay entries into raw
// CloudFormation schema JSON. It returns the updated JSON bytes, the matched CFN
// type name (empty if no overlay applied), diagnostic notes for keys already
// present upstream (distinguishing matching redundant entries from differing
// upstream overrides), and an error if a configured pointer does not resolve to
// an object.
func applySchemaOverlay(
	raw []byte,
	overlay map[string]ResourceSchemaOverlay,
) ([]byte, string, []string, error) {
	if len(overlay) == 0 {
		return raw, "", nil, nil
	}

	var header struct {
		TypeName string `json:"typeName"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, "", nil, err
	}
	resourceOverlay, ok := overlay[header.TypeName]
	if !ok {
		return raw, "", nil, nil
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", nil, err
	}

	var notes []string
	modified := false
	for _, pointer := range slices.Sorted(maps.Keys(resourceOverlay)) {
		entry := resourceOverlay[pointer]
		target, err := resolveJSONPointerObject(doc, pointer)
		if err != nil {
			return nil, "", nil, fmt.Errorf("%s %s: %w", header.TypeName, pointer, err)
		}
		for _, field := range slices.Sorted(maps.Keys(entry.Fields)) {
			if upstreamVal, exists := target[field]; exists {
				if jsonValuesEqual(upstreamVal, entry.Fields[field]) {
					notes = append(notes, fmt.Sprintf(
						"note: schema overlay entry already matches upstream and can be pruned: %s %s.%s",
						header.TypeName, pointer, field,
					))
				} else {
					notes = append(notes, fmt.Sprintf(
						"warning: upstream value (%v) overrides schema overlay (%v): %s %s.%s",
						upstreamVal, entry.Fields[field], header.TypeName, pointer, field,
					))
				}
				continue
			}
			target[field] = entry.Fields[field]
			modified = true
		}
	}

	if !modified {
		return raw, header.TypeName, notes, nil
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		return nil, "", nil, err
	}
	return updated, header.TypeName, notes, nil
}

func jsonValuesEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

// resolveJSONPointerObject traverses an RFC 6901 JSON Pointer inside doc and
// returns the target JSON object. It returns an error if any segment is missing
// or does not resolve to an object.
func resolveJSONPointerObject(doc map[string]any, pointer string) (map[string]any, error) {
	if pointer == "" {
		return doc, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("invalid JSON pointer %q: must start with '/'", pointer)
	}

	var current any = doc
	for _, rawSeg := range strings.Split(pointer[1:], "/") {
		seg := strings.ReplaceAll(strings.ReplaceAll(rawSeg, "~1", "/"), "~0", "~")
		obj, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("cannot traverse segment %q: parent is not a JSON object", seg)
		}
		next, exists := obj[seg]
		if !exists {
			return nil, fmt.Errorf("path segment %q not found", seg)
		}
		current = next
	}

	target, ok := current.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("target is not a JSON object")
	}
	return target, nil
}

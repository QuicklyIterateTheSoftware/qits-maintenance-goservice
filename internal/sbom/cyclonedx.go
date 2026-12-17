package sbom

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Component is one parsed CycloneDX component entry.
type Component struct {
	BomRef    *string
	Purl      *string
	Ecosystem *string
	Name      string
	Version   *string
	Direct    bool
}

// Edge is one dependency edge by component index (Parent == -1 means root).
type Edge struct {
	Parent int
	Child  int
}

// Parsed is the result of parsing a CycloneDX JSON document.
type Parsed struct {
	RootRef    *string
	Components []Component
	Edges      []Edge
	Problems   []string
}

// ParseCycloneDX parses a CycloneDX JSON document without throwing.
func ParseCycloneDX(raw []byte) Parsed {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return Parsed{Problems: []string{"the sbom document is not a json object"}}
	}
	var problems []string

	var rootRef *string
	if meta, ok := doc["metadata"].(map[string]any); ok {
		if comp, ok := meta["component"].(map[string]any); ok {
			rootRef = trimStr(comp["bom-ref"])
		}
	}
	if rootRef == nil {
		problems = append(problems, "the document names no metadata.component bom-ref; nothing is marked direct")
	}

	directRefs := extractDirectRefs(doc, rootRef)

	rawComps, ok := doc["components"].([]any)
	if !ok {
		problems = append(problems, "the document lists no components array")
		return Parsed{RootRef: rootRef, Problems: problems}
	}

	var components []Component
	byRef := make(map[string]int, len(rawComps))
	for _, entry := range rawComps {
		comp, ok := entry.(map[string]any)
		if !ok {
			problems = append(problems, "a components[] entry is not an object and was skipped")
			continue
		}
		bomRef := trimStr(comp["bom-ref"])
		purlRaw := trimStr(comp["purl"])

		var eco *string
		var name string
		var ver *string
		if purlRaw != nil {
			if p, ok := ParsePurl(*purlRaw); ok {
				e := p.Ecosystem
				eco = &e
				name = p.Name
				if p.Version != nil {
					ver = p.Version
				} else {
					ver = trimStr(comp["version"])
				}
			}
		}
		if eco == nil {
			if n := trimStr(comp["name"]); n != nil {
				name = *n
			}
			ver = trimStr(comp["version"])
		}
		if name == "" {
			problems = append(problems, "a components[] entry carries neither a readable purl nor a name")
			continue
		}
		idx := len(components)
		isDirect := bomRef != nil && directRefs[*bomRef]
		components = append(components, Component{
			BomRef:    bomRef,
			Purl:      purlRaw,
			Ecosystem: eco,
			Name:      name,
			Version:   ver,
			Direct:    isDirect,
		})
		if bomRef != nil {
			if _, exists := byRef[*bomRef]; !exists {
				byRef[*bomRef] = idx
			}
		}
	}

	edges := extractEdges(doc, rootRef, byRef, &problems)
	return Parsed{
		RootRef:    rootRef,
		Components: components,
		Edges:      edges,
		Problems:   problems,
	}
}

func extractDirectRefs(doc map[string]any, rootRef *string) map[string]bool {
	direct := make(map[string]bool)
	if rootRef == nil {
		return direct
	}
	deps, ok := doc["dependencies"].([]any)
	if !ok {
		return direct
	}
	for _, d := range deps {
		m, ok := d.(map[string]any)
		if !ok {
			continue
		}
		if ref := trimStr(m["ref"]); ref != nil && *ref == *rootRef {
			for _, child := range dependsOnList(m) {
				direct[child] = true
			}
		}
	}
	return direct
}

func extractEdges(doc map[string]any, rootRef *string, byRef map[string]int, problems *[]string) []Edge {
	deps, ok := doc["dependencies"].([]any)
	if !ok {
		return nil
	}
	var edges []Edge
	seen := make(map[string]bool)
	unknownParents := 0
	unknownChildren := 0

	for _, d := range deps {
		m, ok := d.(map[string]any)
		if !ok {
			continue
		}
		ref := trimStr(m["ref"])
		if ref == nil {
			unknownParents++
			continue
		}
		var parent int
		if rootRef != nil && *ref == *rootRef {
			parent = -1
		} else if idx, exists := byRef[*ref]; exists {
			parent = idx
		} else {
			unknownParents++
			continue
		}
		for _, child := range dependsOnList(m) {
			target, exists := byRef[child]
			if !exists {
				unknownChildren++
				continue
			}
			k := fmt.Sprintf("%d>%d", parent, target)
			if !seen[k] {
				seen[k] = true
				edges = append(edges, Edge{Parent: parent, Child: target})
			}
		}
	}
	if unknownParents > 0 {
		*problems = append(*problems, fmt.Sprintf("%d dependencies[] entries name a ref no component declares", unknownParents))
	}
	if unknownChildren > 0 {
		*problems = append(*problems, fmt.Sprintf("%d dependsOn refs name no component and were skipped", unknownChildren))
	}
	return edges
}

func dependsOnList(m map[string]any) []string {
	raw, ok := m["dependsOn"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if s := trimStr(item); s != nil {
			out = append(out, *s)
		}
	}
	return out
}

func trimStr(v any) *string {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

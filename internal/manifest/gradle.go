package manifest

import (
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// gradleCatalog is the file name of a Gradle version catalog, with its directory.
const gradleCatalog = "gradle/libs.versions.toml"

// IsGradleCatalog says that a path is a Gradle version catalog the scan reads,
// at any depth.
func IsGradleCatalog(path string) bool {
	return path == gradleCatalog || strings.HasSuffix(path, "/"+gradleCatalog)
}

// richVersionKeys make a version table a rich version. The order is the one the
// pin's readable version is taken in.
var richVersionKeys = []string{"strictly", "require", "prefer", "reject", "rejectAll"}

// catalogVersion is the version of one library entry as read.
type catalogVersion struct {
	value      string
	location   string
	unresolved bool
}

// ParseGradleCatalog extracts Maven dependency pins from the [libraries] of a
// Gradle version catalog, in alias order. A version.ref is located like a pom
// property, "property:<ref>", and a literal version at
// "dependency:<group>:<artifact>". A library without a version (a BOM manages
// it) gives no pin.
//
// A version no bump can edit gives an UNRESOLVED pin. Its version reads
// "${<ref>}" for a ref [versions] does not define as a plain string; for an
// inline rich version it is the first string of strictly, require and prefer,
// else "rich version". The "1.0!!" shorthand of strictly is rich too.
//
// [plugins] and [bundles] give no pins. A malformed entry is skipped.
func ParseGradleCatalog(manifestPath, content string, rules OwnershipRules) []ParsedPin {
	var doc map[string]any
	if _, err := toml.Decode(content, &doc); err != nil {
		return nil
	}
	versions, _ := doc["versions"].(map[string]any)
	libraries, _ := doc["libraries"].(map[string]any)

	aliases := make([]string, 0, len(libraries))
	for alias := range libraries {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	var pins []ParsedPin
	seen := make(map[string]bool)
	for _, alias := range aliases {
		coord, v, ok := catalogLibrary(libraries[alias], versions)
		if !ok {
			continue
		}
		key := coord + "\x00" + v.location
		if seen[key] {
			continue
		}
		seen[key] = true
		kind := pending.KindUnresolved
		if !v.unresolved {
			kind = rules.Classify(version.EcosystemMaven, coord)
		}
		pins = append(pins, ParsedPin{
			ManifestPath: manifestPath,
			Ecosystem:    version.EcosystemMaven,
			Name:         coord,
			Version:      v.value,
			Kind:         kind,
			Location:     v.location,
		})
	}
	return pins
}

// catalogLibrary reads one [libraries] entry: the "group:artifact:version"
// string, or a table with module, or with group and name. ok is false for an
// entry that gives no pin.
func catalogLibrary(entry any, versions map[string]any) (string, catalogVersion, bool) {
	var group, artifact string
	var raw any
	switch e := entry.(type) {
	case string:
		parts := strings.Split(e, ":")
		if len(parts) != 3 {
			return "", catalogVersion{}, false
		}
		group, artifact, raw = parts[0], parts[1], parts[2]
	case map[string]any:
		if module, ok := e["module"].(string); ok {
			group, artifact, _ = strings.Cut(module, ":")
		} else {
			group, _ = e["group"].(string)
			artifact, _ = e["name"].(string)
		}
		raw = e["version"]
	}
	group, artifact = strings.TrimSpace(group), strings.TrimSpace(artifact)
	if group == "" || artifact == "" || strings.Contains(artifact, ":") {
		return "", catalogVersion{}, false
	}
	coord := group + ":" + artifact
	v, ok := readCatalogVersion(raw, "dependency:"+coord, versions)
	return coord, v, ok
}

// readCatalogVersion reads the version of a library entry: a literal, a ref
// into [versions] or an inline rich version. location is the library's own.
func readCatalogVersion(raw any, location string, versions map[string]any) (catalogVersion, bool) {
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		return catalogVersion{value: s, location: location, unresolved: strings.Contains(s, "!!")}, s != ""
	case map[string]any:
		if ref, ok := v["ref"].(string); ok && ref != "" {
			out := catalogVersion{value: "${" + ref + "}", location: pending.LocationPrefixProperty + ref, unresolved: true}
			if s, ok := versions[ref].(string); ok {
				s = strings.TrimSpace(s)
				if s != "" && !strings.Contains(s, "!!") {
					out.value, out.unresolved = s, false
				}
			}
			return out, true
		}
		rich := false
		for _, k := range richVersionKeys {
			val, ok := v[k]
			if !ok {
				continue
			}
			rich = true
			if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
				return catalogVersion{value: strings.TrimSpace(s), location: location, unresolved: true}, true
			}
		}
		return catalogVersion{value: "rich version", location: location, unresolved: true}, rich
	}
	return catalogVersion{}, false
}

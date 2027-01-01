// Package manifest parses dependency manifests (pom.xml, package.json,
// package-lock.json, Dockerfile, go.mod, .gitmodules, Gradle version catalogs)
// and repository config files (.config/qits/release.yml,
// .config/qits/maintenance.yml).
package manifest

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// OwnershipRules classifies a coordinate as INTERNAL vs EXTERNAL.
type OwnershipRules struct {
	MavenGroups   []string
	NPMScopes     []string
	ImagePrefixes []string
	GoPrefixes    []string
}

// Classify returns INTERNAL or EXTERNAL for a resolved coordinate.
func (o OwnershipRules) Classify(eco, name string) string {
	switch strings.ToLower(eco) {
	case version.EcosystemGitlink:
		return pending.KindInternal
	case version.EcosystemMaven:
		group := name
		if i := strings.IndexByte(name, ':'); i >= 0 {
			group = name[:i]
		}
		for _, g := range o.MavenGroups {
			if group == g || strings.HasPrefix(group, g+".") {
				return pending.KindInternal
			}
		}
		return pending.KindExternal
	case version.EcosystemNPM:
		for _, scope := range o.NPMScopes {
			if strings.HasPrefix(name, scope+"/") {
				return pending.KindInternal
			}
		}
		return pending.KindExternal
	case version.EcosystemDocker:
		for _, pref := range o.ImagePrefixes {
			if strings.HasPrefix(name, pref) {
				return pending.KindInternal
			}
		}
		return pending.KindExternal
	case version.EcosystemGo:
		for _, pref := range o.GoPrefixes {
			if name == pref || strings.HasPrefix(name, pref+"/") {
				return pending.KindInternal
			}
		}
		return pending.KindExternal
	default:
		return pending.KindUnresolved
	}
}

// ParsedPin is a dependency pin extracted from a manifest file.
type ParsedPin struct {
	ManifestPath string
	Ecosystem    string
	Name         string
	Version      string
	Range        *string
	Kind         string
	Location     string
}

// ReleasePacts is the parsed contracts.pacts section of .config/qits/release.yml.
type ReleasePacts struct {
	Providers []string
	Problem   string
}

// ParseReleasePacts extracts sorted provider repository names from contracts.pacts.
func ParseReleasePacts(raw string) ReleasePacts {
	if strings.TrimSpace(raw) == "" {
		return ReleasePacts{}
	}
	var root any
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return ReleasePacts{Problem: ".config/qits/release.yml is not valid yaml: " + strings.ReplaceAll(err.Error(), "\n", " ")}
	}
	if root == nil {
		return ReleasePacts{}
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return ReleasePacts{Problem: ".config/qits/release.yml is not a mapping"}
	}
	rawContracts, exists := rootMap["contracts"]
	if !exists || rawContracts == nil {
		return ReleasePacts{}
	}
	contractsMap, ok := rawContracts.(map[string]any)
	if !ok {
		return ReleasePacts{Problem: "`contracts` in .config/qits/release.yml is not a mapping"}
	}
	rawPacts, exists := contractsMap["pacts"]
	if !exists || rawPacts == nil {
		return ReleasePacts{}
	}
	pactsMap, ok := rawPacts.(map[string]any)
	if !ok {
		return ReleasePacts{Problem: "`contracts.pacts` in .config/qits/release.yml is not a mapping"}
	}
	seen := make(map[string]bool)
	var providers []string
	for k := range pactsMap {
		name := strings.TrimSpace(k)
		if name != "" && !seen[name] {
			seen[name] = true
			providers = append(providers, name)
		}
	}
	sort.Strings(providers)
	return ReleasePacts{Providers: providers}
}

// ReleaseProviders is the provider names a repository serves, parsed from the
// contracts section of its .config/qits/release.yml (qits-4195).
type ReleaseProviders struct {
	// Provider is contracts.provider, or the repository's own name when the
	// key is absent or blank.
	Provider string
	// FormerProviders is contracts.former-providers: names the repository
	// still serves on behalf of the repositories it replaced.
	FormerProviders []string
	Problem         string
}

// Names returns the sorted, deduplicated provider names: Provider plus
// FormerProviders.
func (r ReleaseProviders) Names() []string {
	seen := make(map[string]bool)
	var out []string
	for _, n := range append([]string{r.Provider}, r.FormerProviders...) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// ParseReleaseProviders extracts contracts.provider and
// contracts.former-providers. self is the repository's own name, the default
// provider. A malformed file still answers self, with a Problem.
func ParseReleaseProviders(raw, self string) ReleaseProviders {
	self = strings.TrimSpace(self)
	out := ReleaseProviders{Provider: self}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var root any
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		out.Problem = ".config/qits/release.yml is not valid yaml: " + strings.ReplaceAll(err.Error(), "\n", " ")
		return out
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		if root != nil {
			out.Problem = ".config/qits/release.yml is not a mapping"
		}
		return out
	}
	contractsMap, ok := rootMap["contracts"].(map[string]any)
	if !ok {
		if rootMap["contracts"] != nil {
			out.Problem = "`contracts` in .config/qits/release.yml is not a mapping"
		}
		return out
	}
	switch p := contractsMap["provider"].(type) {
	case nil:
	case string:
		if t := strings.TrimSpace(p); t != "" {
			out.Provider = t
		}
	default:
		out.Problem = "`contracts.provider` in .config/qits/release.yml is not a string"
	}
	switch fp := contractsMap["former-providers"].(type) {
	case nil:
	case string:
		if t := strings.TrimSpace(fp); t != "" {
			out.FormerProviders = []string{t}
		}
	case []any:
		seen := make(map[string]bool)
		for _, item := range fp {
			s, ok := item.(string)
			if !ok {
				out.Problem = "`contracts.former-providers` in .config/qits/release.yml holds a non-string entry"
				continue
			}
			if t := strings.TrimSpace(s); t != "" && !seen[t] {
				seen[t] = true
				out.FormerProviders = append(out.FormerProviders, t)
			}
		}
		sort.Strings(out.FormerProviders)
	default:
		out.Problem = "`contracts.former-providers` in .config/qits/release.yml is not a list"
	}
	return out
}

// MaintenanceFile is the parsed .config/qits/maintenance.yml.
type MaintenanceFile struct {
	// Holds are dependency-name globs no bump may move; matched later, not
	// validated here.
	Holds []string
	// Ignore lists the ecosystems (version.Ecosystem*) the scan takes no pins from.
	Ignore          []string
	DependencyBumps *bool
	BumpsReason     string
	MemoryLimit     MemoryLimitConfig
}

// MemoryLimitConfig is the memory-limit section of .config/qits/maintenance.yml
// (qits-3831):
//
//	memory-limit:
//	  floor: 256m                          # no limit below this, for every application
//	  floors: { qits-x-private: 512m }     # per application, over floor
//	  enabled: false                       # opt out, with a reason
//	  reason: sized by hand for the import job
//
// `memory-limit: false` is the short opt-out. Sizes are kept as written; the
// rule parses them with qits-deployments' spelling and skips a bad one.
type MemoryLimitConfig struct {
	Enabled *bool
	Reason  string
	Floor   string
	Floors  map[string]string
	// Problem says why the section could not be read as written.
	Problem string
}

// FloorFor is the floor written for application: its own, else the
// repository's, else "".
func (m MemoryLimitConfig) FloorFor(application string) string {
	if f, ok := m.Floors[application]; ok && strings.TrimSpace(f) != "" {
		return strings.TrimSpace(f)
	}
	return strings.TrimSpace(m.Floor)
}

func parseMemoryLimit(node *yaml.Node) MemoryLimitConfig {
	var out MemoryLimitConfig
	if node == nil || node.Kind == 0 || node.Tag == "!!null" {
		return out
	}
	switch node.Kind {
	case yaml.ScalarNode:
		var b bool
		if err := node.Decode(&b); err != nil {
			out.Problem = "`memory-limit` in .config/qits/maintenance.yml is neither a mapping nor true/false"
			return out
		}
		out.Enabled = &b
		return out
	case yaml.MappingNode:
		var doc struct {
			Enabled *bool          `yaml:"enabled"`
			Reason  string         `yaml:"reason"`
			Floor   any            `yaml:"floor"`
			Floors  map[string]any `yaml:"floors"`
		}
		if err := node.Decode(&doc); err != nil {
			out.Problem = "`memory-limit` in .config/qits/maintenance.yml does not parse: " + err.Error()
			return out
		}
		out.Enabled = doc.Enabled
		out.Reason = strings.TrimSpace(doc.Reason)
		if doc.Floor != nil {
			out.Floor = strings.TrimSpace(fmt.Sprint(doc.Floor))
		}
		if len(doc.Floors) > 0 {
			out.Floors = make(map[string]string, len(doc.Floors))
			for app, f := range doc.Floors {
				if a := strings.TrimSpace(app); a != "" && f != nil {
					out.Floors[a] = strings.TrimSpace(fmt.Sprint(f))
				}
			}
		}
		return out
	}
	out.Problem = "`memory-limit` in .config/qits/maintenance.yml is neither a mapping nor true/false"
	return out
}

// maintenanceKeys names the accepted keys in the sentences below.
const maintenanceKeys = "hold, ignore, dependency-bumps, dependency-bumps-reason and memory-limit"

// ParseMaintenanceConfig parses .config/qits/maintenance.yml. The root is read
// as a mapping and only the accepted keys are decoded, so the retired `groups:`
// key is ignored whatever its shape. A file that cannot be read as written is an
// error whose message is one sentence naming the file.
func ParseMaintenanceConfig(raw string) (MaintenanceFile, error) {
	if strings.TrimSpace(raw) == "" {
		return MaintenanceFile{}, nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return MaintenanceFile{}, fmt.Errorf(".config/qits/maintenance.yml does not parse: %w", err)
	}
	if root.Kind == 0 { // only comments
		return MaintenanceFile{}, nil
	}
	top := &root
	if top.Kind == yaml.DocumentNode && len(top.Content) > 0 {
		top = top.Content[0]
	}
	if top.Kind == yaml.ScalarNode && top.Tag == "!!null" {
		return MaintenanceFile{}, nil
	}
	if top.Kind != yaml.MappingNode {
		return MaintenanceFile{}, fmt.Errorf(".config/qits/maintenance.yml is not a mapping of %s", maintenanceKeys)
	}
	var out MaintenanceFile
	for i := 0; i+1 < len(top.Content); i += 2 {
		key, val := top.Content[i].Value, top.Content[i+1]
		switch key {
		case "hold":
			var hold []string
			if err := val.Decode(&hold); err != nil {
				return MaintenanceFile{}, fmt.Errorf("`hold` in .config/qits/maintenance.yml must be a list of dependency names: %w", err)
			}
			for _, h := range hold {
				if t := strings.TrimSpace(h); t != "" {
					out.Holds = append(out.Holds, t)
				}
			}
		case "ignore":
			ig, err := parseIgnore(val)
			if err != nil {
				return MaintenanceFile{}, err
			}
			out.Ignore = ig
		case "dependency-bumps":
			var b *bool
			if err := val.Decode(&b); err != nil {
				return MaintenanceFile{}, fmt.Errorf("`dependency-bumps` in .config/qits/maintenance.yml must be true or false: %w", err)
			}
			out.DependencyBumps = b
		case "dependency-bumps-reason":
			var r string
			if err := val.Decode(&r); err != nil {
				return MaintenanceFile{}, fmt.Errorf("`dependency-bumps-reason` in .config/qits/maintenance.yml must be a string: %w", err)
			}
			out.BumpsReason = strings.TrimSpace(r)
		case "memory-limit":
			out.MemoryLimit = parseMemoryLimit(val)
		}
	}
	return out, nil
}

// parseIgnore reads the `ignore` list: ecosystem names, any case, normalised to
// the version.Ecosystem* constants and deduplicated.
func parseIgnore(node *yaml.Node) ([]string, error) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("`ignore` in .config/qits/maintenance.yml must be a list of ecosystem names")
	}
	known := map[string]bool{}
	for _, e := range ignorableEcosystems {
		known[e] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range node.Content {
		var name string
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return nil, fmt.Errorf("`ignore` in .config/qits/maintenance.yml must be a list of non-empty ecosystem names")
		}
		name = strings.ToLower(strings.TrimSpace(item.Value))
		if name == "" {
			return nil, fmt.Errorf("`ignore` in .config/qits/maintenance.yml must be a list of non-empty ecosystem names")
		}
		if !known[name] {
			return nil, fmt.Errorf("`ignore` in .config/qits/maintenance.yml names an unknown ecosystem '%s' (%s)", strings.TrimSpace(item.Value), strings.Join(ignorableEcosystems, ", "))
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// ignorableEcosystems are the spellings `ignore` accepts, in the order the
// error sentence lists them.
var ignorableEcosystems = []string{
	version.EcosystemMaven, version.EcosystemNPM, version.EcosystemGo,
	version.EcosystemDocker, version.EcosystemGitlink,
}

// --- pom.xml parser ----------------------------------------------------------

type pomProject struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
	Parent     *struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Version    string `xml:"version"`
	} `xml:"parent"`
	Properties struct {
		Inner []pomProperty `xml:",any"`
	} `xml:"properties"`
	DepMgmt struct {
		Deps []pomDep `xml:"dependencies>dependency"`
	} `xml:"dependencyManagement"`
	Deps []pomDep `xml:"dependencies>dependency"`
}

type pomProperty struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type pomDep struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

var reMavenPropRef = regexp.MustCompile(`^\$\{([^}]+)\}$`)

// PomProp is a Maven property value together with the pom that defines it.
type PomProp struct {
	Value string
	File  string
}

// ParsePom extracts Maven dependency pins from a pom.xml file. A pin whose
// version is a property reference names the pom that defines the property, so a
// child that reads a root property is pinned at the root pom.xml, where a bump
// has to edit it.
func ParsePom(manifestPath, content string, rules OwnershipRules, parentProps map[string]PomProp) ([]ParsedPin, map[string]PomProp) {
	var proj pomProject
	if err := xml.Unmarshal([]byte(content), &proj); err != nil {
		return nil, parentProps
	}
	props := make(map[string]PomProp, len(parentProps)+len(proj.Properties.Inner))
	for k, v := range parentProps {
		props[k] = v
	}
	for _, p := range proj.Properties.Inner {
		name := strings.TrimSpace(p.XMLName.Local)
		val := strings.TrimSpace(p.Value)
		if name != "" && val != "" {
			props[name] = PomProp{Value: val, File: manifestPath}
		}
	}

	coords := pomCoordinates(&proj, manifestPath)

	var pins []ParsedPin
	seen := make(map[string]bool)
	addDep := func(groupID, artifactID, rawVer, defaultLoc string) {
		g := resolveProp(strings.TrimSpace(groupID), props, coords)
		a := resolveProp(strings.TrimSpace(artifactID), props, coords)
		v := strings.TrimSpace(rawVer)
		if g == "" || a == "" || v == "" {
			return
		}
		coord := g + ":" + a
		loc := defaultLoc
		path := manifestPath
		kind := ""
		resolved := v
		if m := reMavenPropRef.FindStringSubmatch(v); m != nil {
			propName := m[1]
			if propName == "project.version" || propName == "revision" {
				kind = pending.KindReactor
				resolved = v
			} else if pv, ok := props[propName]; ok && !strings.Contains(pv.Value, "${") {
				resolved = pv.Value
				path = pv.File
				loc = pending.LocationPrefixProperty + propName
				kind = rules.Classify(version.EcosystemMaven, coord)
			} else {
				kind = pending.KindUnresolved
				resolved = v
			}
		} else if strings.Contains(v, "${") {
			kind = pending.KindUnresolved
		} else {
			kind = rules.Classify(version.EcosystemMaven, coord)
		}
		key := coord + "\x00" + loc
		if seen[key] {
			return
		}
		seen[key] = true
		pins = append(pins, ParsedPin{
			ManifestPath: path,
			Ecosystem:    version.EcosystemMaven,
			Name:         coord,
			Version:      resolved,
			Kind:         kind,
			Location:     loc,
		})
	}

	if proj.Parent != nil {
		addDep(proj.Parent.GroupID, proj.Parent.ArtifactID, proj.Parent.Version, "parent")
	}
	for _, d := range proj.DepMgmt.Deps {
		addDep(d.GroupID, d.ArtifactID, d.Version, "dependencyManagement:"+strings.TrimSpace(d.GroupID)+":"+strings.TrimSpace(d.ArtifactID))
	}
	for _, d := range proj.Deps {
		addDep(d.GroupID, d.ArtifactID, d.Version, "dependency:"+strings.TrimSpace(d.GroupID)+":"+strings.TrimSpace(d.ArtifactID))
	}
	return pins, props
}

// pomCoordinates builds the pom's own coordinate keys (project.groupId and
// friends). It is per pom and never inherited: a child without its own groupId
// takes its parent's. Values that still contain a placeholder are left out.
func pomCoordinates(proj *pomProject, manifestPath string) map[string]PomProp {
	out := make(map[string]PomProp)
	put := func(v string, keys ...string) {
		v = strings.TrimSpace(v)
		if v == "" || strings.Contains(v, "${") {
			return
		}
		for _, k := range keys {
			out[k] = PomProp{Value: v, File: manifestPath}
		}
	}
	var pg, pv string
	if proj.Parent != nil {
		pg, pv = proj.Parent.GroupID, proj.Parent.Version
		put(pg, "project.parent.groupId", "parent.groupId")
		put(pv, "project.parent.version", "parent.version")
	}
	g := strings.TrimSpace(proj.GroupID)
	if g == "" {
		g = pg
	}
	put(g, "project.groupId", "pom.groupId")
	put(proj.ArtifactID, "project.artifactId", "pom.artifactId")
	v := strings.TrimSpace(proj.Version)
	if v == "" {
		v = pv
	}
	put(v, "project.version", "pom.version")
	return out
}

// resolveProp resolves a ${name} reference against <properties> first, then the
// pom's own coordinates.
func resolveProp(s string, props, coords map[string]PomProp) string {
	if m := reMavenPropRef.FindStringSubmatch(s); m != nil {
		if pv, ok := props[m[1]]; ok {
			return pv.Value
		}
		if cv, ok := coords[m[1]]; ok {
			return cv.Value
		}
	}
	return s
}

// DedupePins drops pins that repeat another pin's manifest, coordinate and
// location, keeping the first. Two child poms reading one root property now
// yield the same pin at the root pom.xml.
func DedupePins(pins []ParsedPin) []ParsedPin {
	seen := make(map[string]bool, len(pins))
	out := pins[:0:0]
	for _, p := range pins {
		k := p.ManifestPath + "\x00" + p.Ecosystem + "\x00" + p.Name + "\x00" + p.Location
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, p)
	}
	return out
}

// --- package.json + package-lock.json parser ---------------------------------

// ParsePackageJSON extracts npm pins from package.json, resolving ranges via the lockfile beside it when
// provided: the text of a package-lock.json, or of a pnpm-lock.yaml (qits-5494).
func ParsePackageJSON(manifestPath, pkgContent, lockContent string, rules OwnershipRules) []ParsedPin {
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal([]byte(pkgContent), &pkg); err != nil {
		return nil
	}
	locked := parsePackageLockVersions(lockContent)
	var pins []ParsedPin
	addSection := func(section string, deps map[string]string) {
		names := make([]string, 0, len(deps))
		for n := range deps {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			rawSpec := strings.TrimSpace(deps[name])
			if rawSpec == "" {
				continue
			}
			ver := cleanNPMSpec(rawSpec)
			var rangePtr *string
			if rawSpec != ver {
				r := rawSpec
				rangePtr = &r
			}
			if lv, ok := locked[name]; ok && lv != "" {
				ver = lv
			}
			kind := rules.Classify(version.EcosystemNPM, name)
			if !version.Readable(version.EcosystemNPM, ver) {
				kind = pending.KindUnresolved
			}
			pins = append(pins, ParsedPin{
				ManifestPath: manifestPath,
				Ecosystem:    version.EcosystemNPM,
				Name:         name,
				Version:      ver,
				Range:        rangePtr,
				Kind:         kind,
				Location:     section + ":" + name,
			})
		}
	}
	addSection("dependencies", pkg.Dependencies)
	addSection("devDependencies", pkg.DevDependencies)
	return pins
}

func parsePackageLockVersions(lockContent string) map[string]string {
	if strings.TrimSpace(lockContent) == "" {
		return nil
	}
	var lock struct {
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(lockContent), &lock); err != nil {
		return parsePnpmLockVersions(lockContent)
	}
	out := make(map[string]string)
	for path, info := range lock.Packages {
		if info.Version == "" || !strings.HasPrefix(path, "node_modules/") {
			continue
		}
		name := strings.TrimPrefix(path, "node_modules/")
		if strings.Contains(name, "node_modules/") {
			continue
		}
		out[name] = info.Version
	}
	for name, info := range lock.Dependencies {
		if info.Version != "" && out[name] == "" {
			out[name] = info.Version
		}
	}
	return out
}

// parsePnpmLockVersions are the versions a pnpm-lock.yaml installs for the package.json beside it, its
// importer ".". A version carries the peers it was resolved with, "1.2.3(react@19.0.0)", and a link or a
// tarball is no version. Without them a range counts as its lowest version, which is what the clean-up
// would then keep.
func parsePnpmLockVersions(lockContent string) map[string]string {
	type deps map[string]struct {
		Version string `yaml:"version"`
	}
	var lock struct {
		Importers map[string]struct {
			Dependencies    deps `yaml:"dependencies"`
			DevDependencies deps `yaml:"devDependencies"`
		} `yaml:"importers"`
	}
	if err := yaml.Unmarshal([]byte(lockContent), &lock); err != nil {
		return nil
	}
	out := make(map[string]string)
	root := lock.Importers["."]
	for _, section := range []deps{root.DevDependencies, root.Dependencies} {
		for name, info := range section {
			ver, _, _ := strings.Cut(info.Version, "(")
			if version.Readable(version.EcosystemNPM, ver) {
				out[name] = ver
			}
		}
	}
	return out
}

func cleanNPMSpec(spec string) string {
	return strings.TrimLeft(strings.TrimSpace(spec), "^~=")
}

// --- Dockerfile parser -------------------------------------------------------

var reDockerArg = regexp.MustCompile(`(?i)^\s*ARG\s+(.*)$`)
var reDockerFrom = regexp.MustCompile(`(?i)^\s*FROM\s+(?:--[^\s]+\s+)*([^\s]+)(?:\s+AS\s+([^\s]+))?`)
var reDockerArgName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseDockerfile extracts container image pins from a Dockerfile.
//
// An ARG whose default is an image reference (name:tag, with an optional
// registry host, possibly templated) is a pin addressed "arg:<NAME>": that is
// the location the dependency-bump script anchors its edit on. A FROM whose
// image name and tag are literal (with an optional registry host, possibly
// templated) is a pin addressed "FROM:<name>". A FROM whose image name, tag,
// or expansion references an ARG produces no pin of its own, since the ARG
// pin covers it. Stage aliases, scratch and digests are skipped.
func ParseDockerfile(manifestPath, content string, rules OwnershipRules) []ParsedPin {
	stages := make(map[string]bool)
	var pins []ParsedPin
	newPin := func(name, tag, location string) ParsedPin {
		kind := rules.Classify(version.EcosystemDocker, name)
		if !version.Readable(version.EcosystemDocker, tag) {
			kind = pending.KindUnresolved
		}
		return ParsedPin{
			ManifestPath: manifestPath,
			Ecosystem:    version.EcosystemDocker,
			Name:         name,
			Version:      tag,
			Kind:         kind,
			Location:     location,
		}
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := reDockerArg.FindStringSubmatch(trimmed); m != nil {
			for _, word := range strings.Fields(m[1]) {
				argName, value, found := strings.Cut(word, "=")
				if !found || !reDockerArgName.MatchString(argName) {
					continue
				}
				value = strings.Trim(value, `"'`)
				if strings.Contains(value, "://") || !strings.Contains(value, "/") || strings.Contains(value, "@") {
					continue
				}
				name, tag, ok := splitDockerImage(value)
				if !ok || strings.ContainsAny(name, "${}") || strings.ContainsAny(tag, "${}") {
					continue
				}
				pins = append(pins, newPin(name, tag, "arg:"+argName))
			}
			continue
		}
		if m := reDockerFrom.FindStringSubmatch(trimmed); m != nil {
			ref := m[1]
			isStage := stages[strings.ToLower(ref)]
			if alias := strings.TrimSpace(m[2]); alias != "" {
				stages[strings.ToLower(alias)] = true
			}
			if strings.EqualFold(ref, "scratch") || isStage || strings.Contains(ref, "@") {
				continue
			}
			name, tag, ok := splitDockerImage(ref)
			if !ok || strings.ContainsAny(name, "${}") || strings.ContainsAny(tag, "${}") {
				continue
			}
			pins = append(pins, newPin(name, tag, "FROM:"+name))
		}
	}
	return pins
}

func splitDockerImage(ref string) (string, string, bool) {
	colon := strings.LastIndexByte(ref, ':')
	lastSlash := strings.LastIndexByte(ref, '/')
	if colon <= lastSlash || colon <= 0 {
		return "", "", false
	}
	name := ref[:colon]
	tag := ref[colon+1:]
	if firstSlash := strings.IndexByte(name, '/'); firstSlash > 0 {
		host := name[:firstSlash]
		if (strings.ContainsAny(host, ".:") || strings.Contains(host, "$")) && balancedBraces(host) {
			name = name[firstSlash+1:]
		}
	}
	if name == "" || tag == "" {
		return "", "", false
	}
	return name, tag, true
}

func balancedBraces(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// --- go.mod parser -----------------------------------------------------------

// ParseGoMod extracts direct require pins from go.mod.
func ParseGoMod(manifestPath, content string, rules OwnershipRules) []ParsedPin {
	var pins []ParsedPin
	inBlock := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		indirect := strings.Contains(line, "// indirect")
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "require (") || line == "require(" {
			inBlock = true
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			if indirect {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				modPath, ver := fields[0], fields[1]
				pins = append(pins, ParsedPin{
					ManifestPath: manifestPath,
					Ecosystem:    version.EcosystemGo,
					Name:         modPath,
					Version:      ver,
					Kind:         rules.Classify(version.EcosystemGo, modPath),
					Location:     "require:" + modPath,
				})
			}
			continue
		}
		if strings.HasPrefix(line, "require ") && !indirect {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				modPath, ver := fields[0], fields[1]
				pins = append(pins, ParsedPin{
					ManifestPath: manifestPath,
					Ecosystem:    version.EcosystemGo,
					Name:         modPath,
					Version:      ver,
					Kind:         rules.Classify(version.EcosystemGo, modPath),
					Location:     "require:" + modPath,
				})
			}
		}
	}
	return pins
}

// --- .gitmodules parser ------------------------------------------------------

// GitmoduleEntry describes one submodule entry from .gitmodules.
type GitmoduleEntry struct {
	Name string
	Path string
	URL  string
}

var reSubmoduleHeader = regexp.MustCompile(`^\[\s*submodule\s+"([^"]+)"\s*\]$`)

// ParseGitmodules parses .gitmodules entries.
func ParseGitmodules(content string) []GitmoduleEntry {
	var out []GitmoduleEntry
	var cur *GitmoduleEntry
	flush := func() {
		if cur != nil && cur.Path != "" {
			if cur.Name == "" {
				cur.Name = repoFromURL(cur.URL)
			}
			out = append(out, *cur)
		}
	}
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if m := reSubmoduleHeader.FindStringSubmatch(line); m != nil {
			flush()
			cur = &GitmoduleEntry{Name: strings.TrimSpace(m[1])}
			continue
		}
		if cur == nil {
			continue
		}
		if eq := strings.IndexByte(line, '='); eq > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:eq]))
			v := strings.TrimSpace(line[eq+1:])
			switch k {
			case "path":
				cur.Path = v
			case "url":
				cur.URL = v
				if derived := repoFromURL(v); derived != "" {
					cur.Name = derived
				}
			}
		}
	}
	flush()
	return out
}

func repoFromURL(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimSuffix(u, ".git")
	if i := strings.LastIndexByte(u, '/'); i >= 0 {
		u = u[i+1:]
	}
	return strings.TrimSpace(u)
}

// Package pending implements dependency-version evaluation, glob matching,
// gitlink SHA matching, group assignment, shared Maven property resolution,
// and first-pin pact adoption rules matching qits-maintenance-service.
package pending

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

const (
	KindInternal   = "INTERNAL"
	KindExternal   = "EXTERNAL"
	KindReactor    = "REACTOR"
	KindUnresolved = "UNRESOLVED"

	// LocationPrefixProperty marks a Maven pin versioned by a declared property:
	// a pom property, or a version.ref into a Gradle version catalog.
	LocationPrefixProperty = "property:"
	// LocationPrefixPactAdopt marks a transient first-pin pact adoption change.
	LocationPrefixPactAdopt = "pact-adopt:"
	// PactGroup is the Maven groupId of every platform pact artifact.
	PactGroup = "eu.wohlben.qits"
	// GitlinkShaPrefix is the prefix stored in mt_latest.source_url for gitlinks.
	GitlinkShaPrefix = "sha:"
)

var reGitlinkHex = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// Actionable reports whether a pin kind can be bumped (INTERNAL or EXTERNAL).
func Actionable(kind string) bool {
	return kind == KindInternal || kind == KindExternal
}

// KnownEcosystem reports whether eco is one of the 5 known ecosystems.
func KnownEcosystem(eco string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(eco)) {
	case version.EcosystemMaven:
		return version.EcosystemMaven, true
	case version.EcosystemNPM:
		return version.EcosystemNPM, true
	case version.EcosystemDocker:
		return version.EcosystemDocker, true
	case version.EcosystemGitlink:
		return version.EcosystemGitlink, true
	case version.EcosystemGo:
		return version.EcosystemGo, true
	default:
		return "", false
	}
}

// --- Globs -------------------------------------------------------------------

// GlobToRegex converts a flat wildcard glob (* and ? only) into an anchored
// regular expression suitable for Go regexp and PostgreSQL ~ matching.
func GlobToRegex(glob string) string {
	var b strings.Builder
	b.Grow(len(glob) + 16)
	b.WriteByte('^')
	for i := 0; i < len(glob); i++ {
		switch glob[i] {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	b.WriteByte('$')
	return b.String()
}

// GlobMatch reports whether value matches glob (case-sensitive, flat string).
func GlobMatch(glob, value string) bool {
	if glob == "" {
		return value == ""
	}
	re, err := regexp.Compile(GlobToRegex(glob))
	if err != nil {
		return false
	}
	return re.MatchString(value)
}

// GlobMatchAny reports whether value matches any glob in patterns.
func GlobMatchAny(patterns []string, value string) bool {
	for _, p := range patterns {
		if GlobMatch(p, value) {
			return true
		}
	}
	return false
}

// --- GitlinkSha --------------------------------------------------------------

// FormatGitlinkSha encodes a commit SHA for mt_latest.source_url.
func FormatGitlinkSha(sha string) string {
	return GitlinkShaPrefix + strings.ToLower(strings.TrimSpace(sha))
}

// ReadGitlinkSha extracts a valid commit SHA from mt_latest.source_url.
func ReadGitlinkSha(sourceURL string) (string, bool) {
	trimmed := strings.TrimSpace(sourceURL)
	if !strings.HasPrefix(trimmed, GitlinkShaPrefix) {
		return "", false
	}
	sha := strings.ToLower(strings.TrimSpace(trimmed[len(GitlinkShaPrefix):]))
	if !reGitlinkHex.MatchString(sha) {
		return "", false
	}
	return sha, true
}

// SameGitlinkSha compares two commit SHAs with git's abbreviation prefix rule.
func SameGitlinkSha(left, right string) bool {
	a := strings.ToLower(strings.TrimSpace(left))
	b := strings.ToLower(strings.TrimSpace(right))
	if a == "" || b == "" {
		return false
	}
	if len(a) <= len(b) {
		return strings.HasPrefix(b, a)
	}
	return strings.HasPrefix(a, b)
}

// --- Domain types ------------------------------------------------------------

// Pin is one manifest dependency pin (or transient pact adoption pin).
type Pin struct {
	Repository   string
	ManifestPath string
	Ecosystem    string
	Name         string
	Version      string // empty for transient pact adoption pins
	Range        *string
	Kind         string
	Location     string
}

// Group is one repository bump group (glob-based or kind-based).
type Group struct {
	Name     string
	Ordinal  int
	Patterns []string
	Source   string
	Kind     string // empty when claiming by glob
}

// ParsePatterns decodes the JSON string array stored in mt_group.patterns.
func ParsePatterns(raw string) []string {
	var out []string
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// Latest holds the newest known version row from mt_latest.
type Latest struct {
	Ecosystem string
	Name      string
	Latest    string
	SourceURL string
	Error     string
}

// Key returns the join key for (ecosystem, name).
func Key(ecosystem, name string) string {
	return strings.ToLower(ecosystem) + " " + name
}

// Change is one planned dependency edit (matches Java Change record).
type Change struct {
	Ecosystem    string  `json:"ecosystem"`
	ManifestPath string  `json:"manifestPath"`
	Name         string  `json:"name"`
	From         *string `json:"from"`
	To           string  `json:"to"`
	Location     *string `json:"location"`
}

// Planned binds a Change to the Pin that produced it.
type Planned struct {
	Pin    Pin
	Change Change
}

// Pending binds a Change to its bump group.
type Pending struct {
	Group  string
	Change Change
}

// PublishedLookup is the result of querying a registry for all published versions of a coordinate.
type PublishedLookup struct {
	OK       bool
	Versions []string
	Error    string
}

// PublishedVersions looks up all published versions of a coordinate from registries.
type PublishedVersions interface {
	Lookup(ecosystem, kind, name string) PublishedLookup
}

// Resolution is the outcome of Resolve over a set of pins.
type Resolution struct {
	Planned []Planned
	Held    []string
	Blocked []string
}

// Changes returns only the planned Change values.
func (r Resolution) Changes() []Change {
	out := make([]Change, 0, len(r.Planned))
	for _, p := range r.Planned {
		out = append(out, p.Change)
	}
	return out
}

// --- PactAdoptions -----------------------------------------------------------

// PactCoordinate builds eu.wohlben.qits:<consumer>-pacts-<provider>.
func PactCoordinate(consumer, provider string) string {
	return PactGroup + ":" + consumer + "-pacts-" + provider
}

// IsPactAdoption reports whether a pin is a transient first-pin adoption.
func IsPactAdoption(pin Pin) bool {
	return strings.HasPrefix(pin.Location, LocationPrefixPactAdopt)
}

// IsPactAdoptionChange reports whether a change is a pact adoption.
func IsPactAdoptionChange(c Change) bool {
	return c.Location != nil && strings.HasPrefix(*c.Location, LocationPrefixPactAdopt)
}

// PactAdoptions computes transient first-pin adoption pins for provider given its
// current pins and the consumers that declare a pact against it.
func PactAdoptions(provider string, pins []Pin, consumers []string) []Pin {
	if provider == "" || len(consumers) == 0 {
		return nil
	}
	suffix := "-pacts-" + provider
	pinned := make(map[string]bool)
	var siblings []Pin
	for _, p := range pins {
		if strings.ToLower(p.Ecosystem) != version.EcosystemMaven || p.Name == "" || IsPactAdoption(p) {
			continue
		}
		pinned[p.Name] = true
		if strings.HasPrefix(p.Name, PactGroup+":") && strings.HasSuffix(p.Name, suffix) {
			siblings = append(siblings, p)
		}
	}
	sortedConsumers := make([]string, 0, len(consumers))
	seen := make(map[string]bool, len(consumers))
	for _, c := range consumers {
		c = strings.TrimSpace(c)
		if c == "" || c == provider || seen[c] {
			continue
		}
		seen[c] = true
		sortedConsumers = append(sortedConsumers, c)
	}
	sort.Strings(sortedConsumers)

	var out []Pin
	manifest := ""
	for _, consumer := range sortedConsumers {
		name := PactCoordinate(consumer, provider)
		if pinned[name] {
			continue
		}
		if len(siblings) == 0 {
			return nil
		}
		if manifest == "" {
			manifest = pactAdoptionManifest(siblings)
		}
		out = append(out, Pin{
			Repository:   provider,
			ManifestPath: manifest,
			Ecosystem:    version.EcosystemMaven,
			Name:         name,
			Version:      "",
			Kind:         KindInternal,
			Location:     LocationPrefixPactAdopt + name,
		})
	}
	return out
}

func pactAdoptionManifest(siblings []Pin) string {
	best := ""
	for _, s := range siblings {
		if s.ManifestPath == "pom.xml" {
			return "pom.xml"
		}
		if s.ManifestPath != "" && (best == "" || s.ManifestPath < best) {
			best = s.ManifestPath
		}
	}
	if best == "" {
		return "pom.xml"
	}
	return best
}

// WithPactAdoptions appends owed pact adoptions to pins.
func WithPactAdoptions(provider string, pins []Pin, consumers []string) []Pin {
	adoptions := PactAdoptions(provider, pins, consumers)
	if len(adoptions) == 0 {
		return pins
	}
	all := make([]Pin, 0, len(pins)+len(adoptions))
	all = append(all, pins...)
	all = append(all, adoptions...)
	return all
}

// --- Evaluation rules --------------------------------------------------------

// NewerVersion returns the version pin should move to, or ("", false).
func NewerVersion(pin Pin, latest map[string]Latest) (string, bool) {
	if !Actionable(pin.Kind) {
		return "", false
	}
	row, ok := latest[Key(pin.Ecosystem, pin.Name)]
	if !ok {
		return "", false
	}
	return NewerVersionFromRow(pin, row)
}

// NewerVersionFromRow evaluates pin against its already-joined mt_latest row.
func NewerVersionFromRow(pin Pin, row Latest) (string, bool) {
	if !Actionable(pin.Kind) {
		return "", false
	}
	if IsPactAdoption(pin) {
		v := strings.TrimSpace(row.Latest)
		if v == "" || version.Prerelease(version.EcosystemMaven, v) {
			return "", false
		}
		return v, true
	}
	if strings.TrimSpace(row.Latest) == "" {
		return "", false
	}
	eco, ok := KnownEcosystem(pin.Ecosystem)
	if !ok {
		return "", false
	}
	if eco == version.EcosystemGitlink {
		sha, ok := ReadGitlinkSha(row.SourceURL)
		if !ok || strings.TrimSpace(pin.Version) == "" {
			return "", false
		}
		if SameGitlinkSha(pin.Version, sha) {
			return "", false
		}
		return row.Latest, true
	}
	if !version.Newer(eco, pin.Version, row.Latest) {
		return "", false
	}
	if version.Prerelease(eco, row.Latest) && !version.Prerelease(eco, pin.Version) {
		return "", false
	}
	return row.Latest, true
}

// GroupOf returns the first group claiming pin, or ("", false).
func GroupOf(pin Pin, groups []Group) (string, bool) {
	for _, g := range groups {
		var matched bool
		if g.Kind != "" {
			matched = strings.EqualFold(g.Kind, pin.Kind) && Actionable(g.Kind)
		} else {
			matched = GlobMatchAny(g.Patterns, pin.Name)
		}
		if matched {
			return g.Name, true
		}
	}
	return "", false
}

// Resolve evaluates pins against latest, holds, and optional published-version lookups
// (handling shared Maven properties and pact jar presence checks).
func Resolve(pins []Pin, latest map[string]Latest, holds func(name string) bool, published PublishedVersions) Resolution {
	if holds == nil {
		holds = func(string) bool { return false }
	}
	var shared map[string][]Pin
	if published != nil {
		shared = sharedProperties(pins)
	}
	var res Resolution
	decided := make(map[string]bool)

	for _, pin := range pins {
		if propKey := sharedKey(pin); propKey != "" {
			if readers, ok := shared[propKey]; ok {
				if !decided[propKey] {
					decided[propKey] = true
					resolveShared(readers, latest, holds, published, &res)
				}
				continue
			}
		}
		newer, ok := NewerVersion(pin, latest)
		if !ok {
			continue
		}
		if holds(pin.Name) {
			res.Held = append(res.Held, pin.Name)
			continue
		}
		if published != nil && IsPactAdoption(pin) {
			lookup := published.Lookup(version.EcosystemMaven, KindInternal, pin.Name)
			if !lookup.OK {
				errMsg := lookup.Error
				if errMsg == "" {
					errMsg = "no answer"
				}
				res.Blocked = append(res.Blocked, fmt.Sprintf("pact adoption %s: the published versions could not be read: %s", pin.Name, errMsg))
				continue
			}
			present := false
			for _, v := range lookup.Versions {
				if strings.TrimSpace(v) == newer {
					present = true
					break
				}
			}
			if !present {
				res.Blocked = append(res.Blocked, fmt.Sprintf("pact adoption %s: %s is not present in the Maven registry", pin.Name, newer))
				continue
			}
		}
		var fromPtr *string
		if pin.Version != "" {
			v := pin.Version
			fromPtr = &v
		}
		var locPtr *string
		if pin.Location != "" {
			l := pin.Location
			locPtr = &l
		}
		res.Planned = append(res.Planned, Planned{
			Pin: pin,
			Change: Change{
				Ecosystem:    pin.Ecosystem,
				ManifestPath: pin.ManifestPath,
				Name:         pin.Name,
				From:         fromPtr,
				To:           newer,
				Location:     locPtr,
			},
		})
	}
	return res
}

func resolveShared(readers []Pin, latest map[string]Latest, holds func(string) bool, published PublishedVersions, res *Resolution) {
	anyBehind := false
	for _, r := range readers {
		if _, ok := NewerVersion(r, latest); ok {
			anyBehind = true
			break
		}
	}
	if !anyBehind {
		return
	}
	names := make([]string, len(readers))
	anyHeld := false
	for i, r := range readers {
		names[i] = r.Name
		if holds(r.Name) {
			anyHeld = true
		}
	}
	if anyHeld {
		res.Held = append(res.Held, names...)
		return
	}
	keyed := readers[0]
	prop := strings.TrimPrefix(keyed.Location, LocationPrefixProperty)
	var common map[string]bool
	for _, r := range readers {
		lookup := published.Lookup(version.EcosystemMaven, r.Kind, r.Name)
		if !lookup.OK {
			errMsg := lookup.Error
			if errMsg == "" {
				errMsg = "no answer"
			}
			res.Blocked = append(res.Blocked, fmt.Sprintf("property %s: the published versions of %s could not be read: %s", prop, r.Name, errMsg))
			return
		}
		vs := make(map[string]bool, len(lookup.Versions))
		for _, v := range lookup.Versions {
			vs[strings.TrimSpace(v)] = true
		}
		if common == nil {
			common = vs
		} else {
			for k := range common {
				if !vs[k] {
					delete(common, k)
				}
			}
		}
	}
	current := keyed.Version
	var candidates []string
	for v := range common {
		if !version.Newer(version.EcosystemMaven, current, v) {
			continue
		}
		if version.Prerelease(version.EcosystemMaven, v) && !version.Prerelease(version.EcosystemMaven, current) {
			continue
		}
		candidates = append(candidates, v)
	}
	target, ok := version.Highest(version.EcosystemMaven, candidates)
	if !ok {
		res.Blocked = append(res.Blocked, fmt.Sprintf("property %s: no version newer than %s is published for every artifact reading it (%s)", prop, current, strings.Join(names, ", ")))
		return
	}
	from := current
	loc := keyed.Location
	res.Planned = append(res.Planned, Planned{
		Pin: keyed,
		Change: Change{
			Ecosystem:    keyed.Ecosystem,
			ManifestPath: keyed.ManifestPath,
			Name:         keyed.Name,
			From:         &from,
			To:           target,
			Location:     &loc,
		},
	})
}

func sharedKey(pin Pin) string {
	if strings.ToLower(pin.Ecosystem) != version.EcosystemMaven || !Actionable(pin.Kind) || !strings.HasPrefix(pin.Location, LocationPrefixProperty) {
		return ""
	}
	return pin.ManifestPath + "\x00" + pin.Location
}

func sharedProperties(pins []Pin) map[string][]Pin {
	byProp := make(map[string]map[string]Pin)
	var order []string
	for _, p := range pins {
		k := sharedKey(p)
		if k == "" {
			continue
		}
		m, exists := byProp[k]
		if !exists {
			m = make(map[string]Pin)
			byProp[k] = m
			order = append(order, k)
		}
		if _, seen := m[p.Name]; !seen {
			m[p.Name] = p
		}
	}
	out := make(map[string][]Pin)
	for _, k := range order {
		m := byProp[k]
		if len(m) > 1 {
			names := make([]string, 0, len(m))
			for n := range m {
				names = append(names, n)
			}
			sort.Strings(names)
			readers := make([]Pin, len(names))
			for i, n := range names {
				readers[i] = m[n]
			}
			out[k] = readers
		}
	}
	return out
}

// WithPropertyReaders appends to pins every property-versioned reader not
// already among them (same manifest, name and location). A caller that loads
// only behind pins needs the up-to-date readers of a shared property too:
// Resolve moves a shared property only to a version every reader of it has
// published, and an up-to-date reader is one of them.
func WithPropertyReaders(pins []Pin, readers []Pin) []Pin {
	if len(readers) == 0 {
		return pins
	}
	have := make(map[string]bool, len(pins))
	key := func(p Pin) string { return p.ManifestPath + "\x00" + p.Name + "\x00" + p.Location }
	for _, p := range pins {
		have[key(p)] = true
	}
	out := append([]Pin(nil), pins...)
	for _, r := range readers {
		if sharedKey(r) == "" || have[key(r)] {
			continue
		}
		have[key(r)] = true
		out = append(out, r)
	}
	return out
}

// HoldsFrom returns the predicate maintenance.yml's hold: globs make: a
// dependency name is held when it matches any glob, in the group-glob syntax
// (GlobMatchAny). No globs hold nothing.
func HoldsFrom(globs []string) func(name string) bool {
	if len(globs) == 0 {
		return func(string) bool { return false }
	}
	patterns := append([]string(nil), globs...)
	return func(name string) bool { return GlobMatchAny(patterns, name) }
}

// HoldsFromJSON decodes the JSON string array stored in mt_repository.holds
// and returns its HoldsFrom predicate; an empty or unreadable value holds
// nothing.
func HoldsFromJSON(raw string) func(name string) bool {
	return HoldsFrom(ParsePatterns(raw))
}

// Of computes all grouped pending changes for a repository: what Resolve
// plans under holds and published (both may be nil), claimed by groups. A
// held change, a blocked shared property and an unclaimed change are not
// pending.
func Of(pins []Pin, latest map[string]Latest, groups []Group, holds func(name string) bool, published PublishedVersions) []Pending {
	res := Resolve(pins, latest, holds, published)
	var out []Pending
	for _, pl := range res.Planned {
		g, ok := GroupOf(pl.Pin, groups)
		if !ok {
			continue
		}
		out = append(out, Pending{Group: g, Change: pl.Change})
	}
	return out
}

// CountByGroup returns the number of pending changes (Of) for every declared
// group.
func CountByGroup(pins []Pin, latest map[string]Latest, groups []Group, holds func(name string) bool, published PublishedVersions) map[string]int {
	counts := make(map[string]int, len(groups))
	for _, g := range groups {
		counts[g.Name] = 0
	}
	for _, entry := range Of(pins, latest, groups, holds, published) {
		counts[entry.Group]++
	}
	return counts
}

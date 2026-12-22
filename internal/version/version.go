// Package version implements ecosystem-specific version ordering matching
// qits-maintenance-service's VersionOrder, SemVer, and Calver (and the
// PostgreSQL mt_version_compare / mt_version_newer functions).
package version

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Ecosystem names matching qits-bootstrap's Ecosystem wire names.
const (
	EcosystemMaven   = "maven"
	EcosystemNPM     = "npm"
	EcosystemDocker  = "docker"
	EcosystemGitlink = "gitlink"
	EcosystemGo      = "go"
)

var (
	reCalverRelease = regexp.MustCompile(`^([0-9]{4})\.([0-9]{1,4})\.([0-9]+)$`)
	reGoRelease     = regexp.MustCompile(`^v0\.([0-9]{4})([0-9]{2})([0-9]{2})\.(0|[1-9][0-9]*)$`)
	reCalverAny     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
	reSemVer        = regexp.MustCompile(`^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+[0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*)?$`)
	reMavenPre      = regexp.MustCompile(`(?i).*(?:snapshot|alpha|beta|-rc|\.rc|-cr|\.cr|milestone|-m\d|preview|-pre|-ea|-dev).*`)
	reOCITag        = regexp.MustCompile(`^v?\d+(?:\.\d+)*(?:[.\-+][0-9A-Za-z.\-+]*)?$`)
	reMavenTokens   = regexp.MustCompile(`[0-9]+|[a-z]+`)
	reLeadingVDigit = regexp.MustCompile(`^[vV]([0-9])`)
)

// CalverToGo turns a platform calver (2026.1204.81632) into its Go module
// version (v0.20261204.81632).
func CalverToGo(v string) (string, bool) {
	m := reCalverRelease.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return "", false
	}
	md, err := strconv.Atoi(m[2])
	if err != nil {
		return "", false
	}
	mo, dy := md/100, md%100
	if mo < 1 || mo > 12 || dy < 1 || dy > 31 {
		return "", false
	}
	tm := strings.TrimLeft(m[3], "0")
	if tm == "" {
		tm = "0"
	}
	return fmt.Sprintf("v0.%s%02d%02d.%s", m[1], mo, dy, tm), true
}

// CalverFromGo turns v0.20261204.81632 back into 2026.1204.81632.
func CalverFromGo(v string) (string, bool) {
	m := reGoRelease.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return "", false
	}
	mo, _ := strconv.Atoi(m[2])
	dy, _ := strconv.Atoi(m[3])
	if mo < 1 || mo > 12 || dy < 1 || dy > 31 {
		return "", false
	}
	return fmt.Sprintf("%s.%d.%s", m[1], mo*100+dy, m[4]), true
}

// GoSpelling converts calver to its Go spelling, leaving other strings trimmed.
func GoSpelling(v string) string {
	trimmed := strings.TrimSpace(v)
	if g, ok := CalverToGo(trimmed); ok {
		return g
	}
	return trimmed
}

// IsCalver reports whether v is dot-separated digit groups.
func IsCalver(v string) bool {
	return reCalverAny.MatchString(v)
}

// CompareCalver compares two calver strings component by component as big ints.
func CompareCalver(a, b string) int {
	ca, cb := IsCalver(a), IsCalver(b)
	if !ca || !cb {
		if ca != cb {
			if ca {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	}
	la, lb := strings.Split(a, "."), strings.Split(b, ".")
	n := max(len(la), len(lb))
	var za, zb big.Int
	for i := 0; i < n; i++ {
		if i < len(la) {
			za.SetString(la[i], 10)
		} else {
			za.SetInt64(0)
		}
		if i < len(lb) {
			zb.SetString(lb[i], 10)
		} else {
			zb.SetInt64(0)
		}
		if cmp := za.Cmp(&zb); cmp != 0 {
			return cmp
		}
	}
	return 0
}

// SemVer is a parsed SemVer 2.0.0 version.
type SemVer struct {
	Major      *big.Int
	Minor      *big.Int
	Patch      *big.Int
	Prerelease string
}

// ParseSemVer parses a SemVer 2.0.0 string (with optional leading v).
func ParseSemVer(v string) (*SemVer, bool) {
	m := reSemVer.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return nil, false
	}
	maj, _ := new(big.Int).SetString(m[1], 10)
	min, _ := new(big.Int).SetString(m[2], 10)
	pat, _ := new(big.Int).SetString(m[3], 10)
	return &SemVer{Major: maj, Minor: min, Patch: pat, Prerelease: m[4]}, true
}

// Compare compares two SemVer 2.0.0 strings.
func CompareSemVer(a, b string) int {
	sa, oka := ParseSemVer(a)
	sb, okb := ParseSemVer(b)
	if !oka && !okb {
		return strings.Compare(strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b)))
	}
	if !oka {
		return -1
	}
	if !okb {
		return 1
	}
	if cmp := sa.Major.Cmp(sb.Major); cmp != 0 {
		return cmp
	}
	if cmp := sa.Minor.Cmp(sb.Minor); cmp != 0 {
		return cmp
	}
	if cmp := sa.Patch.Cmp(sb.Patch); cmp != 0 {
		return cmp
	}
	if sa.Prerelease == "" && sb.Prerelease == "" {
		return 0
	}
	if sa.Prerelease == "" {
		return 1
	}
	if sb.Prerelease == "" {
		return -1
	}
	pa := strings.Split(sa.Prerelease, ".")
	pb := strings.Split(sb.Prerelease, ".")
	for i := 0; i < min(len(pa), len(pb)); i++ {
		if cmp := comparePreIdent(pa[i], pb[i]); cmp != 0 {
			return cmp
		}
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}

func comparePreIdent(a, b string) int {
	na, nb := isAllDigits(a), isAllDigits(b)
	if na && nb {
		za, _ := new(big.Int).SetString(a, 10)
		zb, _ := new(big.Int).SetString(b, 10)
		return za.Cmp(zb)
	}
	if na {
		return -1
	}
	if nb {
		return 1
	}
	return strings.Compare(a, b)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func mavenQualifierRank(q string) int {
	switch strings.ToLower(q) {
	case "alpha", "a":
		return 0
	case "beta", "b":
		return 1
	case "milestone", "m":
		return 2
	case "rc", "cr":
		return 3
	case "snapshot":
		return 4
	case "", "ga", "final", "release":
		return 5
	case "sp":
		return 6
	default:
		return 7
	}
}

// CompareMaven compares two versions using Maven ComparableVersion semantics
// (matching mt_maven_compare in PostgreSQL).
func CompareMaven(a, b string) int {
	na := reLeadingVDigit.ReplaceAllString(strings.TrimSpace(a), "$1")
	nb := reLeadingVDigit.ReplaceAllString(strings.TrimSpace(b), "$1")
	if na == nb {
		return 0
	}
	ta := reMavenTokens.FindAllString(strings.ToLower(na), -1)
	tb := reMavenTokens.FindAllString(strings.ToLower(nb), -1)
	n := max(len(ta), len(tb))
	var za, zb big.Int
	for i := 0; i < n; i++ {
		var sa, sb string
		if i < len(ta) {
			sa = ta[i]
		}
		if i < len(tb) {
			sb = tb[i]
		}
		if sa == sb {
			continue
		}
		naNum, nbNum := isAllDigits(sa), isAllDigits(sb)
		if sa == "" {
			if nbNum {
				zb.SetString(sb, 10)
				if zb.Sign() == 0 {
					continue
				}
				return -1
			}
			rb := mavenQualifierRank(sb)
			if rb < 5 {
				return 1
			}
			if rb == 5 {
				continue
			}
			return -1
		}
		if sb == "" {
			if naNum {
				za.SetString(sa, 10)
				if za.Sign() == 0 {
					continue
				}
				return 1
			}
			ra := mavenQualifierRank(sa)
			if ra < 5 {
				return -1
			}
			if ra == 5 {
				continue
			}
			return 1
		}
		if naNum && nbNum {
			za.SetString(sa, 10)
			zb.SetString(sb, 10)
			if cmp := za.Cmp(&zb); cmp != 0 {
				return cmp
			}
			continue
		}
		if naNum {
			return 1
		}
		if nbNum {
			return -1
		}
		ra, rb := mavenQualifierRank(sa), mavenQualifierRank(sb)
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if cmp := strings.Compare(sa, sb); cmp != 0 {
			return cmp
		}
	}
	return 0
}

// Compare compares two versions in the given ecosystem's order.
func Compare(ecosystem, a, b string) int {
	switch strings.ToLower(ecosystem) {
	case EcosystemNPM:
		return CompareSemVer(a, b)
	case EcosystemGo:
		return CompareSemVer(GoSpelling(a), GoSpelling(b))
	default:
		return CompareMaven(a, b)
	}
}

// Newer reports whether candidate is strictly newer than current.
func Newer(ecosystem, current, candidate string) bool {
	if current == "" || candidate == "" {
		return false
	}
	return Compare(ecosystem, candidate, current) > 0
}

// Prerelease reports whether version is a prerelease in ecosystem.
func Prerelease(ecosystem, version string) bool {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return false
	}
	switch strings.ToLower(ecosystem) {
	case EcosystemNPM:
		sv, ok := ParseSemVer(trimmed)
		if !ok {
			return strings.Contains(trimmed, "-")
		}
		return sv.Prerelease != ""
	case EcosystemGo:
		sv, ok := ParseSemVer(GoSpelling(trimmed))
		if !ok {
			return strings.Contains(trimmed, "-")
		}
		return sv.Prerelease != ""
	default:
		return reMavenPre.MatchString(trimmed)
	}
}

// Readable reports whether a registry version string is rankable in ecosystem.
func Readable(ecosystem, version string) bool {
	trimmed := strings.TrimSpace(version)
	if trimmed == "" {
		return false
	}
	switch strings.ToLower(ecosystem) {
	case EcosystemNPM:
		_, ok := ParseSemVer(trimmed)
		return ok
	case EcosystemGo:
		_, ok := ParseSemVer(GoSpelling(trimmed))
		return ok
	case EcosystemDocker:
		return reOCITag.MatchString(trimmed)
	default:
		return true
	}
}

// Highest selects the highest non-prerelease version (falling back to the
// highest prerelease when no release exists).
func Highest(ecosystem string, published []string) (string, bool) {
	var bestRelease, bestAny string
	for _, raw := range published {
		if !Readable(ecosystem, raw) {
			continue
		}
		c := strings.TrimSpace(raw)
		if bestAny == "" || Compare(ecosystem, c, bestAny) > 0 {
			bestAny = c
		}
		if !Prerelease(ecosystem, c) && (bestRelease == "" || Compare(ecosystem, c, bestRelease) > 0) {
			bestRelease = c
		}
	}
	if bestRelease != "" {
		return bestRelease, true
	}
	if bestAny != "" {
		return bestAny, true
	}
	return "", false
}

// reDockerVersionPrefix is the leading numeric version of a Docker tag, with an
// optional v: what is left after it is the tag's suffix.
var reDockerVersionPrefix = regexp.MustCompile(`^[vV]?\d+(?:\.\d+)*`)

// DockerVariant is the shape of a Docker tag, the key its latest is ranked by:
// "<n>|<suffix>", where n is the number of numeric components of the tag's
// version prefix and suffix is what follows that prefix, lowercased. So 3.22 is
// "2|", 24-alpine "1|-alpine", 26.15.1-alpine "3|-alpine", v0.33.0-rootless
// "3|-rootless", 3.9-eclipse-temurin-25 "2|-eclipse-temurin-25". A leading v is
// no component and no part of the suffix, so v0.33.0 and 0.33.0 share "3|". A
// tag with no numeric prefix (latest) has 0 components and is all suffix:
// "0|latest". A date-only tag, whose prefix is a single 8-digit component that
// reads as a plausible YYYYMMDD date (year 1900-2999, month 01-12, day 01-31),
// has the distinct shape "date|<suffix>": 20261128 is "date|", so a snapshot
// never ranks against a 1-component pin like 24. A prerelease-looking suffix
// (-rc1) is simply another shape (qits-4344, qits-4361). Callers treat the
// string as opaque.
func DockerVariant(tag string) string {
	t := strings.TrimSpace(tag)
	prefix := reDockerVersionPrefix.FindString(t)
	suffix := strings.ToLower(t[len(prefix):])
	if prefix == "" {
		return "0|" + suffix
	}
	digits := strings.TrimLeft(prefix, "vV")
	if isDateStamp(digits) {
		return "date|" + suffix
	}
	return strconv.Itoa(strings.Count(digits, ".")+1) + "|" + suffix
}

// isDateStamp reports whether s is exactly eight digits reading as YYYYMMDD.
func isDateStamp(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	y, _ := strconv.Atoi(s[:4])
	m, _ := strconv.Atoi(s[4:6])
	d, _ := strconv.Atoi(s[6:])
	return y >= 1900 && y <= 2999 && m >= 1 && m <= 12 && d >= 1 && d <= 31
}

// HighestInVariant is Highest for a Docker repository's tags, ranking only the
// tags of the shape variant names (DockerVariant): a suffixed tag
// (v0.33.0-rootless) ranks above its bare one in Maven ordering, and a longer or
// date-stamped tag (20261128, 26.15.1-alpine) above a shorter pin's, so ranking
// every tag together drifts the latest onto another shape (qits-4344,
// qits-4361). No tag of the shape answers ("", false). Other ecosystems have no
// shapes, and it is Highest for them.
func HighestInVariant(ecosystem string, published []string, variant string) (string, bool) {
	if !strings.EqualFold(ecosystem, EcosystemDocker) {
		return Highest(ecosystem, published)
	}
	want := strings.TrimSpace(variant)
	same := make([]string, 0, len(published))
	for _, tag := range published {
		if DockerVariant(tag) == want {
			same = append(same, tag)
		}
	}
	return Highest(ecosystem, same)
}

// MajorityDockerVariant is the shape (DockerVariant) most of an image's pinned
// tags carry; a tie goes to the lexicographically smallest shape, so the answer
// is deterministic. No pins is "", which no tag has, so nothing ranks (qits-4361).
func MajorityDockerVariant(pinned []string) string {
	counts := map[string]int{}
	for _, v := range pinned {
		counts[DockerVariant(v)]++
	}
	best, bestN := "", 0
	for variant, n := range counts {
		if n > bestN || (n == bestN && variant < best) {
			best, bestN = variant, n
		}
	}
	return best
}

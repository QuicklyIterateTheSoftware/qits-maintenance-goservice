// Package sbom parses PURLs and CycloneDX SBOM documents and ingests them
// into PostgreSQL, refreshing mt_dependency_edge, mt_artifact_dependent_summary,
// and mt_adoption_generation on every write.
package sbom

import (
	"bytes"
	"strings"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// Purl is a parsed package URL in mt_pin's coordinate spelling.
type Purl struct {
	Ecosystem string
	Name      string
	Version   *string
}

// ParsePurl parses a PURL into mt_pin's (ecosystem, name, version), or returns (Purl{}, false).
func ParsePurl(raw string) (Purl, bool) {
	v := strings.TrimSpace(raw)
	if len(v) < 4 || !strings.EqualFold(v[:4], "pkg:") {
		return Purl{}, false
	}
	v = v[4:]
	if i := strings.IndexByte(v, '#'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '?'); i >= 0 {
		v = v[:i]
	}
	slash := strings.IndexByte(v, '/')
	if slash <= 0 {
		return Purl{}, false
	}
	typ := strings.ToLower(v[:slash])
	rest := v[slash+1:]
	if strings.TrimSpace(rest) == "" {
		return Purl{}, false
	}

	coord := rest
	var verPtr *string
	if at := strings.LastIndexByte(rest, '@'); at > 0 {
		coord = rest[:at]
		tail := rest[at+1:]
		if strings.TrimSpace(tail) != "" {
			dec := percentDecode(tail)
			verPtr = &dec
		}
	}
	coord = percentDecode(coord)
	if strings.TrimSpace(coord) == "" {
		return Purl{}, false
	}

	switch typ {
	case "maven":
		i := strings.LastIndexByte(coord, '/')
		if i <= 0 || i == len(coord)-1 {
			return Purl{}, false
		}
		return Purl{
			Ecosystem: version.EcosystemMaven,
			Name:      coord[:i] + ":" + coord[i+1:],
			Version:   verPtr,
		}, true
	case "npm":
		return Purl{Ecosystem: version.EcosystemNPM, Name: coord, Version: verPtr}, true
	case "docker", "oci":
		return parseDockerPurl(coord, verPtr)
	case "golang":
		return Purl{Ecosystem: version.EcosystemGo, Name: coord, Version: verPtr}, true
	default:
		return Purl{}, false
	}
}

func parseDockerPurl(coord string, verPtr *string) (Purl, bool) {
	name := coord
	var tag *string
	if verPtr != nil && !strings.HasPrefix(*verPtr, "sha256:") && strings.TrimSpace(*verPtr) != "" {
		v := *verPtr
		tag = &v
	}
	if at := strings.IndexByte(name, '@'); at > 0 {
		name = name[:at]
	}
	colon := strings.LastIndexByte(name, ':')
	lastSlash := strings.LastIndexByte(name, '/')
	if colon > lastSlash && colon > 0 {
		if tag == nil {
			t := name[colon+1:]
			if strings.TrimSpace(t) != "" {
				tag = &t
			}
		}
		name = name[:colon]
	}
	if strings.TrimSpace(name) == "" {
		return Purl{}, false
	}
	return Purl{Ecosystem: version.EcosystemDocker, Name: name, Version: tag}, true
}

// percentDecode decodes %XX escapes without turning '+' into space (unlike url.QueryUnescape).
func percentDecode(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var out bytes.Buffer
	out.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi := hexVal(s[i+1])
			lo := hexVal(s[i+2])
			if hi >= 0 && lo >= 0 {
				out.WriteByte(byte(hi<<4 | lo))
				i += 2
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

func hexVal(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	default:
		return -1
	}
}

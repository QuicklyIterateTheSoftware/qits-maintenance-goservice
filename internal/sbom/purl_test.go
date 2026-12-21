package sbom_test

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
)

func TestParsePurl(t *testing.T) {
	type want struct {
		eco, name, ver string // ver "" means a nil version
	}
	for _, tc := range []struct {
		name string
		in   string
		want *want // nil: rejected
	}{
		{"maven", "pkg:maven/org.apache.commons/commons-lang3@3.14.0", &want{"maven", "org.apache.commons:commons-lang3", "3.14.0"}},
		{"maven qualifiers and subpath dropped", "pkg:maven/g/a@1.0?type=jar&classifier=x#sub/path", &want{"maven", "g:a", "1.0"}},
		{"maven without version", "pkg:maven/g/a", &want{"maven", "g:a", ""}},
		{"maven without group", "pkg:maven/a@1", nil},
		{"maven trailing slash", "pkg:maven/g/@1", nil},
		{"maven leading slash coordinate", "pkg:maven//a@1", nil},
		{"scheme is case-insensitive and input trimmed", "  PKG:Maven/g/a@1  ", &want{"maven", "g:a", "1"}},
		{"npm", "pkg:npm/left-pad@1.3.0", &want{"npm", "left-pad", "1.3.0"}},
		{"npm scope percent-encoded", "pkg:npm/%40qits/ui@2.0.0", &want{"npm", "@qits/ui", "2.0.0"}},
		{"npm scope literal", "pkg:npm/@qits/ui@2.0.0", &want{"npm", "@qits/ui", "2.0.0"}},
		{"npm scope without version", "pkg:npm/@qits/ui", &want{"npm", "@qits/ui", ""}},
		{"plus survives decoding", "pkg:npm/a@1.0.0%2Bbuild", &want{"npm", "a", "1.0.0+build"}},
		{"plus literal", "pkg:npm/a@1.0.0+build", &want{"npm", "a", "1.0.0+build"}},
		{"golang", "pkg:golang/github.com/x/y@v1.2.3", &want{"go", "github.com/x/y", "v1.2.3"}},
		{"golang without version", "pkg:golang/github.com/x/y", &want{"go", "github.com/x/y", ""}},
		{"docker with version", "pkg:docker/library/alpine@3.19", &want{"docker", "library/alpine", "3.19"}},
		{"oci tag in coordinate", "pkg:oci/qits/base:1.2.3", &want{"docker", "qits/base", "1.2.3"}},
		{"docker digest version ignored", "pkg:docker/alpine@sha256:abc123", &want{"docker", "alpine", ""}},
		{"docker digest in coordinate", "pkg:docker/alpine:3@sha256:abc", &want{"docker", "alpine", "3"}},
		{"docker explicit version beats tag", "pkg:docker/alpine:3@4", &want{"docker", "alpine", "4"}},
		{"docker registry port is not a tag", "pkg:docker/host:5000/img", &want{"docker", "host:5000/img", ""}},
		{"docker no version", "pkg:docker/alpine", &want{"docker", "alpine", ""}},
		{"docker empty tag", "pkg:docker/alpine:", &want{"docker", "alpine", ""}},
		{"unknown type", "pkg:pypi/requests@2.0", nil},
		{"not a purl", "maven/g/a@1", nil},
		{"too short", "pkg", nil},
		{"empty", "", nil},
		{"no type separator", "pkg:maven", nil},
		{"empty type", "pkg:/a@1", nil},
		{"empty rest", "pkg:npm/", nil},
		{"blank rest", "pkg:npm/%20", nil},
		{"blank coordinate", "pkg:npm/%20@1", nil},
		{"bad escape kept verbatim", "pkg:npm/a%zz@1%2", &want{"npm", "a%zz", "1%2"}},
		{"truncated escape kept verbatim", "pkg:npm/a@1%4", &want{"npm", "a", "1%4"}},
		{"upper and lower hex escapes", "pkg:npm/%41%61@1", &want{"npm", "Aa", "1"}},
		{"escape at end of input", "pkg:npm/a%41", &want{"npm", "aA", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := sbom.ParsePurl(tc.in)
			if tc.want == nil {
				if ok {
					t.Fatalf("ParsePurl(%q) = %+v, want rejection", tc.in, got)
				}
				return
			}
			if !ok {
				t.Fatalf("ParsePurl(%q) rejected", tc.in)
			}
			if got.Ecosystem != tc.want.eco || got.Name != tc.want.name {
				t.Errorf("got %s %s, want %s %s", got.Ecosystem, got.Name, tc.want.eco, tc.want.name)
			}
			switch {
			case tc.want.ver == "" && got.Version != nil:
				t.Errorf("version = %q, want nil", *got.Version)
			case tc.want.ver != "" && (got.Version == nil || *got.Version != tc.want.ver):
				t.Errorf("version = %v, want %q", got.Version, tc.want.ver)
			}
		})
	}
}

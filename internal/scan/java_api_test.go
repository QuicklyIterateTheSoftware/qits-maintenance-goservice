package scan_test

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// eJScan scans one declared repository holding files, in scope, with reg as
// the registries, and returns what the registries were asked.
func eJScan(t *testing.T, files map[string]string, scope string) (*fakeRegistry, func(sql string) []string) {
	t.Helper()
	pool := testkit.OpenDB(t)
	reg := &fakeRegistry{}
	svc := svcFor(pool, &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files}, listed("qits-x")...)
	svc.Registries = reg
	if _, err := svc.Request(context.Background(), scope, "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	sort.Strings(reg.asked)
	return reg, func(sql string) []string { return strings1(t, pool, sql) }
}

// TestJavaMaintenanceApi_AScanFillsTheInventoryAndARetiredGroupsKeyIsIgnored:
// keys maintenance.yml no longer reads (a group's retired mode and schedule, a
// retired top-level branches block) are ignored, and the scan still fills the
// repository row, its pins and its configured groups.
func TestJavaMaintenanceApi_AScanFillsTheInventoryAndARetiredGroupsKeyIsIgnored(t *testing.T) {
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "branches:\n  prefix: maintenance/\ngroups:\n  - name: qits\n    mode: grouped\n    schedule: weekly\n    deps: ['eu.wohlben.qits:*']\n"
	_, q := eJScan(t, files, "INTERNAL")
	if got := q(`SELECT status || ' ' || head_sha FROM mt_repository WHERE name = 'qits-x'`); !reflect.DeepEqual(got, []string{"OK sha-head"}) {
		t.Fatalf("row = %v", got)
	}
	if got := q(`SELECT count(*)::text FROM mt_pin WHERE repository = 'qits-x'`); !reflect.DeepEqual(got, []string{"9"}) {
		t.Errorf("pins = %v", got)
	}
	groups := q(`SELECT name || ' ' || source || ' ' || patterns FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`)
	want := []string{`qits CONFIGURED ["eu.wohlben.qits:*"]`, `dependencies DEFAULT []`, `external DEFAULT []`}
	if !reflect.DeepEqual(groups, want) {
		t.Errorf("groups = %v, want %v", groups, want)
	}
}

// TestJavaMaintenanceApi_AGroupSaysWhichKindItClaims: the two default groups
// claim a pin kind (INTERNAL, EXTERNAL); a configured group claims by its
// patterns and names no kind.
func TestJavaMaintenanceApi_AGroupSaysWhichKindItClaims(t *testing.T) {
	files := estateFiles()
	files[".config/qits/maintenance.yml"] = "groups:\n  - name: tools\n    deps: [left-pad]\n"
	_, q := eJScan(t, files, "INTERNAL")
	got := q(`SELECT name || ' ' || COALESCE(kind, '-') FROM mt_group WHERE repository = 'qits-x' ORDER BY ordinal`)
	if want := []string{"tools -", "dependencies INTERNAL", "external EXTERNAL"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
}

// TestJavaMaintenanceApi_AScanKeepsTheCatalogRowsOwnId: the row keeps the
// catalog's own id beside the name, so a release frame naming the catalog id
// can be read back as the repository's name.
func TestJavaMaintenanceApi_AScanKeepsTheCatalogRowsOwnId(t *testing.T) {
	_, q := eJScan(t, estateFiles(), "INTERNAL")
	if got := q(`SELECT name FROM mt_repository WHERE catalog_id = 'cat-qits-x'`); !reflect.DeepEqual(got, []string{"qits-x"}) {
		t.Fatalf("catalog id lookup = %v", got)
	}
}

// TestJavaMaintenanceApi_EveryEcosystemIsParsedAndTheLocationIsWhereTheVersionIsSet:
// every ecosystem yields its pins, each at the manifest and location that set
// its version (a property pin at the pom declaring the property).
func TestJavaMaintenanceApi_EveryEcosystemIsParsedAndTheLocationIsWhereTheVersionIsSet(t *testing.T) {
	files := estateFiles()
	gh := &fakeRepo{shas: map[string]string{"main": "sha-head"}, files: files, gitlinks: map[string]string{"sub": "sha-sub"}}
	pool := testkit.OpenDB(t)
	if _, err := svcFor(pool, gh, listed("qits-x")...).Request(context.Background(), "INTERNAL", "", "MANUAL"); err != nil {
		t.Fatal(err)
	}
	got := strings1(t, pool, `SELECT ecosystem || ' ' || name || ' @ ' || manifest_path || ' ' || location FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
	want := []string{
		"docker alpine @ Dockerfile FROM:alpine",
		"docker postgres @ Dockerfile FROM:postgres",
		"docker qits/base @ Dockerfile FROM:qits/base",
		"gitlink qits-sub @ .gitmodules submodule:sub",
		"go github.com/google/uuid @ go.mod require:github.com/google/uuid",
		"go qits.wohlben.eu/qits-lib @ go.mod require:qits.wohlben.eu/qits-lib",
		"maven eu.wohlben.qits:qits-lib @ pom.xml property:qits.lib.version",
		"maven eu.wohlben.qits:qits-other @ a/pom.xml dependency:eu.wohlben.qits:qits-other",
		"npm @qits/ui @ web/package.json dependencies:@qits/ui",
		"npm left-pad @ web/package.json dependencies:left-pad",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pins =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestJavaMaintenanceApi_SiblingsAndUndeclaredExpressionsAreVisibleAndNeverAskedAbout
// covers aSiblingModuleIsTheRepositorysOwnAndIsNeverPending and
// anExpressionNobodyDeclaredIsVisibleAndIsNeverAskedAboutOrBumped: a sibling
// module (${project.version}) is stored as REACTOR and an expression no pom
// declares as UNRESOLVED; both are in the inventory and neither is asked of a
// registry, whatever the scope. (Neither is ever bumped: pending.NewerVersion
// refuses both kinds, see pending_test.go:TestNewerVersion.)
func TestJavaMaintenanceApi_SiblingsAndUndeclaredExpressionsAreVisibleAndNeverAskedAbout(t *testing.T) {
	files := map[string]string{
		"pom.xml": pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-x-core</artifactId><version>${project.version}</version></dependency>`+
			`<dependency><groupId>org.example</groupId><artifactId>mystery</artifactId><version>${nobody.declared.this}</version></dependency>`+
			`<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-lib</artifactId><version>1.0.0</version></dependency>`),
	}
	for _, scope := range []string{"INTERNAL", "EXTERNAL", "ALL"} {
		t.Run(scope, func(t *testing.T) {
			reg, q := eJScan(t, files, scope)
			pins := q(`SELECT name || ' ' || version || ' ' || kind FROM mt_pin WHERE repository = 'qits-x' ORDER BY 1`)
			want := []string{
				"eu.wohlben.qits:qits-lib 1.0.0 INTERNAL",
				"eu.wohlben.qits:qits-x-core ${project.version} REACTOR",
				"org.example:mystery ${nobody.declared.this} UNRESOLVED",
			}
			if !reflect.DeepEqual(pins, want) {
				t.Fatalf("pins = %v, want %v", pins, want)
			}
			for _, a := range reg.asked {
				if strings.Contains(a, "qits-x-core") || strings.Contains(a, "mystery") {
					t.Errorf("asked the registry about %q", a)
				}
			}
			if got := q(`SELECT name FROM mt_latest WHERE name IN ('eu.wohlben.qits:qits-x-core', 'org.example:mystery')`); len(got) != 0 {
				t.Errorf("latest rows for non-actionable pins: %v", got)
			}
		})
	}
}

// TestJavaMaintenanceApi_AnExternalBaseImageIsRecorded: an external base image
// is stored as an EXTERNAL docker pin (and a main pin), and an INTERNAL scan
// never looks it up. See the map: an EXTERNAL or ALL scan does ask for it.
func TestJavaMaintenanceApi_AnExternalBaseImageIsRecorded(t *testing.T) {
	files := map[string]string{"Dockerfile": "FROM eclipse-temurin:21-jre\n"}
	reg, q := eJScan(t, files, "INTERNAL")
	if got := q(`SELECT ecosystem || ' ' || name || ' ' || version || ' ' || kind FROM mt_pin WHERE repository = 'qits-x'`); !reflect.DeepEqual(got, []string{"docker eclipse-temurin 21-jre EXTERNAL"}) {
		t.Fatalf("pins = %v", got)
	}
	if got := q(`SELECT name FROM mt_main_pin WHERE repository = 'qits-x'`); !reflect.DeepEqual(got, []string{"eclipse-temurin"}) {
		t.Errorf("main pins = %v", got)
	}
	if len(reg.asked) != 0 {
		t.Errorf("an INTERNAL scan asked %v", reg.asked)
	}
}

// TestJavaMaintenanceApi_AnOutsideParentIsADependency: a parent pom from
// outside the repository is an ordinary pin at location "parent".
func TestJavaMaintenanceApi_AnOutsideParentIsADependency(t *testing.T) {
	files := map[string]string{
		"pom.xml": `<project><parent><groupId>org.springframework.boot</groupId><artifactId>spring-boot-starter-parent</artifactId><version>3.2.0</version></parent>` +
			`<groupId>eu.wohlben.qits</groupId><artifactId>qits-x-parent</artifactId><version>1</version></project>`,
	}
	_, q := eJScan(t, files, "INTERNAL")
	got := q(`SELECT name || ' ' || version || ' ' || kind || ' ' || location FROM mt_pin WHERE repository = 'qits-x'`)
	if want := []string{"org.springframework.boot:spring-boot-starter-parent 3.2.0 EXTERNAL parent"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pins = %v, want %v", got, want)
	}
}

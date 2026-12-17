package manifest

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
)

var coordRules = OwnershipRules{MavenGroups: []string{"eu.wohlben.qits"}}

const workspaceOCIPom = `<project>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>qits-workspace-base-image</artifactId>
  <version>2026.1217.160147</version>
  <properties><qits.platform-access-cli-binary.version>2026.1217.134617</qits.platform-access-cli-binary.version></properties>
  <dependencies><dependency>
    <groupId>${project.groupId}</groupId>
    <artifactId>qits-platform-access-cli-binary</artifactId>
    <version>${qits.platform-access-cli-binary.version}</version>
  </dependency></dependencies>
</project>`

func TestParsePomProjectGroupIDWorkspaceOCI(t *testing.T) {
	pins, _ := ParsePom("pom.xml", workspaceOCIPom, coordRules, nil)
	if len(pins) != 1 {
		t.Fatalf("want 1 pin, got %+v", pins)
	}
	p := pins[0]
	if p.Name != "eu.wohlben.qits:qits-platform-access-cli-binary" || p.Version != "2026.1217.134617" ||
		p.Kind != pending.KindInternal || p.Location != "property:qits.platform-access-cli-binary.version" ||
		p.ManifestPath != "pom.xml" {
		t.Fatalf("unexpected pin %+v", p)
	}
}

const rootWithProps = `<project>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>root</artifactId>
  <version>1</version>
  <properties><lib.version>3.4.5</lib.version></properties>
</project>`

func childPom(own string) string {
	return `<project>
  <parent><groupId>eu.wohlben.qits</groupId><artifactId>root</artifactId><version>1</version></parent>
  ` + own + `
  <artifactId>child</artifactId>
  <dependencies><dependency>
    <groupId>${project.groupId}</groupId><artifactId>lib</artifactId><version>${lib.version}</version>
  </dependency></dependencies>
</project>`
}

func TestParsePomChildGroupIDFromParent(t *testing.T) {
	_, props := ParsePom("pom.xml", rootWithProps, coordRules, nil)
	pins, _ := ParsePom("child/pom.xml", childPom(""), coordRules, props)
	if len(pins) != 2 {
		t.Fatalf("want parent pin + dep, got %+v", pins)
	}
	var dep ParsedPin
	for _, p := range pins {
		if p.Location != "parent" {
			dep = p
		}
	}
	if dep.Name != "eu.wohlben.qits:lib" || dep.Kind != pending.KindInternal || dep.ManifestPath != "pom.xml" ||
		dep.Version != "3.4.5" || dep.Location != "property:lib.version" {
		t.Fatalf("unexpected pin %+v", dep)
	}
}

func TestParsePomChildOwnGroupIDWins(t *testing.T) {
	_, props := ParsePom("pom.xml", rootWithProps, coordRules, nil)
	pins, _ := ParsePom("child/pom.xml", childPom("<groupId>org.example</groupId>"), coordRules, props)
	found := false
	for _, p := range pins {
		if p.Name == "org.example:lib" && p.Kind == pending.KindExternal {
			found = true
		}
	}
	if !found {
		t.Fatalf("own groupId not used: %+v", pins)
	}
}

func TestParsePomDependencyManagementProjectGroupID(t *testing.T) {
	pom := `<project>
  <groupId>eu.wohlben.qits</groupId><artifactId>orch</artifactId><version>1</version>
  <properties><qits.auth-core.version>1.2.3</qits.auth-core.version></properties>
  <dependencyManagement><dependencies><dependency>
    <groupId>${project.groupId}</groupId><artifactId>qits-auth-core</artifactId><version>${qits.auth-core.version}</version>
  </dependency></dependencies></dependencyManagement>
</project>`
	pins, _ := ParsePom("pom.xml", pom, coordRules, nil)
	if len(pins) != 1 {
		t.Fatalf("want 1 pin, got %+v", pins)
	}
	p := pins[0]
	if p.Name != "eu.wohlben.qits:qits-auth-core" || p.Kind != pending.KindInternal ||
		p.Location != "property:qits.auth-core.version" || p.Version != "1.2.3" {
		t.Fatalf("unexpected pin %+v", p)
	}
}

func TestParsePomProjectVersionStaysReactor(t *testing.T) {
	pom := `<project>
  <groupId>eu.wohlben.qits</groupId><artifactId>x</artifactId><version>1</version>
  <dependencies><dependency>
    <groupId>${project.groupId}</groupId><artifactId>sibling</artifactId><version>${project.version}</version>
  </dependency></dependencies>
</project>`
	pins, _ := ParsePom("pom.xml", pom, coordRules, nil)
	if len(pins) != 1 || pins[0].Kind != pending.KindReactor || pins[0].Version != "${project.version}" ||
		pins[0].Name != "eu.wohlben.qits:sibling" {
		t.Fatalf("unexpected pins %+v", pins)
	}
}

package scan_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

const (
	foldSha = "f01df01df01df01df01df01df01df01df01df01d"
	foldVia = " | the open release request qx-rr-7"
)

// openRequests answers one listing for every project.
type openRequests []inventory.ReleaseRequest

func (o openRequests) ProjectRequests(context.Context, string) ([]inventory.ReleaseRequest, error) {
	return o, nil
}

// foldTree is a commit with a manifest of every kind and a gitlinked frontend.
func foldTree(goVersion string) estateTree {
	return estateTree{
		files: map[string]string{
			"go.mod":                  "module qits.wohlben.eu/x\n\nrequire (\n\tqits.wohlben.eu/qits-release-golden-masters " + goVersion + "\n\tgolang.org/x/sync v0.1.0\n)\n",
			"pom.xml":                 pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-lib</artifactId><version>2.0.0</version></dependency>`),
			"web/package.json":        `{"dependencies":{"@qits/ui":"^3.0.0"}}`,
			"web/package-lock.json":   `{"lockfileVersion":3,"packages":{"node_modules/@qits/ui":{"version":"3.1.0"}}}`,
			"pnpm/package.json":       `{"dependencies":{"@qits/ui":"^3.0.0"}}`,
			"pnpm/pnpm-lock.yaml":     "importers:\n  .:\n    dependencies:\n      '@qits/ui':\n        specifier: ^3.0.0\n        version: 3.2.0(rxjs@7.8.2)\n",
			"Dockerfile":              "FROM qits/base:2026.1.1\nFROM alpine:3.20\n",
			".config/qits/other.yml":  "",
			"testdata/pkg/Dockerfile": "FROM qits/ignored:1.0.0\n",
			".gitmodules":             "[submodule \"" + gnFrontend + "\"]\n\tpath = " + gnPath + "\n\turl = ../" + gnFrontend + ".git\n",
		},
		gitlinks: map[string]string{gnPath: gnSha},
	}
}

// The fold of an open request pins what main pins at the same tree, spelled the
// same (qits-5370).
func TestPinsOfAnOpenRequestsFold(t *testing.T) {
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	host.head(gnService, gnHead)
	host.commit(gnService, gnHead, foldTree("v0.20261226.1"))
	host.commit(gnService, foldSha, foldTree("v0.20261225.222822"))
	frontendAt(host, gnSha, "1.2.3")
	svc := svcFor(pool, host, listed(gnService, gnFrontend)...)
	scanTheService(t, pool, host, gnService, gnFrontend)
	inv := inventory.Service{Q: svc.Q, Graph: svc.Graph, Folds: inventory.NewOpenFolds(openRequests{
		{QualifiedID: "qx-rr-7", Repository: gnService, State: "FOLDED", MergedSha: foldSha},
	}, svc)}

	src, err := inv.Pins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var main, fold []string
	for _, p := range src.Pins {
		if p.Repository != gnService {
			t.Errorf("pin of %s", p.Repository)
		}
		line, via := p.Ecosystem+" "+p.Name+" "+p.Version+" "+p.ManifestPath, ""
		if p.Via != nil {
			via = " | " + *p.Via
		}
		if strings.HasPrefix(via, foldVia) {
			fold = append(fold, line+strings.TrimPrefix(via, foldVia))
		} else {
			main = append(main, line+strings.Replace(via, " | gitlink:", ", gitlink:", 1))
		}
	}
	want := []string{
		"docker qits/base 2026.1.1 Dockerfile",
		"go qits.wohlben.eu/qits-release-golden-masters v0.20261225.222822 go.mod",
		"maven eu.wohlben.qits:qits-lib 2.0.0 pom.xml",
		"npm @qits/ui 3.1.0 web/package.json",
		"npm @qits/ui 3.2.0 pnpm/package.json",
		"npm " + gnInternal + " 1.2.3 " + gnPath + "/package.json, gitlink:" + gnPath + "@" + gnSha,
	}
	slices.Sort(fold)
	slices.Sort(want)
	if !slices.Equal(fold, want) {
		t.Fatalf("fold pins:\n%s\nwant:\n%s", strings.Join(fold, "\n"), strings.Join(want, "\n"))
	}
	for _, line := range want {
		if strings.HasPrefix(line, "go ") {
			line = strings.Replace(line, "v0.20261225.222822", "v0.20261226.1", 1)
		}
		if !slices.Contains(main, line) {
			t.Errorf("main does not spell it %q:\n%s", line, strings.Join(main, "\n"))
		}
	}
	images, err := inv.Images(ctx)
	if err != nil || len(images) != 1 || images[0].Name != "alpine" {
		t.Fatalf("images = %v, %v", images, err)
	}
}

// A package only a fold pins keeps the image and the daemon it carries.
func TestCarriedArtifactsOfAnOpenRequestsFold(t *testing.T) {
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	host.head(gnService, gnHead)
	host.commit(gnService, foldSha, estateTree{files: map[string]string{
		"pom.xml": pom("", `<dependency><groupId>eu.wohlben.qits</groupId><artifactId>qits-lib</artifactId><version>2.0.0</version></dependency>`)}})
	svc := svcFor(pool, host, listed(gnService)...)
	scanTheService(t, pool, host, gnService)
	for _, a := range [][2]string{{"maven", "eu.wohlben.qits:qits-lib"}, {"docker", "qits/lib-image"}, {"daemon", "lib-daemon"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO mt_artifact (id, ecosystem, name, version, repository, occurred_at, sbom_status)
			VALUES ($1, $2, $3, '2.0.0', 'lib-repo', now(), 'INGESTED')`, uuid.NewString(), a[0], a[1]); err != nil {
			t.Fatal(err)
		}
	}
	src, err := inventory.Service{Q: svc.Q, Graph: svc.Graph, Folds: inventory.NewOpenFolds(openRequests{
		{QualifiedID: "qx-rr-7", Repository: gnService, State: "FOLDED", MergedSha: foldSha},
	}, svc)}.Pins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range src.Pins {
		got = append(got, p.Ecosystem+" "+p.Name+" "+p.Version+" "+p.ManifestPath+" | "+*p.Via)
	}
	want := []string{
		"daemon lib-daemon 2.0.0 pom.xml | maven eu.wohlben.qits:qits-lib",
		"docker qits/lib-image 2.0.0 pom.xml | maven eu.wohlben.qits:qits-lib",
		"maven eu.wohlben.qits:qits-lib 2.0.0 pom.xml" + foldVia,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pins:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Nothing that cannot be read is left out: every gap is an error.
func TestFoldPinsRefusesWhatItCannotRead(t *testing.T) {
	ctx := context.Background()
	pool := testkit.OpenDB(t)
	at := func(change func(*estateHost)) *estateHost {
		host := newEstateHost()
		host.commit(gnService, foldSha, foldTree("v0.20261225.222822"))
		frontendAt(host, gnSha, "1.2.3")
		change(host)
		return host
	}
	all := listed(gnService, gnFrontend)
	nameless := append(listed(gnService), scan.CatalogEntry{ProjectSlug: "elsewhere", CatalogID: "cat-nameless"})
	for name, c := range map[string]struct {
		host *estateHost
		in   []scan.CatalogEntry
		say  string
	}{
		"the commit is gone": {at(func(h *estateHost) { h.commit(gnService, "x", estateTree{}); delete(h.trees[gnService], foldSha) }), all, "404"},
		"the tree":           {at(func(h *estateHost) { h.treeErr[gnService+"@"+foldSha] = errors.New("tree 500") }), all, "tree 500"},
		"a submodule":        {at(func(h *estateHost) { h.treeErr[gnFrontend+"@"+gnSha] = errors.New("sub 500") }), all, "its submodule webui at " + gnSha + " could not be read: sub 500"},
		"which submodule":    {at(func(*estateHost) {}), nameless, "is not clear"},
	} {
		t.Run(name, func(t *testing.T) {
			pins, err := svcFor(pool, c.host, c.in...).FoldPins(ctx, "qits", gnService, foldSha)
			if err == nil || !strings.Contains(err.Error(), c.say) || pins != nil {
				t.Fatalf("pins %v, error %v, want one that says %q", pins, err, c.say)
			}
		})
	}
	// A submodule the platform does not catalogue pins nothing, as on main.
	pins, err := svcFor(pool, at(func(*estateHost) {}), listed(gnService)...).FoldPins(ctx, "qits", gnService, foldSha)
	if err != nil || slices.ContainsFunc(pins, func(p inventory.FoldPin) bool { return p.GitlinkPath != "" }) {
		t.Fatalf("pins %v, error %v", pins, err)
	}
	svc := svcFor(pool, at(func(*estateHost) {}), all...)
	svc.Catalog = nil
	if _, err := svc.FoldPins(ctx, "qits", gnService, foldSha); err == nil {
		t.Fatal("no catalog: want an error")
	}
	svc.Catalog = catalog{err: errors.New("catalog 500")}
	if _, err := svc.FoldPins(ctx, "qits", gnService, foldSha); err == nil || !strings.Contains(err.Error(), "catalog 500") {
		t.Fatalf("catalog down: %v", err)
	}
	svc.GitHost = nil
	if _, err := svc.FoldPins(ctx, "qits", gnService, foldSha); err == nil {
		t.Fatal("no git host: want an error")
	}
}

package peers

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
)

// gJRead answers one githost catalogue body through ListRepositories.
func gJRead(t *testing.T, body string) ([]scan.CatalogEntry, error) {
	t.Helper()
	p := newPeer(t, map[string]reply{"GET /githost/api/repository-records": {body: body}})
	return p.client().ListRepositories(ctx)
}

// TestJavaCatalogReader_Rows covers the Java CatalogReaderTest row-reading
// scenarios: archetypes are carried as the row spells them, unknown ones are
// kept, a null or absent one is empty, declared false is read as false and
// archived defaults to false.
func TestJavaCatalogReader_Rows(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		want scan.CatalogEntry
	}{
		{"archetype verbatim", `{"id":"i","name":"n","projectSlug":"p","archetype":"SERVICE","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", Archetype: "SERVICE", MainBranch: "main", Declared: true}},
		{"null archetype", `{"id":"i","name":"n","projectSlug":"p","archetype":null,"declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", MainBranch: "main", Declared: true}},
		{"absent archetype", `{"id":"i","name":"n","projectSlug":"p","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", MainBranch: "main", Declared: true}},
		{"unknown archetype is carried", `{"id":"i","name":"n","projectSlug":"p","archetype":"HOLOGRAM","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", Archetype: "HOLOGRAM", MainBranch: "main", Declared: true}},
		{"archetype naming no deployable", `{"id":"i","name":"n","projectSlug":"p","archetype":"LIBRARY","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", Archetype: "LIBRARY", MainBranch: "main", Declared: true}},
		{"server rendered application", `{"id":"i","name":"n","projectSlug":"p","archetype":"SERVER_RENDERED_APPLICATION","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", Archetype: "SERVER_RENDERED_APPLICATION", MainBranch: "main", Declared: true}},
		{"declared false", `{"id":"i","name":"n","projectSlug":"p","declared":false}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", MainBranch: "main", Declared: false}},
		{"archived absent is false", `{"id":"i","name":"n","projectSlug":"p","declared":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", MainBranch: "main", Declared: true, Archived: false}},
		{"archived true", `{"id":"i","name":"n","projectSlug":"p","declared":true,"archived":true}`,
			scan.CatalogEntry{Name: "n", ProjectSlug: "p", CatalogID: "i", MainBranch: "main", Declared: true, Archived: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := gJRead(t, `{"repositories":[`+tc.row+`]}`)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, []scan.CatalogEntry{tc.want}) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestJavaCatalogReader_EmptyListingIsAnEmptyCatalog(t *testing.T) {
	got, err := gJRead(t, `{"repositories":[]}`)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %#v, %v", got, err)
	}
}

func TestJavaCatalogReader_FailedReads(t *testing.T) {
	for name, body := range map[string]string{
		"null repositories array":                  `{"repositories":null}`,
		"no repositories array":                    `{"other":[]}`,
		"declared that is not a boolean":           `{"repositories":[{"id":"i","name":"n","projectSlug":"p","declared":"yes"}]}`,
		"nameless row with a non boolean declared": `{"repositories":[{"id":"i","projectSlug":"p","declared":"yes"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := gJRead(t, body); err == nil {
				t.Fatalf("no error, got %+v", got)
			}
		})
	}
}

func TestJavaCatalogReader_NamelessRowIsAnsweredWithoutAName(t *testing.T) {
	got, err := gJRead(t, `{"repositories":[
		{"id":"a","projectSlug":"p","archetype":"SERVICE","declared":true},
		{"id":"b","name":"","projectSlug":"p","archetype":"SERVICE","declared":true},
		{"id":"c","name":"kept","projectSlug":"p","archetype":"SERVICE","declared":true}]}`)
	if err != nil || len(got) != 3 || got[0].Name != "" || got[0].CatalogID != "a" || got[1].Name != "" || got[2].Name != "kept" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

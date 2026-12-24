package peers

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
)

// The answers carry no id: nothing here reads one.
func TestProjectSlugs(t *testing.T) {
	const path = "GET /projects/api/projects"
	p := newPeer(t, map[string]reply{path: {body: `{"entries":[
		{"project":{"slug":"one","name":"The first"}},
		{"project":{"slug":"two","name":"one"}},
		{"project":{"slug":"three","name":"twin"}},
		{"project":{"slug":"four","name":"twin"}}]}`}})
	for wanted, want := range map[string][]string{"two": {"two"}, "The first": {"one"}, "one": {"one"}, "twin": {"three", "four"}, "x": nil} {
		if got, err := p.client().ProjectSlugs(ctx, wanted); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v, want %v", wanted, got, err, want)
		}
	}
	for name, r := range map[string]reply{"refused": {status: 503, body: `{}`}, "no entries": {body: `{}`}, "no JSON": {body: `x`}} {
		if _, err := newPeer(t, map[string]reply{path: r}).client().ProjectSlugs(ctx, "one"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := deadClient(t).ProjectSlugs(ctx, "one"); err == nil {
		t.Error("unreachable: no error")
	}
	if _, err := (&Client{Cfg: config.Config{}}).ProjectSlugs(ctx, "one"); err == nil {
		t.Error("not configured: no error")
	}
}

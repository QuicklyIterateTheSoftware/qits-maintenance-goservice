package peers

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
)

func TestProjectIDs(t *testing.T) {
	const path = "GET /projects/api/projects"
	p := newPeer(t, map[string]reply{path: {body: `{"entries":[
		{"project":{"id":"1","slug":"one","name":"The first"}},
		{"project":{"id":"2","slug":"two","name":"one"}}]}`}})
	for wanted, want := range map[string][]string{"1": {"1"}, "two": {"2"}, "The first": {"1"}, "one": {"1", "2"}, "x": nil} {
		if got, err := p.client().ProjectIDs(ctx, wanted); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v, want %v", wanted, got, err, want)
		}
	}
	for name, r := range map[string]reply{"refused": {status: 503, body: `{}`}, "no entries": {body: `{}`}, "no JSON": {body: `x`}} {
		if _, err := newPeer(t, map[string]reply{path: r}).client().ProjectIDs(ctx, "1"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := deadClient(t).ProjectIDs(ctx, "1"); err == nil {
		t.Error("unreachable: no error")
	}
	if _, err := (&Client{Cfg: config.Config{}}).ProjectIDs(ctx, "1"); err == nil {
		t.Error("not configured: no error")
	}
}

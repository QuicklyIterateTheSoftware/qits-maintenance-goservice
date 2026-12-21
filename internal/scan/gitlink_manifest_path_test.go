package scan_test

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/testkit"
)

// qits-4340: a gitlink pin is recorded at the submodule's path, not at
// .gitmodules, and under the sibling repository's name. qits-release refuses
// a gitlink change whose manifest path is not a submodule path .gitmodules
// declares for that repository.
func TestGitlinkPin_IsRecordedAtTheSubmodulePathUnderTheRepositoryName(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	serviceAt(host, gnHead, gnSha)
	scanTheService(t, pool, host, gnService, gnFrontend)

	got := strings1(t, pool, `SELECT manifest_path || ' ' || name || ' ' || location FROM mt_pin WHERE repository = $1 AND ecosystem = 'gitlink'`, gnService)
	want := []string{gnPath + " " + gnFrontend + " submodule:" + gnPath}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gitlink pins = %v, want %v", got, want)
	}
}

// A section name that differs from the url's repository is recorded under the
// repository, which is what the release side matches.
func TestGitlinkPin_NameIsTheUrlRepositoryNotTheSectionName(t *testing.T) {
	pool := testkit.OpenDB(t)
	host := newEstateHost()
	host.head(gnService, gnHead)
	host.commit(gnService, gnHead, estateTree{
		files:    map[string]string{".gitmodules": "[submodule \"some-alias\"]\n\tpath = " + gnPath + "\n\turl = ../" + gnFrontend + ".git\n"},
		gitlinks: map[string]string{gnPath: gnSha},
	})
	scanTheService(t, pool, host, gnService, gnFrontend)

	got := strings1(t, pool, `SELECT manifest_path || ' ' || name FROM mt_pin WHERE repository = $1 AND ecosystem = 'gitlink'`, gnService)
	want := []string{gnPath + " " + gnFrontend}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gitlink pins = %v, want %v", got, want)
	}
}

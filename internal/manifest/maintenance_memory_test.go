package manifest

import (
	"reflect"
	"testing"
)

// TestParseMaintenanceMemoryLimit reads the memory-limit section of
// .config/qits/maintenance.yml (qits-3831).
func TestParseMaintenanceMemoryLimit(t *testing.T) {
	for _, c := range []struct {
		name string
		raw  string
		want MemoryLimitConfig
	}{
		{"absent", "dependency-bumps: true\n", MemoryLimitConfig{}},
		{"empty", "memory-limit:\n", MemoryLimitConfig{}},
		{"floors", "memory-limit:\n  floor: 256m\n  floors:\n    qits-x-private: 512m\n",
			MemoryLimitConfig{Floor: "256m", Floors: map[string]string{"qits-x-private": "512m"}}},
		{"opt-out", "memory-limit:\n  enabled: false\n  reason: sized by hand\n",
			MemoryLimitConfig{Enabled: ptrBool(false), Reason: "sized by hand"}},
		{"short opt-out", "memory-limit: false\n", MemoryLimitConfig{Enabled: ptrBool(false)}},
		{"a list", "memory-limit: [1, 2]\n", MemoryLimitConfig{Problem: "`memory-limit` in .config/qits/maintenance.yml is neither a mapping nor true/false"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseMaintenanceConfig(c.raw)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.MemoryLimit, c.want) {
				t.Errorf("memory-limit = %+v, want %+v", got.MemoryLimit, c.want)
			}
		})
	}
	m := MemoryLimitConfig{Floor: "256m", Floors: map[string]string{"qits-x-private": "512m"}}
	if m.FloorFor("qits-x-private") != "512m" || m.FloorFor("qits-x") != "256m" {
		t.Errorf("FloorFor = %q, %q", m.FloorFor("qits-x-private"), m.FloorFor("qits-x"))
	}
}

func ptrBool(b bool) *bool { return &b }

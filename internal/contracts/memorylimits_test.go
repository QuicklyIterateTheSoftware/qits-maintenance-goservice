package contracts_test

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// stateMemoryLimitDecisions is the memory-limit dry run over three deployed
// applications (qits-3831): one OOM-killed at its limit, one a floor holds,
// one with no limit declared, and a retired service no file claims.
const stateMemoryLimitDecisions = "memory-limit decisions for three deployed applications"

// stateMemoryLimitOfOneRepository is the same estate asked for one
// repository's decisions: no array element there holds a null another fills,
// so a Go consumer can pact it.
const stateMemoryLimitOfOneRepository = "the memory-limit decision of one repository"

const (
	constMemoryService      = constRepository
	constMemoryDatabaseRepo = "contract-database-oci"
)

func (s *providerStates) memoryLimitDecisions() map[string]any {
	s.scanned(constMemoryService, constRepositoryID, "SERVICE")
	s.scanned(constMemoryDatabaseRepo, "0c0a1d1e-0000-4000-8000-00000000db01", "OCI")
	file := func(repo, path, app string, memory, floor *string) {
		s.exec(`
			INSERT INTO mt_deployment_file (id, repository, path, application, memory, head_sha, floor,
				memory_limit_enabled, memory_limit_reason, problem, scanned_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, NULL, NULL, $8)
		`, uuid.NewString(), repo, path, app, memory, constHeadSHA, floor, timeScanned)
	}
	file(constMemoryService, ".config/qits/deployments.yml", constMemoryService, strPtr("256m"), nil)
	file(constMemoryDatabaseRepo, ".config/qits/deployments.yml", "contract-database", nil, nil)
	file(constMemoryDatabaseRepo, ".config/qits/deployments.private.yml", "contract-database-private", strPtr("512m"), strPtr("512m"))

	// qits-observability's report for the eleven days up to 2026-01-01, the
	// day testkit.MemoryLimitNow falls on.
	const mib = int64(1 << 20)
	until := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dayOf := func(n int) string { return until.AddDate(0, 0, n).Format("2006-01-02") }
	type totals = map[string]any
	row := func(extra totals, peak, ws, limit any, oom, hits int64) totals {
		r := totals{"peakBytes": peak, "workingSetPeakBytes": ws, "limitBytes": limit, "oomKills": oom, "limitHits": hits, "oomEvents": oom}
		for k, v := range extra {
			r[k] = v
		}
		return r
	}
	var dbDaily []totals
	for n := -10; n <= 0; n++ {
		dbDaily = append(dbDaily, row(totals{"day": dayOf(n)}, 600*mib, 100*mib, 512*mib, 0, 0))
	}
	report := map[string]any{
		"days": 11, "from": dayOf(-10), "until": dayOf(0),
		"services": []totals{
			row(totals{"service": "contract-database-private", "peakDay": dayOf(0),
				"versions": []totals{row(totals{"version": "2025.1201.1", "firstDay": dayOf(-10), "lastDay": dayOf(0), "firstSeenAt": nil}, 600*mib, 100*mib, 512*mib, 0, 0)},
				"daily":    dbDaily,
			}, 600*mib, 100*mib, 512*mib, 0, 0),
			row(totals{"service": "contract-retired", "peakDay": dayOf(-3),
				"versions": []totals{row(totals{"version": "2025.1101.1", "firstDay": dayOf(-3), "lastDay": dayOf(-3), "firstSeenAt": nil}, 300*mib, nil, 384*mib, 0, 0)},
				"daily":    []totals{row(totals{"day": dayOf(-3)}, 300*mib, nil, 384*mib, 0, 0)},
			}, 300*mib, nil, 384*mib, 0, 0),
			row(totals{"service": constMemoryService, "peakDay": dayOf(-1),
				"versions": []totals{
					row(totals{"version": "2026.1231.120000", "firstDay": dayOf(0), "lastDay": dayOf(0), "firstSeenAt": "2026-01-01T00:02:00Z"}, 150*mib, 80*mib, 256*mib, 0, 0),
					row(totals{"version": "2026.1230.100000", "firstDay": dayOf(-2), "lastDay": dayOf(-1), "firstSeenAt": nil}, 256*mib, 240*mib, 256*mib, 1, 7),
				},
				"daily": []totals{
					row(totals{"day": dayOf(-2)}, 200*mib, 120*mib, 256*mib, 0, 3),
					row(totals{"day": dayOf(-1)}, 256*mib, 240*mib, 256*mib, 1, 4),
					row(totals{"day": dayOf(0)}, 150*mib, 80*mib, 256*mib, 0, 0),
				},
			}, 256*mib, 240*mib, 256*mib, 1, 7),
		},
	}
	raw, err := json.Marshal(report)
	if err != nil {
		s.t.Fatal(err)
	}
	s.env.Peers.Answer(fmt.Sprintf("/observability/api/memory?days=%d", 11), string(raw))
	return map[string]any{}
}

func (s *providerStates) memoryLimitOfOneRepository() map[string]any {
	s.memoryLimitDecisions()
	return map[string]any{"repository": constMemoryService}
}

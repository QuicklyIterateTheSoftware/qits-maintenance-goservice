# The golden masters of nodes-control-goservice

A copy of `golden-masters/` from the Go module `qits.wohlben.eu/nodes-control-golden-masters` at
`v0.20261224.131525`, the release 2026.1224.131525 of nodes-control-goservice. The pact of the read of
the agent versions (`nodesControlPact`, qits-5155) is made from it.

It is a copy because that service belongs to the project `nodes`. A repository of the project `qits`
names no module of another project in a `go.mod` or `go.sum`: a new platform has only its own project,
and could not build this one (qits-5163).

The service checks the released pact before each of its releases, so an old copy hides no break. Refresh
it when this service asks something new. No bump does it. Do not edit the files by hand:

    cd "$(mktemp -d)" && go mod init copy
    go mod download -json qits.wohlben.eu/nodes-control-golden-masters@<version>   # says "Dir"

Replace `golden-masters/` here by the one in that folder, make it writable, and write the version above.
Then write the pact again: `QITS_GOLDEN_UPDATE=true go test ./internal/contracts -run TestOwnPacts`.

// Package nodescontrol has a copy of the golden masters of
// nodes-control-goservice, a service of the project nodes. README.md says why
// it is a copy, and how to refresh it.
package nodescontrol

import "embed"

//go:embed all:golden-masters
var FS embed.FS

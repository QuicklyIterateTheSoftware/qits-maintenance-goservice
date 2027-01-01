package manifest

import (
	"testing"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

type wantPin struct{ name, version, location string }

func TestParseDockerfile(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []wantPin
	}{
		{
			name: "arg pinned base shared through stage alias",
			content: "ARG QITS_DOMAIN=wohlben.eu\n" +
				"ARG BROWSER_BASE=registry.qits.${QITS_DOMAIN}/qits/build-images/node-browser-base:2026.1217.144452\n" +
				"FROM ${BROWSER_BASE} AS workspace-base\n" +
				"FROM workspace-base AS check\n",
			want: []wantPin{{"qits/build-images/node-browser-base", "2026.1217.144452", "arg:BROWSER_BASE"}},
		},
		{
			name: "release-tools shape",
			content: "# syntax=docker/dockerfile:1\n" +
				"ARG QITS_DOMAIN\n" +
				"ARG QITS_RELEASE_IMAGE=registry.qits.${QITS_DOMAIN}/qits/qits-release:2026.1214.4808\n" +
				"ARG CI_SLOT_IMAGE\n\n" +
				"FROM ${QITS_RELEASE_IMAGE} AS qits-release\n\n" +
				"FROM ${CI_SLOT_IMAGE} AS release-tools\n" +
				"COPY --from=qits-release /a /b\n\n" +
				"FROM release-tools AS check\n",
			want: []wantPin{{"qits/qits-release", "2026.1214.4808", "arg:QITS_RELEASE_IMAGE"}},
		},
		{
			name:    "registry host with port",
			content: "ARG WORKSPACE_BASE=registry.dev.localhost:8080/qits/workspace-base:2026.902.143920\nFROM ${WORKSPACE_BASE}\n",
			want:    []wantPin{{"qits/workspace-base", "2026.902.143920", "arg:WORKSPACE_BASE"}},
		},
		{
			name:    "literal FROM",
			content: "FROM qits/build-images/node-base:2026.813.1\n",
			want:    []wantPin{{"qits/build-images/node-base", "2026.813.1", "FROM:qits/build-images/node-base"}},
		},
		{
			name:    "literal FROM with platform flag, host and alias",
			content: "FROM --platform=linux/amd64 registry.example.com/qits/x:2026.1.1 AS b\n",
			want:    []wantPin{{"qits/x", "2026.1.1", "FROM:qits/x"}},
		},
		{
			name: "non-image args and scratch",
			content: "ARG GO_VERSION=1.27.4\n" +
				"ARG JDTLS_URL=https://download.eclipse.org/jdtls/x.tar.gz\n" +
				"ARG PORT=8080:3000\n" +
				"ARG BARE\n" +
				"FROM scratch\n",
		},
		{
			name:    "several pairs on one ARG line",
			content: "ARG A=qits/a:2026.1.1 B=qits/b:2026.1.2\n",
			want: []wantPin{
				{"qits/a", "2026.1.1", "arg:A"},
				{"qits/b", "2026.1.2", "arg:B"},
			},
		},
		{
			name:    "digest arg",
			content: "ARG D=qits/d:1@sha256:abc\n",
		},
		{
			name:    "digest FROM",
			content: "FROM qits/d:1@sha256:abc\n",
		},
		{
			name:    "templated registry host in FROM",
			content: "ARG QITS_DOMAIN\nFROM registry.qits.${QITS_DOMAIN}/qits/build-images/backup-runner:2026.1231.103218\n",
			want:    []wantPin{{"qits/build-images/backup-runner", "2026.1231.103218", "FROM:qits/build-images/backup-runner"}},
		},
		{
			name: "unbraced templated registry host in FROM with stage alias",
			content: "FROM registry.qits.$QITS_DOMAIN/hub/library/golang:1.27 AS build\n" +
				"FROM build AS test\n",
			want: []wantPin{{"hub/library/golang", "1.27", "FROM:hub/library/golang"}},
		},
		{
			name:    "templated registry host in FROM with platform flag and alias",
			content: "FROM --platform=linux/amd64 registry.qits.${QITS_DOMAIN}/qits/x:2026.1.1 AS b\n",
			want:    []wantPin{{"qits/x", "2026.1.1", "FROM:qits/x"}},
		},
		{
			name:    "templated registry host in FROM with variable platform flag",
			content: "FROM --platform=$BUILDPLATFORM registry.qits.${QITS_DOMAIN}/qits/x:2026.1.1\n",
			want:    []wantPin{{"qits/x", "2026.1.1", "FROM:qits/x"}},
		},
		{
			name: "bare variable registry host in FROM",
			content: "FROM ${REG}/qits/x:2026.1.1\n" +
				"FROM $REG/qits/y:2026.1.2\n",
			want: []wantPin{
				{"qits/x", "2026.1.1", "FROM:qits/x"},
				{"qits/y", "2026.1.2", "FROM:qits/y"},
			},
		},
		{
			name: "templated name, tag, expansion or digest in FROM still skipped",
			content: "ARG BASE=qits/a\n" +
				"ARG FALLBACK=${IMAGE:-registry.qits.wohlben.eu/qits/x:1.0}\n" +
				"FROM ${BASE}\n" +
				"FROM ${BASE}:1.0\n" +
				"FROM registry.qits.${QITS_DOMAIN}/qits/${IMG}:1.0\n" +
				"FROM registry.qits.${QITS_DOMAIN}/qits/x:${TAG}\n" +
				"FROM ${IMAGE:-registry.qits.wohlben.eu/qits/x:1.0}\n" +
				"FROM registry.qits.${QITS_DOMAIN}/qits/x:1.0@sha256:abc\n" +
				"FROM scratch\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseDockerfile("Dockerfile", tc.content, OwnershipRules{})
			if len(got) != len(tc.want) {
				t.Fatalf("got %d pins %+v, want %d", len(got), got, len(tc.want))
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Name != w.name || g.Version != w.version || g.Location != w.location {
					t.Errorf("pin %d = %s@%s at %s, want %s@%s at %s",
						i, g.Name, g.Version, g.Location, w.name, w.version, w.location)
				}
				if g.ManifestPath != "Dockerfile" {
					t.Errorf("pin %d ManifestPath = %q", i, g.ManifestPath)
				}
				if g.Ecosystem != version.EcosystemDocker {
					t.Errorf("pin %d Ecosystem = %q", i, g.Ecosystem)
				}
			}
		})
	}
}

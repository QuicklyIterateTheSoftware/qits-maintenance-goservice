// Package peers implements authenticated HTTP clients to all platform peer
// services (deployments, githost, projects, release, system, artifacts/sboms,
// and hosted/mirrored registries) using qits-integrations-golib/httpx.
package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/bump"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/config"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/deployedpacts"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/inventory"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/memtrigger"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbom"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/sbomcheck"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/scan"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

const maxBodyBytes = 32 << 20 // 32 MiB cap for jars / SBOMs

// Client wraps one shared httpx.Client and the configured peer origins.
type Client struct {
	HTTP *http.Client
	Cfg  config.Config

	// published caches registry listings for Published (published.go).
	publishedOnce sync.Once
	published     *publishedCache
}

// New constructs a Client using tokens for service-to-service auth.
func New(cfg config.Config, tokens *auth.ClientCredentials) *Client {
	hc := httpx.NewClient(tokens)
	if cfg.CallTimeout > 0 {
		hc.Timeout = cfg.CallTimeout
	} else {
		hc.Timeout = 60 * time.Second
	}
	return &Client{HTTP: hc, Cfg: cfg}
}

func (c *Client) get(ctx context.Context, rawURL string, hdrOut ...*http.Header) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if len(hdrOut) > 0 && hdrOut[0] != nil {
		*hdrOut[0] = resp.Header.Clone()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	return resp.StatusCode, body, err
}

func (c *Client) postJSON(ctx context.Context, rawURL string, payload any) (int, []byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	return resp.StatusCode, body, err
}

// post sends a POST with no body: a door that reads none (qits-release's
// automation run).
func (c *Client) post(ctx context.Context, rawURL string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	return resp.StatusCode, body, err
}

// --- inventory.DeployedReader ------------------------------------------------

// ByApplication reads GET /deployments/api/pins from qits-deployments.
func (c *Client) ByApplication(ctx context.Context) (map[string][]string, error) {
	if c.Cfg.DeploymentsURL == "" {
		return nil, errors.New("qits-deployments URL is not configured")
	}
	status, body, err := c.get(ctx, c.Cfg.DeploymentsURL+"/deployments/api/pins")
	if err != nil {
		return nil, fmt.Errorf("qits-deployments unreachable: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("qits-deployments answered %d", status)
	}
	var doc struct {
		Pins []struct {
			ApplicationName string   `json:"applicationName"`
			Shas            []string `json:"shas"`
		} `json:"pins"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Pins == nil {
		return nil, errors.New("qits-deployments answer carries no 'pins' array")
	}
	out := make(map[string][]string, len(doc.Pins))
	for _, p := range doc.Pins {
		if p.Shas == nil {
			return nil, errors.New("a pin carries no 'shas' array")
		}
		app := strings.TrimSpace(p.ApplicationName)
		for _, s := range p.Shas {
			if v := strings.TrimSpace(s); v != "" {
				out[app] = append(out[app], v)
			}
		}
	}
	return out, nil
}

// --- deployedpacts.RunnerReader ----------------------------------------------

// RunnerVersions reads GET /system/api/pins from qits-system: the runner
// versions that run on a target or are pinned, by image.
func (c *Client) RunnerVersions(ctx context.Context) (map[string][]string, error) {
	return c.versionPins(ctx, "qits-system", c.Cfg.SystemURL, "/system/api/pins")
}

// NodeAgentVersions reads GET /nodes/api/pins from the nodes control service:
// the versions of the agent that nodes last reported, by image, in the form of
// qits-system's (qits-5155).
func (c *Client) NodeAgentVersions(ctx context.Context) (map[string][]string, error) {
	return c.versionPins(ctx, "the nodes control service", c.Cfg.NodesURL, "/nodes/api/pins")
}

// versionPins reads the versions by image that service lists at origin+path.
func (c *Client) versionPins(ctx context.Context, service, origin, path string) (map[string][]string, error) {
	if origin == "" {
		return nil, errors.New(service + " URL is not configured")
	}
	status, body, err := c.get(ctx, origin+path)
	if err != nil {
		return nil, fmt.Errorf("%s unreachable: %w", service, err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("%s answered %d", service, status)
	}
	var doc struct {
		Pins []struct {
			Image   string `json:"image"`
			Version string `json:"version"`
		} `json:"pins"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Pins == nil {
		return nil, errors.New(service + " answer carries no 'pins' array")
	}
	out := make(map[string][]string, len(doc.Pins))
	for _, p := range doc.Pins {
		image, ver := strings.TrimSpace(p.Image), strings.TrimSpace(p.Version)
		if image == "" || ver == "" {
			return nil, errors.New("a pin of " + service + " carries no image or no version")
		}
		out[image] = append(out[image], ver)
	}
	return out, nil
}

// --- deployedpacts.JarFetcher ------------------------------------------------

// DownloadJar downloads a Maven jar from the hosted Maven registry.
func (c *Client) DownloadJar(ctx context.Context, groupID, artifactID, ver string) deployedpacts.JarDownload {
	jarPath := "/" + strings.ReplaceAll(groupID, ".", "/") + "/" + artifactID + "/" + ver + "/" + artifactID + "-" + ver + ".jar"
	u := c.Cfg.MavenRegistryURL + jarPath
	if c.Cfg.MavenRegistryURL == "" {
		return deployedpacts.JarDownload{URL: u, Failure: "maven registry URL is not configured"}
	}
	status, body, err := c.get(ctx, u)
	if err != nil {
		return deployedpacts.JarDownload{URL: u, Failure: err.Error()}
	}
	if status == http.StatusNotFound {
		return deployedpacts.JarDownload{URL: u, NotFound: true}
	}
	if status < 200 || status >= 300 {
		return deployedpacts.JarDownload{URL: u, Failure: fmt.Sprintf("HTTP %d", status)}
	}
	return deployedpacts.JarDownload{OK: true, Body: body, URL: u}
}

// --- deployedpacts.ReleaseBlobReader & scan.RepoReader -----------------------

// ReadBlob fetches one file from githost at ref.
func (c *Client) ReadBlob(ctx context.Context, project, repo, ref, filePath string) deployedpacts.BlobLookup {
	content, ok, err := c.readGithostBlob(ctx, project, repo, ref, filePath)
	if err != nil {
		return deployedpacts.BlobLookup{Error: err.Error()}
	}
	if !ok {
		return deployedpacts.BlobLookup{Absent: true}
	}
	return deployedpacts.BlobLookup{Found: true, Content: content}
}

func encodeRevision(rev string) string {
	return strings.ReplaceAll(rev, "/", "%2F")
}

func (c *Client) readGithostBlob(ctx context.Context, project, repo, ref, filePath string) (string, bool, error) {
	if c.Cfg.GithostURL == "" {
		return "", false, errors.New("githost URL is not configured")
	}
	u := fmt.Sprintf("%s/git/%s/%s/blob/%s/%s",
		c.Cfg.GithostURL, url.PathEscape(project), url.PathEscape(repo), encodeRevision(ref), strings.TrimLeft(filePath, "/"))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if status < 200 || status >= 300 {
		return "", false, fmt.Errorf("githost answered %d", status)
	}
	return string(body), true, nil
}

// HeadSha reads the commit SHA a revision resolves to via the Git-Commit-Sha header
// of GET /git/<project>/<repo>/tree/<rev> (matching Java GitHostReader.head).
func (c *Client) HeadSha(ctx context.Context, project, repo, branch string) (string, error) {
	if c.Cfg.GithostURL == "" {
		return "", errors.New("githost URL is not configured")
	}
	u := fmt.Sprintf("%s/git/%s/%s/tree/%s",
		c.Cfg.GithostURL, url.PathEscape(project), url.PathEscape(repo), encodeRevision(branch))
	var hdr http.Header
	status, _, err := c.get(ctx, u, &hdr)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", fmt.Errorf("githost tree of %s at %s answered 404: %w", repo, branch, scan.ErrNotHeld)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("githost tree answered %d", status)
	}
	sha := strings.TrimSpace(hdr.Get("Git-Commit-Sha"))
	if sha == "" {
		return "", fmt.Errorf("githost tree of %s had no Git-Commit-Sha header", repo)
	}
	return sha, nil
}

// ListTree reads GET /git/<project>/<repo>/tree/<rev>?recursive=true from githost.
func (c *Client) ListTree(ctx context.Context, project, repo, ref string) ([]scan.TreeEntry, error) {
	if c.Cfg.GithostURL == "" {
		return nil, errors.New("githost URL is not configured")
	}
	u := fmt.Sprintf("%s/git/%s/%s/tree/%s?recursive=true",
		c.Cfg.GithostURL, url.PathEscape(project), url.PathEscape(repo), encodeRevision(ref))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("githost tree of %s at %s answered 404: %w", repo, ref, scan.ErrNotHeld)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("githost tree answered %d", status)
	}
	var doc struct {
		Entries []struct {
			Path string `json:"path"`
			Name string `json:"name"`
			Type string `json:"type"`
			Sha  string `json:"sha"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	out := make([]scan.TreeEntry, 0, len(doc.Entries))
	for _, e := range doc.Entries {
		p := e.Path
		if p == "" {
			p = e.Name
		}
		out = append(out, scan.TreeEntry{Path: p, Type: e.Type, Sha: e.Sha})
	}
	return out, nil
}

// Contains asks GET /githost/api/repositories/{repo}/contains?commit=&in=&project=
// whether commit is an ancestor of (or equal to) in. The project goes with the
// name, since two projects can have a repository of one name. A non-2xx answer (including
// 404 for no-such-repository/no-such-commit) is returned as an error, never false.
func (c *Client) Contains(ctx context.Context, project, repo, commit, in string) (bool, error) {
	if c.Cfg.GithostURL == "" {
		return false, errors.New("githost URL is not configured")
	}
	project, repo = strings.TrimSpace(project), strings.TrimSpace(repo)
	commit = strings.TrimSpace(commit)
	in = strings.TrimSpace(in)
	if project == "" || repo == "" || commit == "" || in == "" {
		return false, errors.New("nothing to ask githost contains about")
	}
	u := fmt.Sprintf("%s/githost/api/repositories/%s/contains?commit=%s&in=%s&project=%s",
		c.Cfg.GithostURL, url.PathEscape(repo), url.QueryEscape(commit), url.QueryEscape(in), url.QueryEscape(project))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return false, err
	}
	if status < 200 || status >= 300 {
		return false, fmt.Errorf("githost contains answered %d", status)
	}
	var doc struct {
		Contains *bool `json:"contains"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Contains == nil {
		return false, errors.New("githost contains answer carried no boolean 'contains' field")
	}
	return *doc.Contains, nil
}

// ReadBlobString implements scan.RepoReader.ReadBlob.
type ScanRepoAdapter struct{ C *Client }

func (a ScanRepoAdapter) HeadSha(ctx context.Context, project, repo, branch string) (string, error) {
	return a.C.HeadSha(ctx, project, repo, branch)
}
func (a ScanRepoAdapter) ListTree(ctx context.Context, project, repo, ref string) ([]scan.TreeEntry, error) {
	return a.C.ListTree(ctx, project, repo, ref)
}
func (a ScanRepoAdapter) ReadBlob(ctx context.Context, project, repo, ref, filePath string) (string, bool, error) {
	return a.C.readGithostBlob(ctx, project, repo, ref, filePath)
}
func (a ScanRepoAdapter) Contains(ctx context.Context, project, repo, commit, in string) (bool, error) {
	return a.C.Contains(ctx, project, repo, commit, in)
}

// --- scan.CatalogReader ------------------------------------------------------

// ListRepositories reads GET /githost/api/repository-records from qits-githost
// Every row is answered, also one without a name or without its project's slug:
// a caller that lost one would take its repository for deleted.
func (c *Client) ListRepositories(ctx context.Context) ([]scan.CatalogEntry, error) {
	if c.Cfg.GithostURL == "" {
		return nil, errors.New("githost URL is not configured")
	}
	status, body, err := c.get(ctx, c.Cfg.GithostURL+"/githost/api/repository-records")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("githost catalog answered %d", status)
	}
	var wrapped struct {
		Repositories []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			ProjectSlug string `json:"projectSlug"`
			Archetype   string `json:"archetype"`
			MainBranch  string `json:"mainBranch"`
			Declared    *bool  `json:"declared"`
			Archived    bool   `json:"archived"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil || wrapped.Repositories == nil {
		return nil, fmt.Errorf("githost catalog body missing repositories array: %w", err)
	}
	out := make([]scan.CatalogEntry, 0, len(wrapped.Repositories))
	for _, r := range wrapped.Repositories {
		declared := true
		if r.Declared != nil {
			declared = *r.Declared
		}
		mb := strings.TrimSpace(r.MainBranch)
		if mb == "" {
			mb = "main"
		}
		out = append(out, scan.CatalogEntry{
			Name:        strings.TrimSpace(r.Name),
			ProjectSlug: strings.TrimSpace(r.ProjectSlug),
			CatalogID:   strings.TrimSpace(r.ID),
			Archetype:   strings.TrimSpace(r.Archetype),
			MainBranch:  mb,
			Declared:    declared,
			Archived:    r.Archived,
		})
	}
	return out, nil
}

// --- sbom.Fetcher ------------------------------------------------------------

// FetchSbom fetches GET /artifacts/sboms/<type>/<name>/-/<version> from qits-artifacts.
func (c *Client) FetchSbom(ctx context.Context, artifactType, name, ver string) sbom.FetchAnswer {
	if !sbom.Addressable(artifactType) {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, Reason: fmt.Sprintf("'%s' is not an artifact type the sbom route keys", artifactType)}
	}
	if c.Cfg.ArtifactsURL == "" {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, Reason: "qits-artifacts URL is not configured"}
	}
	typ := strings.ToLower(strings.TrimSpace(artifactType))
	sbomName := strings.TrimSpace(name)
	if typ == version.EcosystemGo && len(c.Cfg.InternalGoPrefixes) > 0 {
		pref := c.Cfg.InternalGoPrefixes[0] + "/"
		if strings.HasPrefix(sbomName, pref) && len(sbomName) > len(pref) {
			sbomName = sbomName[len(pref):]
		}
	}
	u := fmt.Sprintf("%s/artifacts/sboms/%s/%s/-/%s", c.Cfg.ArtifactsURL, typ, sbomName, strings.TrimSpace(ver))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, URL: u, Reason: err.Error()}
	}
	if status == http.StatusNotFound {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeMissing, URL: u}
	}
	if status < 200 || status >= 300 {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeUnreachable, URL: u, Reason: fmt.Sprintf("HTTP %d", status)}
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return sbom.FetchAnswer{Outcome: sbom.OutcomeFailed, URL: u, Reason: "the sbom answer did not parse as json"}
	}
	return sbom.FetchAnswer{Outcome: sbom.OutcomeFound, Body: body, URL: u}
}

// --- sbomcheck.PresenceChecker & scan.RegistryLatest -------------------------

// PresentVersions lists all currently stored versions of (eco, name) in qits-artifacts.
// For Go modules, each listed v0.YYYYMMDD.HMMSS version is also keyed by its release
// calver spelling (YYYY.MDD.HMMSS) because mt_artifact.version stores calver for Go
// releases (matching Java ArtifactPresence.go).
func (c *Client) PresentVersions(ctx context.Context, eco, name string) (map[string]bool, error) {
	vers, _, err := c.listRegistryVersions(ctx, eco, "INTERNAL", name)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(vers))
	for _, v := range vers {
		out[v] = true
		if strings.EqualFold(eco, version.EcosystemGo) {
			if calver, ok := version.CalverFromGo(v); ok {
				out[calver] = true
			}
		}
	}
	return out, nil
}

// LookupLatest resolves the highest version of (eco, kind, name) from registries/mirrors.
// For docker only the tags of the shape variant names (version.DockerVariant) are
// ranked, and none of it answers no latest; other ecosystems ignore variant
// (qits-4344, qits-4361).
func (c *Client) LookupLatest(ctx context.Context, eco, kind, name, variant string) (string, string, error) {
	vers, srcURL, err := c.listRegistryVersions(ctx, eco, kind, name)
	if err != nil {
		return "", srcURL, err
	}
	best, ok := version.HighestInVariant(eco, vers, variant)
	if !ok {
		return "", srcURL, nil
	}
	return best, srcURL, nil
}

func (c *Client) listRegistryVersions(ctx context.Context, eco, kind, name string) ([]string, string, error) {
	isInternal := strings.EqualFold(kind, "INTERNAL")
	switch strings.ToLower(eco) {
	case version.EcosystemMaven:
		parts := strings.SplitN(name, ":", 2)
		if len(parts) != 2 {
			return nil, "", fmt.Errorf("invalid maven coordinate: %s", name)
		}
		base := c.Cfg.MavenMirrorURL
		if isInternal {
			base = c.Cfg.MavenRegistryURL
		}
		u := fmt.Sprintf("%s/%s/%s/maven-metadata.xml", base, strings.ReplaceAll(parts[0], ".", "/"), parts[1])
		status, body, err := c.get(ctx, u)
		if err != nil {
			return nil, u, err
		}
		if status == http.StatusNotFound {
			return nil, u, nil
		}
		if status < 200 || status >= 300 {
			return nil, u, fmt.Errorf("maven metadata HTTP %d", status)
		}
		var meta struct {
			Versioning struct {
				Versions []string `xml:"versions>version"`
			} `xml:"versioning"`
		}
		if err := xml.Unmarshal(body, &meta); err != nil {
			return nil, u, err
		}
		return meta.Versioning.Versions, u, nil

	case version.EcosystemNPM:
		base := c.Cfg.NPMMirrorURL
		if isInternal {
			base = c.Cfg.NPMRegistryURL
		}
		u := fmt.Sprintf("%s/%s", base, strings.ReplaceAll(name, "/", "%2F"))
		status, body, err := c.get(ctx, u)
		if err != nil {
			return nil, u, err
		}
		if status == http.StatusNotFound {
			return nil, u, nil
		}
		if status < 200 || status >= 300 {
			return nil, u, fmt.Errorf("npm registry HTTP %d", status)
		}
		var doc struct {
			Versions map[string]any `json:"versions"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, u, err
		}
		out := make([]string, 0, len(doc.Versions))
		for v := range doc.Versions {
			out = append(out, v)
		}
		return out, u, nil

	case version.EcosystemDocker:
		repo := name
		if !isInternal {
			repo = ociRegistryPath(name)
		}
		u := fmt.Sprintf("%s/%s/tags/list", c.Cfg.OCIRegistryURL, repo)
		status, body, err := c.get(ctx, u)
		if err != nil {
			return nil, u, err
		}
		if status == http.StatusNotFound {
			return nil, u, nil
		}
		if status < 200 || status >= 300 {
			return nil, u, fmt.Errorf("oci tags/list HTTP %d", status)
		}
		var doc struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, u, err
		}
		return doc.Tags, u, nil

	case version.EcosystemGo:
		// The name comes from a go.mod, so it is checked here whatever the caller
		// checked, and nothing is asked for a name that fails (qits-4321).
		if p := ModulePathProblem(name); p != "" {
			return nil, "", fmt.Errorf("'%s' is not a valid Go module path (%s); nothing was asked", Printable(name), p)
		}
		rel := "/" + EscapeModulePath(name) + "/@v/list"
		if !StaysUnderBase(rel) {
			return nil, "", fmt.Errorf("'%s' would leave the Go registry's base path; nothing was asked", Printable(name))
		}
		// External modules are pulled through the golang mirror; the hosted go
		// registry holds only the platform's own modules (qits-4349).
		base := c.Cfg.GoMirrorURL
		if isInternal {
			base = c.Cfg.GoRegistryURL
		}
		u := base + rel
		status, body, err := c.get(ctx, u)
		if err != nil {
			return nil, u, err
		}
		if status == http.StatusNotFound {
			return nil, u, nil
		}
		if status < 200 || status >= 300 {
			return nil, u, fmt.Errorf("go proxy list HTTP %d", status)
		}
		var out []string
		for _, line := range strings.Split(string(body), "\n") {
			if t := strings.TrimSpace(line); t != "" {
				out = append(out, t)
			}
		}
		return out, u, nil

	case "daemon":
		return c.listDaemonVersions(ctx, name)

	default:
		return nil, "", nil
	}
}

// listDaemonVersions reads the versions qits-artifacts still stores for a daemon from
// its browse listing, GET /artifacts/api/repositories/<repo>/daemons/<name>/versions,
// as the retired Java ArtifactPresence.daemon did (qits-4321). It never fetches the
// binary: that read moves accessed_at and would keep the version alive against GC.
//
// A 404 is nothing left, as in Java; on this provider it can only mean the repository
// is wrong (an unknown daemon answers an empty list), so it is also logged. Any other
// failure, or an answer without a versions array, fails the caller's run. Daemons have
// no INTERNAL/EXTERNAL split, so kind does not matter. LookupLatest reaches this only
// through the scan's latest refresh, and no pin has ecosystem daemon, so the scan path
// is unchanged.
func (c *Client) listDaemonVersions(ctx context.Context, name string) ([]string, string, error) {
	if c.Cfg.ArtifactsURL == "" {
		return nil, "", errors.New("qits-artifacts URL is not configured")
	}
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\?#%") || strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return nil, "", fmt.Errorf("'%s' is not a daemon name this service can address; nothing was asked", Printable(name))
	}
	repo := c.Cfg.DaemonRepository
	if repo == "" {
		repo = "daemons"
	}
	u := c.Cfg.ArtifactsURL + "/artifacts/api/repositories/" + url.PathEscape(repo) + "/daemons/" + url.PathEscape(name) + "/versions"
	status, body, err := c.get(ctx, u)
	if err != nil {
		return nil, u, err
	}
	if status == http.StatusNotFound {
		slog.Warn("the qits-artifacts daemon listing answered 404: the daemon repository is likely misconfigured (QITS_MAINTENANCE_ARTIFACTS_DAEMON_REPOSITORY)", "url", u)
		return nil, u, nil
	}
	if status < 200 || status >= 300 {
		return nil, u, fmt.Errorf("qits-artifacts daemon listing HTTP %d", status)
	}
	var doc struct {
		Versions *[]struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Versions == nil {
		return nil, u, fmt.Errorf("the daemon version listing of '%s' carries no versions array", Printable(name))
	}
	out := make([]string, 0, len(*doc.Versions))
	for _, v := range *doc.Versions {
		if t := strings.TrimSpace(v.Version); t != "" {
			out = append(out, t)
		}
	}
	return out, u, nil
}

// --- bump.ProjectReader ------------------------------------------------------

// ProjectSlugs reads GET /projects/api/projects from qits-projects and answers
// the slug wanted is, else the slugs of the projects with that name.
func (c *Client) ProjectSlugs(ctx context.Context, wanted string) ([]string, error) {
	projects, err := c.listProjects(ctx)
	if err != nil {
		return nil, err
	}
	var byName []string
	for _, p := range projects {
		if p.Slug == wanted {
			return []string{p.Slug}, nil
		}
		if p.Name == wanted {
			byName = append(byName, p.Slug)
		}
	}
	return byName, nil
}

type project struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

func (c *Client) listProjects(ctx context.Context) ([]project, error) {
	if c.Cfg.ProjectsURL == "" {
		return nil, errors.New("qits-projects URL is not configured")
	}
	status, body, err := c.get(ctx, c.Cfg.ProjectsURL+"/projects/api/projects")
	if err != nil {
		return nil, fmt.Errorf("qits-projects unreachable: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("qits-projects answered %d", status)
	}
	var doc struct {
		Entries []struct {
			Project project `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Entries == nil {
		return nil, errors.New("qits-projects answer carries no 'entries' array")
	}
	out := make([]project, 0, len(doc.Entries))
	for _, e := range doc.Entries {
		out = append(out, e.Project)
	}
	return out, nil
}

// --- sbomcheck.TicketClient --------------------------------------------------

func (c *Client) Get(ctx context.Context, ticketID string) (sbomcheck.TicketInfo, error) {
	u := fmt.Sprintf("%s/projects/api/work/%s", c.Cfg.ProjectsURL, url.PathEscape(ticketID))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return sbomcheck.TicketInfo{}, err
	}
	if status == http.StatusNotFound {
		return sbomcheck.TicketInfo{Exists: false}, nil
	}
	if status < 200 || status >= 300 {
		return sbomcheck.TicketInfo{}, fmt.Errorf("projects get work HTTP %d", status)
	}
	var doc struct {
		Status     string `json:"status"`
		TicketType string `json:"ticketType"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return sbomcheck.TicketInfo{}, err
	}
	return sbomcheck.TicketInfo{Status: doc.Status, TicketType: doc.TicketType, Exists: true}, nil
}

func (c *Client) Create(ctx context.Context, project, title, impetus, description string) (sbomcheck.TicketInfo, error) {
	u := fmt.Sprintf("%s/projects/api/work", c.Cfg.ProjectsURL)
	status, body, err := c.postJSON(ctx, u, map[string]any{
		"archetype":   "TICKET",
		"project":     project,
		"ticketType":  "MAINTENANCE",
		"title":       title,
		"impetus":     impetus,
		"description": description,
	})
	if err != nil {
		return sbomcheck.TicketInfo{}, err
	}
	if status < 200 || status >= 300 {
		return sbomcheck.TicketInfo{}, fmt.Errorf("projects create ticket HTTP %d", status)
	}
	var doc struct {
		QualifiedID string `json:"qualifiedId"`
		Status      string `json:"status"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return sbomcheck.TicketInfo{}, err
	}
	if doc.QualifiedID == "" {
		return sbomcheck.TicketInfo{}, errors.New("projects created a ticket and answered no qualifiedId")
	}
	return sbomcheck.TicketInfo{QualifiedID: doc.QualifiedID, Status: doc.Status, TicketType: "MAINTENANCE", Exists: true}, nil
}

func (c *Client) Comment(ctx context.Context, ticketID, commentBody string) error {
	u := fmt.Sprintf("%s/projects/api/work/%s/comments", c.Cfg.ProjectsURL, url.PathEscape(ticketID))
	status, _, err := c.postJSON(ctx, u, map[string]string{"body": commentBody})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("projects comment HTTP %d", status)
	}
	return nil
}

func (c *Client) Drop(ctx context.Context, ticketID string) error {
	u := fmt.Sprintf("%s/projects/api/work/%s/status", c.Cfg.ProjectsURL, url.PathEscape(ticketID))
	status, _, err := c.postJSON(ctx, u, map[string]string{"target": "DROPPED", "outcome": "OBSOLETE"})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("projects drop ticket HTTP %d", status)
	}
	return nil
}

// --- bump.Issues --------------------------------------------------------------

// OpenIssue files an issue with POST /projects/api/work and answers its qualified id (qits-5844).
func (c *Client) OpenIssue(ctx context.Context, projectSlug, title, description string) (string, error) {
	status, body, err := c.postJSON(ctx, c.Cfg.ProjectsURL+"/projects/api/work", map[string]string{
		"archetype": "ISSUE", "project": projectSlug, "title": title, "description": description,
	})
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", refusedCall("projects create issue", status, body)
	}
	var doc struct {
		QualifiedID string `json:"qualifiedId"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", err
	}
	if doc.QualifiedID == "" {
		return "", errors.New("projects created an issue and answered no qualifiedId")
	}
	return doc.QualifiedID, nil
}

// FindOpenIssue reads GET /projects/api/work: the qualified id of the open issue whose title starts so,
// "" when there is none.
func (c *Client) FindOpenIssue(ctx context.Context, titleStart string) (string, error) {
	status, body, err := c.get(ctx, c.Cfg.ProjectsURL+"/projects/api/work?archetype=ISSUE&status=OPEN")
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", refusedCall("projects list issues", status, body)
	}
	var doc struct {
		Entities []struct {
			Title       string `json:"title"`
			QualifiedID string `json:"qualifiedId"`
		} `json:"entities"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Entities == nil {
		return "", errors.New("projects' issues carry no 'entities' array")
	}
	for _, e := range doc.Entities {
		if strings.HasPrefix(e.Title, titleStart) {
			return e.QualifiedID, nil
		}
	}
	return "", nil
}

// ResolveIssue resolves an issue with POST /projects/api/work/{id}/status. One that is closed or gone is no error.
func (c *Client) ResolveIssue(ctx context.Context, qualifiedID, reason string) error {
	u := fmt.Sprintf("%s/projects/api/work/%s/status", c.Cfg.ProjectsURL, url.PathEscape(qualifiedID))
	status, body, err := c.postJSON(ctx, u, map[string]string{"target": "RESOLVED", "reason": reason})
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 || status == http.StatusNotFound || status == http.StatusConflict {
		return nil
	}
	return refusedCall("projects resolve issue", status, body)
}

// refusedCall is the error of a call that was refused: the status and, on one line of at most 200 characters, what
// the answer says, its message when it has one.
func refusedCall(what string, status int, body []byte) error {
	var refusal struct {
		Message string `json:"message"`
	}
	said := string(body)
	if json.Unmarshal(body, &refusal) == nil && strings.TrimSpace(refusal.Message) != "" {
		said = refusal.Message
	}
	said = strings.Join(strings.Fields(strings.ToValidUTF8(said, "?")), " ")
	if r := []rune(said); len(r) > maxPrinted {
		said = string(r[:maxPrinted-1]) + "…"
	}
	if said == "" {
		return fmt.Errorf("%s HTTP %d", what, status)
	}
	return fmt.Errorf("%s HTTP %d: %s", what, status, said)
}

// --- bump.CIRoomReader & bump.ReleaseClient ----------------------------------

// ReadCIRoom reads GET /release/api/nodes from qits-release: which nodes take
// release requests, how much free memory each has, and the typical/begin memory
// thresholds (qits-5764, qits-6127). Whatever is no readable answer, a missing
// list too, is Readable false, which counts as busy.
func (c *Client) ReadCIRoom(ctx context.Context) bump.CIRoomReading {
	if c.Cfg.ReleaseURL == "" {
		return bump.CIRoomReading{Readable: false, Error: "qits-release URL is not configured"}
	}
	status, body, err := c.get(ctx, c.Cfg.ReleaseURL+"/release/api/nodes")
	if err != nil {
		return bump.CIRoomReading{Readable: false, Error: "qits-release unreachable: " + err.Error()}
	}
	if status < 200 || status >= 300 {
		return bump.CIRoomReading{Readable: false, Error: fmt.Sprintf("qits-release answered %d", status)}
	}
	var doc struct {
		TypicalMB int `json:"typicalMb"`
		BeginMB   int `json:"beginMb"`
		Nodes     []struct {
			Node          string  `json:"node"`
			TakesRequests bool    `json:"takesRequests"`
			Reason        *string `json:"reason"`
			AtMost        int     `json:"atMost"`
			Fits          int     `json:"fits"`
			Running       int     `json:"running"`
			FreeMB        int     `json:"freeMb"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return bump.CIRoomReading{Readable: false, Error: "qits-release's nodes did not parse: " + err.Error()}
	}
	if doc.Nodes == nil {
		return bump.CIRoomReading{Readable: false, Error: "qits-release's nodes did not parse: no list"}
	}
	targets := make([]bump.TargetInfo, 0, len(doc.Nodes))
	for _, n := range doc.Nodes {
		t := bump.TargetInfo{
			Name:          n.Node,
			TakesRequests: n.TakesRequests,
			AtMost:        n.AtMost,
			Fits:          n.Fits,
			Running:       n.Running,
			FreeMB:        n.FreeMB,
		}
		if n.Reason != nil {
			t.Reason = *n.Reason
		}
		targets = append(targets, t)
	}
	return bump.CIRoomReading{
		Readable:  true,
		TypicalMB: doc.TypicalMB,
		BeginMB:   doc.BeginMB,
		Targets:   targets,
	}
}

// ReadBuildMemory reads GET /release/api/build-memory from qits-release: each
// repository's learned historical build-stage memory (MiB) plus the estate-wide
// typical fallback (qits-6127). Any error returns Readable false so bump
// packing falls back to typicalMb.
func (c *Client) ReadBuildMemory(ctx context.Context) bump.BuildMemoryReading {
	if c.Cfg.ReleaseURL == "" {
		return bump.BuildMemoryReading{Readable: false, Error: "qits-release URL is not configured"}
	}
	status, body, err := c.get(ctx, c.Cfg.ReleaseURL+"/release/api/build-memory")
	if err != nil {
		return bump.BuildMemoryReading{Readable: false, Error: "qits-release unreachable: " + err.Error()}
	}
	if status < 200 || status >= 300 {
		return bump.BuildMemoryReading{Readable: false, Error: fmt.Sprintf("qits-release answered %d", status)}
	}
	var doc struct {
		TypicalMB    int `json:"typicalMb"`
		Repositories []struct {
			RepoID   string `json:"repoId"`
			MemoryMB int    `json:"memoryMb"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return bump.BuildMemoryReading{Readable: false, Error: "qits-release's build memory did not parse: " + err.Error()}
	}
	if doc.Repositories == nil {
		return bump.BuildMemoryReading{Readable: false, Error: "qits-release's build memory did not parse: no list"}
	}
	byRepo := make(map[string]int, len(doc.Repositories))
	for _, r := range doc.Repositories {
		if id := strings.TrimSpace(r.RepoID); id != "" && r.MemoryMB > 0 {
			byRepo[id] = r.MemoryMB
		}
	}
	return bump.BuildMemoryReading{
		Readable:  true,
		TypicalMB: doc.TypicalMB,
		ByRepoID:  byRepo,
	}
}

// openRequestStates are qits-release's open states (requests.OpenStates): a
// request in any of them may still fold, so it holds its repository. FAILED
// is a release that did not happen and is re-armed by the next fold (Java
// UNRELEASED); RELEASED is judged by its publish and deployment instead.
var openRequestStates = map[string]bool{
	"QUEUED": true, "PENDING": true, "FOLDED": true, "CONFLICTED": true, "SOURCE_MISSING": true,
	"REJECTED": true, "READY": true, "FAILED": true,
}

// listedRequestRow is one request of qits-release's listing. A RELEASED
// request's publish and deployment are read off its pipeline (the PUBLISH
// phase) and its qualityGates (the publish and deployment gates); the flat
// publishStatus/deployStatus and placed are read too.
type listedRequestRow struct {
	QualifiedID   string `json:"qualifiedId"`
	State         string `json:"state"`
	Placed        bool   `json:"placed"`
	PublishStatus string `json:"publishStatus"`
	DeployStatus  string `json:"deployStatus"`
	// CreatedAt is when the request was opened.
	CreatedAt time.Time `json:"createdAt"`
	// Placement.Node is the name of the target holding the request's work
	// volume (or running its step): a request with one is placed on a node. It
	// is null too when qits-release does not know the target's name; the request
	// then counts as not placed, which opens fewer requests, never more.
	Placement *struct {
		Node *string `json:"node"`
	} `json:"placement"`
	QualityGates []struct {
		Kind  string `json:"kind"`
		State string `json:"state"`
	} `json:"qualityGates"`
	Pipeline *struct {
		Phases []struct {
			Phase string `json:"phase"`
			State string `json:"state"`
		} `json:"phases"`
	} `json:"pipeline"`
}

// failed reports whether the release's publish or deployment failed: such a
// release goes no further, so it no longer holds its repository.
func (r listedRequestRow) failed() bool {
	if strings.EqualFold(r.PublishStatus, "FAILED") || strings.EqualFold(r.DeployStatus, "FAILED") {
		return true
	}
	for _, g := range r.QualityGates {
		kind := strings.ToLower(g.Kind)
		if (kind == "publish" || kind == "deployment") && strings.EqualFold(g.State, "FAILED") {
			return true
		}
	}
	if r.Pipeline != nil {
		for _, ph := range r.Pipeline.Phases {
			if strings.EqualFold(ph.Phase, "PUBLISH") && strings.EqualFold(ph.State, "FAILED") {
				return true
			}
		}
	}
	return false
}

// ListRequests reads GET /release/api/repositories/{repoId}/release-requests.
func (c *Client) ListRequests(ctx context.Context, repoID string) bump.RequestListing {
	if c.Cfg.ReleaseURL == "" {
		return bump.RequestListing{Readable: false}
	}
	u := fmt.Sprintf("%s/release/api/repositories/%s/release-requests", c.Cfg.ReleaseURL, url.PathEscape(repoID))
	status, body, err := c.get(ctx, u)
	if err != nil || status < 200 || status >= 300 {
		return bump.RequestListing{Readable: false}
	}
	var raw []listedRequestRow
	if err := json.Unmarshal(body, &raw); err != nil {
		var wrapped struct {
			Requests []listedRequestRow `json:"requests"`
		}
		if err2 := json.Unmarshal(body, &wrapped); err2 != nil {
			return bump.RequestListing{Readable: false}
		}
		raw = wrapped.Requests
	}
	out := make([]bump.ListedRequest, 0, len(raw))
	for _, r := range raw {
		st := strings.ToUpper(r.State)
		out = append(out, bump.ListedRequest{
			ID:       r.QualifiedID,
			State:    st,
			Open:     openRequestStates[st],
			InFlight: st == "RELEASED" && !r.failed(),
			Placed:   r.Placed || (r.Placement != nil && r.Placement.Node != nil && strings.TrimSpace(*r.Placement.Node) != ""),
			OpenedAt: r.CreatedAt,
		})
	}
	return bump.RequestListing{Readable: true, Requests: out}
}

// ProjectRequests implements inventory.ReleaseRequestSource with GET
// /release/api/projects/{projectId}/release-requests, the project named by its
// slug: every open request and the last few finalized ones.
func (c *Client) ProjectRequests(ctx context.Context, project string) ([]inventory.ReleaseRequest, error) {
	if c.Cfg.ReleaseURL == "" {
		return nil, errors.New("qits-release URL is not configured")
	}
	u := fmt.Sprintf("%s/release/api/projects/%s/release-requests", c.Cfg.ReleaseURL, url.PathEscape(project))
	status, body, err := c.get(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("qits-release unreachable: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("qits-release answered %d", status)
	}
	var doc struct {
		Requests []struct {
			QualifiedID string `json:"qualifiedId"`
			RepoName    string `json:"repoName"`
			State       string `json:"state"`
			MergedSha   string `json:"mergedSha"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Requests == nil {
		return nil, errors.New("qits-release answer carries no 'requests' array")
	}
	out := make([]inventory.ReleaseRequest, 0, len(doc.Requests))
	for _, r := range doc.Requests {
		out = append(out, inventory.ReleaseRequest{
			QualifiedID: r.QualifiedID, Repository: r.RepoName, State: r.State, MergedSha: r.MergedSha,
		})
	}
	return out, nil
}

// RequestMainOnly asks qits-release for a LOWEST-priority main-only release request carrying changes.
func (c *Client) RequestMainOnly(ctx context.Context, repoID, branch string, changes []pending.Change) bump.RequestOutcome {
	return c.askRelease(ctx, repoID, branch, "LOWEST", changes, false)
}

// AskBump asks qits-release to carry changes in the repository's open release
// request (qits-4064). It sends no priority, so main keeps the priority it has
// in that request.
func (c *Client) AskBump(ctx context.Context, repoID, branch string, changes []pending.Change) bump.RequestOutcome {
	return c.askRelease(ctx, repoID, branch, "", changes, false)
}

// OpenMainOnly asks qits-release for a LOWEST-priority main-only release
// request with no changes (qits-3831): the request the memory-limit ask then
// goes on. A repository with an open request answers that one (PRESENT).
// It sends "automatic": the platform opened the request by itself, so
// qits-deployments does not deploy a retired application for it (qits-5142).
// A request with changes needs no mark: qits-release knows it is automatic.
func (c *Client) OpenMainOnly(ctx context.Context, repoID, branch string) bump.RequestOutcome {
	return c.askRelease(ctx, repoID, branch, "LOWEST", nil, true)
}

// AskMemoryLimit asks qits-release for the memory-limit automation on a
// request, named by its qualified id (qits-3831): POST …/release-requests/{requestId}/automations/
// memory-limit/runs, regenerate's door, which qits-release stores as the
// request's ask so every later fold runs the kind too. 202 is taken; 409
// says why not (the fold is not decided yet, the kind already runs, or it
// does not apply).
func (c *Client) AskMemoryLimit(ctx context.Context, repoID, requestID string) memtrigger.AskAnswer {
	if c.Cfg.ReleaseURL == "" {
		return memtrigger.AskAnswer{Message: "qits-release URL is not configured"}
	}
	u := fmt.Sprintf("%s/release/api/repositories/%s/release-requests/%s/automations/%s/runs",
		c.Cfg.ReleaseURL, url.PathEscape(repoID), url.PathEscape(requestID), memtrigger.Kind)
	status, answer, err := c.post(ctx, u)
	if err != nil {
		return memtrigger.AskAnswer{Message: err.Error()}
	}
	msg := strings.TrimSpace(string(answer))
	var problem struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(answer, &problem) == nil && problem.Message != "" {
		msg = problem.Message
	}
	return memtrigger.AskAnswer{Status: status, Message: msg}
}

// askRelease posts an open with changes to
// /release/api/repositories/{repoId}/release-requests. qits-release answers
// {"request": {...}, "placement": {"outcome": ...}}.
func (c *Client) askRelease(ctx context.Context, repoID, branch, priority string, changes []pending.Change, automatic bool) bump.RequestOutcome {
	if c.Cfg.ReleaseURL == "" {
		return bump.RequestOutcome{Outcome: "RETRY", Message: "qits-release URL is not configured"}
	}
	u := fmt.Sprintf("%s/release/api/repositories/%s/release-requests", c.Cfg.ReleaseURL, url.PathEscape(repoID))
	body := map[string]any{"branch": branch}
	if len(changes) > 0 {
		body["changes"] = changes
	}
	if priority != "" {
		body["priority"] = priority
	}
	if automatic {
		body["automatic"] = true
	}
	status, answer, err := c.postJSON(ctx, u, body)
	if err != nil {
		return bump.RequestOutcome{Outcome: "RETRY", Message: err.Error()}
	}
	if status >= 500 || status == http.StatusTooManyRequests {
		return bump.RequestOutcome{Outcome: "RETRY", Message: fmt.Sprintf("HTTP %d", status)}
	}
	if status < 200 || status >= 300 {
		return bump.RequestOutcome{Outcome: "REFUSED", Message: fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(answer)))}
	}
	var doc struct {
		Request struct {
			QualifiedID string `json:"qualifiedId"`
		} `json:"request"`
		Placement struct {
			Outcome string `json:"outcome"`
		} `json:"placement"`
	}
	_ = json.Unmarshal(answer, &doc)
	return bump.RequestOutcome{Outcome: "REQUESTED", RequestID: doc.Request.QualifiedID, Placement: doc.Placement.Outcome}
}

// --- memlimit.ReportReader ---------------------------------------------------

// MemoryReport reads GET /observability/api/memory?days=<days> from
// qits-observability (qits-3831): per service its memory over the window, per
// version and per day. A field the provider answers null (no working set yet,
// no limit, a first sighting before the column) is nil.
func (c *Client) MemoryReport(ctx context.Context, days int) (memlimit.Report, error) {
	if c.Cfg.ObservabilityURL == "" {
		return memlimit.Report{}, errors.New("qits-observability URL is not configured")
	}
	u := fmt.Sprintf("%s/observability/api/memory?days=%d", c.Cfg.ObservabilityURL, days)
	status, body, err := c.get(ctx, u)
	if err != nil {
		return memlimit.Report{}, fmt.Errorf("qits-observability unreachable: %w", err)
	}
	if status < 200 || status >= 300 {
		return memlimit.Report{}, fmt.Errorf("qits-observability memory report answered %d", status)
	}
	type totals struct {
		PeakBytes           *int64 `json:"peakBytes"`
		WorkingSetPeakBytes *int64 `json:"workingSetPeakBytes"`
		LimitBytes          *int64 `json:"limitBytes"`
		OOMKills            int64  `json:"oomKills"`
		LimitHits           int64  `json:"limitHits"`
	}
	var doc struct {
		Days     int    `json:"days"`
		From     string `json:"from"`
		Until    string `json:"until"`
		Services []struct {
			Service string `json:"service"`
			totals
			Versions []struct {
				Version string `json:"version"`
				totals
				FirstDay    string  `json:"firstDay"`
				LastDay     string  `json:"lastDay"`
				FirstSeenAt *string `json:"firstSeenAt"`
			} `json:"versions"`
			Daily []struct {
				Day string `json:"day"`
				totals
			} `json:"daily"`
		} `json:"services"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return memlimit.Report{}, fmt.Errorf("qits-observability memory report did not parse: %w", err)
	}
	if doc.Services == nil {
		return memlimit.Report{}, errors.New("qits-observability memory report carries no 'services' array")
	}
	day := func(s string) (time.Time, error) { return time.Parse("2006-01-02", strings.TrimSpace(s)) }
	out := memlimit.Report{Days: doc.Days}
	if out.From, err = day(doc.From); err != nil {
		return memlimit.Report{}, fmt.Errorf("qits-observability memory report 'from': %w", err)
	}
	if out.Until, err = day(doc.Until); err != nil {
		return memlimit.Report{}, fmt.Errorf("qits-observability memory report 'until': %w", err)
	}
	for _, s := range doc.Services {
		h := memlimit.History{
			Service:             strings.TrimSpace(s.Service),
			PeakBytes:           s.PeakBytes,
			WorkingSetPeakBytes: s.WorkingSetPeakBytes,
			LimitBytes:          s.LimitBytes,
			OOMKills:            s.OOMKills,
			LimitHits:           s.LimitHits,
		}
		for _, v := range s.Versions {
			first, err := day(v.FirstDay)
			if err != nil {
				return memlimit.Report{}, fmt.Errorf("%s %s firstDay: %w", h.Service, v.Version, err)
			}
			last, err := day(v.LastDay)
			if err != nil {
				return memlimit.Report{}, fmt.Errorf("%s %s lastDay: %w", h.Service, v.Version, err)
			}
			mv := memlimit.Version{
				Version: v.Version, FirstDay: first, LastDay: last,
				PeakBytes: v.PeakBytes, WorkingSetPeakBytes: v.WorkingSetPeakBytes, LimitBytes: v.LimitBytes,
				OOMKills: v.OOMKills, LimitHits: v.LimitHits,
			}
			if v.FirstSeenAt != nil {
				if at, err := time.Parse(time.RFC3339, *v.FirstSeenAt); err == nil {
					mv.FirstSeenAt = &at
				}
			}
			h.Versions = append(h.Versions, mv)
		}
		for _, d := range s.Daily {
			t, err := day(d.Day)
			if err != nil {
				return memlimit.Report{}, fmt.Errorf("%s day: %w", h.Service, err)
			}
			h.Days = append(h.Days, memlimit.Day{
				Day: t, PeakBytes: d.PeakBytes, WorkingSetPeakBytes: d.WorkingSetPeakBytes, LimitBytes: d.LimitBytes,
				OOMKills: d.OOMKills, LimitHits: d.LimitHits,
			})
		}
		out.Services = append(out.Services, h)
	}
	return out, nil
}

// ociRepositories mirrors qits-artifacts-goservice's seeded OCI repositories: `qits`
// holds the platform's own images, and `hub` (docker.io), `quay` (quay.io) and
// `redhat` (registry.access.redhat.com) are mirrors (internal/oci/mirror.go there).
var ociRepositories = map[string]bool{"qits": true, "hub": true, "quay": true, "redhat": true}

// ociRegistryPath maps an image name as written in a Dockerfile to its path in the
// platform registry: names that already start with one of its repositories stay,
// bare Docker Hub names live under hub/library, other Docker Hub names under hub.
func ociRegistryPath(name string) string {
	first, _, hasSlash := strings.Cut(name, "/")
	switch {
	case ociRepositories[first]:
		return name
	case !hasSlash:
		return "hub/library/" + name
	default:
		return "hub/" + name
	}
}

package inventory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-maintenance-goservice/internal/pending"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/store"
	"qits.wohlben.eu/qits-maintenance-goservice/internal/version"
)

// The refusals of a keep-set without the open release requests (qits-5370).
var (
	ErrReleaseUnanswered = errors.New("qits-release did not answer")
	ErrFoldUnread        = errors.New("the fold of an open release request was not read")
)

const (
	// FoldWait is how long one answer waits for qits-release and the folds.
	// qits-artifacts gives the whole keep-set 10 s, and its other reads need
	// some of that.
	FoldWait = 5 * time.Second
	// foldReadLimit ends a fold's read that no answer waits for any more.
	foldReadLimit = time.Minute
	// foldReaders is how many folds are read at a time.
	foldReaders = 4
)

// ReleaseRequest is one release request as qits-release lists it.
type ReleaseRequest struct {
	QualifiedID string // qprgs-rr-248
	Repository  string // the repository's name; "" when it has none
	State       string
	MergedSha   string // the fold's commit; "" before the first fold
}

// ReleaseRequestSource lists a project's release requests, every open one among them.
type ReleaseRequestSource interface {
	ProjectRequests(ctx context.Context, project string) ([]ReleaseRequest, error)
}

// FoldPin is one pin of a fold the GC keeps: an INTERNAL artifact, or an
// EXTERNAL Docker image.
type FoldPin struct {
	Ecosystem    string
	Name         string
	Version      string
	Kind         string
	ManifestPath string
	// GitlinkPath and GitlinkSha name the submodule commit that holds the pin;
	// both are "" for a pin of the repository's own manifests.
	GitlinkPath string
	GitlinkSha  string
}

// FoldReader reads the pins of a repository's tree at a commit.
type FoldReader interface {
	FoldPins(ctx context.Context, project, repository, sha string) ([]FoldPin, error)
}

// OpenFolds reads what the open release requests would release. A commit never
// changes, so its pins are kept in memory for as long as a request names it.
// It is shared by pointer, since Service is passed by value.
type OpenFolds struct {
	Requests ReleaseRequestSource
	Reader   FoldReader
	// Wait is FoldWait when zero.
	Wait time.Duration

	slots chan struct{}
	mu    sync.Mutex
	reads map[foldKey]*foldRead
}

type foldKey struct{ project, repository, sha string }

// foldRead is one fold's read; pins and err are set once done is closed.
type foldRead struct {
	done chan struct{}
	pins []FoldPin
	err  error
}

// openFold is one open release request with a fold, and the fold's pins.
type openFold struct {
	foldKey
	request string
	pins    []FoldPin
}

// NewOpenFolds makes an OpenFolds that has read nothing yet.
func NewOpenFolds(requests ReleaseRequestSource, reader FoldReader) *OpenFolds {
	return &OpenFolds{Requests: requests, Reader: reader,
		slots: make(chan struct{}, foldReaders), reads: map[foldKey]*foldRead{}}
}

// read is every open request of projects that has a fold, with its pins, or the
// refusal that says which could not be read. After a failure the requests are
// listed once more: one that ended or folded again in between has left its old
// commit behind, and only a fold that is still open is refused.
func (o *OpenFolds) read(caller context.Context, projects []string) ([]openFold, error) {
	wait := o.Wait
	if wait <= 0 {
		wait = FoldWait
	}
	ctx, cancel := context.WithTimeout(caller, wait)
	defer cancel()
	for again := false; ; again = true {
		folds, err := o.list(ctx, projects)
		if err == nil {
			err = o.readAll(ctx, folds)
			if err == nil {
				return folds, nil
			}
			if !again && ctx.Err() == nil {
				continue
			}
		}
		if caller.Err() != nil {
			return nil, caller.Err()
		}
		return nil, err
	}
}

// list is the open requests of projects that have a fold, without their pins.
func (o *OpenFolds) list(ctx context.Context, projects []string) ([]openFold, error) {
	listed := make([][]ReleaseRequest, len(projects))
	errs := make([]error, len(projects))
	var wg sync.WaitGroup
	for i, project := range projects {
		wg.Go(func() { listed[i], errs[i] = o.Requests.ProjectRequests(ctx, project) })
	}
	wg.Wait()
	var folds []openFold
	for i, project := range projects {
		if errs[i] != nil {
			return nil, &DomainError{Kind: ErrReleaseUnanswered,
				Message: "the open release requests of project " + project + " could not be read: " + errs[i].Error()}
		}
		for _, r := range listed[i] {
			sha := strings.TrimSpace(r.MergedSha)
			if sha == "" || endedRequest(r.State) {
				continue
			}
			folds = append(folds, openFold{request: r.QualifiedID,
				foldKey: foldKey{project: project, repository: strings.TrimSpace(r.Repository), sha: sha}})
		}
	}
	return folds, nil
}

// endedRequest says that a request releases nothing any more. A state this
// service does not know counts as open.
func endedRequest(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "FINALIZED", "WITHDRAWN", "OBSOLETE":
		return true
	}
	return false
}

// readAll fills in the pins of folds. Its error names every fold that has none.
func (o *OpenFolds) readAll(ctx context.Context, folds []openFold) error {
	reads := o.start(ctx, folds)
	var unread []string
	for i := range folds {
		f := &folds[i]
		if err := reads[i].wait(ctx); err != nil {
			unread = append(unread, fmt.Sprintf("%s (%s at %s: %s)", f.request, f.repository, f.sha, err))
			continue
		}
		f.pins = reads[i].pins
	}
	if len(unread) > 0 {
		return &DomainError{Kind: ErrFoldUnread,
			Message: "the pins of open release request(s) could not be read: " + strings.Join(unread, ", ")}
	}
	return nil
}

// wait is the read's error, or that ctx ended first.
func (r *foldRead) wait(ctx context.Context) error {
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
	}
	select {
	case <-r.done: // both were ready, and the pins are there
		return r.err
	default:
		return errors.New("it is still being read; a later read finds it done")
	}
}

// start finds or begins the read of every fold, and forgets the reads no fold
// asks for any more. A read outlives the answer that began it, so a slow one
// is there for the next answer instead of starting over each time.
func (o *OpenFolds) start(ctx context.Context, folds []openFold) []*foldRead {
	o.mu.Lock()
	defer o.mu.Unlock()
	asked := make(map[foldKey]*foldRead, len(folds))
	out := make([]*foldRead, len(folds))
	for i, f := range folds {
		read := asked[f.foldKey]
		if read == nil {
			read = o.reads[f.foldKey]
		}
		if read == nil {
			read = &foldRead{done: make(chan struct{})}
			go o.run(context.WithoutCancel(ctx), f.foldKey, read)
		}
		asked[f.foldKey], out[i] = read, read
	}
	o.reads = asked
	return out
}

// run reads one fold. A failed read is forgotten, so the next answer asks again.
func (o *OpenFolds) run(ctx context.Context, key foldKey, read *foldRead) {
	o.slots <- struct{}{}
	defer func() { <-o.slots }()
	ctx, cancel := context.WithTimeout(ctx, foldReadLimit)
	defer cancel()
	read.pins, read.err = o.fold(ctx, key)
	if read.err != nil {
		o.mu.Lock()
		if o.reads[key] == read {
			delete(o.reads, key)
		}
		o.mu.Unlock()
	}
	close(read.done)
}

// fold reads the pins at key. A fold is work nobody has approved yet: a
// manifest that breaks a parser fails its own read, not the process.
func (o *OpenFolds) fold(ctx context.Context, key foldKey) (pins []FoldPin, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("a manifest broke the parser: %v", p)
		}
	}()
	if key.repository == "" {
		return nil, errors.New("qits-release names no repository for it")
	}
	return o.Reader.FoldPins(ctx, key.project, key.repository, key.sha)
}

// openFolds is the open release requests' folds, over every project the
// inventory knows. Call it before the stored pins are read: a request that is
// released in between is then in one of the two.
func (s Service) openFolds(ctx context.Context, repos []store.MtRepository) ([]openFold, error) {
	if s.Folds == nil {
		return nil, nil
	}
	slugs, err := s.Q.ProjectSlugs(ctx)
	if err != nil {
		return nil, err
	}
	var projects []string
	for _, slug := range slugs {
		projects = append(projects, slug)
	}
	for _, r := range repos {
		// A project no scan has heard of has no slug here: it goes as its row has it.
		if key := strings.TrimSpace(deref(r.Project)); key != "" && slugs.Of(key) == nil {
			projects = append(projects, key)
		}
	}
	slices.Sort(projects)
	return s.Folds.read(ctx, slices.Compact(projects))
}

// foldPins is the internal artifacts folds pin.
func foldPins(folds []openFold) []ArtifactPinDTO {
	var out []ArtifactPinDTO
	for _, f := range folds {
		for _, p := range f.pins {
			if p.Kind != pending.KindInternal || strings.TrimSpace(p.Version) == "" {
				continue
			}
			via := openRequestVia(f.request)
			if p.GitlinkPath != "" {
				via += ", " + gitlinkVia(p.GitlinkPath, p.GitlinkSha)
			}
			out = append(out, ArtifactPinDTO{
				Ecosystem:    p.Ecosystem,
				Name:         p.Name,
				Version:      p.Version,
				Repository:   f.repository,
				ManifestPath: p.ManifestPath,
				Via:          &via,
			})
		}
	}
	return out
}

// foldImages is the external Docker images folds pin.
func foldImages(folds []openFold) []ImagePinDTO {
	var out []ImagePinDTO
	for _, f := range folds {
		for _, p := range f.pins {
			if p.Kind == pending.KindExternal && p.Ecosystem == version.EcosystemDocker &&
				strings.TrimSpace(p.Name) != "" && strings.TrimSpace(p.Version) != "" {
				out = append(out, ImagePinDTO{Name: p.Name, Version: p.Version})
			}
		}
	}
	return out
}

func openRequestVia(qualifiedID string) string {
	return "the open release request " + qualifiedID
}

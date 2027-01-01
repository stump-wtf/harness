// Package provenance records session git provenance: for every working
// directory a harvested session's transcript reports, the origin remote URL
// with its credentials stripped, and every distinct (branch, HEAD) pair the
// directory shows while the session is live. The observer asks for a sample
// as it delivers a session's events and once more as the session goes idle;
// the sampler reads the directory with local, read-only git on its own
// goroutine, so neither the observer's scan nor the stream ever waits on it.
//
// What the sampler writes is governed by SPEC-0007 REQ "Session Git
// Provenance": a pair is authored only when its HEAD first appeared during
// the session, a directory that is not a repository has an empty record, and
// a record outlives its working directory. A directory that is gone, or that
// git cannot read just now, changes nothing: the record stays what the last
// good sample left it. "First HEAD" lives in the store, not here, so the
// measure of authored survives the sampler's own restart.
//
// @joestump-agent 01/01/2027 - Added for stump.wtf/harness#1041.
package provenance

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"charm.land/log/v2"
	agentredact "github.com/stump-wtf/agent-trace/redact"
	"github.com/stump-wtf/agent-trace/tail"

	"github.com/stump-wtf/harness/internal/gitcmd"
	"github.com/stump-wtf/harness/internal/redact"
	"github.com/stump-wtf/harness/internal/store"
)

const (
	// DefaultTimeout bounds one directory's sample: four git commands that
	// read local state take milliseconds, and a repository on a stalled
	// mount must not hold the queue.
	DefaultTimeout = 5 * time.Second
	// DefaultCooldown is the least time between two samples of one
	// directory while a session streams. The observer asks for a sample at
	// every delivery, and a run's stream delivers many items a second; the
	// directory changes far slower than that.
	DefaultCooldown = time.Second
)

// Options configures New.
type Options struct {
	// Store receives the samples. A nil Store records nothing, and Deliver
	// and Idle return at once: a harness daemon without the distill feature
	// pays nothing for the seam.
	Store store.ProvenanceStore
	// Git runs one read-only git command in dir and returns trimmed stdout,
	// with stderr on the error, as gitcmd.OutputEnv does. Nil runs git with
	// the minimal environment below. Tests substitute it.
	Git func(ctx context.Context, dir string, args ...string) (string, error)
	// Timeout bounds one directory's sample (default DefaultTimeout).
	Timeout time.Duration
	// Cooldown is the least time between two non-final samples of one
	// directory, measured on the observer's clock the requests carry
	// (default DefaultCooldown). A request inside the cooldown is dropped,
	// not deferred.
	Cooldown time.Duration
	// Logger receives debug and warning lines (default log.Default()).
	Logger *log.Logger
}

// Stats counts what the sampler did, for the log at shutdown.
type Stats struct {
	// Samples counts directories read, including those found gone.
	Samples uint64
	// Writes counts samples the store took.
	Writes uint64
	// Errors counts reads and writes that failed; nothing was written for
	// them, and the next request for the directory tries again.
	Errors uint64
	// Pending is the number of requests waiting for the worker.
	Pending int
}

// key is one session's working directory: the store's record key.
type key struct {
	harness string
	session string
	workdir string
}

// request is a pending sample of one key. Several deliveries between two
// runs of the worker collapse into one request, timed at the latest.
type request struct {
	adapter string
	at      time.Time
	// final marks the session's last sample, as it goes idle: the store is
	// brought up to date whatever the directory holds, and the sampler
	// forgets the key.
	final bool
}

// observation is what one read of a directory found.
type observation struct {
	origin string
	branch string
	head   string
}

// state is what the worker remembers of a key between samples.
type state struct {
	// recorded is whether the store holds a row for the key.
	recorded bool
	// last is the observation the store was last brought up to.
	last observation
	// failed is whether the last read failed, so the first failure of a
	// run is a warning and the rest are debug lines.
	failed bool
	// lastSampleAt is the time the last sample carried.
	lastSampleAt time.Time
}

// Sampler reads working directories and records what they show.
type Sampler struct {
	opts Options

	mu      sync.Mutex
	pending map[key]*request
	stats   Stats
	busy    bool
	started bool

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}

	// states belongs to the worker goroutine alone.
	states map[key]*state
}

// errGone reports a working directory that no longer exists.
var errGone = errors.New("provenance: working directory is gone")

// New builds a sampler over o.Store. Start runs it.
func New(o Options) *Sampler {
	if o.Git == nil {
		env := gitEnv()
		o.Git = func(ctx context.Context, dir string, args ...string) (string, error) {
			return gitcmd.OutputEnv(ctx, dir, env, args...)
		}
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.Cooldown <= 0 {
		o.Cooldown = DefaultCooldown
	}
	if o.Logger == nil {
		o.Logger = log.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Sampler{
		opts:    o,
		ctx:     ctx,
		pending: make(map[key]*request),
		wake:    make(chan struct{}, 1),
		cancel:  cancel,
		done:    make(chan struct{}),
		states:  make(map[key]*state),
	}
}

// gitEnv is the environment the sampler's git runs with: the user's
// configuration, where safe.directory lives, and nothing inherited that
// could redirect the read (GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE) or turn
// it into a prompt. LC_ALL=C keeps git's messages in the wording read.
func gitEnv() []string {
	env := []string{"LC_ALL=C", "GIT_TERMINAL_PROMPT=0"}
	for _, k := range []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "XDG_CONFIG_HOME"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Start runs the worker goroutine. A second call does nothing.
func (s *Sampler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return
	}
	s.started = true
	go s.run()
}

// Stop cancels the sample in flight and waits for the worker. Requests not
// yet taken are dropped: the daemon is stopping, and the records stand as
// their last samples left them.
func (s *Sampler) Stop() {
	s.cancel()
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.done
	}
}

// Deliver asks for a sample of meta.Cwd, taken as the session's events are
// delivered. It never waits: the sample runs on the worker, and deliveries
// of one directory between two runs collapse into the latest.
func (s *Sampler) Deliver(harness, adapter string, meta tail.SessionMeta, now time.Time) {
	s.enqueue(harness, adapter, meta, now, false)
}

// Idle asks for the session's last sample, as the observer forgets it: the
// record is completed with what the directory holds now.
func (s *Sampler) Idle(harness, adapter string, meta tail.SessionMeta, now time.Time) {
	s.enqueue(harness, adapter, meta, now, true)
}

func (s *Sampler) enqueue(harness, adapter string, meta tail.SessionMeta, now time.Time, final bool) {
	if s == nil || s.opts.Store == nil || harness == "" || meta.ID == "" || meta.Cwd == "" {
		return
	}
	k := key{harness, meta.ID, meta.Cwd}
	s.mu.Lock()
	if r, ok := s.pending[k]; ok {
		r.adapter, r.at = adapter, now
		r.final = r.final || final
	} else {
		s.pending[k] = &request{adapter: adapter, at: now, final: final}
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Stats reports the counters under the lock.
func (s *Sampler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.Pending = len(s.pending)
	return st
}

func (s *Sampler) run() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		for s.drain() {
		}
	}
}

// drain takes every pending request and samples each. It reports whether a
// request arrived meanwhile: the wake channel holds one token, already
// spent, so the loop must not wait on it again before looking.
func (s *Sampler) drain() bool {
	s.mu.Lock()
	keys := make([]key, 0, len(s.pending))
	batch := make([]request, 0, len(s.pending))
	for k, r := range s.pending {
		keys = append(keys, k)
		batch = append(batch, *r)
		delete(s.pending, k)
	}
	s.busy = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}()
	for i, r := range batch {
		if s.ctx.Err() != nil {
			return false
		}
		s.sample(keys[i], r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending) > 0
}

// sample reads k's directory and brings its record up to date.
func (s *Sampler) sample(k key, r request) {
	ctx, cancel := context.WithTimeout(s.ctx, s.opts.Timeout)
	defer cancel()
	st := s.states[k]
	if st == nil {
		st = &state{}
		s.states[k] = st
	}
	if !r.final && !st.lastSampleAt.IsZero() && !r.at.IsZero() && r.at.Sub(st.lastSampleAt) < s.opts.Cooldown {
		return
	}
	st.lastSampleAt = r.at
	s.count(func(c *Stats) { c.Samples++ })

	obs, err := s.read(ctx, k.workdir)
	switch {
	case errors.Is(err, errGone):
		// The record outlives the directory; nothing is added, and nothing
		// is claimed about a directory that can no longer be read.
		s.opts.Logger.Debug("provenance: working directory gone", "session", k.session, "workdir", k.workdir)
		if r.final {
			delete(s.states, k)
		}
		return
	case err != nil:
		s.count(func(c *Stats) { c.Errors++ })
		s.logFailure(st, k, r, err)
		if r.final {
			delete(s.states, k)
		}
		return
	}
	st.failed = false
	if !st.recorded || r.final || obs != st.last {
		if err := s.opts.Store.Record(ctx, store.Sample{
			Harness: k.harness, Session: k.session, Adapter: r.adapter, Workdir: k.workdir,
			Origin: obs.origin, Branch: obs.branch, Head: obs.head, At: r.at,
		}); err != nil {
			if s.ctx.Err() == nil {
				s.count(func(c *Stats) { c.Errors++ })
				s.opts.Logger.Warn("provenance: record failed", "session", k.session, "workdir", k.workdir, "err", agentredact.Redact(err.Error()))
			}
			// The state stays behind, so the next request writes what this one could not.
			return
		}
		s.count(func(c *Stats) { c.Writes++ })
		st.recorded = true
		st.last = obs
	}
	if r.final {
		delete(s.states, k)
	}
}

// logFailure warns of a directory's first failure in a run and keeps the rest
// to the debug log: a repository git will not read fails every scan.
func (s *Sampler) logFailure(st *state, k key, r request, err error) {
	if s.ctx.Err() != nil {
		return
	}
	msg, level := "provenance: read failed", s.opts.Logger.Debug
	if !st.failed || r.final {
		msg, level = "provenance: working directory could not be read; its record is left as it was", s.opts.Logger.Warn
	}
	st.failed = true
	level(msg, "session", k.session, "workdir", k.workdir, "err", agentredact.Redact(err.Error()))
}

func (s *Sampler) count(f func(*Stats)) {
	s.mu.Lock()
	f(&s.stats)
	s.mu.Unlock()
}

// read reports what dir's repository shows: the origin remote with its
// credentials stripped, the branch (empty on a detached HEAD) and HEAD
// (empty when the branch has no commit yet). A directory that is not a
// repository, or a repository with no working tree, is an empty observation,
// not an error: that is the empty record.
func (s *Sampler) read(ctx context.Context, dir string) (observation, error) {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return observation{}, errGone
		}
		return observation{}, err
	}
	inside, err := s.opts.Git(ctx, dir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if isNotARepository(err) {
			return observation{}, nil
		}
		return observation{}, err
	}
	if strings.TrimSpace(inside) != "true" {
		return observation{}, nil
	}
	var obs observation
	// --verify fails with 128 when HEAD names a branch with no commit, and
	// for a repository in any other broken state; both have no HEAD to record.
	if head, err := s.opts.Git(ctx, dir, "rev-parse", "--verify", "HEAD"); err == nil {
		obs.head = strings.TrimSpace(head)
	} else if gitcmd.ExitCode(err) != 128 {
		return observation{}, err
	}
	// symbolic-ref exits 1 on a detached HEAD; any other failure is a read error.
	if branch, err := s.opts.Git(ctx, dir, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
		obs.branch = strings.TrimSpace(branch)
	} else if gitcmd.ExitCode(err) != 1 {
		return observation{}, err
	}
	// remote get-url exits 2 when there is no such remote.
	if origin, err := s.opts.Git(ctx, dir, "remote", "get-url", "origin"); err == nil {
		obs.origin = redact.URL(origin)
	} else if gitcmd.ExitCode(err) != 2 {
		return observation{}, err
	}
	return obs, nil
}

// isNotARepository reports the failure git gives outside any repository.
func isNotARepository(err error) bool {
	return gitcmd.ExitCode(err) == 128 && strings.Contains(err.Error(), "not a git repository")
}

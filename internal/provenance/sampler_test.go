package provenance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/log/v2"
	"github.com/stump-wtf/agent-trace/tail"

	"github.com/stump-wtf/harness/internal/gitcmd"
	"github.com/stump-wtf/harness/internal/store"
)

// memStore is a ProvenanceStore that keeps its samples in memory.
type memStore struct {
	mu      sync.Mutex
	samples []store.Sample
	err     error
}

func (m *memStore) Record(_ context.Context, s store.Sample) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.samples = append(m.samples, s)
	return nil
}

func (m *memStore) Sessions(context.Context) ([]store.Session, error) { return nil, nil }

func (m *memStore) recorded() []store.Sample {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Sample(nil), m.samples...)
}

// newSampler starts a sampler and stops it with the test.
func newSampler(t *testing.T, o Options) *Sampler {
	t.Helper()
	if o.Logger == nil {
		o.Logger = log.New(io.Discard)
	}
	s := New(o)
	s.Start()
	t.Cleanup(s.Stop)
	return s
}

// settled waits until the worker has taken every request and finished it.
func (s *Sampler) settled(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		idle := len(s.pending) == 0 && !s.busy
		s.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sampler did not settle")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func openStore(t *testing.T) store.ProvenanceStore {
	t.Helper()
	s, err := store.Open(context.Background(), store.OpenOptions{Path: filepath.Join(t.TempDir(), store.FileName)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.Provenance()
}

// theRecord returns the one record the store holds.
func theRecord(t *testing.T, p store.ProvenanceStore) store.Session {
	t.Helper()
	got, err := p.Sessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("sessions = %+v, want one", got)
	}
	return got[0]
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitcmd.Output(dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s: %v", strings.Join(args, " "), dir, err)
	}
	return out
}

// newRepo is a clone with a past and a credentialed origin, as an agent's
// working directory would be.
func newRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	commit(t, dir, "base")
	gitRun(t, dir, "remote", "add", "origin", "https://user:secret-token@gitea.example/stump.wtf/harness.git")
	return dir
}

func commit(t *testing.T, dir, msg string) string {
	t.Helper()
	gitRun(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"commit", "-q", "--allow-empty", "-m", msg)
	return gitRun(t, dir, "rev-parse", "HEAD")
}

var start = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// Governing: SPEC-0007 REQ "Session Git Provenance", scenarios "Branch
// changes are all recorded" and "Credentials never enter the record".
func TestSamplerRecordsEveryPairAndMarksOnlyNewHEADsAuthored(t *testing.T) {
	p := openStore(t)
	dir := newRepo(t)
	s := newSampler(t, Options{Store: p})
	meta := tail.SessionMeta{ID: "s1", Cwd: dir}
	deliver := func(at time.Time) {
		s.Deliver("coder", "crush", meta, at)
		s.settled(t)
	}
	base := gitRun(t, dir, "rev-parse", "HEAD")
	deliver(start)
	gitRun(t, dir, "switch", "-q", "-c", "feat/x") // switched, nothing committed yet
	deliver(start.Add(5 * time.Second))
	first := commit(t, dir, "first")
	deliver(start.Add(10 * time.Second))
	second := commit(t, dir, "second")
	deliver(start.Add(15 * time.Second))
	gitRun(t, dir, "switch", "-q", "--detach")
	deliver(start.Add(20 * time.Second))

	got := theRecord(t, p)
	if got.Harness != "coder" || got.Session != "s1" || got.Adapter != "crush" || got.Workdir != dir {
		t.Errorf("record = %+v", got)
	}
	if want := "https://gitea.example/stump.wtf/harness.git"; got.Origin != want {
		t.Errorf("origin = %q, want %q (no user, no token)", got.Origin, want)
	}
	want := []store.Pair{
		{Branch: "main", Head: base, Authored: false, FirstSeenAt: start, LastSeenAt: start},
		{Branch: "feat/x", Head: base, Authored: false, FirstSeenAt: start.Add(5 * time.Second), LastSeenAt: start.Add(5 * time.Second)},
		{Branch: "feat/x", Head: first, Authored: true, FirstSeenAt: start.Add(10 * time.Second), LastSeenAt: start.Add(10 * time.Second)},
		{Branch: "feat/x", Head: second, Authored: true, FirstSeenAt: start.Add(15 * time.Second), LastSeenAt: start.Add(15 * time.Second)},
		{Branch: "", Head: second, Authored: true, FirstSeenAt: start.Add(20 * time.Second), LastSeenAt: start.Add(20 * time.Second)},
	}
	if !reflect.DeepEqual(got.Pairs, want) {
		t.Errorf("pairs = %+v\nwant %+v", got.Pairs, want)
	}
	if !got.FirstSeenAt.Equal(start) || !got.LastSeenAt.Equal(start.Add(20*time.Second)) {
		t.Errorf("first/last seen = %v/%v", got.FirstSeenAt, got.LastSeenAt)
	}
	if st := s.Stats(); st.Samples != 5 || st.Writes != 5 || st.Errors != 0 {
		t.Errorf("stats = %+v, want five samples, five writes, no errors", st)
	}
}

// Governing: SPEC-0007 REQ "Session Git Provenance", scenario "A parked
// branch is not authored", and the idle sample that closes the record.
func TestSamplerLeavesAParkedBranchUnauthoredAndClosesTheRecordAtIdle(t *testing.T) {
	p := openStore(t)
	dir := newRepo(t)
	s := newSampler(t, Options{Store: p})
	meta := tail.SessionMeta{ID: "s1", Cwd: dir}
	base := gitRun(t, dir, "rev-parse", "HEAD")
	for i := 0; i < 3; i++ {
		s.Deliver("coder", "crush", meta, start.Add(time.Duration(i)*time.Minute))
		s.settled(t)
	}
	idle := start.Add(4 * time.Minute)
	s.Idle("coder", "crush", meta, idle)
	s.settled(t)

	got := theRecord(t, p)
	want := []store.Pair{{Branch: "main", Head: base, Authored: false, FirstSeenAt: start, LastSeenAt: idle}}
	if !reflect.DeepEqual(got.Pairs, want) {
		t.Errorf("pairs = %+v, want %+v", got.Pairs, want)
	}
	if !got.LastSeenAt.Equal(idle) {
		t.Errorf("last seen = %v, want the idle sample's time %v", got.LastSeenAt, idle)
	}
	// Only what changed was written: the first sample, and the final one.
	if st := s.Stats(); st.Writes != 2 {
		t.Errorf("writes = %d, want 2", st.Writes)
	}
	// Idle forgets the key; a session rediscovered in the same directory
	// writes again, into the same record.
	s.Deliver("coder", "crush", meta, idle.Add(time.Minute))
	s.settled(t)
	if st := s.Stats(); st.Writes != 3 {
		t.Errorf("writes after rediscovery = %d, want 3", st.Writes)
	}
	if again := theRecord(t, p); !again.LastSeenAt.Equal(idle.Add(time.Minute)) || len(again.Pairs) != 1 {
		t.Errorf("record after rediscovery = %+v", again)
	}
}

// Governing: SPEC-0007 REQ "Session Git Provenance", scenario "Provenance
// survives a deleted worktree".
func TestSamplerKeepsTheRecordAfterTheWorktreeIsDeleted(t *testing.T) {
	p := openStore(t)
	dir := newRepo(t)
	s := newSampler(t, Options{Store: p})
	meta := tail.SessionMeta{ID: "s1", Cwd: dir}
	s.Deliver("coder", "crush", meta, start)
	s.settled(t)
	before := theRecord(t, p)

	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	s.Deliver("coder", "crush", meta, start.Add(time.Minute))
	s.settled(t)
	s.Idle("coder", "crush", meta, start.Add(2*time.Minute))
	s.settled(t)

	if after := theRecord(t, p); !reflect.DeepEqual(after, before) {
		t.Errorf("record changed after its worktree went:\nbefore %+v\nafter  %+v", before, after)
	}
	if st := s.Stats(); st.Writes != 1 || st.Errors != 0 || st.Pending != 0 {
		t.Errorf("stats = %+v, want one write, no errors, nothing pending", st)
	}
}

// Governing: SPEC-0007 REQ "Session Git Provenance": a non-git working
// directory gets an empty record.
func TestSamplerRecordsAnEmptyRecordForADirectoryWithoutAWorkingTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	p := openStore(t)
	s := newSampler(t, Options{Store: p})
	plain := t.TempDir()
	bare := filepath.Join(t.TempDir(), "bare.git")
	gitRun(t, t.TempDir(), "init", "-q", "--bare", bare)
	s.Deliver("coder", "crush", tail.SessionMeta{ID: "plain", Cwd: plain}, start)
	s.Deliver("coder", "crush", tail.SessionMeta{ID: "bare", Cwd: bare}, start)
	s.settled(t)

	got, err := p.Sessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("sessions = %+v, want two", got)
	}
	for _, r := range got {
		if r.Origin != "" || len(r.Pairs) != 0 || r.Workdir == "" {
			t.Errorf("record %s = %+v, want it empty", r.Session, r)
		}
	}
}

// Governing: SPEC-0007 REQ "Database Operation Standards" is beside the
// point here; this is the sampler's own rule: a directory git cannot read
// just now changes nothing, and the first failure of a run is a warning.
func TestSamplerWritesNothingWhenGitCannotReadTheDirectory(t *testing.T) {
	var (
		mu      sync.Mutex
		failing = true
		calls   int
	)
	git := func(ctx context.Context, dir string, args ...string) (string, error) {
		mu.Lock()
		f := failing
		calls++
		mu.Unlock()
		if f {
			// What git says of a repository owned by someone else.
			return "", exitError(t, 128, "fatal: detected dubious ownership in repository at '"+dir+"'")
		}
		return gitcmd.OutputEnv(ctx, dir, nil, args...)
	}
	var logs bytes.Buffer
	mem := &memStore{}
	s := newSampler(t, Options{Store: mem, Git: git, Logger: log.New(&logs)})
	dir := newRepo(t)
	meta := tail.SessionMeta{ID: "s1", Cwd: dir}

	s.Deliver("coder", "crush", meta, start)
	s.settled(t)
	s.Deliver("coder", "crush", meta, start.Add(5*time.Second))
	s.settled(t)
	if got := mem.recorded(); len(got) != 0 {
		t.Errorf("a failed read left a record: %+v", got)
	}
	if st := s.Stats(); st.Errors != 2 || st.Writes != 0 {
		t.Errorf("stats = %+v, want two errors and no writes", st)
	}
	if n := strings.Count(logs.String(), "could not be read"); n != 1 {
		t.Errorf("warnings = %d, want one for the run:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "secret-token") {
		t.Error("a credential reached the log")
	}

	mu.Lock()
	failing = false
	mu.Unlock()
	s.Deliver("coder", "crush", meta, start.Add(time.Minute))
	s.settled(t)
	s.Deliver("coder", "crush", meta, start.Add(2*time.Minute))
	s.settled(t)
	s.Idle("coder", "crush", meta, start.Add(3*time.Minute))
	s.settled(t)
	got := mem.recorded()
	if len(got) != 2 {
		t.Fatalf("samples after recovery = %+v, want the first and the final one", got)
	}
	if !got[0].At.Equal(start.Add(time.Minute)) || !got[1].At.Equal(start.Add(3*time.Minute)) {
		t.Errorf("sample times = %v, %v", got[0].At, got[1].At)
	}
	if got[1].Branch != "main" || got[1].Head == "" || got[1].Origin != "https://gitea.example/stump.wtf/harness.git" {
		t.Errorf("final sample = %+v", got[1])
	}
}

// exitError is an error as exec returns one: the status on the error, the
// message on its stderr line.
func exitError(t *testing.T, code int, msg string) error {
	t.Helper()
	cmd := exec.Command("sh", "-c", `echo "$1" >&2; exit "$2"`, "sh", msg, strconv.Itoa(code))
	return cmd.Run()
}

// A stream delivers many items a second; the directory is sampled at the
// cooldown's pace until the session goes idle, which is always sampled.
func TestSamplerSamplesAStreamAtTheCooldownsPace(t *testing.T) {
	mem := &memStore{}
	s := newSampler(t, Options{Store: mem, Git: fixedGit("main", strings.Repeat("a", 40), "")})
	meta := tail.SessionMeta{ID: "s1", Cwd: t.TempDir()}
	for i := 0; i < 10; i++ {
		s.Deliver("coder", "crush", meta, start.Add(time.Duration(i)*250*time.Millisecond))
		s.settled(t)
	}
	if st := s.Stats(); st.Samples != 3 { // 0 s, 1 s, 2 s
		t.Errorf("samples = %d, want 3 in 2.25 s at a 1 s cooldown: %+v", st.Samples, st.Samples)
	}
	s.Idle("coder", "crush", meta, start.Add(2500*time.Millisecond))
	s.settled(t)
	// An unchanged directory is written once, and once more at idle.
	if got := mem.recorded(); len(got) != 2 || !got[1].At.Equal(start.Add(2500*time.Millisecond)) {
		t.Errorf("samples = %+v, want the first and the idle one", got)
	}
}

// fixedGit answers every command from one observation, as a repository that
// never changes would.
func fixedGit(branch, head, origin string) func(context.Context, string, ...string) (string, error) {
	return func(_ context.Context, _ string, args ...string) (string, error) {
		switch args[0] {
		case "rev-parse":
			if args[1] == "--is-inside-work-tree" {
				return "true", nil
			}
			return head, nil
		case "symbolic-ref":
			return branch, nil
		case "remote":
			return origin, nil
		}
		return "", fmt.Errorf("unexpected command %v", args)
	}
}

// Deliveries between two runs of the worker collapse into one sample each,
// and Deliver never waits for the worker.
func TestDeliverCoalescesAndNeverBlocks(t *testing.T) {
	mem := &memStore{}
	s := New(Options{Store: mem, Logger: log.New(io.Discard)})
	dir := t.TempDir()
	a := tail.SessionMeta{ID: "a", Cwd: dir}
	b := tail.SessionMeta{ID: "b", Cwd: t.TempDir()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10000; i++ {
			s.Deliver("coder", "crush", a, start.Add(time.Duration(i)*time.Second))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Deliver blocked with no worker running")
	}
	s.Deliver("coder", "crush", b, start)
	if st := s.Stats(); st.Pending != 2 {
		t.Fatalf("pending = %d, want one request per directory", st.Pending)
	}
	s.Start()
	t.Cleanup(s.Stop)
	s.settled(t)
	got := mem.recorded()
	if len(got) != 2 {
		t.Fatalf("samples = %d, want 2", len(got))
	}
	for _, sm := range got {
		if sm.Session == "a" && !sm.At.Equal(start.Add(9999*time.Second)) {
			t.Errorf("collapsed sample timed %v, want the latest delivery", sm.At)
		}
	}
}

func TestDeliverWithoutAStoreIsANoOp(t *testing.T) {
	s := New(Options{})
	s.Deliver("coder", "crush", tail.SessionMeta{ID: "s", Cwd: "/w"}, start)
	s.Idle("coder", "crush", tail.SessionMeta{ID: "s", Cwd: "/w"}, start)
	if st := s.Stats(); st.Pending != 0 {
		t.Errorf("pending = %d without a store", st.Pending)
	}
	s.Stop()
}

// The sampler's git sees the directory's own repository, not one the
// daemon's environment points at.
func TestSamplerIgnoresTheInheritedGitEnvironment(t *testing.T) {
	p := openStore(t)
	dir := newRepo(t)
	head := gitRun(t, dir, "rev-parse", "HEAD")
	other := newRepo(t)
	commit(t, other, "elsewhere")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	s := newSampler(t, Options{Store: p})
	s.Deliver("coder", "crush", tail.SessionMeta{ID: "s1", Cwd: dir}, start)
	s.settled(t)
	got := theRecord(t, p)
	if len(got.Pairs) != 1 || got.Pairs[0].Head != head {
		t.Errorf("pairs = %+v, want the directory's own HEAD", got.Pairs)
	}
	if got.Origin != "https://gitea.example/stump.wtf/harness.git" {
		t.Errorf("origin = %q", got.Origin)
	}
}

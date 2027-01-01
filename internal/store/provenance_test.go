package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

var (
	h2 = strings.Repeat("c", 40)
	h3 = strings.Repeat("d", 64) // a SHA-256 repository
)

// samePair compares pairs by instant, not by location: the store reads
// UTC and the table is written in the process's zone.
func samePair(a, b Pair) bool {
	return a.Branch == b.Branch && a.Head == b.Head && a.Authored == b.Authored &&
		a.FirstSeenAt.Equal(b.FirstSeenAt) && a.LastSeenAt.Equal(b.LastSeenAt)
}

func record(t *testing.T, p ProvenanceStore, s Sample) {
	t.Helper()
	if err := p.Record(context.Background(), s); err != nil {
		t.Fatalf("record %+v: %v", s, err)
	}
}

func sessions(t *testing.T, p ProvenanceStore) []Session {
	t.Helper()
	got, err := p.Sessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func openProvenance(t *testing.T) ProvenanceStore {
	t.Helper()
	s := mustOpen(t, t.TempDir()+"/"+FileName, nil)
	t.Cleanup(func() { s.Close() })
	return s.Provenance()
}

// Governing: SPEC-0007 REQ "Session Git Provenance", scenarios "Branch
// changes are all recorded" and "A parked branch is not authored".
func TestRecordMarksAPairAuthoredOnlyWhenItsHEADFirstAppearedDuringTheSession(t *testing.T) {
	p := openProvenance(t)
	ctx := Sample{Harness: "coder", Session: "s1", Adapter: "crush", Workdir: "/w", Origin: "https://gitea.example/stump.wtf/harness.git"}
	record(t, p, Sample{Harness: ctx.Harness, Session: ctx.Session, Adapter: ctx.Adapter, Workdir: ctx.Workdir, Origin: ctx.Origin, Branch: "main", Head: h0, At: time.Unix(1000, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "feat/x", Head: h0, At: time.Unix(1001, 0)}) // switched, not yet committed
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "feat/x", Head: h1, At: time.Unix(1002, 0)}) // first commit
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "feat/x", Head: h2, At: time.Unix(1003, 0)}) // second commit
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "", Head: h3, At: time.Unix(1004, 0)})       // detached

	got := sessions(t, p)
	if len(got) != 1 {
		t.Fatalf("sessions = %d, want 1", len(got))
	}
	s := got[0]
	if s.Origin != ctx.Origin || s.Adapter != "crush" || s.Workdir != "/w" {
		t.Errorf("record = %+v", s)
	}
	if !s.FirstSeenAt.Equal(time.Unix(1000, 0)) || !s.LastSeenAt.Equal(time.Unix(1004, 0)) {
		t.Errorf("first/last seen = %v/%v", s.FirstSeenAt, s.LastSeenAt)
	}
	want := []Pair{
		{Branch: "main", Head: h0, Authored: false, FirstSeenAt: time.Unix(1000, 0), LastSeenAt: time.Unix(1000, 0)},
		{Branch: "feat/x", Head: h0, Authored: false, FirstSeenAt: time.Unix(1001, 0), LastSeenAt: time.Unix(1001, 0)},
		{Branch: "feat/x", Head: h1, Authored: true, FirstSeenAt: time.Unix(1002, 0), LastSeenAt: time.Unix(1002, 0)},
		{Branch: "feat/x", Head: h2, Authored: true, FirstSeenAt: time.Unix(1003, 0), LastSeenAt: time.Unix(1003, 0)},
		{Branch: "", Head: h3, Authored: true, FirstSeenAt: time.Unix(1004, 0), LastSeenAt: time.Unix(1004, 0)},
	}
	if len(s.Pairs) != len(want) {
		t.Fatalf("pairs = %+v, want %d", s.Pairs, len(want))
	}
	for i := range want {
		if !samePair(s.Pairs[i], want[i]) {
			t.Errorf("pair %d = %+v, want %+v", i, s.Pairs[i], want[i])
		}
	}

	// A sample that repeats what is known changes only when it was last seen.
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "feat/x", Head: h2, At: time.Unix(1005, 0)})
	got = sessions(t, p)
	if !got[0].Pairs[3].LastSeenAt.Equal(time.Unix(1005, 0)) || !got[0].Pairs[3].FirstSeenAt.Equal(time.Unix(1003, 0)) {
		t.Errorf("repeated sample: pair = %+v", got[0].Pairs[3])
	}
	if !got[0].LastSeenAt.Equal(time.Unix(1005, 0)) {
		t.Errorf("repeated sample: last seen = %v", got[0].LastSeenAt)
	}
}

// Governing: SPEC-0007 REQ "Session Git Provenance", scenarios "A parked
// branch is not authored" across restarts: the first HEAD a directory showed
// stays the measure of "already there", whatever process samples later.
func TestRecordKeepsTheFirstHEADAcrossSamplesWithNoRecordOfIt(t *testing.T) {
	p := openProvenance(t)
	// The directory's first sample lands before any session is known to
	// have worked there; a parked session on it is never authored.
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "theirs", Head: h0, At: time.Unix(10, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s1", Workdir: "/w", Branch: "theirs", Head: h0, At: time.Unix(20, 0)})
	got := sessions(t, p)
	if len(got[0].Pairs) != 1 || got[0].Pairs[0].Authored {
		t.Errorf("a parked branch's HEAD is recorded as authored: %+v", got[0].Pairs)
	}

	// A second session in the same directory is measured against its own
	// first sample, not the first session's.
	record(t, p, Sample{Harness: "coder", Session: "s2", Workdir: "/w", Branch: "theirs", Head: h1, At: time.Unix(30, 0)})
	got = sessions(t, p)
	if len(got) != 2 {
		t.Fatalf("sessions = %d, want 2", len(got))
	}
	if got[1].Pairs[0].Authored {
		t.Errorf("s2's first HEAD is authored: %+v", got[1].Pairs)
	}

	// A directory with no commits yet records the session and no pair;
	// its first commit later is authored.
	record(t, p, Sample{Harness: "coder", Session: "s3", Workdir: "/unborn", Branch: "main", At: time.Unix(40, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s3", Workdir: "/unborn", Branch: "main", Head: h1, At: time.Unix(41, 0)})
	got = sessions(t, p)
	if len(got) != 3 {
		t.Fatalf("sessions = %d, want 3", len(got))
	}
	if pairs := got[2].Pairs; len(pairs) != 1 || !pairs[0].Authored {
		t.Errorf("the first commit of a repository is not authored: %+v", pairs)
	}
}

// Governing: SPEC-0007 REQ "Session Git Provenance": a non-repository has an
// empty record, and a record outlives its working directory.
func TestRecordHoldsAnEmptyRecordAndOutlivesItsDirectory(t *testing.T) {
	p := openProvenance(t)
	record(t, p, Sample{Harness: "coder", Session: "plain", Workdir: "/plain", At: time.Unix(10, 0)})
	record(t, p, Sample{Harness: "coder", Session: "work", Workdir: "/work", Branch: "main", Head: h0, At: time.Unix(10, 0)})
	// The worktree is removed: the sample that follows reports nothing.
	record(t, p, Sample{Harness: "coder", Session: "work", Workdir: "/work", At: time.Unix(20, 0)})

	got := sessions(t, p)
	if len(got) != 2 {
		t.Fatalf("sessions = %d, want 2", len(got))
	}
	if got[0].Session != "plain" || got[0].Origin != "" || len(got[0].Pairs) != 0 {
		t.Errorf("non-repository record = %+v, want it empty", got[0])
	}
	if got[1].Session != "work" || len(got[1].Pairs) != 1 || got[1].Pairs[0].Head != h0 {
		t.Errorf("record after its directory went = %+v, want its pair kept", got[1])
	}
	if !got[1].LastSeenAt.Equal(time.Unix(20, 0)) {
		t.Errorf("last seen = %v, want the later sample's time", got[1].LastSeenAt)
	}
}

func TestRecordReplacesTheOriginOnlyWithOne(t *testing.T) {
	p := openProvenance(t)
	record(t, p, Sample{Harness: "coder", Session: "s", Workdir: "/w", Branch: "main", Head: h0, At: time.Unix(10, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s", Workdir: "/w", Branch: "main", Head: h1, Origin: "https://gitea.example/o/r.git", At: time.Unix(11, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s", Workdir: "/w", Branch: "main", Head: h1, At: time.Unix(12, 0)})
	record(t, p, Sample{Harness: "coder", Session: "s", Workdir: "/w", Branch: "main", Head: h2, Origin: "git@gitea.example:o/r.git", At: time.Unix(13, 0)})
	if got := sessions(t, p)[0].Origin; got != "git@gitea.example:o/r.git" {
		t.Errorf("origin = %q, want the latest non-empty one", got)
	}
}

func TestRecordRejectsAMalformedHEAD(t *testing.T) {
	p := openProvenance(t)
	for _, head := range []string{"h0", "HEAD", strings.Repeat("g", 40), strings.Repeat("a", 41), strings.ToUpper(h1)} {
		err := p.Record(context.Background(), Sample{Harness: "coder", Session: "s", Workdir: "/w", Head: head, At: time.Unix(10, 0)})
		if err == nil || !strings.Contains(err.Error(), "not a commit id") {
			t.Errorf("HEAD %q: err = %v, want the rejection", head, err)
		}
	}
	if got := sessions(t, p); len(got) != 0 {
		t.Errorf("a rejected sample left a record: %+v", got)
	}
	err := p.Record(context.Background(), Sample{Harness: "coder", Session: "s", At: time.Unix(10, 0)})
	if err == nil {
		t.Error("a sample without a workdir was recorded")
	}
}

// Control-op tests for the distill scan: it answers empty without a store,
// projects every record and pair with RFC 3339 instants, and a store that
// cannot be read is an error, not an empty scan.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; SPEC-0002 REQ "Control
// Operations" (every verb is on the socket).
//
// @joestump-agent 01/01/2027 - Added with `harness distill scan` (harness#1041).
package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/harness/internal/store"
)

type fakeProvenance struct {
	sessions []store.Session
	err      error
}

func (f *fakeProvenance) Sessions(context.Context) ([]store.Session, error) { return f.sessions, f.err }

func TestDistillScanOpAnswersWithoutAStore(t *testing.T) {
	td := newTestDaemon(t, sleeperTOML)
	c := td.dial(t, nil)
	data, err := c.DistillScan()
	if err != nil {
		t.Fatalf("distill_scan: %v", err)
	}
	if data.GeneratedAt == "" || data.Sessions == nil || len(data.Sessions) != 0 {
		t.Fatalf("no store: want a timestamped empty scan, got %+v", data)
	}
}

func TestDistillScanOpProjectsEveryRecord(t *testing.T) {
	at := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeProvenance{sessions: []store.Session{
		{Harness: "coder", Session: "s1", Adapter: "crush", Workdir: "/w", Origin: "https://gitea.example/o/r.git", FirstSeenAt: at, LastSeenAt: at.Add(time.Minute),
			Pairs: []store.Pair{
				{Branch: "main", Head: strings.Repeat("a", 40), FirstSeenAt: at, LastSeenAt: at},
				{Branch: "feat/x", Head: strings.Repeat("b", 40), Authored: true, FirstSeenAt: at.Add(time.Second), LastSeenAt: at.Add(time.Minute)},
			}},
		{Harness: "coder", Session: "plain", Workdir: "/plain", FirstSeenAt: at, LastSeenAt: at},
	}}
	td := newTestDaemon(t, sleeperTOML, func(o *Options) { o.Provenance = src })
	c := td.dial(t, nil)
	data, err := c.DistillScan()
	if err != nil {
		t.Fatalf("distill_scan: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, data.GeneratedAt); err != nil {
		t.Errorf("generated_at %q is not RFC 3339: %v", data.GeneratedAt, err)
	}
	if len(data.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want two records", data.Sessions)
	}
	r := data.Sessions[0]
	if r.Harness != "coder" || r.SessionID != "s1" || r.Adapter != "crush" || r.Workdir != "/w" || r.Origin != "https://gitea.example/o/r.git" ||
		r.FirstSeenAt != "2027-01-01T12:00:00Z" || r.LastSeenAt != "2027-01-01T12:01:00Z" || len(r.Pairs) != 2 {
		t.Errorf("record = %+v", r)
	}
	if p := r.Pairs[1]; p.Branch != "feat/x" || p.Head != strings.Repeat("b", 40) || !p.Authored || p.FirstSeenAt != "2027-01-01T12:00:01Z" {
		t.Errorf("pair = %+v", p)
	}
	if plain := data.Sessions[1]; plain.Origin != "" || plain.Pairs == nil || len(plain.Pairs) != 0 {
		t.Errorf("non-repository record = %+v, want no origin and an empty pair list", plain)
	}
}

func TestDistillScanOpFailsWhenTheStoreCannotBeRead(t *testing.T) {
	src := &fakeProvenance{err: errors.New("disk i/o error")}
	td := newTestDaemon(t, sleeperTOML, func(o *Options) { o.Provenance = src })
	c := td.dial(t, nil)
	if _, err := c.DistillScan(); err == nil || !strings.Contains(err.Error(), "disk i/o error") {
		t.Errorf("err = %v, want the store's failure surfaced", err)
	}
}

package observe

// Provenance hooks — Tests
//
// The observer's part of session git provenance is only to name the moment
// and the directory: a sample at every delivery of a session's events, and a
// final one as the session goes idle. What a sample reads is the sampler's
// (internal/provenance); these tests check the seam, with a recorder.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; SPEC-0007 REQ "Harvest
// Boundary".
//
// @joestump-agent 01/01/2027 - Added with the provenance sampler (harness#1041).
// @review-agent 01/01/2027 - A stream's session is sampled once more as its
// stream ends (stump.wtf/harness#1073).

import (
	"fmt"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/agent-trace/tail"

	"github.com/stump-wtf/harness/internal/core"
	rt "github.com/stump-wtf/harness/internal/runtrace/runtracetest"
)

// recordingProvenance remembers the hooks the observer calls, in order.
type recordingProvenance struct {
	mu    sync.Mutex
	calls []string
}

func (p *recordingProvenance) Deliver(harness, adapter string, meta tail.SessionMeta, at time.Time) {
	p.add("deliver", harness, adapter, meta, at)
}

func (p *recordingProvenance) Idle(harness, adapter string, meta tail.SessionMeta, at time.Time) {
	p.add("idle", harness, adapter, meta, at)
}

func (p *recordingProvenance) add(kind, harness, adapter string, meta tail.SessionMeta, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, fmt.Sprintf("%s %s %s %s %s %d", kind, harness, adapter, meta.ID, meta.Cwd, at.Unix()))
}

func (p *recordingProvenance) recorded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// Governing: SPEC-0007 REQ "Session Git Provenance": sampled at event
// delivery, once more at idle, and not in between.
func TestProvenanceIsSampledAtDeliveryAndAtIdle(t *testing.T) {
	prov := &recordingProvenance{}
	f := newFixture(t, func(o *Options) {
		o.ForgetAfter = time.Hour
		o.Provenance = prov
	})
	f.src.add(core.Harness{Name: "worker", Adapter: "crush", Workdir: f.work, HarvestTrajectory: true}, running(start.Add(-time.Hour)))
	rt.WriteCrushDB(t, f.crushDB(), rt.CrushSession{
		ID: "s", Created: start, Updated: start.Add(10 * time.Second),
		Messages: crushRead("early", start.Add(10*time.Second)),
	})

	f.tick(start.Add(15 * time.Second))
	rt.AppendCrushMessages(t, f.crushDB(), "s", crushRead("late", start.Add(20*time.Second))...)
	f.tick(start.Add(25 * time.Second))
	f.tick(start.Add(30 * time.Second)) // nothing new: no sample
	f.tick(start.Add(2 * time.Hour))    // forgotten: the final sample

	want := []string{
		fmt.Sprintf("deliver worker crush s %s %d", f.work, start.Add(15*time.Second).Unix()),
		fmt.Sprintf("deliver worker crush s %s %d", f.work, start.Add(25*time.Second).Unix()),
		fmt.Sprintf("idle worker crush s %s %d", f.work, start.Add(2*time.Hour).Unix()),
	}
	if got := prov.recorded(); !equal(got, want) {
		t.Errorf("provenance hooks = %v, want %v", got, want)
	}
}

// Governing: SPEC-0007 REQ "Harvest Boundary": a harness without
// harvest_trajectory contributes nothing, at delivery or at idle.
func TestProvenanceLeavesAHarnessWithoutHarvestAlone(t *testing.T) {
	prov := &recordingProvenance{}
	f := newFixture(t, func(o *Options) {
		o.ForgetAfter = time.Hour
		o.Provenance = prov
	})
	f.src.add(core.Harness{Name: "worker", Adapter: "crush", Workdir: f.work}, running(start.Add(-time.Hour)))
	rt.WriteCrushDB(t, f.crushDB(), rt.CrushSession{
		ID: "s", Created: start, Updated: start.Add(10 * time.Second),
		Messages: crushRead("early", start.Add(10*time.Second)),
	})
	f.tick(start.Add(15 * time.Second))
	f.tick(start.Add(2 * time.Hour))
	if got := prov.recorded(); len(got) != 0 {
		t.Errorf("provenance hooks = %v, want none", got)
	}
	// With no seam at all the observer still delivers.
	if st := f.obs.Stats(); st.Delivered != 1 {
		t.Errorf("Delivered = %d, want 1", st.Delivered)
	}
}

// A transcript deleted under the observer is the session's end: the final
// sample is taken before the session is dropped.
func TestProvenanceTakesTheFinalSampleWhenTheTranscriptIsDeleted(t *testing.T) {
	fa := &fakeAdapter{kind: tail.HarnessClaudeCode, id: "cc-1"}
	prov := &recordingProvenance{}
	f := newFixture(t, func(o *Options) {
		o.Sources = fa.sources(true)
		o.Provenance = prov
	})
	fa.cwd = f.work
	f.src.add(core.Harness{Name: "claude", Adapter: "claude-code", Workdir: f.work, HarvestTrajectory: true}, running(start.Add(-time.Hour)))
	fa.append(start, fakeItem{tool: "Bash"})
	f.tick(start.Add(time.Second)) // the baseline read consumes what was there in silence
	fa.append(start.Add(2*time.Second), fakeItem{tool: "Grep"})
	f.tick(start.Add(2 * time.Second)) // what the store gained is live: delivered

	fa.mu.Lock()
	fa.parseErr = fmt.Errorf("open transcript: %w", fs.ErrNotExist)
	fa.mu.Unlock()
	f.tick(start.Add(3 * time.Second))
	want := []string{
		fmt.Sprintf("deliver claude claude-code cc-1 %s %d", f.work, start.Add(2*time.Second).Unix()),
		fmt.Sprintf("idle claude claude-code cc-1 %s %d", f.work, start.Add(3*time.Second).Unix()),
	}
	if got := prov.recorded(); !equal(got, want) {
		t.Errorf("provenance hooks = %v, want %v", got, want)
	}
}

// A stream is a delivery too, and its session is sampled in the workdir the
// supervisor started the run in: at the delivery, and at the stream's end.
func TestProvenanceIsSampledFromAStreamInTheRunsWorkdir(t *testing.T) {
	prov := &recordingProvenance{}
	ps := newFakeStream()
	f := newFixture(t, func(o *Options) {
		o.Provenance = prov
		o.StreamParser = func(h core.Harness) tail.StreamParser {
			if h.Adapter != "claude-code" {
				return nil
			}
			return ps
		}
	})
	f.src.add(core.Harness{Name: "claude", Adapter: "claude-code", Workdir: f.work, HarvestTrajectory: true}, running(f.clock.Now()))

	sink := f.obs.OpenStream("claude", 7)
	sink.Line("meta cc-live-1")
	waitClaimed(t, f.obs, "claude-code/cc-live-1")
	sink.Line("tool Read")
	sink.Close()
	waitStreamed(t, f.obs)

	want := []string{
		fmt.Sprintf("deliver claude claude-code cc-live-1 %s %d", f.work, start.Unix()),
		fmt.Sprintf("idle claude claude-code cc-live-1 %s %d", f.work, start.Unix()),
	}
	if got := prov.recorded(); !equal(got, want) {
		t.Errorf("provenance hooks = %v, want %v", got, want)
	}
}

// Governing: SPEC-0007 REQ "Harvest Boundary": a harness without
// harvest_trajectory contributes nothing from a stream either — neither at
// the delivery nor, once it ends, as an idle sample.
func TestProvenanceLeavesAStreamFromAHarnessWithoutHarvestAlone(t *testing.T) {
	prov := &recordingProvenance{}
	ps := newFakeStream()
	f := newFixture(t, func(o *Options) {
		o.Provenance = prov
		o.StreamParser = func(h core.Harness) tail.StreamParser {
			if h.Adapter != "claude-code" {
				return nil
			}
			return ps
		}
	})
	f.src.add(core.Harness{Name: "claude", Adapter: "claude-code", Workdir: f.work}, running(f.clock.Now()))

	sink := f.obs.OpenStream("claude", 7)
	sink.Line("meta cc-live-1")
	waitClaimed(t, f.obs, "claude-code/cc-live-1")
	sink.Line("tool Read")
	sink.Close()
	waitStreamed(t, f.obs)

	if got := prov.recorded(); len(got) != 0 {
		t.Errorf("provenance hooks = %v, want none", got)
	}
	// The stream itself is still delivered.
	if st := f.obs.Stats(); st.StreamItems != 1 {
		t.Errorf("StreamItems = %d, want 1", st.StreamItems)
	}
}

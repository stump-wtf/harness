package main

// Distill Verb — Tests
//
// The sampler, the store and the op each have their own tests. What they
// cannot show is the whole of it in one daemon, started the way an operator
// starts one: that a harness which opted into harvest has its session's
// working directory read by local git as the observer delivers the session,
// that a commit made during the session is the authored pair, that the
// origin's credentials reach neither the record nor the terminal nor the
// daemon's log, and that `harness distill scan --json` prints all of it while
// a harness that did not opt in contributes nothing.
//
// Governing: SPEC-0007 REQ "Session Git Provenance"; SPEC-0007 REQ "Harvest
// Boundary"; stump.wtf/harness#1041.
//
// @joestump-agent 01/01/2027 - Added with `harness distill scan` (harness#1041).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/xpty"

	"github.com/stump-wtf/harness/internal/observe"
	"github.com/stump-wtf/harness/internal/protocol"
	rt "github.com/stump-wtf/harness/internal/runtrace/runtracetest"
	"github.com/stump-wtf/harness/internal/store"
	"github.com/stump-wtf/harness/internal/testwait"
)

// distillGit runs one git command in dir with no configuration but the
// repository's own, and returns trimmed stdout: the test's global git config
// (a signing key, a hooks path) must not decide whether the commit lands.
func distillGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// distillCommit makes one empty commit on the current branch and returns the
// branch's new HEAD.
func distillCommit(t *testing.T, dir, msg string) string {
	t.Helper()
	distillGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"commit", "-q", "--allow-empty", "-m", msg)
	return distillGit(t, dir, "rev-parse", "HEAD")
}

// distillScan runs `harness distill scan --json` against the daemon on socket
// and decodes its reply, which must not carry the origin's credential.
func distillScan(t *testing.T, bin string, env []string, socket string) protocol.DistillScanData {
	t.Helper()
	var data protocol.DistillScanData
	out, _, code := runCLIStdout(t, bin, env, "--socket", socket, "distill", "scan", "--json")
	if code != 0 {
		t.Fatalf("distill scan --json exited %d\n%s", code, out)
	}
	if strings.Contains(out, distillCredential) {
		t.Errorf("distill scan --json printed the origin's credential:\n%s", out)
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		t.Fatalf("distill scan --json: %v\n%s", err, out)
	}
	if _, err := time.Parse(time.RFC3339, data.GeneratedAt); err != nil {
		t.Errorf("generated_at = %q: %v", data.GeneratedAt, err)
	}
	return data
}

// distillRecord finds the record of one session, if the daemon has one.
func distillRecord(data protocol.DistillScanData, harness, session string) (protocol.ProvenanceRecord, bool) {
	for _, r := range data.Sessions {
		if r.Harness == harness && r.SessionID == session {
			return r, true
		}
	}
	return protocol.ProvenanceRecord{}, false
}

// distillPair finds a record's pair for one branch.
func distillPair(r protocol.ProvenanceRecord, branch string) (protocol.ProvenancePair, bool) {
	for _, p := range r.Pairs {
		if p.Branch == branch {
			return p, true
		}
	}
	return protocol.ProvenancePair{}, false
}

// distillCredential is the userinfo of the origin the repository carries: it
// must appear nowhere the daemon writes.
const distillCredential = "secret-token"

// distillColumns are the table's headers, in order.
var distillColumns = []string{"HARNESS", "SESSION", "WORKDIR", "BRANCH", "HEAD", "AUTHORED", "ORIGIN"}

// distillTable runs `harness distill scan` on a terminal and returns what it
// printed with its styling removed: the table is sized after the terminal,
// and a pipe would size it as an 80-column one.
func distillTable(t *testing.T, bin string, env []string, socket string) string {
	t.Helper()
	pty, err := xpty.NewPty(120, 40)
	if err != nil {
		t.Skipf("no PTY available: %v", err)
	}
	defer func() { _ = pty.Close() }()
	cmd := exec.Command(bin, "--socket", socket, "distill", "scan")
	cmd.Env = env
	cmd.Dir = t.TempDir() // no ancestor project file can rescope anything
	if err := pty.Start(cmd); err != nil {
		t.Fatalf("start on pty: %v", err)
	}
	// The terminal is read while the child writes, and the copy ends with the
	// close after the child's exit: this process holds the slave open too.
	var buf bytes.Buffer
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(&buf, pty)
	}()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("distill scan: %v", err)
	}
	_ = pty.Close()
	<-drained
	return strings.ReplaceAll(ansi.Strip(buf.String()), "\r", "")
}

// distillRows reads the table back into its cells, joining a cell that
// wrapped onto continuation lines, so the check is on what the table says
// at any width. Each column starts where its header label does, and a line
// whose first cell is blank continues the row above it.
func distillRows(t *testing.T, table string) [][]string {
	t.Helper()
	lines := strings.Split(table, "\n")
	var header string
	for _, l := range lines {
		if strings.HasPrefix(l, "HARNESS") {
			header = l
		}
	}
	if header == "" {
		t.Fatalf("the table has no header:\n%s", table)
	}
	starts := make([]int, len(distillColumns))
	for i, c := range distillColumns {
		starts[i] = strings.Index(header, c)
		if starts[i] < 0 {
			t.Fatalf("the table has no %s column:\n%s", c, table)
		}
	}
	var rows [][]string
	for _, l := range lines {
		if l == "" || strings.HasPrefix(l, "HARNESS") || strings.Trim(l, "─ ") == "" {
			continue
		}
		cells := make([]string, len(distillColumns))
		for i := range cells {
			end := len(l)
			if i+1 < len(starts) {
				end = min(starts[i+1], len(l))
			}
			cells[i] = strings.TrimSpace(l[min(starts[i], len(l)):end])
		}
		if cells[0] != "" {
			rows = append(rows, cells)
			continue
		}
		if len(rows) == 0 {
			t.Fatalf("the table has a continuation line before any row:\n%s", table)
		}
		for i, c := range cells {
			rows[len(rows)-1][i] += c
		}
	}
	return rows
}

// Governing: SPEC-0007 REQ "Session Git Provenance", scenarios "Branch changes
// are all recorded" and "Credentials never enter the record"; SPEC-0007 REQ
// "Harvest Boundary".
func TestDistillScanPrintsWhatTheDaemonRecorded(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped under -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	bin := buildHarnessBinary(t)
	dir := shortSockDir(t)
	home := filepath.Join(dir, "home")
	work := filepath.Join(dir, "work")   // the harvested harness's workdir: a git repository
	plain := filepath.Join(dir, "plain") // a harness that did not opt into harvest, not a repository
	fakeBin := filepath.Join(dir, "bin")
	for _, d := range []string{home, work, plain, fakeBin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The crush stand-in the adapter spawns: it stays up and writes nothing;
	// the sessions below are planted in the store it would have written.
	if err := os.WriteFile(filepath.Join(fakeBin, "crush"), []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Everything the daemon derives from the environment — its state, logs,
	// store and the socket lookup — stays in the test's directories.
	env := append(os.Environ(),
		"HOME="+home,
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_DATA_HOME=", "CRUSH_GLOBAL_DATA=",
		"XDG_RUNTIME_DIR="+dir, "XDG_STATE_HOME="+dir,
	)

	// The repository the session works in, with a credentialed origin.
	distillGit(t, work, "init", "-q", "-b", "main")
	base := distillCommit(t, work, "base")
	distillGit(t, work, "remote", "add", "origin", "https://user:"+distillCredential+"@gitea.example/stump.wtf/harness.git")

	cfg := fmt.Sprintf(`[harness.coder]
harness = "crush"
workdir = %q
enabled = true
restart = "no"
harvest_trajectory = true

[harness.plain]
harness = "crush"
workdir = %q
enabled = true
restart = "no"
`, work, plain)
	cfgPath := filepath.Join(dir, "harness.toml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "h.sock")
	d := startDaemonProc(t, bin, env, "daemon", "start", "--socket", socket, "--config", cfgPath)
	d.waitReady(t, bin, env, socket)

	// Both harnesses "wrote" a session, dated after the daemon's boot: the
	// observer delivers only what is newer than itself.
	now := time.Now()
	call := rt.ToolCall("c1", "Read", map[string]any{"path": "main.go"})
	rt.WriteCrushDB(t, filepath.Join(work, ".crush", "crush.db"), rt.CrushSession{ID: "live", Created: now, Updated: now,
		Messages: []rt.CrushMessage{
			{Role: "user", At: now, Parts: `[{"type":"text","data":{"text":"go"}}]`},
			{Role: "assistant", At: now, Parts: call},
			{Role: "tool", At: now, Parts: rt.ToolResult("c1", "package main")},
		}})
	rt.WriteCrushDB(t, filepath.Join(plain, ".crush", "crush.db"), rt.CrushSession{ID: "unharvested", Created: now, Updated: now,
		Messages: []rt.CrushMessage{{Role: "assistant", At: now, Parts: call}}})

	// The observer polls every five seconds: the first sample lands within a
	// poll or two of the delivery, and the daemon's store is where ADR-0037
	// puts it, under the state home the test set.
	var first protocol.ProvenanceRecord
	testwait.Until(t, 2*observe.DefaultPollInterval, 250*time.Millisecond, "the session's first sample", func() bool {
		first, _ = distillRecord(distillScan(t, bin, env, socket), "coder", "live")
		return first.Workdir != ""
	})
	if first.Adapter != "crush" || first.Origin != "https://gitea.example/stump.wtf/harness.git" {
		t.Errorf("first record = %+v, want the origin without its credential", first)
	}
	if p, ok := distillPair(first, "main"); !ok || p.Head != base || p.Authored || len(first.Pairs) != 1 {
		t.Errorf("first pairs = %+v, want exactly main@%s, not authored", first.Pairs, base)
	}
	if _, err := os.Stat(filepath.Join(dir, "harness", store.FileName)); err != nil {
		t.Errorf("the daemon's store is not under the state home: %v", err)
	}

	// A new branch and a commit while the session is live, then more of the
	// session: the new HEAD first appeared during it.
	distillGit(t, work, "switch", "-q", "-c", "feat/x")
	head := distillCommit(t, work, "work")
	now = time.Now()
	rt.AppendCrushMessages(t, filepath.Join(work, ".crush", "crush.db"), "live",
		rt.CrushMessage{Role: "assistant", At: now, Parts: rt.ToolCall("c2", "Edit", map[string]any{"path": "main.go"})},
		rt.CrushMessage{Role: "tool", At: now, Parts: rt.ToolResult("c2", "ok")})

	var record protocol.ProvenanceRecord
	testwait.Until(t, 2*observe.DefaultPollInterval, 250*time.Millisecond, "the authored pair", func() bool {
		record, _ = distillRecord(distillScan(t, bin, env, socket), "coder", "live")
		p, ok := distillPair(record, "feat/x")
		return ok && p.Authored && p.Head == head
	})
	if p, ok := distillPair(record, "main"); !ok || p.Authored || len(record.Pairs) != 2 {
		t.Errorf("pairs = %+v, want main@%s kept and not authored", record.Pairs, base)
	}
	// The times are RFC 3339, and the later sample is the later instant.
	seen, err := time.Parse(time.RFC3339, record.LastSeenAt)
	if err != nil {
		t.Errorf("last_seen_at = %q: %v", record.LastSeenAt, err)
	}
	seenFirst, err := time.Parse(time.RFC3339, first.LastSeenAt)
	if err != nil {
		t.Errorf("first record's last_seen_at = %q: %v", first.LastSeenAt, err)
	}
	if !seen.After(seenFirst) {
		t.Errorf("last seen = %s, want it after the first sample's %s", record.LastSeenAt, first.LastSeenAt)
	}

	// The table says the same — one row per pair, authored or not — and
	// carries no credential either.
	table := distillTable(t, bin, env, socket)
	want := [][]string{
		{"coder", "live", work, "main", base[:12], "no", first.Origin},
		{"coder", "live", work, "feat/x", head[:12], "yes", first.Origin},
	}
	got := distillRows(t, table)
	if len(got) != len(want) {
		t.Fatalf("table rows = %v, want %v:\n%s", got, want, table)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("table row %d = %v, want %v:\n%s", i, got[i], want[i], table)
		}
	}
	if strings.Contains(table, distillCredential) {
		t.Errorf("the table printed the origin's credential:\n%s", table)
	}

	// The transcript and its working directory go: the observer takes the
	// session's last sample as it finds the transcript gone, and the record
	// stands as the last good sample left it.
	if err := os.Remove(filepath.Join(work, ".crush", "crush.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(work); err != nil {
		t.Fatal(err)
	}
	time.Sleep(testwait.Budget(t, 2*observe.DefaultPollInterval))
	after := distillScan(t, bin, env, socket)
	if len(after.Sessions) != 1 {
		t.Fatalf("records = %+v, want exactly the harvested session's; a harness without harvest_trajectory contributed", after.Sessions)
	}
	if got := after.Sessions[0]; fmt.Sprint(got) != fmt.Sprint(record) {
		t.Errorf("record changed after its transcript and directory went:\n got %+v\nwant %+v", got, record)
	}
	if out := d.output(); strings.Contains(out, distillCredential) {
		t.Errorf("the daemon's log carries the origin's credential:\n%s", out)
	}
}

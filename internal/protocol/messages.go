package protocol

// Governing: SPEC-0002 REQ "Handshake And Versioning" (HELLO with proto/client/
// daemon versions; same major REQUIRED), REQ "Control Operations" (the JSON
// request/response verbs and structured ERROR), REQ "Event Subscription" (the
// EVENT payloads), and REQ "Attach Session" (ATTACH_OPEN/DATA/RESIZE/CLOSE with
// a session id). ADR-0002 (control mirrors the CLI/TUI verbs 1:1).

import (
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/stump-wtf/harness/internal/modelpin"
)

// ProtoMajor / ProtoMinor are this build's protocol version. The MAJOR must
// match between client and daemon (SPEC-0002 REQ "Handshake And Versioning");
// MINOR is informational (additive changes only).
const (
	ProtoMajor = 1
	// ProtoMinor 1 added the project compose ops (project_up/project_down,
	// SPEC-0004) — additive only.
	// ProtoMinor 2 added the prompt field on ProjectHarness and HarnessInfo
	// (agent one-shot harnesses, ADR-0011) — additive only.
	// ProtoMinor 3 added the model field on ProjectHarness and HarnessInfo
	// (agent model selection, issue #57) — additive only.
	// ProtoMinor 4 added the auto_accept field on ProjectHarness and
	// HarnessInfo (agent unattended mode, issue #58) — additive only.
	// ProtoMinor 5 added AttachViewport and AttachSessions on HarnessInfo
	// (describe-only attach session visibility, issue #183) — additive only.
	// ProtoMinor 6 added Cols/Rows on LogsData so the peek pane replays the
	// tail at the guest's authoritative viewport instead of the pane's — additive
	// only.
	// ProtoMinor 7 added the structured activity view of logs (Events, Since,
	// Until and IncludeAmbiguous on ControlReq; Source, Run, Entries, Excluded
	// and Notices on LogsData) and LastStarted/LastExitAt on HarnessInfo
	// (issues #302, #89) — additive only. A daemon older than 7 ignores Events
	// and answers with the raw Text, which a newer client prints as before.
	// ProtoMinor 8 added scheduled-run visibility (issue #120): the jobs,
	// trigger and runs ops; Run and Limit on ControlReq (Run selects one run
	// of a scheduled harness for logs); JobInfo, RunInfo, RunsData and
	// TriggerData; the not_scheduled and unknown_run error codes; and the
	// job_run_started, job_run_finished and job_schedule_changed events with
	// RunID, Trigger, Outcome, ExitCode, DurationMs and NextRunAt on EventMsg
	// — additive only. A daemon older than 8 answers the new ops with
	// unknown_op, and ignores Run, so it returns the harness-wide log.
	//
	// It also records fields that reached the wire earlier without a bump of
	// their own, so this list is complete rather than silently short. On
	// HarnessInfo: Adapter, Workdir, PromptFile, MaxTurns, Quiet, Project,
	// Schedule and NextRun. On DaemonInfo: ProfileResolved, DormantAutostart,
	// SshAddr and SshKeys. All additive and omitempty, so no reader broke; they
	// simply shipped under whatever minor was current.
	//
	// ProtoMinor 9 added Args on HarnessInfo (issue #330): the harness's
	// configured argv, which carries the flag naming a crush instance's
	// session store (--data-dir). A client correlating sessions to harnesses
	// needs it to tell apart several harnesses sharing one working directory,
	// where the store is the only thing that differs — additive only. A daemon
	// older than 9 omits it, and correlation infers the store from the workdir
	// as it did before.
	//
	// ProtoMinor 10 added the operating-hours visibility projection (ADR-0019,
	// SPEC-0012 REQ "Operating Hours Visibility"): OperatingHours, InHours,
	// HoursNext, Held, ClosingUntil, HoursShutdown and LeaseUntil on
	// HarnessInfo, and the harness_hours_changed event with InHours and
	// HoursNext on EventMsg — additive only. It also records For on
	// ControlReq (SPEC-0012 REQ "After-Hours Lease"), which reached the wire
	// under #396 without a minor bump of its own — the same catch-up this
	// list already did for ProtoMinor 8's fields above. A daemon older than
	// 10 omits every field above and never sends the event; a client older
	// than 10 ignores them, exactly like any other unknown field.
	// ProtoMinor 11 added event triggers (ADR-0021 / SPEC-0014): Event on
	// ControlReq (an event envelope supplied to trigger), Source and EventID
	// on RunInfo, the trigger values "channel" and "webhook", and the
	// invalid_event error code — additive only. A daemon older than 11
	// answers not_scheduled for a harness whose only firing source is an
	// event, and ignores Event, so `trigger --event` against one silently
	// starts a run with no event; the client refuses the flag rather than
	// letting that happen (see client.TriggerWithEvent).
	// ProtoMinor 12 added the command harness kind (ADR-0023 / SPEC-0017
	// REQ-2, REQ-14, REQ-16): the "command" value of the harness enum, and
	// Argv on ProjectHarness and HarnessInfo — additive only. A daemon older
	// than 12 refuses a project_up or scratchpad definition naming "command"
	// as an unknown harness kind, so the new field is never silently dropped
	// into a harness that runs something else.
	// ProtoMinor 18 added the pi and omp harness kinds and the command
	// harness's transcripts binding (SPEC-0017 REQ-4, REQ-13): the "pi" and
	// "omp" values of the harness enum, and Transcripts on ProjectHarness and
	// HarnessInfo — additive only. A daemon older than 18 refuses a
	// definition naming "pi" or "omp" as an unknown kind; one that drops
	// Transcripts runs the same argv, unobserved.
	// ProtoMinor 19 added the run ledger query (SPEC-0022 REQ-14, REQ-15):
	// Names, Outcomes, Triggers and BeforeSeq on ControlReq for the runs op,
	// OldestSeq on RunsData, and the SPEC-0022 REQ-4 record fields on RunInfo
	// — additive only. A request carrying only Name and Limit is answered as
	// before.
	// ProtoMinor 20 added NoAgentActivity on LogsData (issue #825): a run
	// window that carried no attributable agent session is flagged so the
	// dashboard's preview falls back to the formatted live stream instead of
	// showing an activity view that is only notices. Additive only — an
	// older daemon omits it, and the client keeps the activity view, the
	// behaviour it has always had. (Renumbered from 19 after #695 landed
	// 19 first.)
	// ProtoMinor 21 added stuck-prompt observability (issue #735; ADR-0040):
	// the capture op with its CaptureData reply and the no_screen error code,
	// and Waiting/WaitingFor/IdleMs on HarnessInfo — additive only. A daemon
	// older than 21 answers capture with unknown_op and omits the Waiting
	// fields, which a client reads as "not waiting", exactly like any other
	// unknown field. (16 through 20 were taken on main while this branch was
	// in flight; renumbered here during the merge.)
	// ProtoMinor 23 added Skills on HarnessInfo (issue #75; SPEC-0006): the
	// resolved skill set with its shadow map, additive only — an older
	// daemon omits it and describe simply shows no skill rows.
	// ProtoMinor 22 added PackageKeys on HarnessInfo (issue #815;
	// ADR-0044): additive only — an older daemon omits it, so describe
	// shows the source without per-key attribution; an older client
	// ignores the unknown field.
	// ProtoMinor 24 replaced Held on HarnessInfo with HoldReasons (ADR-0027,
	// SPEC-0021 REQ-14, REQ-16; issue #468): a harness is held for a set of
	// reasons (hours, quota, budget), and `held` is gone from the wire with
	// no derived field kept — hold_reasons containing "hours" is what it
	// meant. It also added the harness_hold_changed event, with HoldReasons
	// and HoldNext on EventMsg (REQ-19). Not additive for `held`, and kept on
	// a minor anyway (design.md § "Protocol changes"): a client older than 24
	// reads the missing field as false and loses its off-hours label until
	// it is upgraded, nothing worse; a major bump would refuse every older
	// client to save that. A daemon older than 24 sends `held` and no
	// hold_reasons, so a newer client shows a held harness as stopped.
	// ProtoMinor 25 added the admission error codes over_budget, parked and
	// ledger_unavailable, which start, restart, enable and trigger answer
	// when SPEC-0021 REQ-4's admission refuses the start (REQ-21; issue
	// #470), and RunLedger on DaemonInfo (REQ-4, REQ-7: the ledger failures
	// admission met and the record gaps boot found) — additive only. An older
	// client prints an unknown code's message as it prints any error; an
	// older daemon starts an over-budget harness, having no budgets.
	// ProtoMinor 26 added PackageEnv on HarnessInfo (issue #930; SPEC-0026
	// REQ-12): a package-sourced harness's [[env]] declarations, each with
	// whether the daemon's child would see it set — names only, never a
	// value. Additive only: an older daemon omits it, and doctor says the
	// declared variables were not checked rather than passing them.
	// ProtoMinor 27 added Health on HarnessInfo and describe's HealthProbes
	// (issue #960): the health_cmd probe's ok|failing verdict and its last
	// outputs. Additive only: an older daemon omits both, an older client
	// ignores them.
	// ProtoMinor 28 added last_successful_call_at and children on HarnessInfo
	// (issue #958; ADR-0048): the progress timestamp /metrics already exports,
	// and the supervised process's direct children with their age and CPU, so
	// an operator polling the control socket can see a harness blocked for
	// hours inside one tool call. Additive only: an older daemon omits both,
	// and an older client keeps reading `state: running` as health, which is
	// what it reads today.
	// ProtoMinor 29 added OpArmShutdown and ControlReq.Graceful
	// (stump.wtf/harness#871): `harness stop|restart --graceful` and the
	// daemon-wide shutdown drain armed by `harness daemon stop --graceful`.
	// Additive only: an older daemon ignores the Graceful field and answers
	// arm_shutdown with an unknown-op error, which the CLI reports instead of
	// silently stopping; an older client sends neither, and keeps the
	// immediate lifecycle timing it has always had.
	// ProtoMinor 30 added Programs on LogEntry (stump.wtf/harness#913): the
	// executables a shell tool call runs, as agent-trace names them. Additive
	// only: an older daemon omits the field and a newer CLI prints the entry
	// without them; an older client ignores what it does not decode.
	// ProtoMinor 31 added LogDestination on DaemonInfo
	// (stump.wtf/harness#583): the log surface the *running* daemon's own
	// lines land in, so `doctor` and `daemon status` can answer "where does
	// this daemon log" from the process instead of re-deriving it from config
	// or from a file that may be a stale leftover. Additive only: an older
	// daemon leaves it empty, and the CLI then says the daemon did not answer
	// rather than guessing from the filesystem.
	// ProtoMinor 32 added OpDrain and OpUndrain, the ControlReq.Discard,
	// Wait and Timeout fields, and Drain on HarnessInfo
	// (stump.wtf/harness#828): the operator drain gate. Additive only: the
	// drain reason simply joins hold_reasons, which older clients already
	// print as one more string; an older daemon answers the two new ops
	// with unknown_op, which the CLI reports instead of pretending the
	// harness is out of service; an older client ignores the Drain field
	// and still sees the hold on hold_reasons.
	//
	// ProtoMinor 33 added OpDistillScan and DistillScanData, the session
	// git provenance `harness distill scan --json` reads (SPEC-0007 slice 1;
	// stump.wtf/harness#1041). Additive only: a read op with no new request
	// fields; an older daemon answers unknown_op, which the CLI reports as
	// a daemon to restart.
	ProtoMinor = 33
)

// ProtoVersion is the "major.minor" string carried in HELLO.
var ProtoVersion = fmt.Sprintf("%d.%d", ProtoMajor, ProtoMinor)

// ---- HELLO (SPEC-0002 REQ "Handshake And Versioning") --------------------

// Hello is the handshake payload, sent by both sides. A client fills
// ClientVersion + Wants; the daemon replies with DaemonVersion + Capabilities.
type Hello struct {
	ProtoVersion  string   `json:"proto_version"`
	ClientVersion string   `json:"client_version,omitempty"`
	DaemonVersion string   `json:"daemon_version,omitempty"`
	Wants         []string `json:"wants,omitempty"`        // e.g. ["control","events"]
	Capabilities  []string `json:"capabilities,omitempty"` // daemon → client
}

// Major parses the MAJOR component of a "major.minor" proto version string.
func Major(version string) (int, error) {
	var maj, min int
	if _, err := fmt.Sscanf(version, "%d.%d", &maj, &min); err != nil {
		// Tolerate a bare major.
		if _, err2 := fmt.Sscanf(version, "%d", &maj); err2 != nil {
			return 0, fmt.Errorf("protocol: malformed proto version %q", version)
		}
	}
	return maj, nil
}

// ---- Control plane (SPEC-0002 REQ "Control Operations") ------------------

// Op is a control verb. The set mirrors the CLI verbs and the TUI 1:1
// (ADR-0002).
type Op string

const (
	OpList       Op = "list"
	OpDescribe   Op = "describe"
	OpStart      Op = "start"
	OpStop       Op = "stop"
	OpRestart    Op = "restart"
	OpEnable     Op = "enable"
	OpDisable    Op = "disable"
	OpLogs       Op = "logs"
	OpProfiles   Op = "profiles"
	OpUseProfile Op = "use_profile"
	OpReload     Op = "reload"
	OpDaemonInfo Op = "daemon_info"

	// OpArmShutdown arms the daemon-wide graceful turn drain that daemon shutdown
	// then honors before stopping any harness (stump.wtf/harness#871). It is the
	// daemon-wide form of a lifecycle request's Graceful field, and the only way
	// `harness daemon stop --graceful` can say so before sending the SIGTERM that
	// reaches Manager.Close.
	OpArmShutdown Op = "arm_shutdown"

	// Project compose ops. Governing: ADR-0009 (project-scoped compose),
	// SPEC-0004 REQ "Project Control Operations" and REQ "Remove".
	// project_up registers and starts (or reconciles) a project's harnesses
	// under the <project>/<name> namespace; project_down stops and
	// deregisters them; remove stops and deregisters ONE registered harness
	// (the single-member tear-down `harness rm` maps to).
	OpProjectUp   Op = "project_up"
	OpProjectDown Op = "project_down"
	OpRemove      Op = "remove"

	// Scratchpad op. Governing: ADR-0017 (ephemeral scratchpads), SPEC-0011
	// REQ "Control Operation": scratch_run registers and starts ONE ad-hoc
	// harness under a daemon-minted random name with scratch provenance; it
	// is never persisted and dies with the daemon.
	OpScratchRun Op = "scratch_run"

	// Scheduled-run ops. Governing: ADR-0013, SPEC-0008 REQ "Protocol
	// Operations", REQ "Manual Trigger". jobs lists every scheduled harness
	// with its next window and latest run; trigger starts a manual run through
	// the same path a schedule firing takes (so on_overlap applies); runs
	// returns one harness's run history, newest first.
	OpJobs    Op = "jobs"
	OpTrigger Op = "trigger"
	OpRuns    Op = "runs"

	// OpNotifyTest runs the daemon's [notify] hook once with a `test` event
	// and answers with the NotifyDelivery. Governing: SPEC-0003 REQ
	// "Operator Notification".
	OpNotifyTest Op = "notify_test"
	// OpTriggers lists every declared trigger source with its state, its
	// last event and error, its counters and the harnesses it fires.
	// Governing: ADR-0021, SPEC-0014 REQ "Trigger Visibility".
	OpTriggers Op = "triggers"

	// OpSkillsSynced reports which serving clones `harness skills sync`
	// created or fast-forwarded, so the daemon reindexes them (SPEC-0007 REQ
	// "Default-Branch Gate"). OpSkillsStatus returns each skill repo's
	// serving state for `harness doctor`.
	OpSkillsSynced Op = "skills_synced"
	OpSkillsStatus Op = "skills_status"

	// OpCapture renders a harness's current terminal screen without an
	// interactive TTY — the observability half the durable log deliberately
	// does not carry (ADR-0007 as amended for #279 stores scrolled-off rows
	// only). Governing: issue #735; ADR-0040.
	OpCapture Op = "capture"

	// OpDrain arms the operator drain gate on each harness named in Names:
	// no source starts a new run while it is armed, and the run in flight
	// finishes untouched (stump.wtf/harness#828). Discard drops a queued
	// firing instead of holding it for undrain; Wait makes the reply block
	// until every drained harness is idle, bounded by Timeout (a Go
	// duration string; empty means no deadline). OpUndrain clears the gate
	// on each named harness. Additive: a daemon older than 32 answers both
	// with unknown_op.
	OpDrain   Op = "drain"
	OpUndrain Op = "undrain"

	// OpDistillScan returns every recorded session git provenance record
	// (SPEC-0007 REQ "Session Git Provenance"): the origin remote URL with
	// credentials stripped, and each (branch, HEAD) pair a harvested
	// session's working directory showed, for `harness distill scan`.
	OpDistillScan Op = "distill_scan"
)

// ControlReq is a control-plane request. ID correlates the response; Name
// targets a harness (start/stop/restart/describe/logs) or names the project
// (project_up/project_down); Profile targets use_profile; Lines/Follow tune
// logs; Harnesses carries the project definitions for project_up.
type ControlReq struct {
	ID        uint64           `json:"id"`
	Op        Op               `json:"op"`
	Name      string           `json:"name,omitempty"`
	Profile   string           `json:"profile,omitempty"`
	Lines     int              `json:"lines,omitempty"`
	Follow    bool             `json:"follow,omitempty"`
	Harnesses []ProjectHarness `json:"harnesses,omitempty"`

	// Events asks logs for the structured activity view of one run — agent
	// events attributed to the harness, interleaved with lifecycle lines —
	// instead of the raw durable-log tail. Governing: SPEC-0002 REQ "Control
	// Operations", SPEC-0006 REQ "Run Correlation" (#302).
	Events bool `json:"events,omitempty"`
	// Since/Until (RFC 3339) pin the run window Events describes. Unset, the
	// daemon describes the harness's latest run. This is the seam a run
	// selector (`logs --run N`, #120) resolves a run record into.
	Since string `json:"since,omitempty"`
	Until string `json:"until,omitempty"`
	// IncludeAmbiguous adds sessions more than one harness could have
	// written, flagged as ambiguous. Off by default: correlation fails closed.
	IncludeAmbiguous bool `json:"include_ambiguous,omitempty"`

	// Graceful asks stop/restart to wait for the harness's current turn to end
	// before signaling it, bounded by this duration string ("5m"; "0" means the
	// harness's configured shutdown timeout). Empty is today's behavior: signal
	// at once. Governing: SPEC-0012 REQ "Graceful Shutdown" as extended by
	// stump.wtf/harness#871; it is ignored by every other op.
	Graceful string `json:"graceful,omitempty"`

	// Run selects one run of a scheduled harness by run id (issue #120). On
	// logs it scopes the reply to that run: the raw view reads the run's own
	// log, and the events view uses the run record's exact window, overriding
	// Since/Until. Zero means the harness-wide behavior.
	Run int `json:"run,omitempty"`
	// Names carries the skill repo names a skills_synced report covers
	// (SPEC-0007 REQ "Default-Branch Gate"); on the runs op it names the
	// harnesses the query includes (SPEC-0022 REQ-15).
	Names []string `json:"names,omitempty"`
	// Limit caps the records runs returns, newest first. Zero means 20.
	Limit int `json:"limit,omitempty"`
	// Outcomes, Triggers and BeforeSeq, with Since and Until and Names, make
	// the runs op a query across harnesses (SPEC-0022 REQ-15): outcome and
	// trigger values to keep, and the paging cursor, the OldestSeq of the
	// previous page. Limit is 1–1000.
	Outcomes  []string `json:"outcomes,omitempty"`
	Triggers  []string `json:"triggers,omitempty"`
	BeforeSeq uint64   `json:"before_seq,omitempty"`

	// Event is an event envelope supplied to trigger (SPEC-0014 REQ "Manual
	// Trigger With Event"), verbatim as the operator's file held it. It is a
	// RawMessage rather than a decoded struct so the daemon validates one
	// shape, on its side of the wire: a client that decoded and re-encoded it
	// would silently normalize a field the daemon is about to judge, and a
	// replayed file must be judged as it exists on disk.
	Event json.RawMessage `json:"event,omitempty"`

	// For is the optional length of an after-hours lease on start (SPEC-0012
	// REQ "After-Hours Lease"), a Go duration string ("2h30m"). Additive, so
	// old clients are unaffected: a start without it leases nothing unless
	// the target is gated and out of hours, in which case the daemon applies
	// the one-hour default. The daemon rejects a non-positive or unparseable
	// value, and For on an ungated or in-hours harness, with "no lease
	// applies".
	For string `json:"for,omitempty"`

	// Ansi asks capture for the styled ANSI repaint in addition to the plain
	// text (issue #735). Additive; ignored by a daemon older than 21.
	Ansi bool `json:"ansi,omitempty"`

	// Discard, Wait and Timeout tune drain (stump.wtf/harness#828), named
	// harnesses coming from Names. Discard drops a queued firing instead of
	// holding it for undrain; Wait holds the reply until every drained
	// harness is idle, bounded by Timeout (a Go duration string; empty
	// means no deadline). Additive: a drain without them holds queued
	// firings and answers as soon as the gate is armed.
	Discard bool   `json:"discard,omitempty"`
	Wait    bool   `json:"wait,omitempty"`
	Timeout string `json:"timeout,omitempty"`
}

// ProjectHarness is one project-local harness definition carried by a
// project_up request. Fields mirror the [harness.*] schema (SPEC-0004 REQ
// "Project File Schema"); Name is the project-local name — the daemon
// namespaces it to <project>/<name> at registration (SPEC-0004 REQ "Project
// Naming And Namespacing"). Governing: ADR-0009 (project-scoped compose).
type ProjectHarness struct {
	Name string `json:"name"`
	// Harness is the harness-kind enum ("crush", "claude-code", "codex",
	// "pi", "omp", "generic", "command"); required, and re-validated by the
	// daemon. It selects the adapter and the executable (ADR-0011).
	Harness string   `json:"harness,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Argv is a "command" harness's whole process, argv[0] first, carried
	// verbatim and re-validated by the daemon (SPEC-0017 REQ-2, REQ-14).
	// Set only with Harness = "command", which takes no Args.
	Argv []string `json:"argv,omitempty"`
	// Transcripts is a "command" harness's transcript binding (SPEC-0017
	// REQ-4), re-validated by the daemon. Set only with Harness = "command".
	Transcripts string `json:"transcripts,omitempty"`
	// Prompt mirrors the schema's agent one-shot `prompt`: exactly one of
	// harness/prompt defines the argv, and a prompt harness carries empty
	// args — the daemon synthesizes its argv at spawn time (ADR-0011).
	Prompt string `json:"prompt,omitempty"`
	// Model mirrors the schema's agent `model` selection: set only alongside
	// prompt (parse validation enforces it); the daemon folds it into the
	// synthesized argv at spawn (ADR-0011, issue #57).
	Model string `json:"model,omitempty"`
	// ModelPin mirrors the schema's [harness.<name>.model_pin] table. The
	// wire carries it and the daemon re-validates it (SPEC-0020 REQ-18);
	// mutually exclusive with Model, enforced there.
	ModelPin *modelpin.Pin `json:"model_pin,omitempty"`
	// AutoAccept mirrors the schema's agent `auto_accept` unattended mode: set
	// only alongside prompt (parse validation enforces it); the daemon folds
	// the vendor's yolo flag into the synthesized argv at spawn (ADR-0011,
	// issue #58).
	AutoAccept bool `json:"auto_accept,omitempty"`
	// MaxTurns mirrors the schema's agent `max_turns` budget: set only
	// alongside prompt (parse validation enforces it); the daemon folds
	// --max-turns into the synthesized argv at spawn (ADR-0011, issue #59).
	// 0 means unset/unlimited.
	MaxTurns int `json:"max_turns,omitempty"`
	// SPEC-0018 REQ-11: the claude-code one-shot persona keys, additive and
	// omitempty under ProtoMinor 13. Config validation keeps them
	// claude-code-one-shot-only. An older daemon would ignore the unknown
	// fields and run the one-shot WITHOUT its tool and MCP restrictions, so
	// the client refuses to send them to a daemon older than 13.
	SystemPromptFile string   `json:"system_prompt_file,omitempty"`
	MCPConfig        string   `json:"mcp_config,omitempty"`
	AllowedTools     []string `json:"allowed_tools,omitempty"`
	// Quiet mirrors the schema's agent `quiet` headless switch: a *bool so an
	// omitted key (nil = the headless one-shot default) is distinguishable from
	// an explicit false (stream output to an attach). Set only alongside prompt
	// (parse validation enforces it); the daemon folds --quiet into (or out of)
	// the synthesized argv at spawn (ADR-0011, issue #60).
	Quiet *bool `json:"quiet,omitempty"`
	// PromptFile mirrors the schema's `prompt_file`: the PATH to the file
	// holding the instruction, never its contents (ADR-0018). Clients show
	// and round-trip the path; the daemon reads the file at spawn.
	PromptFile string `json:"prompt_file,omitempty"`
	// SPEC-0017 REQ-5/REQ-15: the templated prompt sources, additive and
	// omitempty. prompt_template round-trips verbatim (placeholders intact);
	// prompt_template_file as its PATH, like prompt_file.
	PromptTemplate     string `json:"prompt_template,omitempty"`
	PromptTemplateFile string `json:"prompt_template_file,omitempty"`
	Workdir            string `json:"workdir,omitempty"`
	// EnvFile is the single-path form; a daemon honors it when EnvFiles is
	// absent, so an older client that sends only a string still works.
	EnvFile string `json:"env_file,omitempty"`
	// EnvFiles is the env_file list in order, later file winning a key
	// collision (SPEC-0018 REQ-12). Additive and omitempty: an older daemon
	// ignores it (the client refuses a multi-file list to a daemon older than
	// 14), and an absent list falls back to EnvFile.
	EnvFiles       []string `json:"env_files,omitempty"`
	RestartDelayMs int64    `json:"restart_delay_ms,omitempty"`
	// Restart mirrors the schema's `restart` policy (core.RestartPolicy);
	// empty means the always-restart default, matching an omitted key.
	Restart     string `json:"restart,omitempty"`
	Backend     string `json:"backend,omitempty"`
	Description string `json:"description,omitempty"`
	TmuxSocket  string `json:"tmux_socket,omitempty"`
	// Enabled mirrors the schema's `enabled`: a disabled harness is registered
	// (visible to list/ps) but not started by project_up — the same way the
	// global config's `enabled` gates autostart (SPEC-0004 REQ "Project File
	// Schema": identical field meanings).
	Enabled bool `json:"enabled,omitempty"`
	// ExportTelemetry carries a project file's telemetry opt-OUT (SPEC-0015
	// REQ-2): only false is meaningful. The daemon discards true, so a
	// hand-built client cannot opt a project harness in; the parser already
	// refuses it in the file.
	ExportTelemetry *bool `json:"export_telemetry,omitempty"`
}

// ControlResp is a successful control-plane response. Data holds the op-specific
// JSON payload (a HarnessInfo list for list, etc.).
type ControlResp struct {
	ID   uint64          `json:"id"`
	Op   Op              `json:"op"`
	Data json.RawMessage `json:"data,omitempty"`
}

// SkillRepoStatus is one skill repo's serving state: the default-branch-gate
// result, the indexed skill count, and reindex warnings naming malformed
// files (SPEC-0007 REQ "Default-Branch Gate", REQ "Error Handling Standards").
type SkillRepoStatus struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Detail   string   `json:"detail,omitempty"`
	Skills   int      `json:"skills"`
	Warnings []string `json:"warnings,omitempty"`
}

// SkillsStatusData is the skills_status response.
type SkillsStatusData struct {
	Repos []SkillRepoStatus `json:"repos"`
}

// ---- Distill (SPEC-0007 REQ "Session Git Provenance") ---------------------

// DistillScanData is the distill_scan response: every provenance record the
// daemon's store holds. GeneratedAt is when the daemon answered (RFC 3339).
type DistillScanData struct {
	GeneratedAt string             `json:"generated_at"`
	Sessions    []ProvenanceRecord `json:"sessions"`
}

// ProvenanceRecord is one harvested session's working directory: where the
// repository came from, and every (branch, HEAD) pair the directory showed
// while the session was live. A directory that is not a repository has a
// record with no origin and no pairs; a record outlives its directory.
type ProvenanceRecord struct {
	Harness   string `json:"harness"`
	SessionID string `json:"session_id"`
	Adapter   string `json:"adapter,omitempty"`
	Workdir   string `json:"workdir"`
	// Origin is the origin remote URL with its credentials stripped, empty
	// when the repository has none or the directory is not a repository.
	Origin string `json:"origin,omitempty"`
	// FirstSeenAt and LastSeenAt are when the directory was first and last
	// sampled for this session (RFC 3339).
	FirstSeenAt string           `json:"first_seen_at"`
	LastSeenAt  string           `json:"last_seen_at"`
	Pairs       []ProvenancePair `json:"pairs"`
}

// ProvenancePair is one distinct (branch, HEAD) a session's working
// directory showed. Branch is empty on a detached HEAD. Authored holds only
// when the HEAD first appeared during the session: a branch the session
// was parked on is recorded, not authored.
type ProvenancePair struct {
	Branch      string `json:"branch,omitempty"`
	Head        string `json:"head"`
	Authored    bool   `json:"authored"`
	FirstSeenAt string `json:"first_seen_at"`
	LastSeenAt  string `json:"last_seen_at"`
}

// SkillAttribution is one resolved skill name: where the winning copy
// lives and which tier supplied it, with every shadowed copy enumerable
// (SPEC-0006 REQ "Ordered Merge and Shadowing").
type SkillAttribution struct {
	Name         string   `json:"name"`
	Winner       string   `json:"winner"`
	WinnerSource string   `json:"winner_source"`
	Shadowed     []string `json:"shadowed,omitempty"`
}

// PackageEnvStatus is one [[env]] declaration of a package-sourced
// harness's manifest, with whether the variable is set (non-empty) in the
// environment the daemon would give the harness's child: its env_file list
// layered over the daemon's own environment (SPEC-0026 REQ-12). It carries
// the variable's NAME and never its value (ADR-0038 rule 9).
type PackageEnvStatus struct {
	Name        string `json:"name"`
	Required    bool   `json:"required,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
	Description string `json:"description,omitempty"`
	// Set is true when the child would see a non-empty value.
	Set bool `json:"set"`
	// From names where the winning value comes from: "env_file" or
	// "environment" (the daemon's). Empty when unset.
	From string `json:"from,omitempty"`
}

// HarnessInfo is one harness's state for list/describe (SPEC-0003 fields; the
// glyph is derived client-side from State). It is the JSON projection of a
// supervisor.Snapshot plus the config-derived Cmd/Backend/Description.
type HarnessInfo struct {
	Name          string `json:"name"`
	State         string `json:"state"`
	Enabled       bool   `json:"enabled"`
	RestartCount  int    `json:"restart_count"`
	LastExitCode  int    `json:"last_exit_code"`
	Flapping      bool   `json:"flapping"`
	NextRetryInMs int64  `json:"next_retry_in_ms,omitempty"`
	ConfigChanged bool   `json:"config_changed,omitempty"`
	PID           int    `json:"pid,omitempty"`
	// ScheduleSuppressed marks a scheduled harness whose cron firings an
	// operator's stop is suppressing (stump.wtf/harness#786): `harness
	// stop` pauses the schedule until the next explicit start, so a
	// reported `next run` will not fire. Omitted when false.
	ScheduleSuppressed bool `json:"schedule_suppressed,omitempty"`
	// SessionStalled reports the daemon's session guard finding (issue #347):
	// every recent assistant turn failed with a context-limit error, so the
	// harness is accepting events and answering none of them no matter what
	// state says. SessionRotations counts rotations the guard has performed.
	SessionStalled   bool `json:"session_stalled,omitempty"`
	SessionRotations int  `json:"session_rotations,omitempty"`
	// Health is the health probe's verdict — "ok" or "failing" — empty when
	// the harness configures no health_cmd or no probe has completed yet
	// (issue #960). The probe outputs ride describe's health_probes only.
	Health string `json:"health,omitempty"`
	// Adapter is the harness-kind enum the harness selected ("crush" default).
	Adapter string `json:"adapter,omitempty"`
	// Workdir is the resolved process working directory the supervisor spawns
	// into — the same value it assigns to cmd.Dir, with a leading ~ already
	// expanded. Empty when the harness configured none (it then inherits the
	// daemon's cwd, which identifies nothing).
	//
	// It is on the wire so a client can correlate an agent session transcript
	// back to the harness that produced it: the transcript records the cwd the
	// agent ran in and nothing else that names a harness (ADR-0015 dashboard
	// activity).
	Workdir string `json:"workdir,omitempty"`
	// Args is the harness's configured argv, as spawned. It is on the wire
	// because it carries the flag that names a crush instance's session store
	// (--data-dir): a working directory shared by several harnesses cannot
	// tell them apart, and the store can, so without this a client attributes
	// nothing on a host where the agents all work in one tree (SPEC-0006 REQ
	// "Run Correlation"; issue #330).
	Args []string `json:"args,omitempty"`
	// Argv is a "command" harness's configured argv, exactly as written and
	// as exec'd: `describe` shows it so an operator can see what runs
	// (SPEC-0017 REQ-16).
	Argv []string `json:"argv,omitempty"`
	// Transcripts is a "command" harness's transcript binding (SPEC-0017
	// REQ-4). It is on the wire for the same reason Workdir is: a client
	// correlating a session back to its harness must treat a bound command
	// harness as the agent it names, not as an arbitrary command.
	Transcripts string `json:"transcripts,omitempty"`
	// Source is the harness's agent-package pin reference, when it is
	// defined by an installed package (SPEC-0026 REQ-7). On the wire so the
	// TUI edit form can round-trip it; the TUI never edits it.
	Source string `json:"source,omitempty"`
	// PackageKeys names the effective keys the resolved package's manifest
	// supplied (SPEC-0026 REQ-12), so describe can mark each field as the
	// package's or the operator's own. Empty on daemons older than
	// ProtoMinor 22, where describe shows the source without attribution.
	PackageKeys []string `json:"package_keys,omitempty"`
	// PackageEnv is the package's [[env]] declarations with whether each is
	// satisfied (SPEC-0026 REQ-12; issue #930), so doctor and describe can
	// name a missing variable without the client ever reading the daemon's
	// environment or the harness's env_file. Names only. Nil when the
	// package declares none, and on daemons older than ProtoMinor 26.
	PackageEnv []PackageEnvStatus `json:"package_env,omitempty"`
	// Skills is the harness's resolved skill set with its shadow map
	// (SPEC-0006 REQ "Ordered Merge and Shadowing"): each name's winning
	// source path and every shadowed one. Nil on daemons older than
	// ProtoMinor 23.
	Skills []SkillAttribution `json:"skills,omitempty"`
	// LastStarted / LastExitAt (RFC 3339) bound the harness's latest run, so a
	// client can attribute a session to the harness whose run covers it, not
	// merely to one sharing its workdir (SPEC-0006 REQ "Run Correlation";
	// ADR-0015 chatroom identity). Empty when never started / never exited.
	LastStarted string `json:"last_started,omitempty"`
	LastExitAt  string `json:"last_exit_at,omitempty"`
	// LastIntentAt / LastIntentSource / LastIntentPeer record the harness's
	// last enabled-intent change (issue #835): when it flipped, the path that
	// set it (verb:stop, policy, autostart, ...) and the socket peer, when
	// the platform reported one. Empty when the intent never changed since
	// first boot.
	LastIntentAt     string `json:"last_intent_at,omitempty"`
	LastIntentSource string `json:"last_intent_source,omitempty"`
	LastIntentPeer   string `json:"last_intent_peer,omitempty"`
	// Prompt is the agent one-shot instruction for a prompt harness; the
	// argv is synthesized at spawn from the same adapter (ADR-0011).
	Prompt string `json:"prompt,omitempty"`
	// PromptFile is the PATH to a file holding the instruction, the
	// alternative to an inline Prompt and mutually exclusive with it. The
	// daemon reads the file at spawn, so the contents never travel on the
	// wire — a client shows and round-trips the path (ADR-0018).
	PromptFile string `json:"prompt_file,omitempty"`
	// SPEC-0017 REQ-5/REQ-15: the templated prompt sources, round-tripped
	// verbatim (prompt_template) and as a path (prompt_template_file).
	PromptTemplate     string `json:"prompt_template,omitempty"`
	PromptTemplateFile string `json:"prompt_template_file,omitempty"`
	// Model is the agent model selection for a prompt harness, folded into the
	// synthesized argv at spawn (issue #57). Empty for cmd harnesses.
	Model string `json:"model,omitempty"`
	// ModelPin is a pinned harness's validated pin, projected so an edit of
	// an unrelated field can round-trip the table even when the config file
	// cannot be re-read (SPEC-0020 REQ-18). The form shows it read-only.
	ModelPin *modelpin.Pin `json:"model_pin,omitempty"`
	// AutoAccept is the agent unattended/yolo mode for a prompt harness,
	// folded into the synthesized argv at spawn (issue #58). Always false for
	// cmd harnesses.
	AutoAccept bool `json:"auto_accept,omitempty"`
	// MaxTurns is the agent turn budget for a prompt harness, folded into the
	// synthesized argv at spawn (issue #59). Always 0 for cmd harnesses.
	MaxTurns int `json:"max_turns,omitempty"`
	// SPEC-0018 REQ-11: the claude-code one-shot persona keys, additive and
	// omitempty. Always empty for cmd harnesses.
	SystemPromptFile string   `json:"system_prompt_file,omitempty"`
	MCPConfig        string   `json:"mcp_config,omitempty"`
	AllowedTools     []string `json:"allowed_tools,omitempty"`
	// Quiet is the agent headless switch for a prompt harness, folded into the
	// synthesized argv at spawn (issue #60). Always true for prompt harnesses
	// unless the config set quiet = false.
	Quiet       bool   `json:"quiet,omitempty"`
	Backend     string `json:"backend,omitempty"`
	Description string `json:"description,omitempty"`
	// Project is the harness's provenance: the owning project's name for a
	// project-registered harness (its Name is then "<project>/<local>"), empty
	// for a global-config harness. Lets `down`/`ps` scope correctly (SPEC-0004
	// REQ "Project Naming And Namespacing"; ADR-0009).
	Project string `json:"project,omitempty"`
	// Schedule is the cron expression from config for a daemon-scheduled
	// one-shot harness (ADR-0013; SPEC-0008 REQ "Schedule Key"). Empty for an
	// always-on or purely manual harness.
	Schedule string `json:"schedule,omitempty"`
	// NextRun is when Schedule next fires, RFC 3339 local time. Empty when
	// there is no schedule or the daemon has not resolved a firing time yet.
	NextRun string `json:"next_run,omitempty"`
	// Triggers are the sources that fire this harness, in config order, each
	// with its source's current state (SPEC-0014 REQ "Trigger Visibility").
	// Empty for a harness nothing but a schedule or an operator starts. A
	// harness with Triggers is triggered like one with a Schedule: a listing
	// shows it as such, not as disabled.
	Triggers []TriggerBinding `json:"triggers,omitempty"`

	// Operating-hours projection (ADR-0019, SPEC-0012 REQ "Operating Hours
	// Visibility"). OperatingHours is the raw expression as configured, empty
	// for an ungated harness — the discriminator every other field here is
	// read against. InHours carries no omitempty (like Enabled and
	// Flapping): it defaults false and stays meaningful for an ungated
	// harness (always false), so a client can read it without first
	// checking OperatingHours. The RFC 3339 timestamps below DO omit empty,
	// each only while its condition holds.
	OperatingHours string `json:"operating_hours,omitempty"`
	// InHours reports whether the gate is open now. Meaningful only when
	// OperatingHours is set.
	InHours bool `json:"in_hours"`
	// HoursNext is the next open (out of hours) or close (in hours), RFC
	// 3339. Omitted when OperatingHours covers the entire week — there is no
	// next flip to report.
	HoursNext string `json:"hours_next,omitempty"`
	// HoldReasons is the set of reasons the daemon is holding this harness
	// down for, in canonical order ("drain", "hours", "quota", "budget"), omitted
	// when it is not held, gated or not (ADR-0027, SPEC-0021 REQ-14,
	// REQ-16). It replaces SPEC-0012's `held` boolean outright: a harness
	// held for its operating hours is one whose HoldReasons contains
	// "hours", and no `held` is sent (ProtoMinor 24).
	HoldReasons []string `json:"hold_reasons,omitempty"`
	// Drain is the operator drain gate's surface label
	// (stump.wtf/harness#828, ProtoMinor 32): "draining" while a drained
	// harness still has a run in flight, "drained" once it is idle, empty
	// when nothing drains it. It rides alongside hold_reasons containing
	// "drain" rather than replacing State: SPEC-0003's lifecycle states are
	// untouched, and an older client still reads the hold on hold_reasons.
	Drain string `json:"drain,omitempty"`
	// ClosingUntil is the close deadline, RFC 3339, present only while a
	// graceful close is in progress (SPEC-0012 REQ "Graceful Shutdown") — the
	// close's own deadline (CloseAt + hours_shutdown_timeout), not the window
	// it started from, since a close can outrun the window.
	ClosingUntil string `json:"closing_until,omitempty"`
	// HoursShutdown is the effective close mode ("graceful" or "immediate")
	// for a gated harness. Empty for an ungated one.
	HoursShutdown string `json:"hours_shutdown,omitempty"`
	// LeaseUntil is the after-hours lease end, RFC 3339, present only while a
	// lease is valid (SPEC-0012 REQ "After-Hours Lease").
	LeaseUntil string `json:"lease_until,omitempty"`

	// AttachViewport is the authoritative (smallest-attached-wins) viewport the
	// guest PTY is sized to, "colsxrows" ("80x24"). Present when a Mux exists
	// — i.e. someone has attached, or the supervisor teed output — so "why is
	// my guest 80 columns wide?" is answerable from describe alone (#183).
	// Describe only; list omits it.
	AttachViewport string `json:"attach_viewport,omitempty"`
	// AttachSessions lists every live attach session with the one(s) setting
	// the minimum flagged, so a stale client clamping the PTY for everyone
	// else is visible instead of only discoverable with lsof (#183).
	// Describe only; list omits it.
	AttachSessions []AttachSessionInfo `json:"attach_sessions,omitempty"`

	// Stuck-at-prompt projection (issue #735; ADR-0040). Waiting reports the
	// conjunction that makes "frozen at an unanswerable prompt" distinguishable
	// from "busy and repaint-heavy": the visible screen has not changed in
	// DefaultIdleThreshold AND a known interactive-prompt pattern is on it.
	// It is a projection over the same x/vt screen the attach plane serves, so
	// it exists only for a harness whose output has ever been teed, and only
	// while the lifecycle state is running — state stays truthful about the
	// PROCESS; Waiting is what state says about its GLASS. WaitingFor names the
	// matched pattern ("y/n prompt"), IdleMs the screen's silence in
	// milliseconds. A client older than 21 ignores them.
	Waiting    bool   `json:"waiting"`
	WaitingFor string `json:"waiting_for,omitempty"`
	IdleMs     int64  `json:"idle_ms,omitempty"`

	// Wedged-progress projection (issue #958; ADR-0048). LastSuccessfulCallAt
	// is the instant the harness's agent last made a successful model call —
	// the same value harness_last_successful_call_timestamp exports
	// (ADR-0020), so the control socket and /metrics cannot disagree. State
	// describes the PROCESS; this describes whether anything is happening, and
	// a running harness whose value is hours old is exactly the case #958
	// reports. Empty when this daemon has observed no call from the harness
	// yet, which for a running harness is itself the finding.
	LastSuccessfulCallAt string `json:"last_successful_call_at,omitempty"`
	// Children are the supervised process's direct children while it is
	// running, eldest first (issue #958): the hung grep, the MCP server that
	// never answered. Omitted when the harness is not running or the daemon
	// cannot read the process table — never an empty list claiming none exist.
	Children []ChildProcess `json:"children,omitempty"`

	// HealthProbes is the health probe's last results, oldest first, output
	// tails capped (issue #960). Describe only; list carries Health alone.
	HealthProbes []HealthProbeInfo `json:"health_probes,omitempty"`
}

// ChildProcess is one direct child of a supervised process on the wire
// (issue #958; ADR-0048). Command is the executable name the process table
// reports, never the child's argv: arguments can carry whatever the agent
// passed to them, including secrets, and the name is what names the hung
// operation anyway.
type ChildProcess struct {
	PID     int    `json:"pid"`
	Command string `json:"command,omitempty"`
	// StartedAt is RFC 3339, to the second — accurate to what the process
	// table's elapsed column reports.
	StartedAt string `json:"started_at,omitempty"`
	// CPUMs is the child's cumulative user+system time in milliseconds.
	// StartedAt plus a CPUMs near zero is the wedged child: alive for hours,
	// has done almost nothing.
	CPUMs int64 `json:"cpu_ms,omitempty"`
}

// HealthProbeInfo is one health probe result on the wire (issue #960).
type HealthProbeInfo struct {
	At       string `json:"at"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output,omitempty"`
}

// CaptureData is the capture op response payload (issue #735; ADR-0040).
type CaptureData struct {
	Name string `json:"name"`
	// Text is the visible screen as plain text: one row per line, trailing
	// blank rows trimmed. The default and the sweep-friendly view.
	Text string `json:"text"`
	// Ansi is the same screen as a self-contained ANSI repaint — the bytes an
	// attach client's first frame carries (SPEC-0002 REQ "Attach Session") —
	// present when the request asked for the styled view. A consumer writing
	// it to a terminal reproduces the guest's screen, cursor included.
	Ansi string `json:"ansi,omitempty"`
	// Cols/Rows are the viewport the screen was rendered at.
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
	// IdleMs is how long the screen has gone without PTY bytes.
	IdleMs int64 `json:"idle_ms,omitempty"`
}

// AttachSessionInfo is one live attach session on a harness (#183).
type AttachSessionInfo struct {
	ID uint32 `json:"id"`
	// Mode is "rw" or "ro" (ADR-0008).
	Mode string `json:"mode"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
	// CreatedAt is when the session opened, RFC3339 — the client renders age.
	CreatedAt string `json:"created_at"`
	// SetsMin marks a session whose viewport defines the current
	// smallest-attached-wins minimum on at least one axis.
	SetsMin bool `json:"sets_minimum,omitempty"`
}

// ProfileInfo is one profile for the profiles op.
type ProfileInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Harnesses   []string `json:"harnesses"`
	Autostart   bool     `json:"autostart"`
	Active      bool     `json:"active"`
}

// LogsData is the logs op response payload.
type LogsData struct {
	Name string `json:"name"`
	Text string `json:"text"`
	// Cols/Rows are the harness's authoritative (smallest-attached-wins)
	// viewport — the geometry Text was drawn at. A client that replays the tail
	// through a terminal emulator (the TUI's peek pane) MUST size that emulator
	// to these dimensions and crop, not to its own pane: replaying a 156-column
	// guest into a 90-column emulator wraps every line and lands cursor-
	// addressed content in the wrong cells, which is the same "not 100%x100%"
	// class of bug the attach path fixed by negotiating a size (ADR-0003).
	// Absent (0) when no Mux exists for the harness — nothing has ever teed
	// output for it — or when the daemon predates ProtoMinor 6; the client then
	// falls back to its own geometry, the historical behaviour.
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`

	// Source is LogSourceAgentTrace when the reply is the structured activity
	// view (Run/Entries). Empty means Text is the rendering — a raw request, a
	// daemon older than ProtoMinor 7, or a harness whose adapter records no
	// native trajectory (generic), for which the durable log is the record
	// (ADR-0007).
	Source string `json:"source,omitempty"`
	// Run is the run window the entries describe.
	Run *LogRun `json:"run,omitempty"`
	// Entries is the run's lifecycle and agent activity, oldest first, trimmed
	// to the requested line count.
	Entries []LogEntry `json:"entries,omitempty"`
	// Excluded lists sessions inside the window that more than one harness
	// could have written. They are never attributed (SPEC-0006 REQ "Run
	// Correlation"); listing them keeps the exclusion observable.
	Excluded []LogExclusion `json:"excluded,omitempty"`
	// Notices explain a degraded view: no attributable session, an unreadable
	// store, a run window recovered from the log. With no agent activity the
	// reply carries notices and points at `--raw`; it does NOT carry the
	// durable-log tail in Text (#279, #328 — the tail of a full-screen agent
	// is a screenshot of its idle TUI).
	Notices []string `json:"notices,omitempty"`
	// NoAgentActivity is set when a run window exists but carried no
	// attributable agent session, so the activity view is notices and
	// lifecycle lines only (issue #825). The dashboard's preview falls back
	// to the formatted live stream in that case. A daemon older than
	// ProtoMinor 20 leaves it unset for every reply, which the client reads
	// as "unknown" and keeps the activity view it has always shown.
	NoAgentActivity bool `json:"no_agent_activity,omitempty"`
}

// LogSourceAgentTrace marks a logs reply rendered from agent-trace sessions.
const LogSourceAgentTrace = "agent-trace"

// LogRun is the run window a structured logs reply describes. Times are
// RFC 3339.
type LogRun struct {
	Start string `json:"start"`
	// End is empty while the run is in flight.
	End string `json:"end,omitempty"`
	// ExitCode is set when the run ended with a recorded exit.
	ExitCode *int   `json:"exit_code,omitempty"`
	Adapter  string `json:"adapter,omitempty"`
	Workdir  string `json:"workdir,omitempty"`
}

// Kinds of LogEntry.
const (
	LogEntryLifecycle = "lifecycle"
	LogEntrySession   = "session"
	LogEntryTool      = "tool"
	LogEntryMark      = "mark"
)

// LogEntry is one line of a run's activity.
type LogEntry struct {
	// ID is stable across repeated requests, so a follower prints each entry
	// once.
	ID   string `json:"id"`
	Time string `json:"time"`
	// Kind is one of the LogEntry* constants.
	Kind string `json:"kind"`
	// Action is the lifecycle message ("state", "exited", "flapping"), the
	// classified tool action ("read", "edit", "exec", "search", "verify",
	// "other"), the mark type ("user-message", "error", …) or "session".
	Action  string `json:"action"`
	Tool    string `json:"tool,omitempty"`
	Target  string `json:"target,omitempty"`
	Summary string `json:"summary,omitempty"`
	// Programs lists the executables a shell tool call runs, in the order the
	// command names them, empty for a call that is not a shell. It is a lower
	// bound: agent-trace names only what a static read of the command can
	// name, and never an env assignment (issue #913).
	Programs []string `json:"programs,omitempty"`
	Session  string   `json:"session,omitempty"`
	Error    bool     `json:"error,omitempty"`
	// ErrorExcerpt is the bounded, credential-masked piece of output a failing
	// tool call produced, empty for everything that succeeded. It answers why
	// the call failed, which the action and summary columns cannot.
	ErrorExcerpt string `json:"error_excerpt,omitempty"`
	// Ambiguous marks an entry from an excluded session, present only on an
	// IncludeAmbiguous request.
	Ambiguous bool `json:"ambiguous,omitempty"`
}

// LogExclusion is a session correlation refused to attribute.
type LogExclusion struct {
	Session   string   `json:"session"`
	StartedAt string   `json:"started_at"`
	Claimants []string `json:"claimants"`
}

// ProjectUpData is the project_up response payload: the project's harnesses
// (fully-qualified names) and their fresh states, so the CLI can print its
// one-shot status table (SPEC-0004 REQ "Bring Up"). Governing: ADR-0009.
type ProjectUpData struct {
	Project   string        `json:"project"`
	Harnesses []HarnessInfo `json:"harnesses"`
}

// ProjectDownData is the project_down response payload: the fully-qualified
// harness names that were stopped and deregistered (SPEC-0004 REQ "Tear
// Down"). Governing: ADR-0009.
type ProjectDownData struct {
	Project string   `json:"project"`
	Removed []string `json:"removed"`
}

// RemoveData is the remove response payload: the fully-qualified harness
// name that was stopped and deregistered, and the owning project (SPEC-0004
// REQ "Remove"). Governing: ADR-0009.
type RemoveData struct {
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
}

// ScratchRunData is the scratch_run response payload: the daemon-minted name
// and the scratchpad's fresh state (SPEC-0011 REQ "Control Operation").
// Governing: ADR-0017.
type ScratchRunData struct {
	Name string      `json:"name"`
	Info HarnessInfo `json:"harness"`
}

// RunInfo is one run record of a scheduled harness (SPEC-0008 REQ "Run
// History"). Times are RFC 3339. It carries outcomes, times and exit codes
// only — never environment, prompt or output (ADR-0008).
type RunInfo struct {
	// Harness names the run's harness. Set on every record of a query
	// across harnesses; a single-harness answer names it in RunsData.Name
	// too.
	Harness string `json:"harness,omitempty"`
	RunID   int    `json:"run_id"`
	// Seq is the ledger seq of the record's first line: its order, and the
	// runs op's paging key (SPEC-0022 REQ-15).
	Seq uint64 `json:"seq,omitempty"`
	// Trigger is "schedule", "manual", "catch_up", "channel" or "webhook".
	Trigger string `json:"trigger"`
	// Outcome is "running", "success", "failed", "timed_out", "skipped",
	// "replaced", "missed", "cancelled" or "interrupted".
	Outcome   string `json:"outcome"`
	StartedAt string `json:"started_at"`
	// EndedAt is empty while running, and for a run a crashed daemon left
	// behind, whose real end is unknown.
	EndedAt string `json:"ended_at,omitempty"`
	// DurationMs is set once the run has ended.
	DurationMs int64 `json:"duration_ms,omitempty"`
	// ExitCode is set only when a process was reaped (-1 if signalled).
	ExitCode *int `json:"exit_code,omitempty"`
	// Window is the schedule window the record honors; FirstWindow and
	// Windows describe what a missed record or a catch-up run covers.
	Window      string `json:"window,omitempty"`
	FirstWindow string `json:"first_window,omitempty"`
	Windows     int    `json:"windows,omitempty"`
	// HasLog reports whether the run has a log to read with logs --run.
	HasLog bool `json:"has_log,omitempty"`
	// LogPruned reports a run whose log keep_runs has deleted; its record
	// stays in the run ledger (SPEC-0022 REQ-4, REQ-12).
	LogPruned bool `json:"log_pruned,omitempty"`
	// Reason qualifies the outcome: why a skip started no process (overlap,
	// stopping, outside_hours, template_unresolved), why an interrupted run
	// was (shutdown, daemon_crash). SPEC-0022 REQ-5, SPEC-0017 REQ-11.
	Reason string `json:"reason,omitempty"`
	// TodoID is the Switchboard todo the run worked, when known: an opaque
	// identifier, never a payload (SPEC-0022 REQ-9).
	TodoID string `json:"todo_id,omitempty"`

	// SPEC-0022 REQ-4's record fields, each omitted when it does not apply.
	Kind          string         `json:"kind,omitempty"`
	Attempt       int            `json:"attempt,omitempty"`
	Model         string         `json:"model,omitempty"`
	Models        []RunModel     `json:"models,omitempty"`
	Tokens        *RunTokens     `json:"tokens,omitempty"`
	CostUSD       *float64       `json:"cost_usd,omitempty"`
	CostSource    string         `json:"cost_source,omitempty"`
	ModelCalls    int            `json:"model_calls,omitempty"`
	Errors        map[string]int `json:"errors,omitempty"`
	UsageComplete *bool          `json:"usage_complete,omitempty"`
	Sessions      []RunSession   `json:"sessions,omitempty"`
	TraceURL      string         `json:"trace_url,omitempty"`
	Log           string         `json:"log,omitempty"`
	Override      bool           `json:"override,omitempty"`
	Mismatch      *RunMismatch   `json:"mismatch,omitempty"`
	Coalesced     int            `json:"coalesced,omitempty"`
	Imported      bool           `json:"imported,omitempty"`
	// Source is the trigger source reference behind the run, e.g.
	// "webhook.gitea-pr" (SPEC-0014 REQ "Run Record Fields").
	Source string `json:"source,omitempty"`
	// EventID identifies the event the run carried. An identifier only — a
	// run record carries no byte of an event payload, no header value and no
	// credential (ADR-0008).
	EventID string `json:"event_id,omitempty"`
	// MissingPath names the template path a template_unresolved skip lacked,
	// e.g. "run.source" — a name, never a value (SPEC-0017 REQ-11).
	MissingPath string `json:"missing_path,omitempty"`
}

// RunModel is one served model and provider of a run (SPEC-0022 REQ-4).
type RunModel struct {
	Model        string `json:"model"`
	Provider     string `json:"provider,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
}

// RunTokens are a run's token counts.
type RunTokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

// RunSession is one agent session attributed to a run.
type RunSession struct {
	ID      string `json:"id"`
	Adapter string `json:"adapter,omitempty"`
	TraceID string `json:"trace_id,omitempty"`
}

// RunMismatch is the first mismatching call of a model_mismatch run.
type RunMismatch struct {
	Kind           string `json:"kind"`
	ServedModel    string `json:"served_model,omitempty"`
	ServedProvider string `json:"served_provider,omitempty"`
	At             string `json:"at"`
}

// TriggerBinding is one entry of a harness's `triggers`, with the state of
// the source it names (SPEC-0014 REQ "Trigger Visibility").
type TriggerBinding struct {
	// Source is the reference as configured, e.g. "webhook.gitea-pr".
	Source string `json:"source"`
	// State is the source's state; see TriggerSourceInfo.State. Empty when
	// the daemon reports no state for it (no source manager).
	State string `json:"state,omitempty"`
}

// TriggerRefs returns the source references of bs, in order — the form a
// listing renders.
func TriggerRefs(bs []TriggerBinding) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Source)
	}
	return out
}

// TriggerSourceInfo is one declared trigger source for the triggers op
// (SPEC-0014 REQ "Trigger Visibility").
//
// It carries no credential in any field: header NAMES, never values; a
// channel URL with its query removed; a last error the daemon scrubbed of
// both (REQ "Credential Resolution", REQ "Error Handling Standards").
type TriggerSourceInfo struct {
	// Source is the reference, e.g. "channel.sb".
	Source string `json:"source"`
	// Kind is "channel" or "webhook".
	Kind string `json:"kind"`
	// State is "disabled", "unbound", "connecting", "connected", "backoff",
	// "error", "listening" or "no_listener".
	State string `json:"state"`
	// Since is when State last changed, RFC 3339.
	Since string `json:"since,omitempty"`
	// DownSince is when a channel source left connected (or, never having
	// connected, first tried), RFC 3339. Present only while it is not
	// connected — the answer to "how long has this been down?", which Since
	// cannot give because an outage cycles backoff and connecting.
	DownSince string `json:"down_since,omitempty"`
	// LastEvent is when the source last fired, RFC 3339; empty for never.
	LastEvent string `json:"last_event,omitempty"`
	// Error is why a source is in error or backoff.
	Error string `json:"error,omitempty"`
	// Harnesses are the harnesses the source fires, in config order.
	Harnesses []string `json:"harnesses"`
	// Counters are the per-outcome counts since the daemon started, keyed by
	// REQ "Trigger Metrics"'s outcome: fired, ignored, duplicate,
	// unauthorized, too_large, rate_limited, invalid. Every outcome is
	// present, zeros included.
	Counters map[string]int `json:"counters"`
	// Description is the source table's operator prose.
	Description string `json:"description,omitempty"`

	// URL is a channel source's endpoint with its query and fragment removed.
	URL string `json:"url,omitempty"`
	// Headers are a channel source's header NAMES, sorted. Never values.
	Headers []string `json:"headers,omitempty"`

	// Path is a webhook source's route, "/hooks/<name>".
	Path string `json:"path,omitempty"`
	// Verify is a webhook source's verification scheme.
	Verify string `json:"verify,omitempty"`
	// Events is a webhook source's event allowlist; empty passes every event.
	Events []string `json:"events,omitempty"`
}

// JobInfo is one triggered harness for the jobs op (SPEC-0008 REQ "Protocol
// Operations"; SPEC-0014 REQ "Trigger Visibility"). NextRun is computed
// daemon-side from the live scheduler, so a client renders "in 6h" without
// doing cron math.
type JobInfo struct {
	Name string `json:"name"`
	// Schedule is empty for a harness only trigger sources fire.
	Schedule    string `json:"schedule"`
	Description string `json:"description,omitempty"`
	// State is the harness state, as on HarnessInfo.
	State string `json:"state"`
	// NextRun is RFC 3339; empty when the schedule never fires again, and
	// always for a harness with no schedule.
	NextRun string `json:"next_run,omitempty"`
	// Triggers are the harness's trigger sources, each with its state.
	Triggers []TriggerBinding `json:"triggers,omitempty"`
	CatchUp  bool             `json:"catch_up,omitempty"`
	// TimeoutMs bounds each run; 0 means no limit.
	TimeoutMs int64  `json:"timeout_ms"`
	OnOverlap string `json:"on_overlap"`
	KeepRuns  int    `json:"keep_runs"`
	// Running is the run in flight, if any.
	Running *RunInfo `json:"running,omitempty"`
	// LastRun is the newest finished record, if any — including a decision
	// that started no process (skipped, missed).
	LastRun *RunInfo `json:"last_run,omitempty"`
	// ConsecutiveFailures counts the newest runs that failed or timed out,
	// back to the latest success. Records that pass no verdict on the harness
	// (skipped, missed, replaced, cancelled, interrupted) neither count nor
	// reset it.
	ConsecutiveFailures int `json:"consecutive_failures"`
}

// RunsData is the runs op response payload.
type RunsData struct {
	Name string `json:"name"`
	// Runs is newest first, capped at the request's Limit.
	Runs []RunInfo `json:"runs"`
	// OldestSeq is the Seq of the oldest record returned (0 for none): pass
	// it as BeforeSeq for the next page (SPEC-0022 REQ-15).
	OldestSeq uint64 `json:"oldest_seq,omitempty"`
}

// Trigger decisions.
const (
	// TriggerStarted: the run started a process (on_overlap = "replace" may
	// have stopped a run in flight first).
	TriggerStarted = "started"
	// TriggerQueued: a run is in flight and on_overlap = "queue" is holding
	// this one; it starts when that run ends, under a run id not yet assigned.
	TriggerQueued = "queued"
	// TriggerSkipped: a run is in flight (or the harness is stopping) and the
	// trigger was recorded skipped.
	TriggerSkipped = "skipped"
)

// TriggerData is the trigger op response payload.
type TriggerData struct {
	Name string `json:"name"`
	// Decision is one of the Trigger* constants.
	Decision string `json:"decision"`
	// Run is the started run, or the skipped record; nil when queued.
	Run *RunInfo `json:"run,omitempty"`
}

// DaemonInfo is the daemon_info response payload.
type DaemonInfo struct {
	Version         string `json:"version"`
	ProtoVersion    string `json:"proto_version"`
	PID             int    `json:"pid"`
	UptimeSeconds   int64  `json:"uptime_seconds"`
	Socket          string `json:"socket"`
	Harnesses       int    `json:"harnesses"`
	ActiveProfile   string `json:"active_profile,omitempty"`
	ProfileResolved *bool  `json:"profile_resolved,omitempty"` // #99: false when persisted profile is missing from config
	// DormantAutostart lists harnesses an autostart profile asks for that
	// state.json restored disabled, so the daemon left them down. Empty/absent
	// is healthy. Clients surface it so `autostart = true` next to a harness
	// that never starts is not silent.
	DormantAutostart []string `json:"dormant_autostart,omitempty"`
	// SshAddr is the bind address of the running remote Wish SSH server
	// (ADR-0004), or empty when it is not running. SshKeys is the size of
	// its resolved public-key allowlist. Set by the daemon only when the
	// server actually started (config enabled or --ssh), so a client can
	// distinguish "off" from "enabled but refused to start" (empty
	// allowlist, ADR-0008).
	SshAddr string `json:"ssh_addr,omitempty"`
	SshKeys int    `json:"ssh_keys,omitempty"`
	// WebhookAddr is the bound address of the running webhook listener
	// (SPEC-0014 REQ "Webhook Listener"), empty when none is running; and
	// WebhookTLS whether it serves HTTPS. Reported from what actually bound,
	// like SshAddr, so doctor judges the listener rather than a config the
	// daemon's own flag or environment may have overridden.
	WebhookAddr string `json:"webhook_addr,omitempty"`
	WebhookTLS  bool   `json:"webhook_tls,omitempty"`
	// Notify is the [notify] hook the daemon is running with, nil when none
	// is configured (ProtoMinor 15). Governing: SPEC-0003 REQ "Operator
	// Notification".
	Notify *NotifyInfo `json:"notify,omitempty"`
	// RunLedger is what admission met of the run ledger, nil when it met
	// nothing (ProtoMinor 25): doctor warns on it. Governing: SPEC-0021 REQ-4
	// Scenario "The ledger cannot be written", REQ-7 Scenario "A lost ledger
	// file".
	RunLedger *RunLedgerInfo `json:"run_ledger,omitempty"`
	// LogDestination is where this daemon's own log lines land, as the running
	// process knows it (ProtoMinor 31, stump.wtf/harness#583): the absolute
	// path it opened for `--log-file`, `journal (stderr)` when a service
	// manager owns its stderr, or `stderr`. Empty means the daemon predates
	// the field — never "it logs nowhere". Governing: ADR-0001 (the daemon
	// logs to stderr and lets the service manager own the surface).
	LogDestination string `json:"log_destination,omitempty"`
}

// RunLedgerInfo is what SPEC-0021's admission met of the run ledger.
type RunLedgerInfo struct {
	// Refused counts budgeted starts refused with ledger_unavailable;
	// Unrecorded counts unbudgeted starts that went ahead with their record
	// still queued for retry (REQ-4).
	Refused    int `json:"refused,omitempty"`
	Unrecorded int `json:"unrecorded,omitempty"`
	// LastError is the newest of those failures, and LastAt (RFC 3339) when.
	LastError string `json:"last_error,omitempty"`
	LastAt    string `json:"last_at,omitempty"`
	// Gaps are harnesses whose run records the ledger lost, found at boot
	// (REQ-7): today's counters were rebuilt without them.
	Gaps []RunLedgerGap `json:"gaps,omitempty"`
}

// RunLedgerGap is a run id range a harness's ledger records are missing.
type RunLedgerGap struct {
	Harness      string `json:"harness"`
	FirstMissing int    `json:"first_missing"`
	LastMissing  int    `json:"last_missing"`
}

// NotifyInfo describes the daemon's notify hook. Only argv[0] is reported:
// the rest of the argv is the operator's and may carry anything.
type NotifyInfo struct {
	Command  string          `json:"command"`
	Events   []string        `json:"events"`
	Timeout  string          `json:"timeout"`
	Cooldown string          `json:"cooldown"`
	Last     *NotifyDelivery `json:"last,omitempty"`
}

// NotifyDelivery is one run of the notify hook: the last one in NotifyInfo,
// or the answer to notify_test. Result is ok, error or timeout.
type NotifyDelivery struct {
	Event   string `json:"event"`
	Harness string `json:"harness,omitempty"`
	Result  string `json:"result"`
	Error   string `json:"error,omitempty"`
	// At is when the event happened, RFC 3339.
	At         string `json:"at"`
	DurationMs int64  `json:"duration_ms"`
}

// ---- Structured errors (SPEC-0002 REQ "Control Operations") --------------

// ErrCode is a machine-readable error code the client can branch on; the
// human Message is safe to surface verbatim (SPEC-0002 REQ "Structured
// failure").
type ErrCode string

const (
	// ErrUnknownHarness: a control/attach request named a harness that does
	// not exist.
	ErrUnknownHarness ErrCode = "unknown_harness"
	// ErrUnknownProfile: use_profile named a profile that does not exist.
	ErrUnknownProfile ErrCode = "unknown_profile"
	// ErrVersionMismatch: HELLO proto major differed (REQ "Handshake And
	// Versioning").
	ErrVersionMismatch ErrCode = "version_mismatch"
	// ErrBadRequest: a malformed frame/payload.
	ErrBadRequest ErrCode = "bad_request"
	// ErrUnknownOp: an unrecognized control verb.
	ErrUnknownOp ErrCode = "unknown_op"
	// ErrInternal: the daemon failed to service an otherwise valid request.
	ErrInternal ErrCode = "internal"
	// ErrReload: a reload failed (config parse/validation); the daemon keeps
	// its last-good config (ADR-0006).
	ErrReload ErrCode = "reload_failed"
	// ErrNoSession: an attach frame referenced an unknown session id.
	ErrNoSession ErrCode = "no_session"
	// ErrNoScreen: capture named a harness whose daemon has never teed output,
	// so there is no emulator screen to render (issue #735).
	ErrNoScreen ErrCode = "no_screen"

	// Project compose errors (SPEC-0004 REQ "Project Control Operations";
	// ADR-0009).

	// ErrProjectCollision: project_up named a project that would shadow an
	// existing bare global harness name; nothing was registered (SPEC-0004 REQ
	// "Project Naming And Namespacing").
	ErrProjectCollision ErrCode = "project_collision"
	// ErrUnknownProject: project_down named a project the daemon has no record
	// of; no state changed.
	ErrUnknownProject ErrCode = "unknown_project"
	// ErrInvalidProject: project_up carried an invalid project name or harness
	// definition; nothing was registered.
	ErrInvalidProject ErrCode = "invalid_project"
	// ErrNotRemovable: remove named a harness the daemon does not own outright
	// (a global-config harness, authored in harness.toml) or an unknown name;
	// no state changed (SPEC-0004 REQ "Remove").
	ErrNotRemovable ErrCode = "not_removable"

	// Scheduled-run errors (SPEC-0008 REQ "Protocol Operations").

	// ErrNotScheduled: trigger named a harness that exists but has no
	// schedule. Distinct from unknown_harness so a script can tell a typo from
	// pointing a job verb at a resident harness.
	ErrNotScheduled ErrCode = "not_scheduled"
	// ErrInvalidEvent: trigger was given an --event envelope that is
	// malformed, too large for the harness, or names a source the harness
	// does not bind (SPEC-0014 REQ "Manual Trigger With Event"). Nothing ran.
	ErrInvalidEvent ErrCode = "invalid_event"
	// ErrUnknownRun: a run selector named a run id the harness's history does
	// not hold — never run, or pruned past keep_runs.
	ErrUnknownRun ErrCode = "unknown_run"

	// Admission errors (SPEC-0021 REQ-4, REQ-21): start, restart, enable or
	// trigger asked for a start that admission refused. The message is the
	// refusal's detail ("over budget: 40/40 runs today"). A refused resident
	// is held, its intent recorded; a refused firing is recorded skipped.

	// ErrOverBudget: a daily cap the harness is subject to is spent.
	ErrOverBudget ErrCode = "over_budget"
	// ErrParked: the harness, or its quota group, is parked on an exhausted
	// provider quota.
	ErrParked ErrCode = "parked"
	// ErrLedgerUnavailable: the run ledger could not record the start of a
	// harness subject to a budget, so it was refused rather than run
	// uncounted.
	ErrLedgerUnavailable ErrCode = "ledger_unavailable"
	// ErrDrainTimeout: `drain --wait --timeout D` passed its deadline with
	// a drained harness still running (stump.wtf/harness#828). The gate
	// armed; it just has not drained yet. The CLI exits non-zero on it.
	ErrDrainTimeout ErrCode = "drain_timeout"
)

// ErrorMsg is a structured error frame body. ID echoes the request it answers
// (0 for connection-level errors like a version mismatch).
type ErrorMsg struct {
	ID      uint64  `json:"id,omitempty"`
	Code    ErrCode `json:"code"`
	Message string  `json:"message"`
}

// Error implements error so daemon/client code can pass an ErrorMsg around.
func (e *ErrorMsg) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// ---- Events (SPEC-0002 REQ "Event Subscription") -------------------------

// EventKind names a pushed event. The first three map 1:1 to the supervisor's
// lifecycle events; config_reloaded and profile_changed are daemon-level.
type EventKind string

const (
	EvStateChanged  EventKind = "harness_state_changed"
	EvExited        EventKind = "harness_exited"
	EvFlapping      EventKind = "harness_flapping"
	EvConfigReload  EventKind = "config_reloaded"
	EvProfileChange EventKind = "profile_changed"

	// Scheduled-run events (SPEC-0008 REQ "Lifecycle Events"). A run that
	// starts a process emits job_run_started; every record that becomes final
	// emits job_run_finished, including a decision that started no process
	// (skipped, missed). job_schedule_changed carries a harness's new next
	// window whenever it moves: armed, re-armed by a reload, advanced past a
	// firing, or disarmed (empty NextRunAt).
	EvJobRunStarted      EventKind = "job_run_started"
	EvJobRunFinished     EventKind = "job_run_finished"
	EvJobScheduleChanged EventKind = "job_schedule_changed"

	// EvHoursChanged is emitted when a gated harness's in_hours flips — never
	// on an unchanged tick, so a subscriber sees exactly one event per real
	// transition (SPEC-0012 REQ "Operating Hours Visibility"). Carries InHours
	// and HoursNext (empty when the expression covers the entire week).
	EvHoursChanged EventKind = "harness_hours_changed"

	// EvHoldChanged is emitted whenever a harness's set of hold reasons
	// changes — a reason added or cleared, or every reason dropped by a
	// start or stop (SPEC-0021 REQ-19). Carries HoldReasons (absent once the
	// harness is no longer held) and HoldNext.
	EvHoldChanged EventKind = "harness_hold_changed"

	// EvTriggerSourceChanged is emitted on every trigger source state
	// transition, in order per source (SPEC-0014 REQ "Trigger Visibility").
	// Carries Source, SourceKind, State and, for error and backoff, Error.
	EvTriggerSourceChanged EventKind = "trigger_source_changed"
)

// EventMsg is a pushed EVENT frame body. Only the fields relevant to Kind are
// populated (mirrors supervisor.Event across the wire).
type EventMsg struct {
	Kind          EventKind `json:"kind"`
	Name          string    `json:"name,omitempty"`
	From          string    `json:"from,omitempty"`
	To            string    `json:"to,omitempty"`
	Code          int       `json:"code,omitempty"`
	Restarts      int       `json:"restarts,omitempty"`
	NextRetryInMs int64     `json:"next_retry_in_ms,omitempty"`
	Profile       string    `json:"profile,omitempty"`

	// Job run fields (job_run_started, job_run_finished). ExitCode is a
	// pointer so a clean exit 0 is distinguishable from "no process exited".
	RunID      int    `json:"run_id,omitempty"`
	Trigger    string `json:"trigger,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	// NextRunAt (RFC 3339) is job_schedule_changed's new next window; empty
	// when the harness no longer has one.
	NextRunAt string `json:"next_run_at,omitempty"`

	// harness_hours_changed fields (SPEC-0012 REQ "Operating Hours
	// Visibility"). InHours is the gate's new state; HoursNext (RFC 3339) is
	// the next flip, empty when OperatingHours covers the entire week.
	InHours   bool   `json:"in_hours,omitempty"`
	HoursNext string `json:"hours_next,omitempty"`

	// harness_hold_changed fields (SPEC-0021 REQ-19: `{ name, hold_reasons,
	// next }`). HoldReasons is the new set in canonical order, absent when
	// the harness is no longer held; HoldNext (RFC 3339) is when the hold is
	// next expected to clear, absent when that is unknown.
	HoldReasons []string `json:"hold_reasons,omitempty"`
	HoldNext    string   `json:"next,omitempty"`

	// Source is the trigger source reference: the source that changed on
	// trigger_source_changed, and the source behind the run on job_run_*
	// (SPEC-0014 REQ "Trigger Visibility"). SourceKind, State and Error are
	// trigger_source_changed's. SourceKind is REQ's `kind`, renamed because
	// Kind above already names the event; Error is scrubbed of credentials
	// daemon-side.
	Source     string `json:"source,omitempty"`
	SourceKind string `json:"source_kind,omitempty"`
	State      string `json:"state,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ---- Attach data plane (SPEC-0002 REQ "Attach Session") ------------------

// AttachMode is the attach access mode (ADR-0008 read-only attach).
type AttachMode string

const (
	// AttachRW is a read-write attach: keystrokes reach the PTY.
	AttachRW AttachMode = "rw"
	// AttachRO is a read-only attach: input is discarded, the PTY never sees
	// it (ADR-0008).
	AttachRO AttachMode = "ro"
)

// AttachOpen is the JSON body of an ATTACH_OPEN frame's payload (after the
// 4-byte session id prefix). The client picks the session id so it can run
// several attaches over one connection.
type AttachOpen struct {
	Name string     `json:"name"`
	Cols int        `json:"cols"`
	Rows int        `json:"rows"`
	Mode AttachMode `json:"mode"`
}

// AttachResize is the JSON body of an ATTACH_RESIZE frame's payload (after the
// session id prefix).
type AttachResize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// --- attach payload framing helpers ---
//
// Attach frames are `session_id (uint32 BE) || rest`. For ATTACH_DATA the rest
// is raw terminal bytes; for ATTACH_OPEN/ATTACH_RESIZE it is JSON; for
// ATTACH_CLOSE it is empty.

// EncodeAttach prefixes rest with the 4-byte big-endian session id.
func EncodeAttach(sessionID uint32, rest []byte) []byte {
	out := make([]byte, 4+len(rest))
	binary.BigEndian.PutUint32(out[:4], sessionID)
	copy(out[4:], rest)
	return out
}

// DecodeAttach splits an attach payload into its session id and remaining
// bytes. The returned slice aliases payload.
func DecodeAttach(payload []byte) (sessionID uint32, rest []byte, err error) {
	if len(payload) < 4 {
		return 0, nil, fmt.Errorf("protocol: attach payload %d bytes, need >=4 for session id", len(payload))
	}
	return binary.BigEndian.Uint32(payload[:4]), payload[4:], nil
}

// ---- JSON convenience ----------------------------------------------------

// marshal is a panic-free JSON encode used by the typed writers below.
func marshal(v any) ([]byte, error) { return json.Marshal(v) }

// WriteJSON marshals v and writes it as a single frame of type t.
func (c *Conn) WriteJSON(t Type, v any) error {
	b, err := marshal(v)
	if err != nil {
		return err
	}
	return c.WriteFrame(t, b)
}

// WriteError writes a structured ERROR frame.
func (c *Conn) WriteError(id uint64, code ErrCode, format string, args ...any) error {
	return c.WriteJSON(TypeError, &ErrorMsg{ID: id, Code: code, Message: fmt.Sprintf(format, args...)})
}

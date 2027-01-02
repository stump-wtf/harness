package main

// Governing: ADR-0002 (one long-lived daemon owns all harness state; clients
// are thin) and ADR-0005 (init supervises only the daemon; the daemon
// supervises harnesses). SPEC-0002 (it serves the framed control+attach
// protocol over the local Unix socket). This wires the pieces together in the
// mandated order — NewManager → Restore → Autostart → serve the socket —
// exposing Start/Stop/Restart/Snapshots + Events over the control plane and one
// x/vt emulator + scrollback ring per harness (fed via the Manager ExtraOut
// hook) over the attach data plane.
//
// The daemon is exposed as `harness daemon` (see main.go dispatch). ADR-0005
// specifies the systemd ExecStart as `harness daemon`; the historical
// standalone `harnessd` binary is retired in favour of the single-binary form.

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"charm.land/log/v2"

	"github.com/stump-wtf/harness/internal/attach"
	"github.com/stump-wtf/harness/internal/buildinfo"
	"github.com/stump-wtf/harness/internal/cliui"
	"github.com/stump-wtf/harness/internal/config"
	"github.com/stump-wtf/harness/internal/core"
	"github.com/stump-wtf/harness/internal/daemon"
	"github.com/stump-wtf/harness/internal/ledger"
	"github.com/stump-wtf/harness/internal/loopguard"
	"github.com/stump-wtf/harness/internal/notify"
	"github.com/stump-wtf/harness/internal/observe"
	"github.com/stump-wtf/harness/internal/provenance"
	"github.com/stump-wtf/harness/internal/quota/feed"
	"github.com/stump-wtf/harness/internal/remote"
	"github.com/stump-wtf/harness/internal/runusage"
	"github.com/stump-wtf/harness/internal/scheduler"
	"github.com/stump-wtf/harness/internal/stallguard"
	"github.com/stump-wtf/harness/internal/store"
	"github.com/stump-wtf/harness/internal/supervisor"
	"github.com/stump-wtf/harness/internal/telemetry"
	"github.com/stump-wtf/harness/internal/trigger/source"
)

// daemonAttachRegistry is the attach data plane the daemon actually runs with:
// each harness's scrollback ring bounded by the resolved --scrollback lines and
// --scrollback-bytes budget (ADR-0007). A function, like daemonManagerOptions
// below, so a test can check the limits the daemon builds rather than ones it
// constructs itself.
func daemonAttachRegistry(o daemonOpts) *attach.Registry {
	return attach.NewRegistryLimits(attach.RingLimits{Lines: o.ringLines, Bytes: int(o.ringBytes)})
}

// daemonManagerOptions is the ManagerOptions the daemon actually runs with.
//
// It is a function rather than a literal at the call site so a test can assert
// on the policy THE DAEMON builds, and that distinction is the whole of #315.
// This construction supplied no Policy at all, so every production supervisor
// ran with the zero value — and Policy.normalize fills in every field except
// MaxRestarts, which the supervisor reads as "never give up". A harness that
// failed on every run retried forever instead of parking in `failed`. Every
// test that exercised give-up handed NewManager its own Policy, so nothing
// pointed at this one.
//
// Governing: SPEC-0003 REQ "Backoff Give-Up"; ADR-0005 (capped-exponential
// backoff); issue #315.
func daemonManagerOptions(reg *attach.Registry) supervisor.ManagerOptions {
	return supervisor.ManagerOptions{
		// Restart, backoff, give-up and stop-grace tunables. Without it the
		// give-up branch is unreachable, which is the protection harness.toml's
		// own comments promise: a harness once restarted 6,212 times and
		// exhausted a model provider's weekly quota.
		Policy:      supervisor.DefaultPolicy(),
		ExtraOutFor: reg.WriterFor,
		// Deregistered project harnesses release their Mux so removed projects
		// never leak emulators/scrollback (SPEC-0004 REQ "Tear Down").
		DropExtraOut: reg.Remove,
		// A harness (re)started while a client is attached is spawned into a PTY
		// the size of that client's viewport, not 80×24 (ADR-0003).
		SizeFor: reg.SizeFor,
	}
}

// daemonManagerOptionsFor is daemonManagerOptions plus what the resolved
// daemon settings decide: whether sealed logs are compressed (`[daemon]
// compress_logs`, default true; ADR-0007 as amended). runDaemon builds its
// Manager from exactly this, so TestDaemonCompressesLogsByDefault resolves the
// settings the way a bare `harness daemon` does and asserts on the result.
// daemonManagerOptions itself leaves compression off, because the wiring
// tests that share it read per-run logs by path.
func daemonManagerOptionsFor(reg *attach.Registry, o daemonOpts) supervisor.ManagerOptions {
	opts := daemonManagerOptions(reg)
	opts.CompressLogs = o.compressLogs
	return opts
}

// daemonObserverOptions is the agent event observer configuration the daemon
// runs with: production defaults throughout. It is a function, like
// daemonManagerOptions, so the wiring test drives the observer the daemon
// builds and shrinks only its poll interval.
//
// Governing: issue #390; SPEC-0007 REQ "Session Git Provenance".
func daemonObserverOptions(prov observe.Provenance) observe.Options {
	return observe.Options{Provenance: prov}
}

// startDaemonObserver builds the agent event observer over the daemon's own
// Manager and starts it. The daemon stops it on shutdown, before the Manager
// closes.
func startDaemonObserver(mgr *supervisor.Manager, opts observe.Options) *observe.Observer {
	obs := newDaemonObserver(mgr, opts)
	obs.Start()
	return obs
}

// newDaemonObserver builds the observer without starting its poll loop. The
// daemon builds it before Autostart so the quota feed can subscribe and
// install its exit sync before anything starts (an exit's Sync scans without
// the loop), and starts the loop once every subscriber has attached, so the
// first poll reaches them all.
func newDaemonObserver(mgr *supervisor.Manager, opts observe.Options) *observe.Observer {
	return observe.New(mgr, opts)
}

// startDaemonStreamIngest installs the seam a structured one-shot hands its
// live stream through (issue #995): the supervisor hands the run's masked
// lines to the observer, agent-trace normalizes them, and they reach every
// subscriber attributed to that run — which is what lets a pipe run's activity
// be reported while it is running, and counted once. It is installed before
// Autostart, so the first run of the boot already has somewhere to put its
// stream; a daemon that built no observer installs nothing.
//
// Governing: ADR-0033 "One activity stream per session"; SPEC-0006 REQ
// "Run Correlation".
func startDaemonStreamIngest(obs *observe.Observer, mgr *supervisor.Manager) {
	mgr.SetStreamIngestSink(func(harness string, runID int) supervisor.StreamSink {
		return obs.OpenStream(harness, runID)
	})
}

// startDaemonLoopGuard subscribes the runaway tool-loop guard to the
// observer, stopping harnesses through the daemon's own Manager and reporting
// each stop to the notifier (nil reports nowhere). The daemon closes it on
// shutdown, before the observer stops and the Manager closes.
//
// Governing: stumpcloud/stumpcloud#469; SPEC-0003 REQ "Operator
// Notification".
func startDaemonLoopGuard(mgr *supervisor.Manager, obs loopguard.Subscriber, n *daemonNotifier, opts loopguard.Options) *loopguard.Guard {
	g := loopguard.New(mgr, n.loopGuardOptions(opts))
	g.Start(obs)
	return g
}

// startDaemonRunUsage builds the run ledger's usage accumulator over the
// Manager's ledger, feeds it from the observer, and keeps its trace_url
// template current across reloads (SPEC-0022 REQ-19: a reload applies it to
// records closed after it). A function, like startDaemonLoopGuard, so the
// wiring test drives the accumulator the daemon builds.
//
// Governing: SPEC-0022 REQ-8, REQ-9, REQ-19; harness#459.
func startDaemonRunUsage(obs *observe.Observer, mgr *supervisor.Manager) *runusage.Feed {
	acc := ledger.NewAccumulator(mgr.Ledger(), ledger.AccumulatorOptions{})
	acc.SetTraceURL(mgr.Config().Ledger.TraceURL)
	// A run whose transcript never flushed gets its usage from its own
	// stream: at the run's end, read the sealed stream's final result once
	// and fold it into the accumulator (issue #994).
	mgr.SetStreamUsageSink(func(name, kind string, runID int, streamPath string) {
		parser, ok := runusage.StreamParserFor(kind)
		if !ok {
			return
		}
		if _, err := runusage.FoldStream(context.Background(), acc, name, runID, streamPath, parser); err != nil {
			log.Warn("run stream usage not folded", "harness", name, "run_id", runID, "err", err)
		}
	})
	prev := mgr.ReloadHook()
	mgr.SetReloadHook(func() {
		if prev != nil {
			prev()
		}
		acc.SetTraceURL(mgr.Config().Ledger.TraceURL)
	})
	return runusage.Start(obs, acc, runusage.Options{})
}

// startDaemonQuota feeds the observer into the Manager's quota park detector
// (SPEC-0021 REQ-11 to REQ-13) and installs the feed's Sync as the Manager's
// quota sync seam, so an exit is judged on everything its agent wrote, not on
// whatever the last poll saw. A function, like startDaemonRunUsage, so the
// wiring test drives the feed the daemon builds. The daemon removes the seam
// and stops the feed on shutdown, before the observer stops.
//
// Governing: ADR-0027; SPEC-0021 REQ-11, REQ-13; stump.wtf/harness#477.
func startDaemonQuota(obs *observe.Observer, mgr *supervisor.Manager) *feed.Feed {
	f := feed.Start(obs, mgr, feed.Options{})
	mgr.SetQuotaSync(f.Sync)
	return f
}

// stopDaemonQuota removes the quota sync seam and stops the feed: an exit
// after this decides on what the detector already has.
func stopDaemonQuota(f *feed.Feed, mgr *supervisor.Manager) {
	mgr.SetQuotaSync(nil)
	f.Stop()
}

// resolveDaemonTelemetry resolves the [telemetry] table against the daemon's
// environment and [telemetry] env_file, logging warnings and notes. It returns
// nil when no destination is configured: the daemon then builds no pipeline,
// takes no observer subscription, opens no file and makes no connection. An
// error — an enabled OTLP signal with no endpoint, a missing env_file — must
// refuse the start, so the daemon calls this before Autostart.
//
// Governing: ADR-0022; SPEC-0015 REQ-1, REQ-3, REQ-14.
func resolveDaemonTelemetry(tc core.TelemetryConfig, env telemetry.Env) (*telemetry.Resolved, error) {
	if note := telemetry.IgnoredEnvNote(tc, env.Getenv); note != "" {
		log.Info(note)
	}
	res, err := telemetry.Resolve(tc, env)
	if err != nil || res == nil {
		return nil, err
	}
	for _, w := range res.Warnings {
		log.Warn("telemetry: " + w)
	}
	for _, n := range res.Notes {
		log.Info("telemetry: " + n)
	}
	return res, nil
}

// startDaemonTelemetry starts the export pipeline over the daemon's observer
// and Manager, logging one line per signal with what was resolved and where
// each setting came from — never a header value. nil when nothing is enabled.
// It is a function, like daemonManagerOptions, so the wiring test drives the
// pipeline the daemon builds.
//
// Governing: ADR-0022; SPEC-0015 REQ-9, REQ-14.
func startDaemonTelemetry(res *telemetry.Resolved, obs telemetry.Subscriber, src telemetry.Source, opts telemetry.Options) *telemetry.Pipeline {
	if !res.Enabled() {
		return nil
	}
	for _, sig := range []*telemetry.Signal{res.Logs, res.Traces} {
		if sig != nil {
			log.Info("telemetry export active", sig.LogKeyvals()...)
		}
	}
	if path := res.EventsFile(); path != "" {
		log.Info("telemetry export active", "signal", telemetry.SignalEventsFile, "path", path, "path_source", telemetry.SourceFile)
	}
	return telemetry.New(res, obs, src, opts)
}

// shutdownDaemonTelemetry starts the pipeline's shutdown flush in the
// background, bounded by [telemetry] shutdown_timeout, and returns a channel
// closed when it is done — at once when there is no pipeline. runDaemon waits
// on it only after the Manager has closed, so the flush never delays the
// harnesses' own stop, and Pipeline.Shutdown keeps the wait itself within
// the budget even when an events-file write hangs (SPEC-0015 REQ-11). A
// function, like startDaemonTelemetry, so a test drives the daemon's own
// timeout wiring.
//
// Governing: ADR-0022; SPEC-0015 REQ-11.
func shutdownDaemonTelemetry(p *telemetry.Pipeline, res *telemetry.Resolved) <-chan struct{} {
	done := make(chan struct{})
	if p == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), res.Config.ShutdownTimeout)
		defer cancel()
		p.Shutdown(ctx)
	}()
	return done
}

// logConfigWarnings logs each of a config load's non-fatal findings at warn
// level. config.Load returns them on core.Config.Warnings rather than logging
// them itself, because every CLI verb loads the same file and must not repeat
// them; the daemon is where they belong, and `harness doctor` lists the same
// ones on its config row.
//
// Governing: SPEC-0014 REQ "Credential Resolution" (a group- or
// other-readable env_file SHALL produce a warning).
func logConfigWarnings(cfg *core.Config) {
	for _, w := range cfg.Warnings {
		log.Warn("config: " + w)
	}
}

// configWarningsReload is the reload reaction that logs the reloaded config's
// warnings. A reload re-reads every env_file (REQ "Credential Resolution"),
// so a finding the operator has not fixed is still true, and one they have
// fixed stops being logged. It rides the scheduler's reload hook, like
// telemetryReloadWarning, so it runs on every reload path: SIGHUP, the config
// watcher and the reload control op.
func configWarningsReload(mgr *supervisor.Manager) func() {
	return func() { logConfigWarnings(mgr.Config()) }
}

// warnTelemetryReload logs, once per reload, that a changed [telemetry] table
// waits for a restart: the exporters hold queues, connections and an open
// file (SPEC-0015 REQ-2). Per-harness export_telemetry needs no warning; the
// gate reads the current definition for every item.
func warnTelemetryReload(running, reloaded core.TelemetryConfig) bool {
	if running == reloaded {
		return false
	}
	log.Warn("[telemetry] changed in harness.toml; the change takes effect after a daemon restart",
		"hint", "restart the daemon (per-harness export_telemetry changes apply on reload)")
	return true
}

// telemetryReloadWarning is the reload reaction runDaemon hands
// startDaemonScheduler: after each reload it compares the reloaded
// [telemetry] table with running, the table the pipeline was built from, and
// warns when they differ (SPEC-0015 REQ-2). It rides the scheduler's hook
// because the Manager holds exactly one; a function so a test drives the
// same pairing the daemon registers.
func telemetryReloadWarning(mgr *supervisor.Manager, running core.TelemetryConfig) func() {
	return func() { warnTelemetryReload(running, mgr.Config().Telemetry) }
}

// runDaemon is the entry point for `harness daemon`. It owns its own flag set
// (the daemon's flags don't overlap with the client verbs') and parses args
// after the `daemon` subcommand token.
//
// Governing: ADR-0001 (the daemon uses charmbracelet/log for structured,
// colorized output); ADR-0005 (the daemon is normally supervised by init;
// `--detach` is a dev convenience that forks into the background and redirects
// stdio to a logfile).
func runDaemon(o daemonOpts) {
	// Flag parsing, --version, and --detach are handled by the Cobra command
	// (daemon_cmd.go) and the settings ladder (settings_wire.go), so by the
	// time we get here every value is resolved and this function no longer
	// cares whether it came from a flag, HARNESS_*, the file, or a default.
	//
	// Governing: ADR-0016, SPEC-0010 REQ "Precedence Order".

	openedLogFile := configureDaemonLogger(o.logLevel, o.logFile)

	// GitHub https://github.com/stump-wtf/harness/issues/18: the Go soft
	// memory limit, before anything allocates in earnest. Off unless set;
	// GOMEMLIMIT stays in charge when no harness setting names one.
	applyDaemonMemoryLimit(o.memoryLimit, o.memoryLimitSource, os.Getenv)

	// Refuse a live socket BEFORE anything with side effects runs. Listen
	// probes again below, but by then Restore and Autostart have started this
	// daemon's copies of the live daemon's harnesses, and the mgr.Close on
	// the refusal path flushes its state.json over the live one's (#578).
	if err := daemon.CheckSocketFree(o.socketPath); err != nil {
		logListenFailure(o.socketPath, err)
		signalDetached('e') // tell the waiting parent we failed
		os.Exit(1)
	}

	// A missing config file is not an error: SPEC-0010 REQ "Fileless Operation"
	// requires a container configured entirely through HARNESS_* to come up and
	// serve, reporting zero harnesses. A file that EXISTS but does not parse
	// stays fatal — that is a broken deployment, not an absent one, and
	// silently starting empty would hide it.
	cfg, err := config.Load(o.configPath)
	if err != nil {
		if !cliui.IsMissingConfig(err) {
			os.Exit(cliui.Fatal(err))
		}
		log.Info("no config file; starting with no harnesses",
			"path", o.configPath,
			"hint", "define harnesses in a harness.toml, or point --config/HARNESS_CONFIG at one",
		)
		cfg = &core.Config{}
	}
	// The load's non-fatal findings; every reload logs its own through
	// configWarningsReload below.
	logConfigWarnings(cfg)

	// The daemon is the one process that holds the [model_api] credential
	// (ADR-0036): resolving it here, from the table's own env_file, is the
	// daemon's load step, and a reference the file cannot answer refuses the
	// start rather than surfacing later as a 401 nobody can reproduce.
	if err := config.ResolveModelAPIKey(cfg); err != nil {
		os.Exit(cliui.Fatal(err))
	}

	// Telemetry export (ADR-0022): resolved before any harness starts, so a
	// signal that is consented to but cannot be delivered refuses the start.
	telemetryRes, err := resolveDaemonTelemetry(cfg.Telemetry, telemetry.ProcessEnv(buildinfo.Version))
	if err != nil {
		os.Exit(cliui.Fatal(err))
	}

	// SPEC-0013 REQ-1: a metrics listener off loopback without a bearer
	// token is refused here, before any harness is started.
	metricsListener, err := daemonMetricsListener(cfg.Server)
	if err != nil {
		log.Error("refusing to start", "err", err)
		signalDetached('e')
		os.Exit(1)
	}

	// SPEC-0013 REQ-8: opt-in pprof, loopback only (a non-loopback address
	// was refused with the other settings). Bound after the refusals above,
	// and stopped last, after the Manager.
	pprofSrv := startDaemonPprof(o.pprofAddr)

	// ADR-0032: the merge train, only when [mergetrain] enabled = true. Its
	// preconditions (the token variable) are checked here, before any harness
	// starts, so a train that cannot run refuses the start instead of
	// half-running (SPEC-0025 REQ-1).
	mergeTrain, err := daemon.StartMergeTrain(context.Background(), daemonMergeTrainOptions(cfg.MergeTrain))
	if err != nil {
		log.Error("refusing to start", "err", err)
		signalDetached('e')
		os.Exit(1)
	}

	// ADR-0037: the single SQLite store, opened and migrated before the
	// supervisor exists. A database ahead of this binary, a failed check and
	// a failed migration refuse the start, naming the way back; nothing is
	// recreated in its place. Today it carries session git provenance
	// (SPEC-0007); #1040 moves state.json and the run ledger into it.
	st, err := store.Open(context.Background(), store.OpenOptions{Path: store.DefaultPath()})
	if err != nil {
		log.Error("refusing to start", "err", err)
		signalDetached('e')
		os.Exit(1)
	}
	log.Info("store opened", "path", st.Path(), "schema_version", st.Version())

	// The attach data plane: one Mux (x/vt emulator + scrollback ring) per
	// harness, lazily created. The Manager tees each harness's raw PTY output
	// into its Mux via the ExtraOut hook, alongside the durable log (ADR-0003/
	// ADR-0007). The Registry's controller (the Manager) applies the
	// smallest-attached-wins resize and delivers read-write keystrokes.
	reg := daemonAttachRegistry(o)
	mgr := supervisor.NewManager(cfg, daemonManagerOptionsFor(reg, o))
	reg.SetController(mgr)

	// The [notify] hook (SPEC-0003 REQ "Operator Notification", #725):
	// subscribed before Autostart, so a harness that gives up during boot
	// reaches the operator rather than only the log.
	notifier := startDaemonNotify(mgr, notify.Options{})

	// Mandated boot order (ADR-0005): restore intent from state.json, then
	// autostart the intended running set, then serve clients.
	if err := mgr.Restore(); err != nil {
		log.Warn("restore state failed (continuing with config defaults)", "err", err)
	}
	if !mgr.ProfileResolved() {
		log.Warn("active profile not found in config; fell back to autostart profile",
			"profile", mgr.ActiveProfile(),
			"hint", "run `harness use-profile <name>` to choose a valid profile",
		)
	}
	// Persisted intent beats autostart membership on purpose (an operator stop
	// must survive a restart), but without this the daemon comes up having
	// silently ignored `autostart = true` — config says one thing, `harness list`
	// shows another, and doctor calls the set healthy.
	if dormant := mgr.DormantAutostart(); len(dormant) > 0 {
		log.Warn("autostart profile members left down by persisted intent",
			"harnesses", strings.Join(dormant, ", "),
			"hint", "run `harness start <name>` to re-enable (it persists across restarts)",
		)
		// Issue #835: the journal line is not enough — an always-on member
		// that silently lost its intent reaches the operator's hook, the same
		// way a give-up does.
		notifier.intentLost(dormant)
	}
	// Issue #356: the metrics collector subscribes to lifecycle events before
	// Autostart, so the transitions boot causes are counted (SPEC-0013 REQ-2).
	// Its observer, schedule and listener arrive below.
	daemonMet := beginDaemonMetrics(mgr, metricsListener)
	notifier.registerMetrics(daemonMet)

	// stump.wtf/harness#477: a harness whose provider refuses it for an
	// exhausted quota is parked until the reset, instead of restarted into the
	// same refusal (SPEC-0021 REQ-12, REQ-13). The park detector watches from
	// before the first start: the observer is built and the quota feed
	// subscribed, with its exit sync installed, before Autostart and the
	// scheduler can start anything, so a boot-time run that fails on its quota
	// is judged on what its agent wrote. Restore has already restored the
	// parks, so admission refuses a parked harness from the first start. The
	// observer's poll loop starts below, once every subscriber has attached.
	// The provenance sampler reads a harvested session's working directory
	// as the observer delivers its events (SPEC-0007 REQ "Session Git
	// Provenance"), on its own goroutine: no scan or stream ever waits on git.
	provSampler := provenance.New(provenance.Options{Store: st.Provenance(), Logger: log.Default()})
	provSampler.Start()
	observer := newDaemonObserver(mgr, daemonObserverOptions(provSampler))
	// A structured one-shot's stream reaches the fan-out through this seam,
	// installed before Autostart so the boot's first run has somewhere to put
	// its stream (issue #995).
	startDaemonStreamIngest(observer, mgr)
	quotaFeed := startDaemonQuota(observer, mgr)

	mgr.Autostart()

	// Scheduled harnesses and the operating-hours gate share one wall-clock
	// tick (ADR-0013, ADR-0019). nil is the real clock. Every reload logs
	// the reloaded config's warnings, and a changed [telemetry] table waits
	// for a restart, so every reload that changes it says so (SPEC-0015
	// REQ-2); both ride the scheduler's reload hook because the Manager holds
	// exactly one.
	sched := startDaemonScheduler(mgr, cfg, nil, configWarningsReload(mgr), telemetryReloadWarning(mgr, cfg.Telemetry))

	// The trigger source manager (ADR-0021 / SPEC-0014). It is built here,
	// on the daemon's own path, even though nothing produces events yet: the
	// listener and the channel session are later stories, and a manager that
	// only ever appeared in their wiring would mean the fan-out was never
	// exercised against the Manager the daemon actually runs. It reads the
	// live config per firing, so a reload's change to a harness's `triggers`
	// applies from the next event (REQ "Source Reconciliation On Reload").
	sources := startDaemonSources(mgr, nil)
	// Issue #480: the harness_trigger_* families read this manager's states
	// and the counters it shares with the webhook listener (SPEC-0014 REQ
	// "Trigger Metrics").
	daemonMet.attachTriggers(sources)
	// After startDaemonScheduler, which registered its own hook: this
	// composes onto it rather than replacing it (see wireSourceReload).
	wireSourceReload(mgr, sources)
	// The webhook listener's reload rides the same hook, composed after
	// source reconciliation, and has to be registered here — before the
	// config watcher or SIGHUP can reload — even though the listener binds
	// beside startRemote below.
	webhooks := beginDaemonWebhooks(mgr, sources, o.webhookListen)
	wireWebhookReload(mgr, webhooks)
	// A changed [notify] table applies on reload, composed onto the same
	// hook after everything above.
	wireNotifyReload(mgr, notifier)

	srv := daemon.NewServer(daemon.Options{
		Manager:    mgr,
		Registry:   reg,
		Scheduler:  sched,
		Notifier:   notifier.d,
		Triggers:   sources,
		Provenance: st.Provenance(),
		SocketPath: o.socketPath,
		ConfigPath: o.configPath,
		Version:    buildinfo.Version,
		// The log surface this process chose, so `doctor` and `daemon status`
		// can answer "where does this daemon log" without guessing from the
		// filesystem (stump.wtf/harness#583).
		LogFile: openedLogFile,
	})
	if err := srv.Listen(); err != nil {
		logListenFailure(o.socketPath, err)
		signalDetached('e') // tell the waiting parent we failed
		mgr.Close()
		os.Exit(1)
	}
	// trigger_source_changed and daemon_info's webhook listener (SPEC-0014
	// REQ "Trigger Visibility"). Here, not at startDaemonSources: the
	// server that broadcasts them does not exist until now.
	wireTriggerVisibility(srv, sources, webhooks)

	// SPEC-0007: index the serving clones of declared skill repos. Created or
	// fast-forwarded only by `harness skills sync`; the daemon never writes a
	// clone. Also refreshed on every config reload (skills.go).
	go func() {
		if err := srv.SyncSkillsManager(); err != nil {
			log.Warn("skill serving index unavailable; searches stay empty until it is rebuilt", "err", err)
		}
	}()

	log.Info("serving",
		"socket", srv.SocketPath(),
		"config", o.configPath,
		"harnesses", len(cfg.Harnesses),
		"version", buildinfo.Version,
	)
	signalDetached('o') // tell the waiting parent we're up

	// Issue #98: watch the config directory for changes and auto-reload.
	// Chezmoi (and czu on its timer) rewrite harness.toml via temp file +
	// rename, so the watcher monitors the directory, not the inode. The
	// opt-out is [daemon] watch_config = false or HARNESS_WATCH_CONFIG=false.
	var cfgWatcher *supervisor.ConfigWatcher
	if daemonWatchesConfig(cfg.Daemon, o) {
		cw, err := supervisor.NewConfigWatcher(mgr, o.configPath)
		if err != nil {
			log.Warn("config watcher disabled (could not start)", "err", err)
		} else {
			cw.Start()
			cfgWatcher = cw
			log.Info("watching config for changes", "config", o.configPath)
		}
	}

	// Issue #347: watch running crush harnesses for sessions wedged on
	// context-limit errors — the failure that reports healthy while the
	// harness answers nothing — and rotate the session (stop, archive the
	// store, start) when one stalls.
	sessionGuard := startDaemonSessionGuard(mgr, notifier, 0, 0)
	log.Info("session guard active", "interval", supervisor.DefaultSessionGuardInterval, "lookback", supervisor.DefaultSessionGuardLookback)

	// Issue #960: run each harness's health_cmd probe on its interval, count
	// consecutive failures, and take the configured action (restart or
	// notify). The verdict overlays onto every snapshot for list and
	// describe; the trip lands on the lifecycle bus, where the notify
	// Watcher turns it into the `health` alert.
	healthProber := supervisor.NewHealthProber(mgr, 0)
	mgr.SetHealthProber(healthProber)
	healthProber.Start()
	log.Info("health prober active", "tick", supervisor.DefaultHealthProbeTick)

	// Issue #390: the observer (built above, before Autostart) reads what the
	// supervised agents write — tool calls, and the provider errors a running
	// process never surfaces — for the consumers that subscribe below. Its
	// history floor is this daemon's start, so nothing from before it is
	// reported as live.

	// stumpcloud/stumpcloud#469: stop a harness whose agent repeats one tool
	// call with identical arguments, back to back — a loop no process exit
	// ever reports.
	loopGuard := startDaemonLoopGuard(mgr, observer, notifier, loopguard.Options{})
	log.Info("runaway tool-loop guard active", "threshold", loopguard.DefaultThreshold)

	// Issue #959: watch persistent harnesses for lost progress. A worker that
	// stays alive and blocks is never recovered by `restart`, which fires on
	// exit, and the wall-clock `timeout` is not a liveness signal for a worker
	// meant to live for days — so this measures observed model calls instead.
	stallGuard := startDaemonStallGuard(mgr, observer, notifier, stallguard.Options{})
	log.Info("stall watchdog active", "interval", stallguard.DefaultInterval, "restart_limit", stallguard.DefaultRestartLimit)

	// Issue #958: the progress clock the watchdog judges stalls by is the same
	// one /metrics exports as harness_last_successful_call_timestamp, so
	// handing it to the control server makes list/describe and /metrics give
	// one answer about whether an agent is making calls. The watchdog exists
	// only after the observer does, which is why this is a setter and not an
	// Option.
	srv.SetProgress(stallGuard)

	// harness#459: fold that activity into each harness's open run in the
	// run ledger (SPEC-0022 REQ-8): model calls, error classes, sessions and
	// their trace links.
	runUsage := startDaemonRunUsage(observer, mgr)

	// Issue #391: export that stream, only when [telemetry] names a
	// destination and only for opted-in harnesses (SPEC-0015 REQ-1).
	telemetryPipeline := startDaemonTelemetry(telemetryRes, observer, mgr, telemetry.Options{})
	// Issue #356: GET /metrics (SPEC-0013), fed by the observer and the
	// Manager, on its own listener.
	daemonMet.serve(observer, sched.NextFire)
	// Every subscriber is attached: the first poll reaches them all.
	observer.Start()
	log.Info("agent event observer active", "interval", observe.DefaultPollInterval)

	// Serve until a termination signal, then shut down cleanly: stop accepting,
	// tear down connections, stop harnesses, flush state. SIGHUP triggers a
	// graceful config reload (hot-reload harness.toml without stopping running
	// processes), matching systemd's ExecReload contract so `systemctl reload`
	// never kills the daemon or its children.
	go srv.Serve()

	// Optional remote access (ADR-0004/0008): the Wish SSH server hosts the same
	// TUI in-process as a local client of the socket above. Off unless enabled
	// via [server] or the -ssh flag. Secrets never touch this path — only public
	// keys and the persisted host key (ADR-0008).
	remoteSrv := startRemote(cfg.Server, o.sshEnable, o.sshListen, srv.SocketPath(), o.configPath)
	if remoteSrv != nil {
		srv.SetRemote(remoteSrv.Addr(), remoteSrv.Keys())
	}

	// The webhook listener (ADR-0021 / SPEC-0014): the second network front
	// door, for machines. Off unless [server] webhook_listen,
	// --webhook-listen or HARNESS_WEBHOOK_LISTEN names an address, and every
	// route on it is authenticated.
	webhooks.serve()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	for {
		s := <-sig
		if s == syscall.SIGHUP {
			log.Info("received SIGHUP, reloading config")
			if err := mgr.ReloadFromFile(o.configPath); err != nil {
				log.Warn("config reload failed", "err", err)
			} else {
				log.Info("config reloaded")
			}
			continue
		}
		break
	}

	log.Info("shutting down")
	// Telemetry first: it stops taking items, then flushes within
	// shutdown_timeout (SPEC-0015 REQ-11). The flush runs alongside the rest
	// of shutdown rather than ahead of it, so it never delays the harnesses'
	// own stop; the daemon waits for it only at the very end.
	telemetryDone := shutdownDaemonTelemetry(telemetryPipeline, telemetryRes)
	// The merge train next: an attempt in flight deletes its train branch
	// and each driver releases its repo lock (SPEC-0025 REQ-15).
	mergeTrain.Stop()
	// Before the observer and the Manager: metrics reads both.
	daemonMet.Stop()
	// Before the observer and the Manager: the guard reads one and stops
	// harnesses through the other.
	loopGuard.Close()
	// Same: it reads the observer and restarts harnesses through the Manager.
	stallGuard.Close()
	// Before the observer too: the runs still open keep what runUsage
	// folded into them, and their closes, in mgr.Close below, carry it.
	runUsage.Stop()
	// Before the observer as well: an exit from here on decides on what the
	// park detector already has, rather than asking a stopped observer.
	stopDaemonQuota(quotaFeed, mgr)
	// Before the Manager closes: the observer reads its snapshots.
	observer.Stop()
	// After the observer, so its last deliveries are sampled; the sampler
	// stops the read in flight and the records stand as their last samples
	// left them.
	provSampler.Stop()
	sessionGuard.Close()
	mgr.SetSessionGuard(nil)
	healthProber.Close()
	mgr.SetHealthProber(nil)
	// After both guards, which report into it; its deliveries in flight get
	// notify.DefaultShutdownGrace.
	notifier.Close()
	if cfgWatcher != nil {
		cfgWatcher.Close()
	}
	sched.Close()
	// Before the source manager closes: stop taking deliveries, and give the
	// ones in flight webhook.ShutdownGrace to reach it and answer, rather
	// than have them fire into a closed manager.
	webhooks.shutdown()
	// Before the Manager closes: a firing in progress is still holding a
	// reference to it, and Close waits for those to reach StartRun.
	sources.Close()
	if remoteSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = remoteSrv.Shutdown(ctx)
		cancel()
	}
	srv.Close()
	mgr.Close()
	// Last: nothing writes to the store once the Manager has closed, and the
	// last connection checkpoints the WAL away.
	if err := st.Close(); err != nil {
		log.Warn("closing store failed", "err", err)
	}
	stopDaemonPprof(pprofSrv)
	<-telemetryDone
}

// daemonWatchesConfig reports whether the daemon watches its config file:
// HARNESS_WATCH_CONFIG when set, else [daemon] watch_config, else on. A
// function, like daemonMergeTrainOptions, so the wiring test checks the
// decision runDaemon makes (#315).
//
// Governing: ADR-0016; SPEC-0010 REQ "Precedence Order" (scenario
// "Environment beats file").
func daemonWatchesConfig(dc core.DaemonConfig, o daemonOpts) bool {
	if o.watchConfig != nil {
		return *o.watchConfig
	}
	return dc.WatchConfigEnabled()
}

// daemonMergeTrainOptions is the merge train configuration the daemon runs
// with: the [mergetrain] table, the process environment for the token
// variable, the daemon's state directory, and its logger. A function, like
// daemonManagerOptions, so the wiring test checks what the daemon builds
// rather than a copy of it (#315).
//
// Governing: ADR-0032; SPEC-0025 REQ-1, REQ-12.
func daemonMergeTrainOptions(mc core.MergeTrainConfig) daemon.MergeTrainOptions {
	return daemon.MergeTrainOptions{
		Config:   mc,
		Getenv:   os.Getenv,
		StateDir: supervisor.StateHome(),
		Log:      log.Default(),
	}
}

// startDaemonSources builds and starts the trigger source manager the daemon
// runs. It is a function rather than inline in runDaemon for the reason
// startDaemonScheduler is: a wiring test must be able to drive THE DAEMON'S
// manager, not one it assembled itself (#315).
//
// clock is the scheduler's clock seam, nil for the real wall clock. The
// source manager stamps each event's receive time from it and its
// operating-hours gate judges the firing at that instant, so the firing gate
// and the scheduler's gate pass (which starts the catch-up when hours open)
// read the same clock — and a test drives both with one fake.
//
// Governing: ADR-0021; SPEC-0014 REQ "Firing", REQ "Concurrency Safety", REQ
// "Operating Hours On Triggered Harnesses".
func startDaemonSources(mgr *supervisor.Manager, clock scheduler.Clock) *source.Manager {
	var now func() time.Time
	if clock != nil {
		now = clock.Now
	}
	sm := source.New(source.Options{
		Runner: mgr,
		// A function, not a snapshot: REQ "Source Reconciliation On Reload"
		// says a change to the set of harnesses bound to a source applies
		// from the next event, which is only true if each firing re-reads it.
		Config: mgr.Config,
		Log:    log.Default(),
		Now:    now,
	})
	sm.Start(context.Background())
	return sm
}

// wireTriggerVisibility connects the source manager and the webhook listener
// to the protocol server: every source state change becomes a
// trigger_source_changed event, and the listener's live bind is what
// daemon_info reports. A function for the reason startDaemonSources is — a
// wiring test drives what the daemon itself connects (#315).
//
// Governing: ADR-0021; SPEC-0014 REQ "Trigger Visibility", REQ "Webhook
// Listener".
func wireTriggerVisibility(srv *daemon.Server, sources *source.Manager, webhooks *daemonWebhooks) {
	sources.SetOnState(srv.PublishTriggerSource)
	webhooks.setReporter(srv.SetWebhook)
}

// wireSourceReload composes source reconciliation onto the Manager's reload
// hook, preserving whatever was already registered.
//
// SetReloadHook takes one callback and is documented as set-once during boot,
// so composing here is how two consumers share it without either having to
// know about the other. Getting this wrong is silent in the worst way: a
// replacement would stop the scheduler being re-applied on reload, and
// schedules would simply stop tracking the config with nothing in the log to
// say so.
//
// Reconciliation runs AFTER the scheduler's re-apply, matching the order they
// appear in runDaemon. Nothing depends on the order; a stable one is just one
// less thing to wonder about when reading a log.
//
// Governing: ADR-0021; SPEC-0014 REQ "Source Reconciliation On Reload".
func wireSourceReload(mgr *supervisor.Manager, sources *source.Manager) {
	prev := mgr.ReloadHook()
	mgr.SetReloadHook(func() {
		if prev != nil {
			prev()
		}
		sources.Reconcile(mgr.Config())
	})
}

// startDaemonScheduler builds, applies and starts the scheduler the daemon
// runs, and registers it to re-apply after every config reload. It is a
// function rather than inline in runDaemon so a test can drive THE DAEMON'S
// wiring with a fake clock — the #315 lesson: a test that builds its own
// scheduler would pass even if the daemon stopped passing the gate. A nil
// clock is the real wall clock.
//
// Governing: ADR-0013; SPEC-0008; ADR-0019, SPEC-0012 REQ "Gate Evaluation",
// REQ "Operating Hours Reload".
func startDaemonScheduler(mgr *supervisor.Manager, cfg *core.Config, clock scheduler.Clock, onReload ...func()) *scheduler.Scheduler {
	// Scheduled harnesses: cron-fired one-shot agent runs owned by the daemon.
	// Governing: ADR-0013; SPEC-0008 REQ "Firing And Overlap", REQ "Overlap
	// Policy", REQ "Missed Window Handling", REQ "Run History"; issues #66,
	// #117, #119.
	// Every firing — on time or catch-up — becomes a run request. The
	// harness's supervisor decides it on its actor loop: from idle it starts a
	// recorded run; with a run in flight it applies on_overlap (skip, queue, or
	// replace), and every one of those decisions leaves a run record. Deciding
	// on the loop is what keeps the check and the start from being split by
	// another start, which a snapshot-then-start guard here could not.
	sched := scheduler.New(scheduler.Options{
		Clock: clock,
		Start: func(f scheduler.Firing) {
			name := f.Name
			trigger := supervisor.TriggerSchedule
			if f.Trigger == scheduler.TriggerCatchUp {
				trigger = supervisor.TriggerCatchUp
				log.Warn("catching up missed schedule: running once for windows that elapsed while the daemon was not evaluating",
					"harness", name, "window", f.Window.Format(time.RFC3339), "late", f.Late.Round(time.Second), "missed", f.Missed)
			} else {
				log.Info("schedule fired", "harness", name)
			}
			req := supervisor.RunRequest{Trigger: trigger, Window: f.Window, Windows: f.Missed}
			if _, ok := mgr.StartRun(name, req); !ok {
				log.Warn("schedule fired for unknown harness", "harness", name)
			}
		},
		// Marks ride in state.json (ADR-0007), so a daemon started after a
		// window it was down for knows it missed one, and a crash right after a
		// firing does not fire the same window again on restart.
		Store: scheduleStore{mgr},
		// A missed window becomes a `missed` run record, and stays loud in the
		// daemon log too.
		Recorder: runHistoryRecorder{mgr},
		// Every move of a next window reaches clients as job_schedule_changed
		// (SPEC-0008 REQ "Lifecycle Events"; #120).
		NextChanged: mgr.PublishScheduleChanged,
		// The operating-hours gate pass rides the same tick: it holds a gated
		// harness out of hours and releases it when they open, both on the
		// harness's actor loop (SPEC-0012 REQ "Gate Enforcement").
		Gate: hoursGate{mgr},
		// Every in_hours flip reaches clients as harness_hours_changed
		// (SPEC-0012 REQ "Operating Hours Visibility").
		HoursChanged: mgr.PublishHoursChanged,
		// A lease ending gets its own durable-log line, alongside close
		// start/hold/open (SPEC-0012 REQ "Operating Hours Visibility").
		LeaseEnded: func(name string) {
			mgr.LogLifecycle(name, "lease end", "reason", "operating_hours")
		},
	})
	sched.Apply(cfg)
	sched.Start()
	// Re-apply schedules after every successful config reload, whichever
	// path triggered it: SIGHUP, the config watcher, or the daemon's reload
	// control op all funnel through Manager.Reload. Registered before any of
	// those sources is live.
	// onReload carries the daemon's other reload reactions: the Manager
	// holds one hook, so a second SetReloadHook would silently replace this
	// one and stop schedules re-applying.
	//
	// runDaemon then composes trigger-source reconciliation onto this same
	// hook (wireSourceReload), so there is one definition of "the config
	// changed" rather than two that can disagree about which reload counted.
	mgr.SetReloadHook(func() {
		sched.Apply(mgr.Config())
		for _, fn := range onReload {
			fn()
		}
	})

	return sched
}

// hoursGate adapts the Manager to the scheduler's operating-hours Gate seam.
// A graceful close is marked by Hold, stepped by CloseStep from the Manager's
// turn-state watch, and bounded by a deadline anchored to CloseAt — the
// instant the harness went out of hours (SPEC-0012 REQ "Graceful Shutdown").
// Governing: ADR-0019, SPEC-0012 REQ "Gate Enforcement", REQ "Graceful
// Shutdown", REQ "Turn State Signal".
type hoursGate struct{ mgr *supervisor.Manager }

func (g hoursGate) Status(name string) (up bool, holds core.HoldSet, closing, ok bool) {
	return g.mgr.GateStatus(name)
}

func (g hoursGate) Lease(name string, now time.Time) (time.Time, bool) {
	return g.mgr.LeaseAt(name, now)
}

func (g hoursGate) CloseAt(name string, now time.Time) (time.Time, bool) {
	return g.mgr.CloseAt(name, now)
}

func (g hoursGate) Hold(name string, mode core.HoursShutdownMode, closeAt time.Time) {
	g.mgr.Hold(name, core.HoldHours, mode, closeAt)
}

func (g hoursGate) CloseStep(name string, now time.Time) { g.mgr.CloseStep(name, now) }

func (g hoursGate) Arm(name string, closeAt time.Time) { g.mgr.Arm(name, closeAt) }

func (g hoursGate) Release(name string, reason core.HoldReason) { g.mgr.Release(name, reason) }

// HoldsCleared is the gate pass's clearing hook for every hold reason other
// than hours (SPEC-0021 REQ-14): the Manager answers from the clearers the
// park and budget stories register.
func (g hoursGate) HoldsCleared(now time.Time) map[string]core.HoldSet {
	return g.mgr.HoldsCleared(now)
}

// HoursSkipped and OpenFirings are the firing half of the gate, for a harness
// with `triggers` (SPEC-0014 REQ "Operating Hours On Triggered Harnesses").
func (g hoursGate) HoursSkipped(name string) bool { return g.mgr.HoursSkipped(name) }

func (g hoursGate) OpenFirings(name string) {
	d, ok := g.mgr.OpenFirings(name)
	if ok && d.Kind != "" {
		log.Info("catch-up after operating hours opened", "harness", name, "decision", string(d.Kind), "run_id", d.Run.RunID)
	}
}

// BudgetDue, AddHolds and SettleBudget are the budget day's half of the gate
// pass (SPEC-0021 REQ-3, REQ-5, REQ-20): the rollover on the tick's clock,
// the budget holds it decides, and a one-shot's settle-up after the day its
// firings were refused in.
func (g hoursGate) BudgetDue(now time.Time) (map[string]core.HoldSet, []string) {
	return g.mgr.BudgetDue(now)
}

func (g hoursGate) AddHolds(name string, reasons core.HoldSet) { g.mgr.AddHolds(name, reasons) }

func (g hoursGate) SettleBudget(name string) {
	d, ok := g.mgr.SettleBudget(name)
	if ok && d.Kind != "" {
		log.Info("catch-up after the budget day rolled over", "harness", name, "decision", string(d.Kind), "run_id", d.Run.RunID)
	}
}

// QuotaDue and SettleQuota settle a one-shot's quota_parked skips when its
// park ended with no quota hold to release (SPEC-0021 REQ-13): a park that
// ended while the daemon was down, or one over a failed member.
func (g hoursGate) QuotaDue(now time.Time) []string { return g.mgr.QuotaDue(now) }

func (g hoursGate) SettleQuota(name string) {
	d, ok := g.mgr.SettleQuota(name)
	if ok && d.Kind != "" {
		log.Info("catch-up after a quota park ended", "harness", name, "decision", string(d.Kind), "run_id", d.Run.RunID)
	}
}

// scheduleStore adapts the Manager's state.json schedule marks to the
// scheduler's Store seam. The two mark types match field for field, so these
// conversions stop compiling the moment either one drifts.
type scheduleStore struct{ mgr *supervisor.Manager }

func (s scheduleStore) LoadMark(name string) (scheduler.Mark, bool) {
	m, ok := s.mgr.LoadScheduleMark(name)
	return scheduler.Mark(m), ok
}

func (s scheduleStore) UpdateMarks(put map[string]scheduler.Mark, forget []string) error {
	marks := make(map[string]supervisor.ScheduleMark, len(put))
	for name, m := range put {
		marks[name] = supervisor.ScheduleMark(m)
	}
	return s.mgr.UpdateScheduleMarks(marks, forget)
}

// runHistoryRecorder fills the scheduler's missed-window seam (#117) with a
// durable `missed` run record (#119). It keeps the warn-level log line as well:
// run history is not on the protocol yet, and a miss should be loud where
// operators already look.
type runHistoryRecorder struct{ mgr *supervisor.Manager }

func (r runHistoryRecorder) RecordMissed(m scheduler.MissedWindow) {
	scheduler.LogRecorder{}.RecordMissed(m)
	if err := r.mgr.RecordMissed(m.Name, m.First, m.Last, m.Count, m.DetectedAt); err != nil {
		log.Error("could not record missed schedule windows in run history", "harness", m.Name, "err", err)
	}
}

// startRemote brings up the optional Wish SSH server when it is enabled by
// config ([server] enabled = true) or the -ssh flag. The flag forces it on and
// -ssh-listen overrides the bind address. It returns nil (and logs) rather than
// aborting the daemon when remote setup fails: the local socket is the critical
// path; remote is a bonus (ADR-0004). Governing: SPEC-0002, ADR-0004, ADR-0008.
func startRemote(sc core.ServerConfig, forceOn bool, listenOverride, socket, configPath string) *remote.Server {
	if !sc.Enabled && !forceOn {
		return nil
	}
	listen := sc.Listen
	if listenOverride != "" {
		listen = listenOverride
	}
	rs, err := remote.New(remote.Options{
		Listen:      listen,
		Socket:      socket,
		ConfigPath:  configPath,
		Version:     buildinfo.Version,
		HostKeyPath: sc.HostKeyPath,
		Keys:        sc.AuthorizedKeys,
		KeysFile:    sc.AuthorizedKeysFile,
	})
	if err != nil {
		log.Warn("remote SSH disabled", "err", err)
		return nil
	}
	// Bind before claiming the server is up. Serve() binds inside the
	// goroutine, so `go rs.Serve()` cannot distinguish a live listener from
	// "address already in use" — and a non-nil return here is what tells
	// daemon_info (and therefore `harness doctor`) that SSH is listening.
	ln, err := rs.Listen()
	if err != nil {
		log.Error("remote SSH disabled: bind failed", "addr", rs.Addr(), "err", err)
		return nil
	}
	log.Info("remote SSH server listening", "addr", rs.Addr())
	go func() {
		if err := rs.ServeListener(ln); err != nil {
			log.Error("remote SSH server", "err", err)
		}
	}()
	return rs
}

// configureDaemonLogger sets up the package-level charmbracelet/log default
// logger per ADR-0001. level may be debug/info/warn/error; logFile may be ""
// (stderr) or a path to append to. Time format is ISO 8601 (sortable, matches
// the log-file-per-harness format in the supervisor).
//
// It returns the path the logger is actually writing to, empty when that is
// stderr, so the daemon can report its own log surface through daemon_info
// even in the case only it can see: a --log-file that failed to open leaves
// the lines on stderr (stump.wtf/harness#583).
func configureDaemonLogger(level, logFile string) string {
	var w io.Writer = os.Stderr
	opened := ""
	if logFile != "" {
		f, err := openLogFile(logFile)
		if err != nil {
			// Fall back to stderr — we can't do much else this early.
			log.Warn("could not open log file, falling back to stderr", "path", logFile, "err", err)
		} else {
			w = f
			opened = f.Name()
		}
	}
	log.SetOutput(w)
	log.SetTimeFormat("2006-01-02T15:04:05.000Z07:00")
	log.SetReportTimestamp(true)
	switch level {
	case "debug":
		log.SetLevel(log.DebugLevel)
	case "info":
		log.SetLevel(log.InfoLevel)
	case "warn":
		log.SetLevel(log.WarnLevel)
	case "error":
		log.SetLevel(log.ErrorLevel)
	default:
		log.SetLevel(log.InfoLevel)
	}
	return opened
}

// logListenFailure reports why the daemon could not take its socket.
//
// A socket another daemon answers on is a refusal, not a bind failure, and it
// needs its own line: the old behaviour removed that socket and bound over it,
// which is how tars ended up with a live daemon nobody could reach (#578).
func logListenFailure(socketPath string, err error) {
	if errors.Is(err, daemon.ErrSocketInUse) {
		log.Error("refusing to start: another harness daemon is already listening",
			"socket", socketPath,
			"err", err,
			"hint", "talk to it (`harness daemon status`), or stop it first (`harness daemon stop`)",
		)
		return
	}
	log.Error("listen failed", "socket", socketPath, "err", err)
}

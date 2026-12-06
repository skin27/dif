package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"dif/api"
	"dif/engine"
	"dif/internal/secret"
	"dif/keystore"
	"dif/message"
	stepdef "dif/steps/definition"
)

type Service struct {
	options                  Options
	logger                   *slog.Logger
	mu                       sync.RWMutex
	runners                  []*engine.Runner // of the generation that runs
	inputs                   map[string]bool  // the channels its flows consume
	ready, started, stopping bool
	readyAt                  time.Time     // when the service first became ready; zero before
	swapping                 bool          // a reload is replacing the generation
	reload                   *reloadStatus // nil without Watch
	work                     engine.Work
	runtime                  *api.Runtime
	stomp                    *api.STOMPServer
	policy                   *api.Policy
	replayToken              string       // of POST /replay; "": the monitor has no such route
	inspectToken             string       // of the /inspect/ routes; "": the monitor has none
	flows                    *flows       // the installed flows of gateway mode; nil otherwise
	auth                     *gatewayAuth // the logins of gateway mode; nil otherwise
	monitorAddr              net.Addr     // where the monitoring listener listens; nil otherwise
	gatewayAddr              net.Addr     // where the management API listens; nil otherwise
	mcpAddr                  net.Addr     // where the MCP endpoint listens; nil otherwise
}

// MonitorAddr returns the address the monitoring listener listens on, or nil
// when it does not (yet).
func (s *Service) MonitorAddr() net.Addr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.monitorAddr
}

// STOMPPasswordEnv holds the passcode of the STOMP login; STOMPPasswordEnv+"_FILE"
// names a file with it.
const STOMPPasswordEnv = "DIF_STOMP_PASSWORD"

func New(o Options, logs io.Writer) *Service {
	var handler slog.Handler = slog.NewJSONHandler(logs, nil)
	if o.LogFormat == "text" {
		handler = slog.NewTextHandler(logs, nil)
	}
	return &Service{options: o, logger: slog.New(handler)}
}

// Run owns startup, supervision and bounded shutdown. ctx signals termination;
// it never directly cancels an accepted message. The executable exits when this
// returns, even if third-party processor code ignores forced cancellation.
func (s *Service) Run(ctx context.Context) (resultErr error) {
	if err := s.options.Validate(); err != nil {
		return err
	}
	token, tokenErr := replayToken()
	if tokenErr != nil {
		return tokenErr
	}
	inspect, inspectErr := inspectToken()
	if inspectErr != nil {
		return inspectErr
	}
	config := api.ChannelConfig{}
	if s.options.Channels != nil {
		config = *s.options.Channels
	}
	config.Logger = s.logger
	runtime, openErr := api.NewRuntime(config)
	if openErr != nil {
		return openErr
	}
	defer func() { resultErr = errors.Join(resultErr, runtime.Close()) }()
	policy, policyErr := s.options.Policy()
	if policyErr != nil {
		return policyErr
	}
	runtime.SetPolicy(policy)
	stompServer, stompErr := s.stompServer(runtime)
	if stompErr != nil {
		return stompErr
	}
	gateway := s.options.GatewayAddress != ""
	var auth *gatewayAuth
	if gateway {
		var authErr error
		if auth, authErr = s.gatewaySetup(); authErr != nil {
			return authErr
		}
	}
	endpoint, mcpErr := s.mcpSetup(runtime)
	if mcpErr != nil {
		return mcpErr
	}
	var store InstallStore
	if gateway && s.options.InstallDir != "" {
		var storeErr error
		if store, storeErr = OpenInstallDir(s.options.InstallDir); storeErr != nil {
			return storeErr
		}
	}
	s.mu.Lock()
	s.runtime = runtime
	s.stomp = stompServer
	s.policy = policy
	s.replayToken = token
	s.inspectToken = inspect
	s.auth = auth
	if gateway {
		s.flows = newFlows(s, runtime, policy, store)
	}
	s.mu.Unlock()
	if gateway {
		defer s.flows.end()
		s.logger.Info("gateway mode: the service starts without flows and takes them only from installs", "gateway_address", s.options.GatewayAddress, "install_dir", s.options.InstallDir)
	}
	if token != "" {
		switch {
		case s.options.MonitorAddress == "":
			s.logger.Warn("replay token set, but the service has no monitoring listener (--monitor-address): nothing can be replayed")
		case runtime.History() == nil:
			s.logger.Warn("replay token set, but the service keeps no message history (channels.history): nothing can be replayed")
		default:
			s.logger.Info("replay enabled on the monitoring listener")
		}
	}
	if inspect != "" {
		switch {
		case s.options.MonitorAddress == "":
			s.logger.Warn("inspect token set, but the service has no monitoring listener (--monitor-address): nothing can be inspected")
		case runtime.History() == nil:
			s.logger.Warn("inspect token set, but the service keeps no message history (channels.history): nothing can be inspected")
		default:
			s.logger.Info("inspect enabled on the monitoring listener")
		}
	}
	var stompDone <-chan struct{}
	if stompServer != nil {
		defer stompServer.Close()
		stompDone = stompServer.Done()
	}
	startup, cancel := context.WithTimeout(ctx, duration(s.options.StartupTimeout))
	defer cancel()
	var monitor, management *http.Server
	listenerErrors := make(chan error, 3) // monitor, gateway and MCP: each sends once at most
	serve := func(srv *http.Server, ln net.Listener, failure error) {
		go func() {
			if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error(failure.Error(), "error", err.Error())
				listenerErrors <- failure
			}
		}()
	}
	if s.options.MonitorAddress != "" {
		ln, err := (&net.ListenConfig{}).Listen(startup, "tcp", s.options.MonitorAddress)
		if err != nil {
			return fmt.Errorf("monitor listener: %w", err)
		}
		s.mu.Lock()
		s.monitorAddr = ln.Addr()
		s.mu.Unlock()
		monitor = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
		serve(monitor, ln, errors.New("monitor listener failed"))
	}
	if gateway {
		// Bound before the stored flows are restored, so that a taken port
		// fails startup before any work; it serves while they are.
		ln, err := (&net.ListenConfig{}).Listen(startup, "tcp", s.options.GatewayAddress)
		if err != nil {
			if monitor != nil {
				monitor.Close()
			}
			return fmt.Errorf("gateway listener: %w", err)
		}
		s.mu.Lock()
		s.gatewayAddr = ln.Addr()
		s.mu.Unlock()
		management = s.gatewayServer()
		serve(management, ln, errors.New("gateway listener failed"))
		s.logger.Info("gateway listener started", "address", ln.Addr().String(), "api_login", auth.password != "", "db_login", auth.users != nil, "public_patterns", len(s.options.GatewayPublic))
	}
	if err := s.listenMCP(startup, endpoint, listenerErrors); err != nil {
		for _, srv := range []*http.Server{monitor, management} {
			if srv != nil {
				srv.Close()
			}
		}
		return err
	}
	// A failed listener also cancels startup, including remote fetches.
	listenerFailure := make(chan error, 1)
	listenerWatchDone := make(chan struct{})
	defer close(listenerWatchDone)
	go func() {
		select {
		case err := <-listenerErrors:
			listenerFailure <- err
			cancel()
		case <-listenerWatchDone:
		}
	}()
	// Constructors are user-extensible and may not support cancellation. Bound
	// the wait without publishing or starting any partially constructed flows.
	preparation := make(chan candidate, 1)
	var before stamps
	beforeOK := false
	if s.options.Watch {
		before, beforeOK = scanInputs(s.options, nil)
	}
	// A watching service starts with no flows when its directories are empty.
	if gateway {
		// A gateway owns no program: every flow it runs is installed.
		preparation <- candidate{&generation{inputs: map[string]bool{}}, nil}
	} else {
		go func() {
			gen, err := s.prepare(startup, resolveMode{allowEmpty: s.options.Watch})
			preparation <- candidate{gen, err}
		}()
	}
	var err error
	var current *generation
	select {
	case result := <-preparation:
		err = result.err
		if staged, ok := err.(*stageError); ok {
			err = staged.err
		}
		if err == nil {
			current = result.gen
			s.setGeneration(current)
			if err = runtime.SyncViews(startup, current.views); err == nil {
				err = s.startRunners(startup, current.runners)
			}
		}
	case <-startup.Done():
		err = startup.Err()
	}
	cancel()
	if err == nil && gateway {
		// The stored flows come back before the service is ready and clients
		// connect, as the flows of a program start; each within a startup
		// budget of its own, so that one does not keep the others out.
		err = s.flows.restore(ctx)
	}
	if err == nil && stompServer != nil {
		err = s.startSTOMP(stompServer)
	}
	if err == nil {
		var w *watcher
		s.mu.Lock()
		s.started = true
		s.ready = true
		if s.readyAt.IsZero() {
			s.readyAt = time.Now()
		}
		if s.options.Watch {
			s.reload = &reloadStatus{Generation: 1, Time: time.Now().UTC().Format(time.RFC3339), Result: reloadOK}
		}
		s.mu.Unlock()
		if s.options.Watch {
			s.logger.Info("service ready", "flows", len(current.runners), "generation", 1)
			// What the program was built from; when the files changed while it
			// was, the first stable scan is loaded.
			after, afterOK := scanInputs(s.options, nil)
			base, baseOK := scanInputs(s.options, current.documents)
			w = newWatcher(s.options, s.logger)
			w.loaded(current.documents, base, beforeOK && afterOK && baseOK && slices.Equal(before, after))
		} else {
			s.logger.Info("service ready", "flows", len(s.runners))
		}
		err = s.supervise(ctx, current, runtime, listenerFailure, stompServer, stompDone, w)
	} else if ctx.Err() != nil {
		err = nil
	}
	select {
	case failure := <-listenerFailure:
		err = failure
	default:
	}
	s.mu.Lock()
	s.ready = false
	s.stopping = true
	started := s.started
	s.mu.Unlock()
	s.logger.Info("service draining")
	shutdown, stop := context.WithTimeout(context.Background(), duration(s.options.ShutdownTimeout))
	defer stop()
	// The MCP endpoint ends first too, as the management API does.
	mcpDone := endpoint.shutdown(shutdown)
	managementDone := make(chan error, 1)
	if management != nil {
		// Management requests end first, before the flows drain: the
		// listener closes now (and the middleware answers 503 to a request
		// on a connection still open); an install in flight ends when the
		// drain stops the installed flows.
		go func() { managementDone <- management.Shutdown(shutdown) }()
	}
	if stompServer != nil {
		// Clients go first: their unacknowledged deliveries return to the
		// channels before the flows drain them.
		stompServer.Close()
	}
	drainErr := s.drain(shutdown, started)
	runtime.StopViews()
	drainErr = errors.Join(drainErr, mcpDone())
	if management != nil {
		if closeErr := <-managementDone; closeErr != nil {
			management.Close()
			drainErr = errors.Join(drainErr, closeErr)
		}
	}
	if monitor != nil {
		if closeErr := monitor.Shutdown(shutdown); closeErr != nil {
			monitor.Close()
			drainErr = errors.Join(drainErr, closeErr)
		}
	}
	if drainErr != nil {
		s.logger.Error("shutdown deadline or source cleanup failure")
	}
	s.logger.Info("service stopped")
	return errors.Join(err, drainErr)
}

// generation is one loaded program: the runners of its flows, built and
// stopped until startRunners. A watching service replaces it on a reload.
type generation struct {
	runners   []*engine.Runner
	views     []api.ViewSpec  // materialized views declared by the program
	inputs    map[string]bool // the channels its flows consume
	documents []string        // its local documents, imports too: what a watcher looks at
	remote    []Document      // its URL documents, used again by a reload
}

// candidate is the outcome of preparing a generation.
type candidate struct {
	gen *generation
	err error
}

// stageError is an error of prepare with the stage that failed, and for a
// refusal by the policy its diagnostics. It reads as the error it wraps.
type stageError struct {
	stage       string
	diagnostics []api.Diagnostic
	err         error
}

func (e *stageError) Error() string { return e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

// prepare resolves, validates and builds a generation without starting it or
// touching the one that runs. Its errors are stageErrors.
func (s *Service) prepare(ctx context.Context, mode resolveMode) (*generation, error) {
	docs, err := resolveContext(ctx, s.options, mode)
	if err != nil {
		return nil, &stageError{stage: stageResolve, err: err}
	}
	gen := &generation{inputs: map[string]bool{}}
	if len(docs) == 0 {
		return gen, ctx.Err() // a watching service without flow files
	}
	for _, d := range docs {
		if d.path == "" {
			gen.remote = append(gen.remote, Document{Name: d.Name, Data: d.Data})
		}
	}
	if mode.allowEmpty {
		// Documents without a flow, such as a library whose flows were
		// deleted: nothing to run, as without flow files.
		if info := docs[0].Program.Info(); len(info.Flows) == 0 {
			gen.documents = localDocuments(info, gen.remote)
			return gen, ctx.Err()
		}
	}
	var runners []*engine.Runner
	loaded, err := docs[0].Program.Load(ctx, s.runtime, s.onResult, nil)
	if err != nil {
		staged := &stageError{stage: stageLoad, err: err}
		if ds := docs[0].Program.Info().CheckPolicy(s.policy); len(ds) > 0 {
			staged.stage, staged.diagnostics = stagePolicy, ds
		}
		return nil, staged
	}
	for _, flow := range loaded.Flows {
		flow.SetLogger(s.logger) // the runner adds the flow id
		runners = append(runners, flow.Runner)
	}
	consumers := map[string]bool{}
	for _, r := range runners {
		input, _ := r.LocalChannels()
		if input != "" {
			consumers[input] = true
		}
	}
	for _, r := range runners {
		_, targets := r.LocalChannels()
		for _, target := range targets {
			if !consumers[target] && !s.consumerOptional(target) {
				return nil, &stageError{stage: stageConsumers, err: fmt.Errorf("flow %q requires a local consumer for %q", r.ID(), target)}
			}
		}
	}
	gen.runners = runners
	gen.views = loaded.Views
	for channel := range consumers {
		gen.inputs[channel] = true
	}
	gen.documents = localDocuments(loaded.Info, gen.remote)
	return gen, ctx.Err()
}

// onResult logs the outcome of a message of flow id that failed, or whose
// error a handler took.
func (s *Service) onResult(id string, res *api.Result, err error) {
	attrs := []any{"flow", id}
	if res != nil {
		attrs = append(attrs, "duration_ms", res.Duration.Milliseconds(), "trace_id", res.Message[message.TraceID], "correlation_id", res.Message[message.CorrelationID])
	}
	if err != nil {
		var stepError *engine.StepError
		if errors.As(err, &stepError) {
			attrs = append(attrs, "step", stepError.Step, "trace_id", stepError.Message[message.TraceID])
		}
		s.logger.Error("message failed", attrs...)
		return
	}
	if res.Err != nil {
		s.logger.Warn("message error handled", attrs...)
	}
}

// consumerOptional reports whether a local channel a flow writes to may lack
// a consumer: a durable queue, or a served topic.
func (s *Service) consumerOptional(target string) bool {
	if s.runtime == nil {
		return false
	}
	// A durable queue can intentionally retain work for a later run,
	// including a dead-letter queue without a live consumer.
	if name, ok := strings.CutPrefix(target, "queue:"); ok && s.runtime.DurableQueue(name) {
		return true
	}
	// STOMP clients may subscribe to a served topic; with none, publication
	// delivers nothing, as for any topic.
	if name, ok := strings.CutPrefix(target, "topic:"); ok && s.runtime.ServedTopic(name) {
		return true
	}
	return false
}

// localDocuments returns the documents of a program that are files: its
// inputs and what they import, without the URL documents.
func localDocuments(info *api.ProgramInfo, remote []Document) []string {
	var paths []string
	for _, d := range info.Documents {
		if !slices.ContainsFunc(remote, func(r Document) bool { return r.Name == d.Name }) {
			paths = append(paths, d.Name)
		}
	}
	return paths
}

// stompServer prepares the listener of the served channels, or returns nil
// when there is none: the passcode comes from DIF_STOMP_PASSWORD (or its
// _FILE companion) and a TLS identity from its keystore. It binds nothing.
func (s *Service) stompServer(runtime *api.Runtime) (*api.STOMPServer, error) {
	srv := runtime.NewSTOMPServer()
	if srv == nil {
		return nil, nil
	}
	passcode, _, err := secret.Env(STOMPPasswordEnv)
	if err != nil {
		return nil, fmt.Errorf("stomp: %w", err)
	}
	if passcode == "" {
		return nil, fmt.Errorf("stomp: set %s or %s_FILE to the passcode of the STOMP login", STOMPPasswordEnv, STOMPPasswordEnv)
	}
	srv.Passcode = passcode
	if t := srv.Config.TLS; t != nil {
		password, given, err := secret.Env("DIF_SERVER_IDENTITY_PASSWORD")
		if err != nil {
			return nil, fmt.Errorf("stomp: %w", err)
		}
		cert, err := keystore.LoadIdentity(t.Identity, password)
		if err != nil {
			if !given && errors.Is(err, keystore.ErrWrongPassword) {
				return nil, fmt.Errorf("stomp: server identity: %w; set DIF_SERVER_IDENTITY_PASSWORD", err)
			}
			return nil, fmt.Errorf("stomp: server identity: %w", err)
		}
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	srv.Logger = s.logger
	return srv, nil
}

// startSTOMP binds the listener once the flows run. A message a client sends
// counts as queued work when a flow consumes its channel; a memory queue that
// only clients consume holds nothing the drain could finish.
func (s *Service) startSTOMP(srv *api.STOMPServer) error {
	tracked := stepdef.WithWorkTracker(context.Background(), &s.work)
	srv.Track = func(channel string) func() {
		// The generation that runs says which queues a flow consumes. While a
		// reload replaces it, what arrives waits in its channel for the new
		// flows and is not work the drain of the old ones could finish.
		s.mu.RLock()
		untracked := s.swapping || strings.HasPrefix(channel, "queue:") && !s.inputs[channel] && !s.flows.consumes(channel)
		s.mu.RUnlock()
		if untracked {
			return func() {}
		}
		return stepdef.TrackWork(tracked, true)
	}
	if err := srv.Start(); err != nil {
		return fmt.Errorf("STOMP listener: %w", err)
	}
	s.logger.Info("STOMP listener started", "address", srv.Addr().String())
	return nil
}

// setGeneration publishes the generation that runs (or is about to).
func (s *Service) setGeneration(gen *generation) {
	s.mu.Lock()
	s.runners, s.inputs = gen.runners, gen.inputs
	s.mu.Unlock()
}

func (s *Service) startRunners(ctx context.Context, runners []*engine.Runner) error {
	return engine.StartGroup(stepdef.WithWorkTracker(api.WithPolicy(ctx, s.policy), &s.work), runners)
}

// drain stops the generation that runs, and in gateway mode the installed
// flows; see drainRunners.
func (s *Service) drain(ctx context.Context, started bool) error {
	s.mu.RLock()
	runners, installed := s.runners, s.flows
	s.mu.RUnlock()
	if installed != nil {
		runners = append(slices.Clone(runners), installed.close(ctx)...)
	}
	return s.drainRunners(ctx, runners, started)
}

// drainRunners stops runners within ctx: external sources first, then the
// accepted work drains while internal consumers still run, then everything
// stops. At the deadline what remains is cancelled. Runners that were never
// started (started false) are only cancelled; runners that already stopped
// are left as they are.
func (s *Service) drainRunners(ctx context.Context, runners []*engine.Runner, started bool) error {
	if !started {
		cancelRunners(runners)
	} else {
		for _, r := range runners {
			input, _ := r.LocalChannels()
			if input == "" {
				r.StopSource()
			}
		}
		for _, r := range runners {
			input, _ := r.LocalChannels()
			if input != "" {
				continue
			}
			select {
			case <-r.SourceDone():
			case <-ctx.Done():
				cancelRunners(runners)
				return ctx.Err()
			}
		}
		if err := s.awaitWork(ctx); err != nil {
			cancelRunners(runners)
			return err
		}
	}
	results := make(chan error, len(runners))
	for _, r := range runners {
		go func() { results <- r.StopContext(ctx) }()
	}
	var errs []error
	for range runners {
		select {
		case err := <-results:
			if err != nil {
				errs = append(errs, err)
			}
		case <-ctx.Done():
			cancelRunners(runners)
			return ctx.Err()
		}
	}
	return errors.Join(errs...)
}

// stallLimit is how long the work counts of a gateway may stay unchanged,
// with nothing active, before a drain stops waiting for the queued work.
const stallLimit = 250 * time.Millisecond

// awaitWork waits within ctx until the accepted work is done. In gateway mode
// a message can wait on a memory queue whose consumer was never installed, or
// was stopped, uninstalled or paused: that work would hold the drain for its
// whole budget, so the wait also ends once nothing is active and the counts
// have not changed for stallLimit.
func (s *Service) awaitWork(ctx context.Context) error {
	if s.options.GatewayAddress == "" {
		return s.work.Wait(ctx)
	}
	waiting, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.work.Wait(waiting) }()
	ticker := time.NewTicker(stallLimit / 10)
	defer ticker.Stop()
	lastActive, lastQueued := s.work.Counts()
	since := time.Now()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			active, queued := s.work.Counts()
			if active != 0 || active != lastActive || queued != lastQueued {
				lastActive, lastQueued, since = active, queued, time.Now()
				continue
			}
			if time.Since(since) >= stallLimit {
				s.logger.Warn("drain leaves queued messages without a consumer", "queued", queued)
				return nil
			}
		}
	}
}

func cancelRunners(runners []*engine.Runner) {
	for _, r := range runners {
		r.Cancel()
	}
}

// watchFailures reports a failure of a source of runners on the channel it
// returns, and logs a source that completes, until stop is called.
func (s *Service) watchFailures(runners []*engine.Runner) (failures <-chan error, stop func()) {
	failed := make(chan error, len(runners))
	watchDone := make(chan struct{})
	for _, r := range runners {
		go func() {
			select {
			case <-r.SourceFailed():
				failed <- fmt.Errorf("flow %q source failed", r.ID())
			case <-r.SourceDone():
				if r.SourceError() != nil {
					failed <- fmt.Errorf("flow %q source failed", r.ID())
				} else {
					s.logger.Info("source completed", "flow", r.ID())
				}
			case <-watchDone:
			}
		}()
	}
	return failed, sync.OnceFunc(func() { close(watchDone) })
}

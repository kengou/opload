// agent.go — the opload agent: a long-lived per-user process that is the only
// one that talks to 1Password, through its SDK (`opload init` and `opload
// doctor` ask the agent). The reason: 1Password approves per process, so one
// long-lived process is asked instead of many short-lived ones. Secrets are
// cached in agent memory only — no secret value is written to disk, which is
// why this file could replace the entire encrypted-disk-cache stack (AES-GCM,
// platform keystores, HMAC filenames, Argon2id) of opload v1.
//
// Trust model (same idea as ssh-agent, except that this agent hands out the
// secret values themselves): the Unix socket lives in a directory that is
// created 0700 and verified to be owned by the current user; directory
// permissions gate who can connect. Any process running as that user can talk
// to the agent, obtain every secret on the agent's list and list the names of
// all vaults, items and fields. It cannot put another secret on the list without
// the user; see secretlist.go. The protocol is one
// JSON request line, one JSON response line, then close.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	agentSockName = "agent.sock"
	agentLockName = "agent.lock"
	agentLogName  = "agent.log"

	// agentOp* are the protocol verbs. "export" returns every profile secret
	// at once (used by `opload env --export` and `opload shell`).
	agentOpGet     = "get"
	agentOpWarm    = "warm"
	agentOpExport  = "export"
	agentOpStatus  = "status"
	agentOpRefresh = "refresh"
	agentOpStop    = "stop"
	agentOpClear   = "clear"
	agentOpCancel  = "cancel" // see clear.go
	// The picker of the menu bar app; see picker.go.
	agentOpVaults = "vaults"
	agentOpItems  = "items"
	agentOpFields = "fields"
	// See addsecret.go, removesecret.go, renamesecret.go and doctor_agent.go.
	agentOpAdd    = "add"
	agentOpRemove = "remove"
	agentOpRename = "rename"
	// The profile file was changed outside opload: take it over, or put it back.
	agentOpUseProfile = "use_profile"
	// Like agentOpUseProfile, with the entries that `opload init` adds to the file.
	agentOpInit           = "init"
	agentOpRestoreProfile = "restore_profile"
	agentOpDoctor         = "doctor"
)

// auditModeReload is the audit mode of agentOpRefresh.
const auditModeReload = "reload"

type agentRequest struct {
	Op   string `json:"op"`
	Name string `json:"name,omitempty"`
	// NewName is what a rename makes of Name.
	NewName string `json:"new_name,omitempty"`
	// Profile is the absolute profile path the client resolved from its own
	// environment. The agent takes its list from the first one that 1Password
	// approves; after that a request for another profile fails. Empty means the
	// agent's own profilePath().
	Profile string `json:"profile,omitempty"`
	// Source says what asked for a clear, one of the clear* sources.
	Source string `json:"source,omitempty"`
	// IDs of 1Password objects, for the picker and `add`. Untrusted: they are
	// checked before anything else is done with them.
	Vault string `json:"vault,omitempty"`
	Item  string `json:"item,omitempty"`
	Field string `json:"field,omitempty"`
	// Entries are what `init` writes, each with the reference the client saw.
	Entries []profileChange `json:"entries,omitempty"`
	// What the client says about itself. The audit log uses the numbers only when
	// the kernel could not be asked, and never takes the name for an actor.
	ClientPID   int    `json:"client_pid,omitempty"`
	ClientPPID  int    `json:"client_ppid,omitempty"`
	ClientPName string `json:"client_pname,omitempty"`

	caller callerInfo // from the kernel, never from the request; see handleConn
}

// Neither a status poll nor a stop writes an audit row or starts a fetch.
// Skip both the client's ps invocation and the agent's process-tree walk.
func (req *agentRequest) needsCaller() bool {
	return req.Op != agentOpStatus && req.Op != agentOpStop
}

type agentResponse struct {
	OK        bool              `json:"ok"`
	Proto     int               `json:"proto"` // set by reply, 0 from a version-1 agent
	Error     string            `json:"error,omitempty"`
	ErrorCode string            `json:"error_code,omitempty"` // one of the codes in wire.go
	Value     string            `json:"value,omitempty"`
	Values    map[string]string `json:"values,omitempty"`
	Warmed    int               `json:"warmed"`
	Failed    int               `json:"failed"`
	// Errors maps each profile entry that warm, refresh or export could not
	// resolve to the reason, ErrorCodes to its code. An export's Values then
	// holds just the entries that resolved.
	Errors     map[string]string `json:"errors,omitempty"`
	ErrorCodes map[string]string `json:"error_codes,omitempty"`
	Status     *agentStatus      `json:"status,omitempty"`
	// Clear only: how many values were dropped, 0 included, or why none were.
	Cleared *int   `json:"cleared,omitempty"`
	Ignored string `json:"ignored,omitempty"`
	// Cancel only: whether a request was there that it ended.
	Cancelled *bool `json:"cancelled,omitempty"`
	// The lists are pointers so that an empty one is sent as [] and a reply to
	// another request has none.
	Vaults        *[]vaultInfo   `json:"vaults,omitempty"`
	Items         *[]itemInfo    `json:"items,omitempty"`
	Fields        *[]fieldInfo   `json:"fields,omitempty"`
	SuggestedName string         `json:"suggested_name,omitempty"` // `fields` only
	Name          string         `json:"name,omitempty"`           // `add`, `remove` and `rename` only
	Added         *bool          `json:"added,omitempty"`          // `add` only
	Removed       *bool          `json:"removed,omitempty"`        // `remove` only
	Renamed       *bool          `json:"renamed,omitempty"`        // `rename` only
	Checks        *[]doctorCheck `json:"checks,omitempty"`

	// lastCheck is set on a reply with a value and never sent: it returns what to
	// send instead when the value may not leave the agent any more.
	lastCheck func() (instead agentResponse, withheld bool)
	// answered, if set, is called when it is settled what is sent; see joinBatch.
	answered func()
}

// cachedValue is keyed by op:// ref, not env var name: a value depends only
// on its ref, so profiles that share a ref share one fetch, and a re-pointed
// entry (or another profile mapping the same name elsewhere) is a miss
// without evicting anything.
type cachedValue struct {
	value string
	// fetchedAt carries no monotonic reading, so age is wall-clock time and
	// system sleep counts toward the TTL.
	fetchedAt time.Time
}

// agentServer holds the in-memory secret cache. ttl is the agent's own cache
// lifetime, fixed when it starts (validateAgentStart reads OPLOAD_CACHE_TTL);
// no request can change it. Each connection is served on
// its own goroutine. mu guards values, lastErrors, fetching, call and the batch
// and is never held across a call to 1Password, so status, clear, cancel and
// stop answer even while a prompt is open.
// turn serializes the batches that call 1Password: prompts come one at a time
// anyway, and a request queued behind a batch re-checks freshness first, so
// concurrent gets don't ask for the same secret twice. See sdkcall.go.
type agentServer struct {
	ctx    context.Context // cancelled on shutdown; ends every batch
	mu     sync.Mutex
	turn   chan struct{}          // holds one while a request has the turn
	call   *sdkCall               // nil while no call to 1Password is out
	values map[string]cachedValue // keyed by op:// ref
	// list is what the agent gives out, nil until 1Password has approved
	// something; see secretlist.go. listMu is held while it or the profile file is
	// changed, and taken before mu.
	list   *secretList
	listMu sync.Mutex
	noted  string // the change of the file last recorded; only for noteProfileChange
	// lastErrors holds the last failed read of an op:// ref until one succeeds.
	lastErrors map[string]readError
	fetching   *fetchState   // nil while no request waits for 1Password
	ttl        time.Duration // how long a cached value stays fresh
	startedAt  time.Time
	logOut     io.Writer // agent's own diagnostics (log file or stderr)

	clearOn clearPolicy   // fixed when the agent starts
	batch   *requestBatch // see currentBatch; nil until the first request after one ended

	watch        lockState     // used while clearOn.lock
	sleepMu      sync.Mutex    // guards slept; taken before mu, never while holding it
	slept        time.Duration // sleptTotal when checkSleep last acted
	dropForSleep func()        // clearSelf(clearSleep), a field so that a test can hold it
	stopping     atomic.Bool   // set before a stop is answered
}

func newAgentServer(ctx context.Context, logOut io.Writer) *agentServer {
	s := &agentServer{
		ctx:        ctx,
		turn:       make(chan struct{}, 1),
		values:     make(map[string]cachedValue),
		lastErrors: make(map[string]readError),
		ttl:        defaultTTL,
		startedAt:  time.Now(),
		logOut:     logOut,
		watch:      lockState{status: lockWatchInactive},
		slept:      sleptTotal(),
	}
	s.dropForSleep = func() { s.clearSelf(clearSleep) }
	return s
}

func agentSocketPath() (string, error) {
	dir, err := runtimeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, agentSockName), nil
}

// runAgentDaemon is the `opload agent run` entrypoint: acquire the
// single-instance lock, bind the socket, and serve until stopped. When
// spawned by a client, stdout/stderr already point at the agent log file.
func runAgentDaemon(stderr io.Writer) error {
	// First of all, before any child process can inherit them.
	dropRefusedEnv()
	// The settings are read once, here, before the lock or the socket exist, so
	// a bad one fails the agent without leaving anything behind.
	cfg, err := validateAgentStart()
	if err != nil {
		return err
	}
	if err := applyAgentSettings(cfg.Settings); err != nil {
		return err
	}
	for _, name := range cfg.Settings.unknown {
		fmt.Fprintf(stderr, "warn: %s: unknown setting %s ignored\n", cfg.Settings.path, name)
	}
	// The agent holds secrets in memory: forbid core dumps.
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
		fmt.Fprintf(stderr, "warn: could not disable core dumps: %v\n", err)
	}

	dir, err := runtimeDir()
	if err != nil {
		return err
	}

	// Single instance per user: hold an flock for the agent's lifetime. If
	// another agent holds it, this one is redundant — exit quietly (the
	// spawn path can race when several shells start at once).
	lockFile, err := lockWithin(filepath.Join(dir, agentLockName), 0)
	if errors.Is(err, errLockHeld) {
		fmt.Fprintln(stderr, "opload agent already running; exiting")
		return nil
	}
	if err != nil {
		return fmt.Errorf("open agent lock: %w", err)
	}
	defer lockFile.Close() // releases the flock on exit

	// Shutdown (SIGINT/SIGTERM or a stop request) cancels ctx: that closes the
	// listener so Accept returns, ends every batch and the lock watch and
	// unblocks connections still waiting on a request line. A call to 1Password
	// that does not return is left behind; the process ends under it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newAgentServer(ctx, stderr)
	srv.ttl = cfg.TTL
	srv.clearOn = cfg.ClearOn
	// Before the socket exists: no request may find an agent without its watch.
	if srv.clearOn.lock {
		if err := srv.startWatching(); err != nil {
			return clearPolicyError(srv.clearOn, fmt.Errorf("watch the screen lock: %w", err))
		}
	}

	sockPath := filepath.Join(dir, agentSockName)
	// We hold the lock, so any existing socket file is stale — remove it.
	os.Remove(sockPath)
	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", sockPath, err)
	}
	// Unlink the socket only on return (below): after in-flight requests have
	// drained and immediately before the flock is released, so shells never
	// see the socket gone while this process still holds the lock (their
	// replacement agent would exit "already running").
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	defer listener.Close()
	defer os.Remove(sockPath)
	if err := os.Chmod(sockPath, 0600); err != nil {
		return fmt.Errorf("chmod socket: %w", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case sig := <-sigCh:
			fmt.Fprintf(stderr, "opload agent: %v, shutting down\n", sig)
			cancel()
		case <-ctx.Done():
		}
	}()
	context.AfterFunc(ctx, func() { listener.Close() })

	fmt.Fprintf(stderr, "opload agent listening on %s (pid %d, ttl %s)\n", sockPath, os.Getpid(), cfg.TTL)
	var wg sync.WaitGroup
	defer wg.Wait()      // runs before the socket/lock cleanup above
	wg.Go(srv.evictLoop) // exits on ctx.Done, which every return below has cancelled
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil // stop request or signal
			}
			cancel()
			return fmt.Errorf("accept: %w", err)
		}
		wg.Go(func() {
			if stop := srv.handleConn(conn); stop {
				cancel()
			}
		})
	}
}

// tracePeerFn is a variable so that a test can choose the caller.
var tracePeerFn = tracePeer

// handleConn serves one request/response exchange. Returns true when the
// client asked the agent to stop. A request that arrives after a stop was
// answered gets no reply, so that nobody mistakes a stopping agent for a
// running one.
func (s *agentServer) handleConn(conn net.Conn) (stop bool) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Minute)) //nolint:errcheck // best-effort guard against wedged clients

	// A client that never sends or stops reading must not hold up shutdown.
	// Give in-flight requests a short chance to send their cancellation reply.
	stopWatch := context.AfterFunc(s.ctx, func() {
		conn.SetDeadline(time.Now().Add(250 * time.Millisecond)) //nolint:errcheck // connection may already be closed
	})
	defer stopWatch()
	var req agentRequest
	line, err := bufio.NewReader(io.LimitReader(conn, 64*1024)).ReadBytes('\n')
	if s.ctx.Err() != nil || (err != nil && len(line) == 0) || s.stopping.Load() {
		return false
	}
	if err := json.Unmarshal(line, &req); err != nil {
		s.reply(conn, failureCode(codeBadRequest, "malformed request: "+err.Error()))
		return false
	}

	ctx, answered := s.accept(req)
	// Before the reply: the client still waits for it, so its process exists. No
	// lock is held, because a trace can take seconds.
	if req.needsCaller() {
		req.caller = tracePeerFn(conn)
	}
	resp := s.answer(ctx, req)
	resp.answered = answered
	stop = req.Op == agentOpStop && resp.OK
	if stop {
		s.stopping.Store(true)
	}
	s.reply(conn, resp)
	return stop
}

// marshalReply is swappable so a test can see the buffer it returns.
var marshalReply = json.Marshal

func (s *agentServer) reply(conn net.Conn, resp agentResponse) {
	resp.Proto = protoVersion
	data, err := marshalReply(resp)
	// As late as possible: writing the audit rows and encoding take time.
	if resp.lastCheck != nil {
		if instead, withheld := resp.lastCheck(); withheld {
			clear(data[:cap(data)])
			instead.answered = resp.answered
			s.reply(conn, instead)
			return
		}
	}
	if resp.answered != nil {
		resp.answered() // before the client can know the answer and act on it
	}
	if err != nil {
		data = []byte(marshalFailureReply)
	}
	line := append(data, '\n') //nolint:gocritic // both slices are needed below
	// The line can hold values. Overwriting it leaves fewer copies in memory; the
	// strings in resp and copies inside the standard library remain. Two calls,
	// because append may have moved the line to another buffer.
	defer clear(data[:cap(data)])
	defer clear(line[:cap(line)])
	if _, err := conn.Write(line); err != nil {
		fmt.Fprintf(s.logOut, "warn: write response: %v\n", err)
	}
}

// handle answers a request whose caller is known. The order of its two steps
// matters: first accept forgets what a sleep made invalid and takes the context
// that a clear or a cancel ends, then answer asks whether the screen is locked.
// handleConn traces the caller between them, so what happens meanwhile ends the
// request. A lock after that ends the context the handler already holds, and
// reply looks once more before it sends a value.
func (s *agentServer) handle(req agentRequest) agentResponse {
	ctx, answered := s.accept(req)
	defer answered()
	return s.answer(ctx, req)
}

// accept is the first step of a request; see handle and joinBatch.
func (s *agentServer) accept(req agentRequest) (ctx context.Context, answered func()) {
	s.checkSleep(true)
	return s.joinBatch(req)
}

// answer is the second step of a request; ctx is from accept.
func (s *agentServer) answer(ctx context.Context, req agentRequest) agentResponse {
	if resp, refused := s.refuseRequest(req); refused {
		return resp
	}
	resp := s.dispatch(ctx, req)
	if resp.Value != "" || len(resp.Values) > 0 {
		resp.lastCheck = s.lastCheck(ctx, req, resp)
	}
	return resp
}

func (s *agentServer) dispatch(ctx context.Context, req agentRequest) agentResponse {
	switch req.Op {
	case agentOpGet:
		return s.handleGet(ctx, req)
	case agentOpWarm:
		return s.handleWarm(ctx, req)
	case agentOpExport:
		return s.handleExport(ctx, req)
	case agentOpStatus:
		return s.handleStatus(req)
	case agentOpRefresh:
		return s.handleRefresh(ctx, req)
	case agentOpClear:
		return s.handleClear(req)
	case agentOpCancel:
		return s.handleCancel(req)
	case agentOpStop:
		return agentResponse{OK: true}
	case agentOpVaults:
		return s.handleVaults(ctx, req)
	case agentOpItems:
		return s.handleItems(ctx, req)
	case agentOpFields:
		return s.handleFields(ctx, req)
	case agentOpAdd:
		return s.handleAdd(ctx, req)
	case agentOpRemove:
		return s.handleRemove(req)
	case agentOpRename:
		return s.handleRename(req)
	case agentOpUseProfile, agentOpInit:
		return s.handleUseProfile(ctx, req)
	case agentOpRestoreProfile:
		return s.handleRestoreProfile(req)
	case agentOpDoctor:
		return s.handleDoctor(ctx, req)
	default:
		return unknownOp(req)
	}
}

func unknownOp(req agentRequest) agentResponse {
	return failureCode(codeUnknownOp, fmt.Sprintf("unknown op %q", req.Op))
}

// audit records what happened to one profile entry. Item is the profile env-var
// name; Vault comes from the entry's op:// ref. cached is true for a value served
// from the cache, false when 1Password was asked, and nil, which omits the
// field, for neither.
func (s *agentServer) audit(req agentRequest, mode string, e profileEntry, cached *bool, err error) {
	s.writeAudit(req, auditEntry{
		Mode:   mode,
		Vault:  refVault(e.Ref),
		Item:   e.Name,
		Cached: cached,
		Error:  auditErrorText(err),
	})
}

// writeAudit adds the process that sent req to entry and appends it to the log.
// The name the client gave itself stays in pname; it is no actor.
func (s *agentServer) writeAudit(req agentRequest, entry auditEntry) {
	entry.PID, entry.PPID = req.ClientPID, req.ClientPPID
	if req.caller.PID != 0 {
		entry.PID, entry.PPID = req.caller.PID, req.caller.PPID
	}
	entry.PName = cleanLabel(req.ClientPName)
	entry.Actor, entry.Via, entry.Context = req.caller.Actor, req.caller.Via, req.caller.Context
	entry.Trace = req.caller.Trace
	writeAuditEntry(entry, s.logOut)
}

// auditErrorText is the error of an audit entry: just the code for a value that
// a lock, a clear or a cancel withheld, else the text.
func auditErrorText(err error) string {
	if err == nil {
		return ""
	}
	switch code := errorCodeOf(err); code {
	case codeLocked, codeCleared, codeCancelled:
		return code
	default:
		return err.Error()
	}
}

// notServed is the audit's cached flag for a value that is withheld after all: a
// hit that was not sent is none.
func notServed(cached *bool) *bool {
	if cached != nil && *cached {
		return nil
	}
	return cached
}

// requestProfilePath returns the profile path the request targets: the
// client-resolved req.Profile; empty means the agent's own profilePath().
func requestProfilePath(req agentRequest) (string, error) {
	if req.Profile != "" {
		return req.Profile, nil
	}
	return profilePath()
}

// fresh returns the cached value of e's ref if it is no older than the agent's
// ttl by the wall clock.
func (s *agentServer) fresh(e profileEntry) (cachedValue, bool) {
	s.mu.Lock()
	cv, ok := s.values[e.Ref]
	s.mu.Unlock()
	if !ok || nowFunc().Sub(cv.fetchedAt) > s.ttl {
		return cachedValue{}, false
	}
	return cv, true
}

// beginFetch makes status show that 1Password is asked for kind and which caller
// asked, until end is called. Its user has the turn from before the call until
// after end.
func (s *agentServer) beginFetch(kind string, caller callerInfo) (end func()) {
	s.setFetching(&fetchState{
		Since: nowFunc().UTC().Format(time.RFC3339),
		Kind:  kind,
		Actor: caller.Actor,
		Via:   caller.Via,
	})
	return func() { s.setFetching(nil) }
}

func (s *agentServer) setFetching(f *fetchState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetching = f
}

// abortsBatch reports whether a failure is about 1Password or the request as a
// whole (a call that failed as such, not approved, no answer, no app or account, an open prompt, a locked
// screen, a clear or a cancel, agent shutting down), so that only the first
// entry of the batch reports it as its own.
func abortsBatch(err error) bool {
	if _, ok := errors.AsType[callError](err); ok {
		return true
	}
	return slices.ContainsFunc([]error{errNotSignedIn, errAppMissing, errAppUnreachable, errNoAccount, errRefused, errPromptOpen, errRateLimited},
		func(target error) bool { return errors.Is(err, target) }) ||
		errors.Is(err, errLocked) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
}

// batchStoppedErr is the error for an entry a batch skipped after name's
// fetch failed with an abortsBatch error.
func batchStoppedErr(name string, cause error) error {
	return fmt.Errorf("not fetched — batch stopped at %s: %w", name, cause)
}

// wantedOutcome is what a warmStale batch did for the entry the caller asked
// for, as seen at the moment the batch reached it.
type wantedOutcome struct {
	value  string // set when err is nil
	cached *bool  // as in audit; nil also when the batch skipped it
	err    error
}

// batchResult is what a warmStale batch did.
type batchResult struct {
	warmed int           // entries other than `wanted`
	failed entryFailures // the same, skipped entries included
	wanted wantedOutcome // the entry the caller asked for, if any
	cause  error         // why entries failed: what stopped the batch, else the first failure
}

// warmStale fetches every profile entry that is missing or expired, in
// profile order, in one call of THIS process — which is the whole point of the
// agent: an approval given to it covers the whole batch. Entries other than
// `wanted` log mode "warm" and their failures are non-fatal; the caller
// audits `wanted` from the returned result. A failure that would repeat for
// every entry (abortsBatch) stops the batch and is returned as cause; the
// remaining stale entries fail with batchStoppedErr. Once ctx
// has ended, the caller must not use the result as a success.
//
// The caller has the turn until end, and calls keep before it.
func (s *agentServer) warmStale(ctx context.Context, req agentRequest, list *secretList, wanted string) (res batchResult, batch *load, end func()) {
	entries := list.entries
	end, turnErr := s.takeTurn(ctx)
	if turnErr != nil {
		end = func() {}
	}
	batch = s.newLoad(ctx, list.path, entries, false, turnErr)
	var skipErr error // set once a fetch fails with an abortsBatch error
	fetching := false
	for _, e := range entries {
		if cv, ok := batch.fresh(e); ok {
			if e.Name == wanted {
				res.wanted = wantedOutcome{value: cv.value, cached: new(true)}
			}
			continue
		}
		if !fetching && turnErr == nil {
			fetching = true
			defer s.beginFetch(fetchKindLoad, req.caller)()
		}
		attempted := skipErr == nil
		var cv cachedValue
		var cached *bool
		fetchErr := skipErr
		if attempted {
			cv, cached, fetchErr = batch.fetch(e)
			if abortsBatch(fetchErr) {
				res.cause = fetchErr
				skipErr = batchStoppedErr(e.Name, fetchErr)
			}
		}
		if res.cause == nil {
			res.cause = fetchErr
		}
		if e.Name == wanted {
			res.wanted = wantedOutcome{value: cv.value, cached: cached, err: fetchErr}
			continue
		}
		if fetchErr != nil {
			res.failed.add(e.Name, fetchErr)
			if attempted {
				s.audit(req, agentOpWarm, e, cached, fetchErr)
				fmt.Fprintf(s.logOut, "warn: warm %s: %v\n", e.Name, fetchErr)
			}
			continue
		}
		res.warmed++
		s.audit(req, agentOpWarm, e, cached, nil)
	}
	return res, batch, end
}

func (s *agentServer) handleGet(ctx context.Context, req agentRequest) agentResponse {
	list, err := s.listFor(req)
	if err != nil {
		return failure(err)
	}
	entries := list.entries
	var entry *profileEntry
	for i := range entries {
		if entries[i].Name == req.Name {
			entry = &entries[i]
			break
		}
	}
	if entry == nil {
		if s.heldList() != nil {
			return failureCode(codeUnknownName, req.Name+" is not on the agent's list — add it with `opload init` or in the Opload app; "+
				"after an edit of the profile, use the changed file in the app or run `opload agent stop`")
		}
		return failureCode(codeUnknownName, req.Name+" is not in the profile — run `opload init` or edit the profile")
	}

	if cv, ok := s.fresh(*entry); ok {
		if err := s.withheld(ctx); err != nil {
			s.audit(req, agentOpGet, *entry, nil, err)
			return failure(err)
		}
		s.audit(req, agentOpGet, *entry, new(true), nil)
		return agentResponse{OK: true, Value: cv.value}
	}

	// Cache miss: batch-fetch every stale entry now: the same request that
	// reads the wanted secret pre-warms the rest, so later first-touches are hits.
	// The outcome is what the batch saw for this entry, so there is no second
	// freshness check: a short TTL cannot turn a successful read into an error.
	res, batch, end := s.warmStale(ctx, req, list, entry.Name)
	defer end()
	defer batch.keep() //nolint:errcheck // lastCheck finds the same before the value is sent
	got := res.wanted
	withheld := s.withheld(ctx) // also what happened while the batch read the other entries
	if withheld != nil {
		got.err = withheld
	}
	if got.err != nil {
		s.audit(req, agentOpGet, *entry, notServed(got.cached), got.err)
		if withheld != nil {
			return failure(withheld)
		}
		return failure(fmt.Errorf("resolve %s: %w", entry.Name, got.err))
	}
	s.audit(req, agentOpGet, *entry, got.cached, nil)
	return agentResponse{OK: true, Value: got.value}
}

func (s *agentServer) handleWarm(ctx context.Context, req agentRequest) agentResponse {
	list, err := s.listFor(req)
	if err != nil {
		return failure(err)
	}
	entries := list.entries
	res, batch, end := s.warmStale(ctx, req, list, "")
	defer end()
	if err := batch.keep(); err != nil {
		return res.failed.in(failure(err)) // also when it read something before that
	}
	if n := res.failed.count(); n > 0 && res.warmed == 0 && !s.anyFresh(entries) {
		return res.failed.in(failure(fmt.Errorf("loading failed for all %d entries: %w", n, res.cause)))
	}
	return res.failed.in(agentResponse{OK: true, Warmed: res.warmed})
}

// handleRefresh rereads every profile entry regardless of freshness, in
// one call and with the turn: it waits for a batch already running (so no
// read started before it can publish a stale value afterwards) and no other
// batch runs meanwhile. A successful read replaces the cached value; a failed
// one leaves the cached value and its age alone. A ref shared by several entries
// is read once and its outcome counts for each of them.
func (s *agentServer) handleRefresh(ctx context.Context, req agentRequest) agentResponse {
	list, err := s.listFor(req)
	if err != nil {
		return failure(err)
	}
	entries := list.entries
	done, turnErr := s.takeTurn(ctx)
	if turnErr == nil {
		defer done()
		defer s.beginFetch(fetchKindLoad, req.caller)()
	}
	batch := s.newLoad(ctx, list.path, entries, true, turnErr)
	var cause error   // what stopped the batch, else the first failure
	var skipErr error // set once a fetch fails with an abortsBatch error
	var failed entryFailures
	refreshed := 0
	outcome := make(map[string]error, len(entries)) // by ref, nil = refreshed
	for _, e := range entries {
		fetchErr, seen := outcome[e.Ref]
		if !seen {
			if skipErr != nil {
				fetchErr = skipErr
			} else {
				var cached *bool
				_, cached, fetchErr = batch.fetch(e)
				outcome[e.Ref] = fetchErr
				s.audit(req, auditModeReload, e, cached, fetchErr)
				if fetchErr != nil {
					fmt.Fprintf(s.logOut, "warn: reload %s: %v\n", e.Name, fetchErr)
				}
				if abortsBatch(fetchErr) {
					cause = fetchErr
					skipErr = batchStoppedErr(e.Name, fetchErr)
				}
			}
		}
		if fetchErr == nil {
			refreshed++
			continue
		}
		failed.add(e.Name, fetchErr)
		if cause == nil {
			cause = fetchErr
		}
	}
	if err := batch.keep(); err != nil {
		return failed.in(failure(err)) // also when it read something before that
	}
	if refreshed > 0 {
		return failed.in(agentResponse{OK: true, Warmed: refreshed})
	}
	if cause == nil {
		cause = errors.New("the profile has no entries")
	}
	return failed.in(failure(fmt.Errorf("reload failed for all %d entries: %w; cached values kept", failed.count(), cause)))
}

// evictInterval is how often the daemon drops expired values and checks its lock
// watch; a variable so a test can shorten it.
var evictInterval = time.Minute

// evictExpired deletes every cached value older than the agent's ttl, whether
// or not its entry is still in a profile. Go cannot scrub the freed memory,
// but the value stops being reachable.
func (s *agentServer) evictExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowFunc()
	for ref, cv := range s.values {
		if now.Sub(cv.fetchedAt) > s.ttl {
			delete(s.values, ref)
		}
	}
}

// evictLoop calls checkSleep, evictExpired, checkWatch and noteProfileChange
// every evictInterval until the server's ctx is done.
func (s *agentServer) evictLoop() {
	t := time.NewTicker(evictInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.checkSleep(false)
			s.evictExpired()
			s.checkWatch()
			s.noteProfileChange()
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *agentServer) anyFresh(entries []profileEntry) bool {
	for _, e := range entries {
		if _, ok := s.fresh(e); ok {
			return true
		}
	}
	return false
}

// handleExport returns every profile secret that resolves. Like get/warm, a
// failing entry doesn't sink the rest: it is left out of Values and reported
// in Errors and ErrorCodes (and counted in Failed). The response is an error
// only when nothing resolved, or when the values may not leave the agent any
// more (see withheld). The entries that resolved are audited once that is known.
func (s *agentServer) handleExport(ctx context.Context, req agentRequest) agentResponse {
	list, err := s.listFor(req)
	if err != nil {
		return failure(err)
	}
	entries := list.entries
	values := make(map[string]string, len(entries))
	type resolved struct {
		entry  profileEntry
		cached *bool
	}
	var served []resolved
	var failed entryFailures
	var cause error   // what stopped the batch, else the first failure
	var skipErr error // set once a fetch fails with an abortsBatch error
	var batch *load   // set once a fetch is needed
	var turnErr error
	fetching := false
	for i, e := range entries {
		var cv cachedValue
		var isFresh bool
		if batch != nil {
			cv, isFresh = batch.fresh(e)
		} else if cv, isFresh = s.fresh(e); !isFresh {
			// Take the turn only once a fetch is needed; newLoad looks again, as a
			// batch we waited on may have filled entries.
			var done func()
			if done, turnErr = s.takeTurn(ctx); turnErr == nil {
				defer done()
			}
			batch = s.newLoad(ctx, list.path, entries[i:], false, turnErr)
			defer batch.keep() //nolint:errcheck // lastCheck finds the same before the values are sent
			cv, isFresh = batch.fresh(e)
		}
		cached := new(true)
		if !isFresh {
			if !fetching && turnErr == nil {
				fetching = true
				defer s.beginFetch(fetchKindLoad, req.caller)()
			}
			attempted := skipErr == nil
			err := skipErr
			if attempted {
				cv, cached, err = batch.fetch(e)
				if abortsBatch(err) {
					skipErr = batchStoppedErr(e.Name, err)
				}
			}
			if err != nil {
				if attempted {
					s.audit(req, agentOpExport, e, cached, err)
				}
				failed.add(e.Name, err)
				if cause == nil || attempted && abortsBatch(err) {
					cause = fmt.Errorf("resolve %s: %w", e.Name, err)
				}
				continue
			}
		}
		served = append(served, resolved{e, cached})
		values[e.Name] = cv.value
	}
	withheld := s.withheld(ctx)
	for _, r := range served {
		if withheld != nil {
			r.cached = notServed(r.cached)
		}
		s.audit(req, agentOpExport, r.entry, r.cached, withheld)
	}
	if withheld != nil {
		return failed.in(failure(withheld))
	}
	if cause != nil && len(values) == 0 {
		return failed.in(failure(cause))
	}
	return failed.in(agentResponse{OK: true, Values: values})
}

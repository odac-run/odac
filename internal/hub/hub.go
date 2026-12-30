// Package hub is the Go port of server/src/Hub.js (+ Hub/WebSocket.js in
// ws.go/signer.go and Hub/Terminal.js in terminal.go): the cloud agent —
// signed WebSocket link, inbound command dispatch, periodic task pushes,
// log-stream forwarding, terminal sessions and the HTTP API (auth/app).
//
// Deviations from Node (deliberate):
//   - onConnect's four initial task pushes run sequentially on one tracked
//     goroutine (Node fires four un-awaited async calls whose sends
//     interleave nondeterministically).
//   - Task/command work runs on goroutines tracked by a WaitGroup so tests
//     can drain them; Node relied on the event loop settling.
//   - Where JS object insertion order leaks into outbound payloads built
//     from Go maps (task envelopes carrying decoded config), keys are
//     emitted sorted — the Hub re-verifies our bytes as-sent, so any fixed
//     order is valid (see internal/jscanon).
//   - Unverifiable messages are logged with the splice reason; Node logs
//     the same two lines from MessageSigner + Hub.
package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"odac/internal/api"
	"odac/internal/applog"
	"odac/internal/appmgr"
	"odac/internal/config"
	"odac/internal/dataplane"
	"odac/internal/docker"
	"odac/internal/jscanon"
	"odac/internal/lang"
	"odac/internal/logx"
	"odac/internal/report"
)

// DefaultURL is the production Hub endpoint; ODAC_HUB_URL overrides.
const DefaultURL = "https://hub.odac.run"

// AppService is the slice of appmgr.Manager the command table calls.
type AppService interface {
	Create(caller api.Caller, config any) *api.Result
	GetBuildStats(id any) *api.Result
	Delete(caller api.Caller, id any, purge bool) *api.Result
	GetEnv(id any) *api.Result
	DeleteEnv(id any, keys []string) *api.Result
	LinkEnv(id any, target string) *api.Result
	SetEnv(id any, env map[string]any) *api.Result
	UnlinkEnv(id any, target string) *api.Result
	List(detailed bool) *api.Result
	SetNetworks(id any, networks []any, payloadOK bool) *api.Result
	SetNetworkMode(id any, mode string) *api.Result
	SetIsolated(id any, isolated bool) *api.Result
	SetPorts(id any, portsPayload []any, payloadOK bool) *api.Result
	SetVolumes(id any, volumes []any, payloadOK bool) *api.Result
	Redeploy(payload appmgr.RedeployPayload) *api.Result
	FetchSource(payload appmgr.SourceFetchPayload) *api.Result
	SetImage(payload appmgr.ImageSetPayload) appmgr.ImageSetResult
	Rollback(payload appmgr.RollbackPayload) appmgr.RollbackResult
	Restart(id any) *api.Result
	Start(id any) *api.Result
	Stop(id any) *api.Result
	SubscribeToLogs(appName string, cb func(applog.Entry)) func()
}

// DNSService is the slice of dataplane.DNS the command table calls.
type DNSService interface {
	Record(args ...map[string]any)
	Delete(args ...map[string]any)
	List(domainArg any) api.Result
	SetNameservers(domainArg, hostsArg any) api.Result
	CheckNameservers(domainArg any) api.Result
}

// DomainService is the slice of domains.Domain the command table calls.
type DomainService interface {
	Add(caller api.Caller, domainArg, appID any) api.Result
	Delete(caller api.Caller, domainArg any, skipSync bool) api.Result
	List(appIDArg any) api.Result
}

// MTLSService is the slice of domains.MTLS the command table calls. The hub
// acts for the server's owner, so it passes api.Operator where a caller is asked.
type MTLSService interface {
	Import(caller api.Caller, optsArg any) api.Result
	Issue(caller api.Caller, domainArg, optsArg any) api.Result
	List(caller api.Caller, domainArg any) api.Result
	Revoke(caller api.Caller, fingerprintArg any) api.Result
	Scope(fingerprintArg, hostsArg any) api.Result
	Set(domainArg, modeArg, optsArg any) api.Result
}

// BackupService is the slice of the backup service (internal/backup/service)
// the command table calls. Each method takes its command's payload. The hub
// acts for the server's owner, so Key gets api.Operator. Staging a restore of
// ODAC's own state is left out on purpose: it is for a freshly installed
// server and stays on the local CLI.
type BackupService interface {
	Targets() api.Result
	PrepareTarget(payload any) api.Result
	ConfirmTarget(payload any) api.Result
	CancelTarget(payload any) api.Result
	UpdateTarget(payload any) api.Result
	DeleteTarget(payload any) api.Result
	AdoptTarget(payload any) api.Result
	TargetServers(payload any) api.Result
	Key(caller api.Caller, payload any) api.Result
	Jobs() api.Result
	CreateJob(payload any) api.Result
	UpdateJob(payload any) api.Result
	DeleteJob(payload any) api.Result
	RunJob(payload any) api.Result
	Retired() api.Result
	PurgeRetired(payload any) api.Result
	Coverage() api.Result
	Status() api.Result
	History(payload any) api.Result
	Points(payload any) api.Result
	PreviewRestore(payload any) api.Result
	StartRestore(payload any) api.Result
	CancelRestore(payload any) api.Result
	Restores() api.Result
	SnapshotStatus() api.Result
	SnapshotPoints(payload any) api.Result
	SnapshotHistory(payload any) api.Result
	SnapshotSettings() api.Result
	UpdateSnapshotSettings(payload any) api.Result
	TakeSnapshot(payload any) api.Result
	DeleteSnapshot(payload any) api.Result
	PreviewSnapshotRestore(payload any) api.Result
	StartSnapshotRestore(payload any) api.Result
}

// ProxyService is the slice of dataplane.Proxy the command table calls.
type ProxyService interface {
	SetTunnels(tunnels []dataplane.Tunnel) int
}

// AnalyticsService is the slice of internal/analytics the command table calls
// (ANALYTICS_PLAN.md §9.5 to §9.7).
type AnalyticsService interface {
	// Configure applies analytics.config.
	Configure(payload any) api.Result
	// SendBatches hands up to four spooled batches to send, which reports
	// whether the link took each message.
	SendBatches(send func(id, body string) bool)
	// Ack deletes the batches analytics.ack names.
	Ack(payload any) api.Result
}

// ReportService is the slice of internal/report/service the command table calls.
type ReportService interface {
	// Configure applies report.config and returns the owner's consent.
	Configure(payload any) api.Result
	// List returns the reports the server holds and the last ones it sent.
	List() api.Result
	// SendBatch hands the batch that is due to send, which reports whether the
	// link took it.
	SendBatch(send func(id, body string) bool)
	// Ack takes report.ack for a batch that arrived.
	Ack(payload any) api.Result
}

// MailService is the slice of dataplane.Mail the command table calls.
// Send is left out: mail sending stays on the local API.
type MailService interface {
	Create(email, password, retype any) api.Result
	Delete(email any) api.Result
	List(domain any) api.Result
	ListAll() api.Result
	Password(email, password, retype any) api.Result
}

// TerminalExec is one container shell session (docker.Terminal's surface).
type TerminalExec interface {
	Write(data []byte) bool
	Resize(cols, rows int) bool
	Close(reason string)
	Closed() bool
}

// ContainerService is the slice of docker.Client the Hub calls.
type ContainerService interface {
	GetStats(name string, nowMs int64) *docker.Stats
	SubscribeToBuildLogs(appName string, cb func(applog.Entry)) func()
	GetLastBuildLog(appName string) string
	CreateTerminalSession(appName string, opts docker.TerminalOptions) (TerminalExec, error)
}

// Deps carries the Hub's collaborators. App/Container may be nil on a
// docker-less host (their commands answer failure); SysUpdate stays nil
// until task 3.7 lands the updater.
type Deps struct {
	App       AppService
	DNS       DNSService
	Domain    DomainService
	MTLS      MTLSService
	Backup    BackupService
	Proxy     ProxyService
	Mail      MailService
	Container ContainerService
	Analytics AnalyticsService
	Report    ReportService
	SysInfo   func() jscanon.Obj
	SysStats  func() jscanon.Obj
	// DiskHealth reads the physical disks' SMART data, one entry per disk. It
	// may take minutes, and is empty when there is nothing to report.
	DiskHealth func() []any
	SysUpdate  func() (any, error)
}

// command mirrors one entry of Node's this.commands table.
type command struct {
	fn          func(payload any) (any, error)
	triggers    []string
	interval    time.Duration
	hasInterval bool // configure() eligibility survives interval=0
	lastRun     time.Time
	// long marks a command that can outlive the socket it came on; it is
	// remembered by request id (operations.go). With once, the same request
	// id never runs it a second time.
	long, once bool
}

// Hub mirrors the Hub.js singleton.
type Hub struct {
	cfg  *config.Store
	log  *logx.Logger
	deps Deps

	ws        *wsClient
	terminals *terminalManager

	baseURL string
	wsURL   string

	// Test seams.
	now      func() time.Time
	sleep    func(time.Duration)
	postJSON func(url string, body []byte, headers map[string]string) (*httpResponse, error)

	bg sync.WaitGroup

	mu       sync.Mutex
	active   bool
	commands map[string]*command
	order    []string
	logSubs  map[string]func()

	ops operations
}

// New wires a Hub against baseURL (pass DefaultURL or the ODAC_HUB_URL
// override; Node computes the same at module load).
func New(cfg *config.Store, baseURL string, deps Deps) *Hub {
	h := &Hub{
		cfg:      cfg,
		log:      logx.New("Hub"),
		deps:     deps,
		ws:       newWSClient(),
		baseURL:  strings.TrimSuffix(baseURL, "/"),
		now:      time.Now,
		sleep:    time.Sleep,
		commands: map[string]*command{},
		logSubs:  map[string]func(){},
	}
	h.ops.now = func() time.Time { return h.now() }
	// HUB_URL.replace(/^http/, 'ws') + '/ws'
	h.wsURL = "ws" + strings.TrimPrefix(h.baseURL, "http") + "/ws"
	h.postJSON = defaultPostJSON

	h.terminals = newTerminalManager(h.wsURL, func() string {
		token, _ := h.hubConfig()
		return token
	}, cfg, deps.Container)

	h.buildCommands()

	h.ws.onConnect = func() {
		h.spawn(func() {
			for _, task := range []string{"system.info", "app.list", "dns.list", "domain.list", "mail.list", "domain.mtls.cert.list"} {
				h.triggerSync(task)
			}
		})
	}
	h.ws.onMessage = h.handleMessage
	h.ws.onDisconnect = func(ev closeEvent) {
		h.log.Log("[Hub] Disconnected from Cloud. Cleaning up active log streams...")
		h.unsubscribeAllLogs()
		h.terminals.closeAll()
		h.applyCloseReason(ev)
	}
	return h
}

func (h *Hub) spawn(fn func()) {
	h.bg.Add(1)
	go func() {
		defer h.bg.Done()
		fn()
	}()
}

// register appends one command preserving Node's table insertion order
// (check() iterates Object.entries in that order).
func (h *Hub) register(name string, c *command) {
	c.hasInterval = c.interval != 0
	h.commands[name] = c
	h.order = append(h.order, name)
}

// Start ports start().
func (h *Hub) Start() {
	h.mu.Lock()
	h.active = true
	h.mu.Unlock()
	h.log.Log("Hub Service started")
}

// Stop ports stop().
func (h *Hub) Stop() {
	h.mu.Lock()
	h.active = false
	h.mu.Unlock()
	h.terminals.closeAll()
	h.ws.disconnect()
	h.log.Log("Hub Service stopped")
}

// Check ports check(): rides the 1s system tick.
func (h *Hub) Check() {
	h.mu.Lock()
	active := h.active
	h.mu.Unlock()
	if !active {
		return
	}

	token, _ := h.hubConfig()
	if token == "" {
		return
	}

	if !h.ws.connected() {
		if h.ws.shouldReconnect() {
			h.ws.connect(h.wsURL, token)
		}
		return
	}

	now := h.now()
	for _, name := range h.order {
		h.mu.Lock()
		cmd := h.commands[name]
		due := cmd.interval > 0 && now.Sub(cmd.lastRun) >= cmd.interval
		if due {
			cmd.lastRun = now
		}
		h.mu.Unlock()
		if due {
			task := name
			h.spawn(func() { h.executeTask(task) }) // without blocking the loop
		}
	}
}

// Triggers returns the lists a command re-sends after it ran. The local API
// sends the same backup actions, and re-sending the same lists after them
// keeps the dashboard current whichever door a change came through.
// It reports false for a command the table does not have.
func (h *Hub) Triggers(name string) ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cmd := h.commands[name]
	if cmd == nil {
		return nil, false
	}
	return append([]string(nil), cmd.triggers...), true
}

// Trigger re-runs (and re-sends) a task after an event; the appmgr Hub seam.
// Fire-and-forget like Node's un-awaited trigger() calls.
func (h *Hub) Trigger(name string) {
	h.spawn(func() { h.triggerSync(name) })
}

func (h *Hub) triggerSync(name string) {
	h.mu.Lock()
	cmd := h.commands[name]
	if cmd == nil {
		h.mu.Unlock()
		return
	}
	if cmd.interval > 0 {
		cmd.lastRun = h.now() // reset timer if it's a task
	}
	h.mu.Unlock()
	h.executeTask(name)
}

func (h *Hub) executeTask(name string) {
	if !h.ws.connected() {
		return
	}
	h.mu.Lock()
	cmd := h.commands[name]
	h.mu.Unlock()
	if cmd == nil {
		return
	}
	data, err := runFn(cmd.fn, nil)
	if err != nil {
		h.log.Log("Task %s error: %s", name, err.Error())
		return
	}
	if data != nil { // Node: undefined → nothing to send
		h.sendSignedMessage(name, data)
	}
}

// runFn invokes a command fn converting panics into errors, the equivalent
// of Node's try/catch around every handler (same policy as api.runHandler).
func runFn(fn func(payload any) (any, error), payload any) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			report.Recovered(r)
			err = fmt.Errorf("%v", r)
		}
	}()
	return fn(payload)
}

// processCommand ports processCommand(): dispatch, optional response,
// trigger fan-out.
func (h *Hub) processCommand(action string, payload any, requestID any) {
	h.mu.Lock()
	cmd := h.commands[action]
	h.mu.Unlock()
	if action == "" || cmd == nil {
		h.log.Log("Invalid or unknown command received: %s", action)
		// An answer instead of silence lets the Cloud tell an agent that
		// predates an action apart from one that is slow or gone.
		if jsTruthy(requestID) {
			h.sendCommandResponse(requestID, cmdResult{
				success: false, hasSuccess: true,
				message: "unknown action", hasMessage: true,
			})
		}
		return
	}

	opID := ""
	if cmd.long {
		opID, _ = requestID.(string)
	}
	if opID != "" {
		switch state, result := h.ops.begin(opID, cmd.once); state {
		case operationRunning:
			h.log.Log("Command %s is still running, its answer follows", action)
			return
		case operationDone:
			h.log.Log("Command %s already ran, answering again", action)
			h.sendCommandResponse(requestID, result)
			return
		}
	}

	h.log.Log("Processing command: %s", action)

	h.mu.Lock()
	if cmd.interval > 0 {
		cmd.lastRun = h.now()
	}
	h.mu.Unlock()

	result, err := runFn(cmd.fn, payload)
	if err != nil {
		h.log.Log("Command execution failed: %s", err.Error())
		h.answer(opID, requestID, cmdResult{
			success: false, hasSuccess: true,
			message: err.Error(), hasMessage: true,
		})
		return
	}

	h.answer(opID, requestID, normalizeResult(result))
	for _, task := range cmd.triggers {
		h.triggerSync(task)
	}
}

// answer sends a command's result. A long command's is stored first, so a Cloud
// that asks after a lost answer never finds the operation still running.
func (h *Hub) answer(opID string, requestID any, r cmdResult) {
	if opID != "" {
		h.ops.finish(opID, r)
	}
	if jsTruthy(requestID) {
		h.sendCommandResponse(requestID, r)
	}
}

// cmdResult is the normalized {success, message, data} triple feeding
// command.response, with JS-undefined tracked per field. flat replaces the
// triple for a reply that defines its own members (flatReply).
type cmdResult struct {
	success    any
	hasSuccess bool
	message    any
	hasMessage bool
	data       any
	hasData    bool
	flat       jscanon.Obj
}

// flatReply is a command result whose members sit beside id at the top of
// command.response instead of inside the {success, message, data} envelope.
// It is opt-in per result type, so no existing action's reply changes shape.
type flatReply interface {
	ReplyFields() jscanon.Obj
}

// normalizeResult ports #sendCommandResponse's normalization: success is
// result.success falling back to result.result (Api.result envelope);
// undefined fields vanish from the JSON.
func normalizeResult(result any) cmdResult {
	switch r := result.(type) {
	case flatReply:
		return cmdResult{flat: r.ReplyFields()}
	case nil:
		// Node: result || {result: true}
		return cmdResult{success: true, hasSuccess: true}
	case api.Result:
		return apiCmdResult(r)
	case *api.Result:
		if r == nil {
			return cmdResult{success: true, hasSuccess: true}
		}
		return apiCmdResult(*r)
	case map[string]any:
		out := cmdResult{}
		if v, ok := r["success"]; ok {
			out.success, out.hasSuccess = v, true
		} else if v, ok := r["result"]; ok {
			out.success, out.hasSuccess = v, true
		}
		if v, ok := r["message"]; ok {
			out.message, out.hasMessage = v, true
		}
		if v, ok := r["data"]; ok {
			out.data, out.hasData = v, true
		}
		return out
	default:
		// A task envelope of another shape; send it as data like Node's
		// property reads would find nothing.
		return cmdResult{}
	}
}

func apiCmdResult(r api.Result) cmdResult {
	out := cmdResult{success: r.Status, hasSuccess: true}
	if r.Message != nil || r.NullMsg {
		out.message, out.hasMessage = r.Message, true
	}
	if r.HasData {
		out.data, out.hasData = r.Data, true
	}
	return out
}

func (h *Hub) sendCommandResponse(requestID any, r cmdResult) {
	h.sendSignedMessage("command.response", append(jscanon.Obj{{K: "id", V: requestID}}, r.fields()...))
}

// fields are the members of a command.response beside its id.
func (r cmdResult) fields() jscanon.Obj {
	if r.flat != nil {
		return r.flat
	}
	out := jscanon.Obj{}
	if r.hasSuccess {
		out = append(out, jscanon.Field{K: "success", V: r.success})
	}
	if r.hasMessage {
		out = append(out, jscanon.Field{K: "message", V: r.message})
	}
	if r.hasData {
		out = append(out, jscanon.Field{K: "data", V: r.data})
	}
	return out
}

// sendSignedMessage ports #sendSignedMessage: canonical JSON + HMAC.
func (h *Hub) sendSignedMessage(msgType string, data any) {
	h.sendSigned(msgType, data)
}

// sendSigned is sendSignedMessage for a caller that must know whether the
// link took the message.
func (h *Hub) sendSigned(msgType string, data any) bool {
	canonical, err := toCanon(data)
	if err != nil {
		h.log.Error("Failed to encode "+msgType+" message:", err.Error())
		return false
	}
	timestamp := h.now().Unix()
	_, secret := h.hubConfig()

	signature, err := sign(nil, msgType, canonical, timestamp, secret)
	if err != nil {
		h.log.Error("Failed to sign "+msgType+" message:", err.Error())
		return false
	}
	var sigVal any
	if signature != "" {
		sigVal = signature
	}

	payload, err := jscanon.Marshal(jscanon.Obj{
		{K: "type", V: msgType},
		{K: "data", V: canonical},
		{K: "timestamp", V: timestamp},
		{K: "signature", V: sigVal},
	})
	if err != nil {
		h.log.Error("Failed to encode "+msgType+" message:", err.Error())
		return false
	}
	return h.ws.send(payload)
}

// toCanon converts service results into jscanon-supported values.
func toCanon(v any) (any, error) {
	switch val := v.(type) {
	case api.Result:
		return resultTree(val), nil
	case *api.Result:
		if val == nil {
			return nil, nil
		}
		return resultTree(*val), nil
	case applog.Entry:
		return entryTree(val), nil
	case []applog.Entry:
		list := make([]any, len(val))
		for i, e := range val {
			list[i] = entryTree(e)
		}
		return list, nil
	default:
		return v, nil
	}
}

// resultTree emits the Api.result envelope with Node's literal key order
// {result, message, data} and undefined-omission.
func resultTree(r api.Result) jscanon.Obj {
	obj := jscanon.Obj{{K: "result", V: r.Status}}
	if r.Message != nil || r.NullMsg {
		obj = append(obj, jscanon.Field{K: "message", V: r.Message})
	}
	if r.HasData {
		obj = append(obj, jscanon.Field{K: "data", V: r.Data})
	}
	return obj
}

func entryTree(e applog.Entry) jscanon.Obj {
	return jscanon.Obj{{K: "t", V: e.T}, {K: "d", V: e.D}, {K: "ts", V: e.TS}}
}

// handleMessage ports #handleMessage over raw wire bytes (the splice
// verifier needs them unparsed; see signer.go).
func (h *Hub) handleMessage(raw []byte) {
	_, secret := h.hubConfig()
	ok, reason := verifyWire(raw, secret, h.now())
	if !ok {
		if announced := unsignedDisconnectReason(raw); announced != "" {
			// The Hub cannot sign these: it rejects the token before it
			// knows a secret. Held until the 1008 close that follows.
			h.log.Log("Cloud announced disconnect: %s", announced)
			h.ws.noteCloseReason(announced, false)
			return
		}
	}
	// An unsigned reason belongs to the 1008 close right behind it; once
	// another frame came, that close is about something else.
	h.ws.forgetUnsignedReason()
	if !ok {
		h.log.Log("WebSocket message verification failed: %s", reason)
		return
	}

	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		h.log.Log("Failed to handle WebSocket message: %s", err.Error())
		return
	}

	switch msg["type"] {
	case "disconnect":
		reason, _ := msg["reason"].(string)
		display := reason
		if display == "" {
			display = "unknown"
		}
		h.log.Log("Cloud requested disconnect: %s", display)
		h.ws.noteCloseReason(reason, true)
		h.ws.disconnect()
	case "command":
		data, _ := msg["data"].(map[string]any)
		action, _ := data["action"].(string)
		requestID := msg["id"] // requestId = message.id || message.requestId
		if !jsTruthy(requestID) {
			requestID = msg["requestId"]
		}
		// Fire-and-forget like Node (processCommand is called without await
		// there). handleMessage runs on the websocket read loop, and
		// coder/websocket only services incoming ping/pong control frames
		// while a Read is in flight — a long command (app.create builds for
		// minutes) run inline would starve the heartbeat into terminating a
		// healthy connection, and would also delay every command sent in the
		// meantime (e.g. app.build_logs.on during that same build).
		h.spawn(func() { h.processCommand(action, data["payload"], requestID) })
	}
}

// unsignedDisconnectReason returns the reason of an unsigned
// {"type":"disconnect"} frame when it is one the agent acts on, else "".
// Only the reasons that change reconnect behaviour pass; anything else the
// Hub announces this way ends in a plain close and the normal window.
func unsignedDisconnectReason(raw []byte) string {
	var frame struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &frame) != nil || frame.Type != "disconnect" {
		return ""
	}
	switch frame.Reason {
	case reasonPlanSuspended, reasonTokenInvalid:
		return frame.Reason
	}
	return ""
}

// applyCloseReason acts on the reason a closed socket carried:
// plan_suspended keeps the credentials and only reports the long wait the
// client armed; a credential reason deletes config.hub so Check stops
// dialing until `odac link` stores new credentials.
func (h *Hub) applyCloseReason(ev closeEvent) {
	switch ev.reason {
	case reasonPlanSuspended:
		h.log.Log("Server suspended due to plan limit; retrying in %s", ev.retryIn.Round(time.Second).String())
	case reasonTokenInvalid, reasonSignatureInvalid:
		if h.clearCredentials(ev.token) {
			h.log.Log("Authentication credentials invalid, clearing config. Run `odac link` to connect again.")
		}
	}
}

// clearCredentials deletes config.hub only while it still holds token, so a
// late close of an old socket never wipes credentials a newer link stored.
func (h *Hub) clearCredentials(token string) bool {
	cleared := false
	h.cfg.Mutate(func() {
		current, _ := h.cfg.Map("hub")["token"].(string)
		if current != "" && current == token {
			h.cfg.Delete("hub")
			cleared = true
		}
	})
	return cleared
}

// handleConfigure ports #handleConfigure: interval overrides from the cloud
// (seconds ×1000, falsy disables). Only commands that were born with an
// interval are configurable.
func (h *Hub) handleConfigure(payload any) (any, error) {
	m, _ := payload.(map[string]any)
	intervals, ok := m["intervals"].(map[string]any)
	if m == nil || !ok {
		// Node's schema check also lets a null/array intervals value
		// through (typeof null === 'object') and then throws on
		// Object.entries(null); the thrown case only differs in the
		// command.response message, which nothing parses.
		h.log.Log("Invalid configure payload")
		return nil, nil
	}

	updated := false
	keys := make([]string, 0, len(intervals))
	for k := range intervals {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic log order (Node: insertion order)

	h.mu.Lock()
	for _, key := range keys {
		value := intervals[key]
		cmd := h.commands[key]
		if cmd == nil || !cmd.hasInterval {
			continue
		}
		var next time.Duration
		if jsTruthy(value) {
			if f, isNum := value.(float64); isNum {
				next = time.Duration(f*1000) * time.Millisecond
			} else {
				continue // Node: NaN interval, task effectively disabled — skip
			}
		}
		if cmd.interval != next {
			cmd.interval = next
			updated = true
			h.log.Log("Task interval updated: %s = %sms", key, fmt.Sprint(next.Milliseconds()))
		}
	}
	h.mu.Unlock()

	if updated {
		h.log.Log("Configuration updated: intervals synced")
	}
	return nil, nil
}

// getAppStats ports getAppStats(): container stats for every running app,
// in app-list order.
func (h *Hub) getAppStats() (any, error) {
	if h.deps.App == nil || h.deps.Container == nil {
		return api.Res(true, jscanon.Obj{}), nil
	}
	res := h.deps.App.List(true)
	var apps []any
	if res != nil && res.Status {
		apps, _ = res.Data.([]any)
	}

	stats := jscanon.Obj{}
	for _, item := range apps {
		app, _ := item.(map[string]any)
		if app == nil || app["status"] != "running" {
			continue
		}
		name, _ := app["name"].(string)
		if s := h.deps.Container.GetStats(name, h.now().UnixMilli()); s != nil {
			raw, err := json.Marshal(s)
			if err != nil {
				continue
			}
			stats = append(stats, jscanon.Field{K: name, V: json.RawMessage(raw)})
		}
	}
	return api.Res(true, stats), nil
}

// hubConfig reads config.hub's credentials under the value lock.
func (h *Hub) hubConfig() (token, secret string) {
	h.cfg.View(func() {
		hubCfg := h.cfg.Map("hub")
		token, _ = hubCfg["token"].(string)
		secret, _ = hubCfg["secret"].(string)
	})
	return token, secret
}

// buildCommands fills the command table in Node's insertion order.
func (h *Hub) buildCommands() {
	appUnavailable := func() (any, error) { return nil, errors.New("App service is not available") }
	withApp := func(fn func(payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.App == nil {
			return func(any) (any, error) { return appUnavailable() }
		}
		return fn
	}
	withContainer := func(fn func(payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.Container == nil {
			return func(any) (any, error) { return nil, errors.New("Container service is not available") }
		}
		return fn
	}

	h.register("configure", &command{fn: h.handleConfigure})
	h.register("app.create", &command{
		fn:       withApp(func(p any) (any, error) { return h.deps.App.Create(api.Operator, p), nil }),
		triggers: []string{"app.list"},
		long:     true, // not once: a failed create is tried again under the same id
	})
	h.register("app.build_stats", &command{
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			id := firstTruthy(m["name"], m["container"], m["id"])
			return h.deps.App.GetBuildStats(id), nil
		}),
	})
	h.register("app.delete", &command{
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.App.Delete(api.Operator, m["id"], m["purge"] != false), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.env.get", &command{
		fn: withApp(func(p any) (any, error) { return h.deps.App.GetEnv(nameOrID(p)), nil }),
	})
	h.register("app.env.delete", &command{
		fn: withApp(func(p any) (any, error) {
			return h.deps.App.DeleteEnv(nameOrID(p), toStrings(pmap(p)["keys"])), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.env.link", &command{
		fn: withApp(func(p any) (any, error) {
			return h.deps.App.LinkEnv(nameOrID(p), str(pmap(p)["target"])), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.env.set", &command{
		fn: withApp(func(p any) (any, error) {
			env, _ := pmap(p)["env"].(map[string]any)
			return h.deps.App.SetEnv(nameOrID(p), env), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.env.unlink", &command{
		fn: withApp(func(p any) (any, error) {
			return h.deps.App.UnlinkEnv(nameOrID(p), str(pmap(p)["target"])), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.list", &command{
		fn:       withApp(func(any) (any, error) { return h.deps.App.List(true), nil }),
		interval: 30 * time.Minute,
	})
	h.register("app.network.set", &command{
		fn: withApp(func(p any) (any, error) {
			networks, ok := pmap(p)["networks"].([]any)
			return h.deps.App.SetNetworks(nameOrID(p), networks, ok), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.network.mode", &command{
		fn: withApp(func(p any) (any, error) {
			return h.deps.App.SetNetworkMode(nameOrID(p), str(pmap(p)["mode"])), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.network.isolate", &command{
		fn: withApp(func(p any) (any, error) {
			return h.deps.App.SetIsolated(nameOrID(p), pmap(p)["isolated"] == true), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.port.set", &command{
		fn: withApp(func(p any) (any, error) {
			ports, ok := pmap(p)["ports"].([]any)
			return h.deps.App.SetPorts(nameOrID(p), ports, ok), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("app.redeploy", &command{
		long: true, once: true,
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			rt, hasRuntime := m["runtime"]
			return h.deps.App.Redeploy(appmgr.RedeployPayload{
				Container:  str(m["container"]),
				URL:        str(m["url"]),
				Token:      str(m["token"]),
				Branch:     str(m["branch"]),
				CommitSha:  str(m["commitSha"]),
				Source:     str(m["source"]),
				Runtime:    rt,
				HasRuntime: hasRuntime,
			}), nil
		}),
		triggers: []string{"app.list", "app.stats"},
	})
	h.register("app.restart", &command{
		fn:       withApp(func(p any) (any, error) { return h.deps.App.Restart(pmap(p)["container"]), nil }),
		triggers: []string{"app.list", "app.stats"},
	})
	h.register("app.start", &command{
		fn:       withApp(func(p any) (any, error) { return h.deps.App.Start(pmap(p)["container"]), nil }),
		triggers: []string{"app.list", "app.stats"},
	})
	h.register("app.stats", &command{
		fn:       func(any) (any, error) { return h.getAppStats() },
		interval: 60 * time.Second,
	})
	h.register("app.stop", &command{
		fn:       withApp(func(p any) (any, error) { return h.deps.App.Stop(pmap(p)["container"]), nil }),
		triggers: []string{"app.list", "app.stats"},
	})
	h.register("app.volumes.set", &command{
		fn: withApp(func(p any) (any, error) {
			volumes, ok := pmap(p)["volumes"].([]any)
			return h.deps.App.SetVolumes(nameOrID(p), volumes, ok), nil
		}),
		triggers: []string{"app.list"},
	})
	h.register("dns.add", &command{
		fn: func(p any) (any, error) {
			h.deps.DNS.Record(pmap(p))
			return api.Res(true, lang.T("DNS record added")), nil
		},
		triggers: []string{"dns.list"},
	})
	h.register("dns.delete", &command{
		fn: func(p any) (any, error) {
			h.deps.DNS.Delete(pmap(p))
			return api.Res(true, lang.T("DNS record deleted")), nil
		},
		triggers: []string{"dns.list"},
	})
	h.register("dns.list", &command{
		fn:       func(any) (any, error) { return h.deps.DNS.List(nil), nil },
		interval: 60 * time.Minute,
	})
	h.register("domain.add", &command{
		fn: func(p any) (any, error) {
			m := pmap(p)
			return h.deps.Domain.Add(api.Operator, m["domain"], m["app"]), nil
		},
		triggers: []string{"domain.list", "system.info"},
	})
	h.register("domain.delete", &command{
		fn: func(p any) (any, error) {
			return h.deps.Domain.Delete(api.Operator, pmap(p)["domain"], false), nil
		},
		triggers: []string{"domain.list", "system.info"},
	})
	h.register("domain.list", &command{
		fn:       func(any) (any, error) { return h.deps.Domain.List(nil), nil },
		interval: 30 * time.Minute,
	})
	h.register("proxy.tunnel", &command{
		fn: func(p any) (any, error) {
			tunnels, ok := pmap(p)["tunnels"].([]any)
			if !ok {
				return api.Res(false, "Invalid tunnels payload"), nil
			}
			list := make([]dataplane.Tunnel, 0, len(tunnels))
			for _, item := range tunnels {
				entry, _ := item.(map[string]any)
				if jsTruthy(entry["domain"]) && jsTruthy(entry["token"]) && jsTruthy(entry["container"]) {
					list = append(list, dataplane.Tunnel{
						Domain:    str(entry["domain"]),
						Token:     str(entry["token"]),
						Container: str(entry["container"]),
					})
				}
			}
			count := h.deps.Proxy.SetTunnels(list)
			// Node: __('%d tunnel(s) configured', size) — Lang substitutes
			// %s only, so the count never lands in the text. Reproduced.
			return api.Res(true, lang.T("%d tunnel(s) configured", fmt.Sprint(count))), nil
		},
	})
	h.register("system.info", &command{
		fn: func(any) (any, error) {
			if h.deps.SysInfo == nil {
				return nil, errors.New("System service is not available")
			}
			return api.Res(true, h.deps.SysInfo()), nil
		},
		interval: 60 * time.Minute,
	})
	h.register("system.stats", &command{
		fn: func(any) (any, error) {
			if h.deps.SysStats == nil {
				return nil, errors.New("System service is not available")
			}
			return api.Res(true, h.deps.SysStats()), nil
		},
		interval: 60 * time.Second,
	})
	// Not among onConnect's tasks: those run one after another, and a slow disk
	// would hold up the rest. Its first round comes from Check, on its own
	// goroutine.
	h.register("disk.health", &command{
		fn: func(any) (any, error) {
			if h.deps.DiskHealth == nil {
				return nil, nil
			}
			disks := h.deps.DiskHealth()
			if len(disks) == 0 {
				return nil, nil
			}
			return api.Res(true, disks), nil
		},
		interval: 60 * time.Minute,
	})
	h.register("app.logs.on", &command{fn: h.logsOn})
	h.register("app.logs.off", &command{fn: h.logsOff})
	h.register("app.build_logs.on", &command{fn: withContainer(h.buildLogsOn)})
	h.register("app.build_logs.off", &command{fn: h.buildLogsOff})
	h.register("terminal.open", &command{fn: func(p any) (any, error) { return h.terminals.open(pmap(p)) }})
	h.register("terminal.close", &command{fn: func(p any) (any, error) { return h.terminals.close(pmap(p)) }})
	// mail.* — the retype argument is the CLI's ask-the-human-twice guard,
	// so Hub payloads carry no retype and the password is passed for both.
	withMail := func(fn func(payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.Mail == nil {
			return func(any) (any, error) { return nil, errors.New("Mail service is not available") }
		}
		return fn
	}
	h.register("mail.create", &command{
		fn: withMail(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.Mail.Create(m["email"], m["password"], m["password"]), nil
		}),
	})
	h.register("mail.delete", &command{
		fn: withMail(func(p any) (any, error) { return h.deps.Mail.Delete(pmap(p)["email"]), nil }),
	})
	h.register("mail.list", &command{
		fn: withMail(func(p any) (any, error) {
			domain := pmap(p)["domain"]
			if !jsTruthy(domain) {
				return h.deps.Mail.ListAll(), nil
			}
			return h.deps.Mail.List(domain), nil
		}),
		interval: 60 * time.Minute,
	})
	h.register("mail.password", &command{
		fn: withMail(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.Mail.Password(m["email"], m["password"], m["password"]), nil
		}),
	})
	h.register("system.update", &command{
		fn: func(any) (any, error) {
			if h.deps.SysUpdate == nil {
				// Task 3.7 fills this seam; nothing flips before 3.8.
				return nil, errors.New("Updater is not available")
			}
			return h.deps.SysUpdate()
		},
	})
	// domain.mtls.*: appended here because this table's order is pinned.
	withMTLS := func(fn func(payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.MTLS == nil {
			return func(any) (any, error) { return nil, errors.New("Client certificates are not available") }
		}
		return fn
	}
	h.register("domain.mtls.set", &command{
		fn: withMTLS(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.MTLS.Set(m["domain"], m["mode"], m), nil
		}),
		triggers: []string{"domain.list", "domain.mtls.cert.list"},
	})
	h.register("domain.mtls.cert.issue", &command{
		fn: withMTLS(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.MTLS.Issue(api.Operator, m["domain"], m), nil
		}),
		triggers: []string{"domain.list", "domain.mtls.cert.list"},
	})
	h.register("domain.mtls.cert.scope", &command{
		fn: withMTLS(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.MTLS.Scope(m["fingerprint"], m["hosts"]), nil
		}),
		triggers: []string{"domain.mtls.cert.list"},
	})
	h.register("domain.mtls.cert.revoke", &command{
		fn: withMTLS(func(p any) (any, error) {
			return h.deps.MTLS.Revoke(api.Operator, pmap(p)["fingerprint"]), nil
		}),
		triggers: []string{"domain.mtls.cert.list"},
	})
	h.register("domain.mtls.cert.list", &command{
		fn: withMTLS(func(p any) (any, error) {
			return h.deps.MTLS.List(api.Operator, pmap(p)["domain"]), nil
		}),
		interval: 30 * time.Minute,
	})
	h.register("domain.mtls.cert.import", &command{
		fn: withMTLS(func(p any) (any, error) {
			return h.deps.MTLS.Import(api.Operator, pmap(p)), nil
		}),
		triggers: []string{"domain.mtls.cert.list"},
	})
	h.registerBackup()
	// Registered after the backup and snapshot commands: the table's
	// order is pinned, so new commands only ever go at the end.
	h.register("app.image.set", &command{
		long: true, once: true,
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.App.SetImage(appmgr.ImageSetPayload{
				Container:       str(m["container"]),
				Image:           str(m["image"]),
				Pull:            m["pull"] == true,
				RequireSnapshot: m["requireSnapshot"] == true,
			}), nil
		}),
		triggers: []string{"app.list", "app.stats"},
	})
	h.register("app.rollback", &command{
		long: true, once: true,
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			return h.deps.App.Rollback(appmgr.RollbackPayload{
				Container:       str(m["container"]),
				BuildID:         str(m["buildId"]),
				RequireSnapshot: m["requireSnapshot"] == true,
			}), nil
		}),
		triggers: []string{"app.list", "app.stats"},
	})
	h.registerAnalytics()
	// Hub only: the local API has no upload to hand over. It changes no app, so
	// it triggers nothing. No address is read from the payload, see
	// internal/hub/AGENTS.md.
	h.register("app.source.fetch", &command{
		fn: withApp(func(p any) (any, error) {
			m := pmap(p)
			size, _ := m["size"].(float64)
			return h.deps.App.FetchSource(appmgr.SourceFetchPayload{
				ID:    str(m["source"]),
				Token: str(m["token"]),
				Size:  int64(size),
				File:  str(m["file"]),
			}), nil
		}),
	})
	h.register("dns.ns.set", &command{
		fn: func(p any) (any, error) {
			m := pmap(p)
			return h.deps.DNS.SetNameservers(m["domain"], m["hosts"]), nil
		},
		triggers: []string{"dns.list"},
	})
	h.register("dns.ns.check", &command{
		fn: func(p any) (any, error) {
			return h.deps.DNS.CheckNameservers(pmap(p)["domain"]), nil
		},
	})
	h.registerReport()
}

// registerReport appends the error report commands at the end of the pinned
// table. report.batch is a task that sends its one batch itself, like
// analytics.batch.
func (h *Hub) registerReport() {
	with := func(fn func(r ReportService, payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.Report == nil {
			return func(any) (any, error) { return nil, errors.New("Error reports are not available") }
		}
		return func(p any) (any, error) { return fn(h.deps.Report, p) }
	}
	every := time.Duration(0)
	if h.deps.Report != nil {
		every = 60 * time.Second
	}
	h.register("report.batch", &command{
		fn: with(func(r ReportService, _ any) (any, error) {
			r.SendBatch(func(id, body string) bool {
				return h.sendSigned("report.batch", batchEnvelope(report.BatchVersion, id, body))
			})
			return nil, nil
		}),
		interval: every,
	})
	h.register("report.ack", &command{
		fn: with(func(r ReportService, p any) (any, error) { return r.Ack(p), nil }),
	})
	h.register("report.config", &command{
		fn: with(func(r ReportService, p any) (any, error) { return r.Configure(p), nil }),
	})
	h.register("report.list", &command{
		fn: with(func(r ReportService, _ any) (any, error) { return r.List(), nil }),
	})
	h.register("command.result", &command{fn: func(p any) (any, error) {
		return map[string]any{"success": true, "data": h.ops.lookup(str(pmap(p)["id"]))}, nil
	}})
}

// batchEnvelope is the message data of a gzipped batch.
func batchEnvelope(version int, id, body string) jscanon.Obj {
	return jscanon.Obj{
		{K: "result", V: true},
		{K: "data", V: jscanon.Obj{
			{K: "v", V: version},
			{K: "id", V: id},
			{K: "enc", V: "gzip"},
			{K: "body", V: body},
		}},
	}
}

// registerAnalytics appends the analytics commands (ANALYTICS_PLAN.md §9.5 to
// §9.7) at the end of the pinned table. analytics.batch is a task that sends
// its batches itself, one signed message each, and returns nothing for
// executeTask to send; its interval follows configure (10 s while an
// analytics page is open on the Cloud).
func (h *Hub) registerAnalytics() {
	with := func(fn func(a AnalyticsService, payload any) (any, error)) func(payload any) (any, error) {
		if h.deps.Analytics == nil {
			return func(any) (any, error) { return nil, errors.New("Analytics is not available") }
		}
		return func(p any) (any, error) { return fn(h.deps.Analytics, p) }
	}
	every := time.Duration(0)
	if h.deps.Analytics != nil {
		every = 60 * time.Second
	}
	h.register("analytics.config", &command{
		fn: with(func(a AnalyticsService, p any) (any, error) { return a.Configure(p), nil }),
	})
	h.register("analytics.batch", &command{
		fn: with(func(a AnalyticsService, _ any) (any, error) {
			a.SendBatches(func(id, body string) bool {
				return h.sendSigned("analytics.batch", batchEnvelope(1, id, body))
			})
			return nil, nil
		}),
		interval: every,
	})
	h.register("analytics.ack", &command{
		fn: with(func(a AnalyticsService, p any) (any, error) { return a.Ack(p), nil }),
	})
}

// registerBackup appends the backup.* commands after the ones that predate
// them, because the table's order is pinned. Each takes the same object payload as
// the local API action of the same name. Lists are periodic tasks; a change
// re-sends the lists it touched. The finished runs and restores themselves
// reach the Hub through those lists too, triggered by the backup manager.
func (h *Hub) registerBackup() {
	with := func(fn func(b BackupService, payload any) api.Result) func(payload any) (any, error) {
		if h.deps.Backup == nil {
			return func(any) (any, error) { return nil, errors.New("Backups are not available") }
		}
		return func(p any) (any, error) { return fn(h.deps.Backup, p), nil }
	}
	// A server without backups keeps the commands, so the table's order
	// holds, but sends no lists that could only fail.
	every := func(d time.Duration) time.Duration {
		if h.deps.Backup == nil {
			return 0
		}
		return d
	}
	const (
		targets  = "backup.target.list"
		jobs     = "backup.job.list"
		retired  = "backup.retired.list"
		coverage = "backup.coverage"
		status   = "backup.status"
		history  = "backup.history"
		restores = "backup.restore.list"
	)
	h.register(targets, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Targets() }),
		interval: every(30 * time.Minute),
	})
	h.register("backup.target.prepare", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.PrepareTarget(p) }),
	})
	h.register("backup.target.confirm", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.ConfirmTarget(p) }),
		triggers: []string{targets, coverage, status},
	})
	h.register("backup.target.cancel", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.CancelTarget(p) }),
	})
	h.register("backup.target.update", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.UpdateTarget(p) }),
		triggers: []string{targets},
	})
	h.register("backup.target.delete", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.DeleteTarget(p) }),
		triggers: []string{targets, retired, coverage, status},
	})
	h.register("backup.target.adopt", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.AdoptTarget(p) }),
		triggers: []string{targets, coverage},
	})
	h.register("backup.target.servers", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.TargetServers(p) }),
	})
	h.register("backup.key", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.Key(api.Operator, p) }),
	})
	h.register(jobs, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Jobs() }),
		interval: every(30 * time.Minute),
	})
	h.register("backup.job.create", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.CreateJob(p) }),
		triggers: []string{jobs, coverage, status},
	})
	h.register("backup.job.update", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.UpdateJob(p) }),
		triggers: []string{jobs, coverage, status},
	})
	h.register("backup.job.delete", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.DeleteJob(p) }),
		triggers: []string{jobs, retired, coverage, status},
	})
	h.register("backup.job.run", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.RunJob(p) }),
		triggers: []string{status},
	})
	h.register(retired, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Retired() }),
		interval: every(30 * time.Minute),
	})
	h.register("backup.retired.purge", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.PurgeRetired(p) }),
		triggers: []string{retired},
	})
	h.register(coverage, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Coverage() }),
		interval: every(30 * time.Minute),
	})
	h.register(status, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Status() }),
		interval: every(5 * time.Minute),
	})
	h.register(history, &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.History(p) }),
		interval: every(30 * time.Minute),
	})
	h.register("backup.point.list", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.Points(p) }),
	})
	h.register("backup.restore.preview", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.PreviewRestore(p) }),
	})
	h.register("backup.restore", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.StartRestore(p) }),
		triggers: []string{restores, status},
	})
	h.register("backup.restore.cancel", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.CancelRestore(p) }),
		triggers: []string{restores},
	})
	h.register(restores, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.Restores() }),
		interval: every(30 * time.Minute),
	})
	h.registerSnapshot(with, every, restores)
}

// registerSnapshot appends the snapshot.* commands after the backup ones,
// on the same terms: the same payloads as the local API actions, lists as
// tasks, changes re-sending what they touched. A snapshot restore is
// listed with the other restores.
func (h *Hub) registerSnapshot(with func(fn func(b BackupService, payload any) api.Result) func(payload any) (any, error), every func(time.Duration) time.Duration, restores string) {
	const (
		status   = "snapshot.status"
		points   = "snapshot.list"
		history  = "snapshot.history"
		settings = "snapshot.settings"
	)
	h.register(status, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.SnapshotStatus() }),
		interval: every(5 * time.Minute),
	})
	h.register(points, &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.SnapshotPoints(p) }),
		interval: every(30 * time.Minute),
	})
	h.register(history, &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.SnapshotHistory(p) }),
		interval: every(30 * time.Minute),
	})
	h.register(settings, &command{
		fn:       with(func(b BackupService, _ any) api.Result { return b.SnapshotSettings() }),
		interval: every(30 * time.Minute),
	})
	h.register("snapshot.settings.update", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.UpdateSnapshotSettings(p) }),
		triggers: []string{settings, status},
	})
	h.register("snapshot.take", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.TakeSnapshot(p) }),
		triggers: []string{status},
	})
	h.register("snapshot.delete", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.DeleteSnapshot(p) }),
		triggers: []string{points, status},
	})
	h.register("snapshot.restore.preview", &command{
		fn: with(func(b BackupService, p any) api.Result { return b.PreviewSnapshotRestore(p) }),
	})
	h.register("snapshot.restore", &command{
		fn:       with(func(b BackupService, p any) api.Result { return b.StartSnapshotRestore(p) }),
		triggers: []string{restores, status},
	})
}

// pmap coerces a command payload to a map (JS property reads on non-objects
// yield undefined).
func pmap(payload any) map[string]any {
	m, _ := payload.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// nameOrID mirrors payload.name || payload.id.
func nameOrID(payload any) any {
	m := pmap(payload)
	return firstTruthy(m["name"], m["id"])
}

func firstTruthy(values ...any) any {
	for _, v := range values {
		if jsTruthy(v) {
			return v
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values[len(values)-1]
}

// str renders a decoded-JSON value the way Node's string usage saw it,
// with null/undefined staying empty.
func str(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case float64:
		return jscanon.NumberToString(val)
	default:
		return fmt.Sprint(val)
	}
}

func toStrings(v any) []string {
	list, _ := v.([]any)
	if list == nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, str(item))
	}
	return out
}

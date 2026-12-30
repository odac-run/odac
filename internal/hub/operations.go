package hub

import (
	"sync"
	"time"

	"odac/internal/jscanon"
)

const (
	// operationTTL is how long a finished operation's answer can still be
	// asked for: longer than any outage the Cloud waits out with a record open.
	operationTTL = 24 * time.Hour
	// maxOperations bounds the finished answers kept.
	maxOperations = 500
)

// The states command.result answers with.
const (
	operationRunning = "running"
	operationDone    = "done"
	operationUnknown = "unknown"
)

// operation is one long command, known by the request id it came with.
type operation struct {
	running bool
	result  cmdResult
	ended   time.Time
}

// operations remembers long commands by request id. A build outlives sockets:
// its answer goes out on whichever link is up when it ends, and is lost when
// none is. Kept here, the answer can be asked for again, and a command sent a
// second time joins the first run instead of building twice. It lives in
// memory because an operation does not survive its process either.
type operations struct {
	mu  sync.Mutex
	now func() time.Time
	ops map[string]*operation
}

// begin claims id for a new run. It returns operationUnknown when the caller
// must run the command, operationRunning when a run of it is under way and will
// answer, and operationDone with the answer of a finished run when once is set.
// Without once a finished command runs again.
func (o *operations) begin(id string, once bool) (string, cmdResult) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if op := o.ops[id]; op != nil {
		if op.running {
			return operationRunning, cmdResult{}
		}
		if once {
			return operationDone, op.result
		}
	}
	if o.ops == nil {
		o.ops = map[string]*operation{}
	}
	o.ops[id] = &operation{running: true}
	return operationUnknown, cmdResult{}
}

// finish stores the answer of a run. A busy answer tried nothing, so it is
// forgotten: the same command must be able to run later.
func (o *operations) finish(id string, r cmdResult) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.busy() {
		delete(o.ops, id)
		return
	}
	now := o.now()
	o.ops[id] = &operation{result: r, ended: now}

	finished, oldest := 0, ""
	for key, op := range o.ops {
		if op.running {
			continue
		}
		if now.Sub(op.ended) > operationTTL {
			delete(o.ops, key)
			continue
		}
		finished++
		if oldest == "" || op.ended.Before(o.ops[oldest].ended) {
			oldest = key
		}
	}
	if finished > maxOperations {
		delete(o.ops, oldest)
	}
}

// lookup answers command.result.
func (o *operations) lookup(id string) jscanon.Obj {
	o.mu.Lock()
	defer o.mu.Unlock()
	op := o.ops[id]
	switch {
	case op == nil:
		return jscanon.Obj{{K: "state", V: operationUnknown}}
	case op.running:
		return jscanon.Obj{{K: "state", V: operationRunning}}
	}
	return jscanon.Obj{
		{K: "state", V: operationDone},
		{K: "response", V: op.result.fields()},
	}
}

// busy reports whether the command was refused because another operation holds
// the app.
func (r cmdResult) busy() bool {
	for _, f := range r.flat {
		if f.K == "reason" {
			return f.V == "busy"
		}
	}
	data, _ := r.data.(map[string]any)
	return data["reason"] == "busy"
}

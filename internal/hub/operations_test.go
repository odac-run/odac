package hub

import (
	"strconv"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/appmgr"
	"odac/internal/jscanon"
)

// slowApp holds each redeploy and create until the test releases it.
type slowApp struct {
	*fakeApp
	started chan string
	release chan *api.Result
}

func (s *slowApp) Redeploy(p appmgr.RedeployPayload) *api.Result {
	s.started <- "redeploy"
	return <-s.release
}

func (s *slowApp) Create(_ api.Caller, _ any) *api.Result {
	s.started <- "create"
	return <-s.release
}

func slowFixture(t *testing.T) (*hubFixture, *slowApp) {
	t.Helper()
	fx := newHubFixture(t)
	slow := &slowApp{fakeApp: fx.app, started: make(chan string, 8), release: make(chan *api.Result, 8)}
	fx.h.deps.App = slow
	fx.connect()
	fx.waitIdle()
	return fx, slow
}

func (fx *hubFixture) command(t *testing.T, id, action string, payload map[string]any) {
	t.Helper()
	fx.cloud.send(t, jscanon.Obj{
		{K: "id", V: id},
		{K: "type", V: "command"},
		{K: "data", V: map[string]any{"action": action, "payload": payload}},
		{K: "timestamp", V: time.Now().Unix()},
	})
}

// response skips the task pushes a command triggers.
func (fx *hubFixture) response(t *testing.T, id string) map[string]any {
	t.Helper()
	for {
		msg := fx.cloud.next(t)
		data, _ := msg["data"].(map[string]any)
		if msg["type"] == "command.response" && data["id"] == id {
			return data
		}
	}
}

func (fx *hubFixture) state(t *testing.T, ask, id string) map[string]any {
	t.Helper()
	fx.command(t, ask, "command.result", map[string]any{"id": id})
	data, _ := fx.response(t, ask)["data"].(map[string]any)
	return data
}

func result(ok bool, message string, data ...any) *api.Result {
	r := api.Res(ok, message, data...)
	return &r
}

func TestRepeatedRedeployJoinsTheFirst(t *testing.T) {
	fx, slow := slowFixture(t)
	if got := fx.state(t, "q0", "deploy:1"); got["state"] != "unknown" {
		t.Fatalf("before = %v", got)
	}
	fx.command(t, "deploy:1", "app.redeploy", map[string]any{"container": "web"})
	<-slow.started
	fx.command(t, "deploy:1", "app.redeploy", map[string]any{"container": "web"})
	if got := fx.state(t, "q1", "deploy:1"); got["state"] != "running" {
		t.Fatalf("during = %v", got)
	}
	slow.release <- result(true, "deployed")
	if got := fx.response(t, "deploy:1"); got["success"] != true || got["message"] != "deployed" {
		t.Fatalf("answer = %v", got)
	}
	got := fx.state(t, "q2", "deploy:1")
	kept, _ := got["response"].(map[string]any)
	if got["state"] != "done" || kept["success"] != true || kept["message"] != "deployed" {
		t.Fatalf("after = %v", got)
	}
	// Sent again after its end: the same answer, no second build.
	fx.command(t, "deploy:1", "app.redeploy", map[string]any{"container": "web"})
	if got := fx.response(t, "deploy:1"); got["message"] != "deployed" {
		t.Fatalf("repeat = %v", got)
	}
	select {
	case <-slow.started:
		t.Fatal("the deploy ran twice")
	default:
	}
}

func TestAnswerOfABuildThatOutlivedItsSocket(t *testing.T) {
	fx, slow := slowFixture(t)
	fx.command(t, "deploy:2", "app.redeploy", map[string]any{"container": "web"})
	<-slow.started
	fx.h.ws.disconnect()
	slow.release <- result(false, "exit 1")
	fx.waitIdle()
	if got := fx.h.ops.lookup("deploy:2"); got[0].V != "done" {
		t.Fatalf("lookup = %v", got)
	}
}

func TestBusyRedeployCanRunLater(t *testing.T) {
	fx, slow := slowFixture(t)
	for _, want := range []*api.Result{result(false, "held", map[string]any{"reason": "busy"}), result(true, "deployed")} {
		fx.command(t, "deploy:3", "app.redeploy", map[string]any{"container": "web"})
		<-slow.started
		slow.release <- want
		if got := fx.response(t, "deploy:3"); got["message"] != want.Message {
			t.Fatalf("answer = %v, want %v", got, want.Message)
		}
	}
}

func TestFailedCreateRunsAgain(t *testing.T) {
	fx, slow := slowFixture(t)
	for _, want := range []*api.Result{result(false, "exit 1"), result(true, "created")} {
		fx.command(t, "create:1", "app.create", map[string]any{"name": "web"})
		<-slow.started
		slow.release <- want
		if got := fx.response(t, "create:1"); got["message"] != want.Message {
			t.Fatalf("answer = %v, want %v", got, want.Message)
		}
	}
}

func TestOperationsAreBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	o := operations{now: func() time.Time { return now }}
	o.begin("running", true)
	for i := range maxOperations + 50 {
		now = now.Add(time.Second)
		o.begin(strconv.Itoa(i), true)
		o.finish(strconv.Itoa(i), cmdResult{success: true, hasSuccess: true})
	}
	if len(o.ops) != maxOperations+1 || o.ops["0"] != nil || o.ops["running"] == nil {
		t.Fatalf("kept %d", len(o.ops))
	}
	now = now.Add(operationTTL + time.Hour)
	o.begin("late", true)
	o.finish("late", cmdResult{})
	if len(o.ops) != 2 {
		t.Fatalf("expired answers kept: %d", len(o.ops))
	}
}

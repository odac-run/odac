package hub

import (
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/jscanon"
)

// fakeAnalytics records the analytics commands and hands out a fixed set of
// spooled batches, recording which ones the link took.
type fakeAnalytics struct {
	mu        sync.Mutex
	configs   []any
	acks      []any
	batches   []string // ids to offer per SendBatches call
	delivered []string
	refused   []string
}

func (f *fakeAnalytics) Configure(p any) api.Result {
	f.mu.Lock()
	f.configs = append(f.configs, p)
	f.mu.Unlock()
	return api.Res(true, "analytics configured")
}

func (f *fakeAnalytics) SendBatches(send func(id, body string) bool) {
	f.mu.Lock()
	ids := append([]string(nil), f.batches...)
	f.mu.Unlock()
	for _, id := range ids {
		ok := send(id, "H4sIAAAAAAAA/w==")
		f.mu.Lock()
		if ok {
			f.delivered = append(f.delivered, id)
		} else {
			f.refused = append(f.refused, id)
		}
		f.mu.Unlock()
	}
}

func (f *fakeAnalytics) Ack(p any) api.Result {
	f.mu.Lock()
	f.acks = append(f.acks, p)
	f.mu.Unlock()
	return api.Res(true, map[string]any{"deleted": float64(1)})
}

func TestAnalyticsBatchTaskSendsEachBatchSigned(t *testing.T) {
	fa := &fakeAnalytics{batches: []string{"AAAAAAAAAAAAAAAA1", "BBBBBBBBBBBBBBBB2"}}
	fx := newHubFixture(t, func(f *hubFixture) { f.stats = fa })
	fx.connect()
	fx.waitIdle()

	fx.h.mu.Lock()
	if got := fx.h.commands["analytics.batch"].interval; got != 60*time.Second {
		t.Errorf("analytics.batch interval = %v, want 60s", got)
	}
	fx.h.commands["analytics.batch"].lastRun = fx.h.now().Add(-61 * time.Second)
	fx.h.mu.Unlock()
	fx.h.Check()

	for _, want := range fa.batches {
		msg := fx.cloud.next(t) // verifies the signature
		if msg["type"] != "analytics.batch" {
			t.Fatalf("type = %v", msg["type"])
		}
		data, _ := msg["data"].(map[string]any)
		inner, _ := data["data"].(map[string]any)
		if data["result"] != true || inner["v"] != float64(1) || inner["id"] != want || inner["enc"] != "gzip" || inner["body"] != "H4sIAAAAAAAA/w==" {
			t.Fatalf("envelope = %v", data)
		}
	}
	fx.waitIdle()
	fx.cloud.expectNone(t, 100*time.Millisecond) // the task itself sends nothing more
	fa.mu.Lock()
	defer fa.mu.Unlock()
	if len(fa.delivered) != 2 || len(fa.refused) != 0 {
		t.Fatalf("delivered %v refused %v", fa.delivered, fa.refused)
	}
}

func TestAnalyticsBatchIntervalFollowsConfigure(t *testing.T) {
	fx := newHubFixture(t, func(f *hubFixture) { f.stats = &fakeAnalytics{} })
	fx.h.handleConfigure(map[string]any{"intervals": map[string]any{"analytics.batch": float64(10)}})
	fx.h.mu.Lock()
	got := fx.h.commands["analytics.batch"].interval
	fx.h.mu.Unlock()
	if got != 10*time.Second {
		t.Fatalf("analytics.batch interval = %v, want 10s", got)
	}
}

func TestAnalyticsConfigAndAckReachTheService(t *testing.T) {
	fa := &fakeAnalytics{}
	fx := newHubFixture(t, func(f *hubFixture) { f.stats = fa })
	fx.connect()
	fx.waitIdle()

	for i, tc := range []struct {
		action  string
		payload map[string]any
	}{
		{"analytics.config", map[string]any{"v": float64(1), "default": map[string]any{"on": true}}},
		{"analytics.ack", map[string]any{"v": float64(1), "ids": []any{"AAAAAAAAAAAAAAAA1"}}},
	} {
		id := "req-a" + string(rune('0'+i))
		fx.cloud.send(t, jscanon.Obj{
			{K: "id", V: id},
			{K: "type", V: "command"},
			{K: "data", V: map[string]any{"action": tc.action, "payload": tc.payload}},
			{K: "timestamp", V: time.Now().Unix()},
		})
		resp := fx.cloud.next(t)
		data, _ := resp["data"].(map[string]any)
		if resp["type"] != "command.response" || data["id"] != id || data["success"] != true {
			t.Fatalf("%s response = %v", tc.action, resp)
		}
	}
	fa.mu.Lock()
	defer fa.mu.Unlock()
	if len(fa.configs) != 1 || len(fa.acks) != 1 {
		t.Fatalf("configs %v acks %v", fa.configs, fa.acks)
	}
}

func TestAnalyticsWithoutTheServiceIsNoTask(t *testing.T) {
	fx := newHubFixture(t)
	for _, name := range fx.h.order {
		if strings.HasPrefix(name, "analytics.") && fx.h.commands[name].hasInterval {
			t.Errorf("%s is a task without analytics", name)
		}
	}
	if _, err := fx.h.commands["analytics.config"].fn(nil); err == nil {
		t.Fatal("analytics.config answered without analytics")
	}
}

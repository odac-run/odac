//go:build unix

package hub

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"odac/internal/config"
	"odac/internal/jscanon"
	"odac/internal/report"
	"odac/internal/report/service"
)

// TestReportsEndToEnd runs the real service behind the link: consent, the signed batch, the
// list that shows it, and the ack.
func TestReportsEndToEnd(t *testing.T) {
	base := t.TempDir()
	cfg, err := config.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(cfg, false, report.Options{BaseDir: base, OS: "linux", OSVersion: "ubuntu 24.04"})
	fx := newHubFixture(t, func(f *hubFixture) { f.report = svc })
	fx.connect()
	fx.waitIdle()

	command := func(action string, payload any) map[string]any {
		t.Helper()
		fx.cloud.send(t, jscanon.Obj{
			{K: "id", V: "req-" + action},
			{K: "type", V: "command"},
			{K: "data", V: map[string]any{"action": action, "payload": payload}},
			{K: "timestamp", V: time.Now().Unix()},
		})
		resp := fx.cloud.next(t)
		data, _ := resp["data"].(map[string]any)
		if resp["type"] != "command.response" || data["success"] != true {
			t.Fatalf("%s response = %v", action, resp)
		}
		out, _ := data["data"].(map[string]any)
		return out
	}
	tick := func() {
		fx.h.mu.Lock()
		fx.h.commands["report.batch"].lastRun = fx.h.now().Add(-61 * time.Second)
		fx.h.mu.Unlock()
		fx.h.Check()
		fx.waitIdle()
	}

	if got := command("report.config", nil); got["errors"] != "unset" || got["locked"] != false {
		t.Fatalf("before anybody was asked: %v", got)
	}
	tick()
	fx.cloud.expectNone(t, 100*time.Millisecond)
	command("report.config", map[string]any{"errors": true})

	dir := filepath.Join(base, "reports", "crash")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "note_1_1_A.json"), []byte(`{"kind":"exit","component":"dns","type":"killed","code":"SIGKILL","count":2,"first":1,"last":2,"version":"2.5.2"}`), 0o600)
	svc.Start()
	defer svc.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if left, _ := os.ReadDir(dir); len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the note was never collected")
		}
		time.Sleep(5 * time.Millisecond)
	}

	tick()
	msg := fx.cloud.next(t) // verifies the signature
	data, _ := msg["data"].(map[string]any)
	batch, _ := data["data"].(map[string]any)
	if msg["type"] != "report.batch" || data["result"] != true || batch["v"] != float64(1) || batch["enc"] != "gzip" {
		t.Fatalf("batch = %v", msg)
	}
	gz, _ := base64.StdEncoding.DecodeString(batch["body"].(string))
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(zr)
	var body struct {
		V       int   `json:"v"`
		Reports []any `json:"reports"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.V != 1 || len(body.Reports) != 1 {
		t.Fatalf("body = %s", raw)
	}

	if got := command("report.list", nil); !reflect.DeepEqual(got["sending"], any(body.Reports)) {
		t.Errorf("the list shows %v, sent was %v", got["sending"], body.Reports)
	}
	command("report.ack", map[string]any{"v": float64(1), "ids": []any{batch["id"]}})
	sent, _ := command("report.list", nil)["sent"].([]any)
	if len(sent) != 1 || !reflect.DeepEqual(sent[0].(map[string]any)["report"], body.Reports[0]) {
		t.Errorf("after the ack the list shows %v", sent)
	}
	tick()
	fx.cloud.expectNone(t, 100*time.Millisecond)
}

func TestReportsWithoutTheServiceAreNoTask(t *testing.T) {
	fx := newHubFixture(t)
	for _, name := range fx.h.order {
		if strings.HasPrefix(name, "report.") && fx.h.commands[name].hasInterval {
			t.Errorf("%s is a task without the service", name)
		}
	}
	if _, err := fx.h.commands["report.config"].fn(nil); err == nil {
		t.Fatal("report.config answered without the service")
	}
}

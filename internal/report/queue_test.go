//go:build unix

package report

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite testdata/batch.json")

// clocked is a collector whose clock the test moves.
func clocked(t *testing.T) (*Collector, *time.Time) {
	t.Helper()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	c := newTestCollector(newBase(t), true)
	c.now = func() time.Time { return at }
	return c, &at
}

func distinct(from, n int) []Report {
	var out []Report
	for i := range n {
		r := valid()
		r.Stack[0].Func = fmt.Sprintf("odac/internal/x.F%d", from+i)
		out = append(out, r)
	}
	return out
}

func mustAdd(t *testing.T, c *Collector, reports ...Report) {
	t.Helper()
	if err := c.addPending(reports); err != nil {
		t.Fatal(err)
	}
}

func next(t *testing.T, c *Collector) *Batch {
	t.Helper()
	b, err := c.Next()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func list(t *testing.T, c *Collector) Listing {
	t.Helper()
	l, err := c.List()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestBatchNeverChangesUntilItIsAcknowledged(t *testing.T) {
	c, at := clocked(t)
	mustAdd(t, c, valid())
	first := next(t, c)
	if first == nil {
		t.Fatal("nothing to send")
	}
	mustAdd(t, c, valid(), valid()) // the same error again
	if b := next(t, c); b != nil {
		t.Fatalf("sent again at once: %+v", b)
	}

	// Another server, such as the one an update starts, sends the same batch.
	*at = at.Add(resendMin)
	other := NewCollector(c.opts)
	other.now = c.now
	again := next(t, other)
	if again == nil || *again != *first {
		t.Fatalf("resent %+v, want %+v", again, first)
	}
	if b := next(t, c); b != nil {
		t.Fatal("both servers sent it")
	}
	*at = at.Add(resendMin)
	if next(t, c) != nil {
		t.Fatal("the wait did not grow")
	}

	l := list(t, c)
	sent := unpack(first.Body)
	if len(sent) != 1 || len(l.Sending) != 1 || !bytes.Equal(l.Sending[0], sent[0]) {
		t.Fatalf("List shows %s, the batch holds %s", l.Sending, sent)
	}
	if n, err := c.Ack([]string{"other"}); n != 0 || err != nil {
		t.Fatalf("a foreign id was acknowledged: %d %v", n, err)
	}
	if n, err := c.Ack([]string{first.ID}); n != 1 || err != nil {
		t.Fatalf("Ack = %d, %v", n, err)
	}
	if n, _ := c.Ack([]string{first.ID}); n != 0 {
		t.Fatal("a repeated ack found the batch")
	}
	l = list(t, c)
	if len(l.Sending) != 0 || len(l.Sent) != 1 || !bytes.Equal(l.Sent[0].Report, sent[0]) || l.Sent[0].Batch != first.ID {
		t.Fatalf("after the ack: %+v", l)
	}
	if len(l.Pending) != 1 || l.Pending[0].Count != 2 {
		t.Fatalf("what came after the batch: %+v", l.Pending)
	}
}

func TestSendingLimits(t *testing.T) {
	c, at := clocked(t)
	mustAdd(t, c, valid())
	b := next(t, c)
	c.Ack([]string{b.ID})

	// A crash loop only counts up until the next batch is due.
	for range 50 {
		mustAdd(t, c, valid())
		*at = at.Add(time.Minute)
		if next(t, c) != nil {
			t.Fatal("a crash loop sent a batch per crash")
		}
	}
	*at = at.Add(batchEvery)
	b = next(t, c)
	var r Report
	if b == nil || json.Unmarshal(unpack(b.Body)[0], &r) != nil || r.Count != 50 {
		t.Fatalf("batch %v, report %+v", b, r)
	}
	c.Ack([]string{b.ID})

	sent := 2
	for hour := 0; at.Add(batchEvery).Day() == 1; hour++ {
		mustAdd(t, c, distinct(hour*MaxBatch, 2*MaxBatch)...)
		*at = at.Add(batchEvery)
		if b := next(t, c); b != nil {
			n := len(unpack(b.Body))
			if n > MaxBatch {
				t.Fatalf("a batch of %d", n)
			}
			sent += n
			c.Ack([]string{b.ID})
		}
	}
	if sent != maxDaily {
		t.Errorf("%d reports left in a day, want %d", sent, maxDaily)
	}
	*at = at.Add(batchEvery)
	if next(t, c) == nil {
		t.Error("nothing left the next day")
	}
	if n := len(list(t, c).Sent); n != maxSent {
		t.Errorf("%d sent reports kept", n)
	}
}

func TestClockSetBackDoesNotHoldReports(t *testing.T) {
	c, at := clocked(t)
	mustAdd(t, c, valid())
	b := next(t, c)
	*at = at.AddDate(-1, 0, 0)
	if again := next(t, c); again == nil || again.ID != b.ID {
		t.Fatalf("no resend: %+v", again)
	}
	c.Ack([]string{b.ID})
	mustAdd(t, c, valid())
	if next(t, c) == nil {
		t.Fatal("no new batch")
	}
}

func TestRefusedBatchStaysDue(t *testing.T) {
	c, _ := clocked(t)
	mustAdd(t, c, valid())
	b := next(t, c)
	if err := c.Refused(b.ID); err != nil {
		t.Fatal(err)
	}
	if again := next(t, c); again == nil || *again != *b {
		t.Fatalf("got %+v, want %+v", again, b)
	}
}

func TestBatchNobodyAcceptsIsGivenUp(t *testing.T) {
	c, at := clocked(t)
	mustAdd(t, c, valid())
	first := next(t, c)
	mustAdd(t, c, distinct(1, 1)...)
	tries := 1
	for range 2 * maxTries {
		*at = at.Add(resendMax)
		b := next(t, c)
		if b.ID != first.ID {
			if tries != maxTries {
				t.Errorf("given up after %d tries", tries)
			}
			return
		}
		tries++
	}
	t.Fatal("it blocked the next batch for ever")
}

func TestTurningOffDeletesWhatWaits(t *testing.T) {
	for name, leave := range map[string]bool{"never sent": false, "maybe sent": true} {
		t.Run(name, func(t *testing.T) {
			c, _ := clocked(t)
			mustAdd(t, c, valid())
			b := next(t, c)
			if !leave {
				c.Refused(b.ID)
			}
			mustAdd(t, c, distinct(1, 3)...)
			c.opts.Enabled = func() bool { return false }
			if b := next(t, c); b != nil {
				t.Fatal("sent without consent")
			}
			if err := c.Collect(); err != nil {
				t.Fatal(err)
			}
			l := list(t, c)
			if len(l.Pending) != 0 || len(l.Sending) != 0 {
				t.Fatalf("kept %+v", l)
			}
			if want := map[bool]int{true: 1}[leave]; len(l.Sent) != want {
				t.Errorf("%d sent reports, want %d", len(l.Sent), want)
			}
			if _, err := os.Stat(c.queuePath()); os.IsNotExist(err) == leave {
				t.Errorf("queue file: %v", err)
			}
		})
	}
}

// Two servers run at once during an update and share the queue.
func TestUpdateOverlapLosesAndRepeatsNothing(t *testing.T) {
	base := newBase(t)
	const notes = 40
	var mu sync.Mutex
	var at time.Duration
	seen := map[string]string{}
	counted := 0
	take := func(b *Batch) {
		mu.Lock()
		defer mu.Unlock()
		if body, dup := seen[b.ID]; dup {
			if body != b.Body {
				t.Errorf("batch %s changed", b.ID)
			}
			return
		}
		seen[b.ID] = b.Body
		for _, raw := range unpack(b.Body) {
			var r Report
			json.Unmarshal(raw, &r)
			counted += r.Count
		}
	}
	var wg sync.WaitGroup
	servers := []*Collector{newTestCollector(base, true), newTestCollector(base, true)}
	for i, collector := range servers {
		// Only the sending side skips ahead: to a clock hours in the future, a note the
		// other server is just writing is a stale temporary file.
		c := NewCollector(collector.opts)
		c.now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			at += 10 * time.Minute
			return time.Now().Add(at)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range notes {
				r := valid()
				r.Component = []string{Proxy, DNS}[i]
				writeNote(crashDir(base), r)
				if err := collector.Collect(); err != nil {
					t.Error(err)
				}
				b, err := c.Next()
				if err != nil {
					t.Error(err)
				}
				if b == nil {
					continue
				}
				take(b)
				if n%3 == 0 { // the other acks are lost
					c.Ack([]string{b.ID})
				}
			}
		}()
	}
	wg.Wait()
	servers[0].Collect()
	for _, r := range servers[0].readQueue().Pending {
		counted += r.Count
	}
	if counted != 2*notes {
		t.Errorf("%d errors counted, want %d", counted, 2*notes)
	}
	if len(seen) < 2 {
		t.Errorf("only %d batches were made", len(seen))
	}
}

// example is a report of each kind, the contract the receiving side is tested against too.
func example() []Report {
	exit := valid()
	exit.Kind, exit.Component, exit.Type, exit.Code, exit.Stack = KindExit, DNS, "killed", "SIGKILL", nil
	crash := valid()
	crash.Count, crash.First, crash.Last = 3, 1772323200000, 1772326800000
	crash.Stack = append(crash.Stack, Frame{Func: "net/http.(*conn).serve", File: "server.go", Line: 2095})
	install := valid()
	install.Kind, install.Component, install.Type = KindInstall, Server, InstallBuildExit
	install.Stack = []Frame{{Func: "odac/internal/appmgr.(*Manager).createBuilt", File: "built.go", Line: 214}}
	update := valid()
	update.Kind, update.Component, update.Type = KindUpdate, Server, UpdateRolledBack
	update.Stack = []Frame{{Func: "odac/internal/updater.(*Updater).executeInner", File: "execute.go", Line: 346}}
	for _, r := range []*Report{&exit, &install, &update} {
		r.First, r.Last = crash.First, crash.First
	}
	return []Report{crash, exit, install, update}
}

type exampleFile struct {
	Batch   map[string]any  `json:"batch"`
	Decoded json.RawMessage `json:"decoded"`
}

func TestExampleBatch(t *testing.T) {
	path := filepath.Join("testdata", "batch.json")
	body, err := pack(example())
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(batchBody{V: BatchVersion, Reports: unpack(body)})
	if *update {
		raw, _ := json.MarshalIndent(exampleFile{
			Batch:   map[string]any{"v": BatchVersion, "id": "EXAMPLEBATCHID234567ABCDEF", "enc": "gzip", "body": body},
			Decoded: want,
		}, "", "  ")
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f exampleFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	var decoded bytes.Buffer
	json.Compact(&decoded, f.Decoded)
	if !bytes.Equal(decoded.Bytes(), want) {
		t.Errorf("a batch is now\n%s\nthe example says\n%s\n(go test -run TestExampleBatch -update, and the receiving side has to follow)", want, decoded.Bytes())
	}
	packed, _ := f.Batch["body"].(string)
	got, _ := json.Marshal(batchBody{V: BatchVersion, Reports: unpack(packed)})
	if !bytes.Equal(got, want) {
		t.Errorf("the example's body holds %s", got)
	}
	for _, r := range example() {
		if clean, ok := r.Clean(); !ok || clean.Fingerprint() != r.Fingerprint() {
			t.Errorf("the example does not pass Clean: %+v", r)
		}
	}
}

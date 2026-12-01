package analytics

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func pv(site string, i int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"t":%d,"site":%q,"path":"/p/%d"}`, 1764547200000+i, site, i))
}

func row(site string, i int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"t":1764547200000,"bucket":60,"site":%q,"path":"/h/%d","count":1}`, site, i))
}

func TestRawRoundTrip(t *testing.T) {
	r := &Raw{
		Pageviews: []json.RawMessage{pv("a.test", 1)},
		Health:    []json.RawMessage{row("a.test", 1), row("a.test", 2)},
		Bots:      []json.RawMessage{row("a.test", 3)},
		Dropped:   Dropped{Pageviews: 7, Health: 18446744073709551615},
	}
	body := r.encode()
	var generic map[string]any
	if err := json.Unmarshal(body, &generic); err != nil {
		t.Fatalf("encode is not JSON: %v\n%s", err, body)
	}
	if generic["notfound"] == nil {
		t.Fatal("an empty section must encode as [] for the hub")
	}
	back, err := parseRaw(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Pageviews) != 1 || len(back.Health) != 2 || len(back.NotFound) != 0 || len(back.Bots) != 1 || back.Dropped != r.Dropped {
		t.Fatalf("round trip %+v", back)
	}
	if _, err := parseRaw([]byte(`{"v":2}`)); err == nil {
		t.Fatal("accepted another version")
	}
	if _, err := parseRaw([]byte(`{"pageviews":[]}`)); err == nil {
		t.Fatal("accepted a body without a version")
	}
}

func TestRawSplitAtTheLimit(t *testing.T) {
	r := &Raw{Dropped: Dropped{Pageviews: 3, Health: 4}}
	for i := range 40_000 {
		r.Pageviews = append(r.Pageviews, pv("a.test", i))
		r.Health = append(r.Health, row("a.test", i))
	}
	parts := r.split(MaxBatchBytes)
	if len(parts) < 2 {
		t.Fatalf("%d bytes did not split", len(r.encode()))
	}
	var pvs, rows int
	next := 0
	for i, p := range parts {
		if n := len(p.encode()); n > MaxBatchBytes {
			t.Fatalf("part %d is %d bytes", i, n)
		}
		if i > 0 && !p.Dropped.zero() {
			t.Fatal("drop counters counted twice")
		}
		for _, e := range p.Pageviews {
			if !strings.Contains(string(e), fmt.Sprintf(`"/p/%d"`, next)) {
				t.Fatalf("pageview order broken at %d", next)
			}
			next++
		}
		pvs += len(p.Pageviews)
		rows += len(p.Health)
	}
	if pvs != 40_000 || rows != 40_000 || parts[0].Dropped != r.Dropped {
		t.Fatalf("split lost rows: %d pageviews, %d rows, dropped %+v", pvs, rows, parts[0].Dropped)
	}
	if one := (&Raw{Pageviews: r.Pageviews[:3]}).split(MaxBatchBytes); len(one) != 1 {
		t.Fatalf("small batch split into %d", len(one))
	}
}

func TestRawFilter(t *testing.T) {
	r := &Raw{
		Pageviews: []json.RawMessage{pv("on.test", 1), pv("paused.test", 2), pv("off.test", 3), json.RawMessage(`{"path":"/"}`)},
		Health:    []json.RawMessage{row("on.test", 1), row("paused.test", 2), row("off.test", 3)},
	}
	r.filter(func(site string, pageview bool) bool {
		switch site {
		case "off.test":
			return false
		case "paused.test":
			return !pageview
		}
		return true
	})
	if len(r.Pageviews) != 1 || !strings.Contains(string(r.Pageviews[0]), "on.test") {
		t.Fatalf("pageviews %s", r.Pageviews)
	}
	if len(r.Health) != 2 || strings.Contains(string(r.Health[0])+string(r.Health[1]), "off.test") {
		t.Fatalf("health %s", r.Health)
	}
}

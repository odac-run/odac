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

func live(site string, i int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"t":%d,"site":%q,"path":"/l/%d","status":502,"kind":"html","bot":false,"country":"TR","region":"Istanbul","city":"Istanbul"}`, 1764547200000+i, site, i))
}

// TestRawCarriesLive pins that the live samples (D24) pass through the server as the
// proxy wrote them: parsed, encoded, merged, filtered by site and never counted as rows.
func TestRawCarriesLive(t *testing.T) {
	body := []byte(`{"v":1,"pageviews":[],"health":[],"notfound":[],"bots":[],"live":[` + string(live("a.test", 1)) + `],"dropped":{"pageviews":0,"health":0}}`)
	r, err := parseRaw(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Live) != 1 || string(r.Live[0]) != string(live("a.test", 1)) {
		t.Fatalf("live %s", r.Live)
	}
	if r.empty() || r.rows() != 0 {
		t.Fatalf("a drain of live samples alone is empty %v, rows %d", r.empty(), r.rows())
	}
	if !strings.Contains(string(r.encode()), `"live":[`+string(live("a.test", 1))+`]`) {
		t.Fatalf("encode %s", r.encode())
	}
	if !strings.Contains(string((&Raw{}).encode()), `"live":[]`) {
		t.Fatal("an empty live section must encode as []")
	}
	old, err := parseRaw([]byte(`{"v":1,"pageviews":[],"health":[],"notfound":[],"bots":[],"dropped":{"pageviews":0,"health":0}}`))
	if err != nil || len(old.Live) != 0 || !strings.Contains(string(old.encode()), `"live":[]`) {
		t.Fatalf("a spooled body from before live: %v %+v", err, old)
	}

	r.merge(&Raw{Live: []json.RawMessage{live("off.test", 2), live("a.test", 3)}})
	if len(r.Live) != 3 {
		t.Fatalf("merge %s", r.Live)
	}
	r.filter(func(site string, pageview bool) bool {
		if pageview {
			t.Fatal("a live sample filtered as a pageview")
		}
		return site != "off.test"
	})
	if len(r.Live) != 2 || strings.Contains(string(r.Live[0])+string(r.Live[1]), "off.test") {
		t.Fatalf("filter %s", r.Live)
	}
}

func TestRawSplitCarriesLive(t *testing.T) {
	r := &Raw{}
	for i := range 30_000 {
		r.Health = append(r.Health, row("a.test", i))
		r.Live = append(r.Live, live("a.test", i))
	}
	parts := r.split(MaxBatchBytes)
	if len(parts) < 2 {
		t.Fatalf("%d bytes did not split", len(r.encode()))
	}
	next, rows := 0, 0
	for i, p := range parts {
		if n := len(p.encode()); n > MaxBatchBytes {
			t.Fatalf("part %d is %d bytes", i, n)
		}
		for _, e := range p.Live {
			if !strings.Contains(string(e), fmt.Sprintf(`"/l/%d"`, next)) {
				t.Fatalf("live order broken at %d", next)
			}
			next++
		}
		rows += len(p.Health)
	}
	if next != 30_000 || rows != 30_000 {
		t.Fatalf("split lost samples: %d live, %d rows", next, rows)
	}
}

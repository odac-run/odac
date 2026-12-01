package analytics

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

const goodSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseConfig(t *testing.T) {
	c, geo, err := parseConfig(decode(t, `{"v":1,
		"default":{"on":true,"pageviews":false,"bucket":60,"top":50},
		"sites":{"example.com":{"on":false,"pageviews":false,"bucket":300,"top":10},
		         "*.example.org":{"on":true},
		         "Bad.Example":{"on":false}, "*.*.x.com":{}, "a..b":{}, "-a.com":{}},
		"geo":{"url":"https://download.db-ip.com/free/dbip-city-lite-2026-12.mmdb.gz","sha256":"`+goodSHA+`","version":"2026-12"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Default != (Site{On: true, Pageviews: false, Bucket: 60, Top: 50}) {
		t.Errorf("default %+v", c.Default)
	}
	want := map[string]Site{
		"example.com":   {On: false, Pageviews: false, Bucket: 300, Top: 10},
		"*.example.org": {On: true, Pageviews: false, Bucket: 60, Top: 50}, // missing fields take the default
	}
	if !reflect.DeepEqual(c.Sites, want) {
		t.Errorf("sites %+v", c.Sites)
	}
	if geo == nil || geo.Version != "2026-12" || geo.SHA256 != goodSHA {
		t.Errorf("geo %+v", geo)
	}
	if c.site("example.com").On || !c.site("other.com").On || c.site("other.com").Pageviews {
		t.Error("site lookup does not fall back to the default")
	}
}

func TestParseConfigFallbacks(t *testing.T) {
	c, geo, err := parseConfig(decode(t, `{"v":1,"default":{"on":"yes","bucket":120,"top":5000},"geo":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Default != (Site{On: true, Pageviews: true, Bucket: 300, Top: 1000}) {
		t.Errorf("default %+v", c.Default)
	}
	if geo != nil {
		t.Error("geo:null must keep the current file")
	}
	if c, _, _ := parseConfig(decode(t, `{"v":1}`)); c.Default != AgentDefault || len(c.Sites) != 0 {
		t.Errorf("empty config %+v", c)
	}
}

func TestParseConfigRefusals(t *testing.T) {
	for name, payload := range map[string]string{
		"version 2":     `{"v":2,"default":{}}`,
		"no version":    `{"default":{}}`,
		"string v":      `{"v":"1"}`,
		"not an object": `[1]`,
		"http geo":      `{"v":1,"geo":{"url":"http://x.test/a.gz","sha256":"` + goodSHA + `","version":"1"}}`,
		"geo userinfo":  `{"v":1,"geo":{"url":"https://u:p@x.test/a.gz","sha256":"` + goodSHA + `","version":"1"}}`,
		"geo bad sha":   `{"v":1,"geo":{"url":"https://x.test/a.gz","sha256":"abc","version":"1"}}`,
		"geo upper sha": `{"v":1,"geo":{"url":"https://x.test/a.gz","sha256":"` + strings.ToUpper(goodSHA) + `","version":"1"}}`,
		"geo version":   `{"v":1,"geo":{"url":"https://x.test/a.gz","sha256":"` + goodSHA + `","version":"../x"}}`,
		"geo not obj":   `{"v":1,"geo":"https://x.test"}`,
	} {
		if _, _, err := parseConfig(decode(t, payload)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDisabledByEnv(t *testing.T) {
	for v, want := range map[string]bool{"off": true, "OFF": true, " false ": true, "0": true, "no": true, "": false, "on": false, "1": false} {
		if DisabledByEnv(v) != want {
			t.Errorf("DisabledByEnv(%q) != %v", v, want)
		}
	}
}

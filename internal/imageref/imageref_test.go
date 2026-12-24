package imageref

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/distribution/reference"
)

var errByName = map[string]error{
	"invalid": ErrInvalid, "registry": ErrRegistry, "digest": ErrDigest, "local": ErrLocal,
}

type vector struct{ In, Out, Error string }

func vectors(t testing.TB) []vector {
	t.Helper()
	raw, err := os.ReadFile("testdata/refs.json")
	if err != nil {
		t.Fatal(err)
	}
	var list []vector
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	return list
}

func TestParse(t *testing.T) {
	for _, v := range vectors(t) {
		got, err := Parse(v.In)
		if v.Error != "" {
			if !errors.Is(err, errByName[v.Error]) {
				t.Errorf("Parse(%q) = %v, %v; want error %s", v.In, got, err, v.Error)
			}
			continue
		}
		if err != nil || got.String() != v.Out {
			t.Errorf("Parse(%q) = %v, %v; want %s", v.In, got, err, v.Out)
		}
	}
	if _, err := Parse(strings.Repeat("a", maxInput+1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("oversized input: %v", err)
	}
}

func TestName(t *testing.T) {
	for in, want := range map[string]string{"nginx": "nginx", "ghcr.io/org/app/web:1": "web"} {
		ref, err := Parse(in)
		if err != nil || ref.Name() != want {
			t.Errorf("%s: %q, %v", in, ref.Name(), err)
		}
	}
}

// Whatever is accepted must mean the same to the engine: the same registry,
// from the closed list, and a stable second parse.
func FuzzParse(f *testing.F) {
	for _, v := range vectors(f) {
		f.Add(v.In)
	}
	f.Fuzz(func(t *testing.T, in string) {
		ref, err := Parse(in)
		if err != nil {
			return
		}
		named, err := reference.ParseNormalizedNamed(ref.String())
		if err != nil {
			t.Fatalf("%q -> %q: the engine refuses it: %v", in, ref, err)
		}
		if d := reference.Domain(named); d != ref.Registry || !slices.Contains(Registries, d) {
			t.Fatalf("%q -> %q: the engine reads registry %q", in, ref, d)
		}
		again, err := Parse(ref.String())
		if err != nil || again != ref {
			t.Fatalf("%q -> %q -> %v, %v", in, ref, again, err)
		}
	})
}

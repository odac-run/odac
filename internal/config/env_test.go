package config

import "testing"

func TestEnvOff(t *testing.T) {
	for v, want := range map[string]bool{"off": true, "OFF": true, " false ": true, "0": true, "no": true, "": false, "on": false, "1": false} {
		if EnvOff(v) != want {
			t.Errorf("EnvOff(%q) != %v", v, want)
		}
	}
}

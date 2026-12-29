package config

import "strings"

// EnvOff reads the value of an environment switch that can only turn something off: "off",
// "false", "0" and "no" do, anything else leaves the decision to its other settings.
func EnvOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "false", "0", "no":
		return true
	}
	return false
}

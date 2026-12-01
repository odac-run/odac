package netutil

import "net/http"

// IsInterimStatus reports a 1xx response that a final status still follows. Every
// response writer wrapper in the proxy sees the backend's 1xx through WriteHeader, so
// treating one as final would lose the real status. 101 is excluded because it does end
// the response.
func IsInterimStatus(code int) bool {
	return code >= 100 && code < 200 && code != http.StatusSwitchingProtocols
}

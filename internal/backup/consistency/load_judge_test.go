package consistency

import (
	"strings"
	"testing"
)

func TestJudgePostgres(t *testing.T) {
	for name, c := range map[string]struct {
		stderr string
		ok     bool
	}{
		"init roles": {`psql:<stdin>:14: ERROR:  role "postgres" already exists
psql:<stdin>:30: ERROR:  database "app" already exists`, true},
		"init schema":    {`psql:<stdin>:9: ERROR:  schema "public" already exists`, true},
		"table conflict": {`psql:<stdin>:88: ERROR:  relation "users" already exists`, false},
		"constraint":     {`psql:<stdin>:91: ERROR:  constraint "users_pkey" for relation "users" already exists`, false},
		"failed connect": {`\connect: connection to server at "127.0.0.1", port 5432 failed: FATAL:  database "gone" does not exist
Previous connection kept`, false},
		"copy data as commands": {`psql:<stdin>:120: invalid command \N`, false},
		"warnings only":         {`psql:<stdin>:3: WARNING:  no privileges were granted for "x"`, true},
	} {
		if err := judgePostgres(c.stderr); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestPostgresLoadReadsEnglishWithoutNotices: lc_messages is refused to a
// role that is not a superuser, so only a superuser's load asks for it.
func TestPostgresLoadReadsEnglishWithoutNotices(t *testing.T) {
	for _, super := range []bool{true, false} {
		opts := postgresLoadOptions(super)
		if !strings.Contains(opts, "client_min_messages=warning") || strings.Contains(opts, "lc_messages=C") != super {
			t.Errorf("superuser %v: %q", super, opts)
		}
	}
}

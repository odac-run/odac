package imap

import (
	"database/sql"
	"strings"
	"testing"
)

// TestFetchItemsSeparator pins RFC 3501 msg-att spacing: one space between
// items and none before the closing paren. Apple Mail rejected
// "* 1 FETCH (UID 1 FLAGS () )" outright.
func TestFetchItemsSeparator(t *testing.T) {
	blobs, msg := rawRow(t, attachmentMsg)
	msg.Flags = sql.NullString{String: `["seen"]`, Valid: true}

	cases := []struct {
		items string
		want  string
	}{
		{"(FLAGS)", "UID 7 FLAGS (\\Seen)"},
		{"(UID FLAGS INTERNALDATE)", "UID 7 FLAGS (\\Seen) INTERNALDATE \""},
	}
	for _, tc := range cases {
		out := capture(t, blobs, func(c *Connection) {
			c.writeFetchItems(tc.items, msg, newRawView(c, msg), true)
		})
		if !strings.HasPrefix(out, tc.want) {
			t.Errorf("%s: got %q, want prefix %q", tc.items, out, tc.want)
		}
		if strings.HasSuffix(out, " ") || strings.Contains(out, "  ") {
			t.Errorf("%s: bad spacing in %q", tc.items, out)
		}
	}

	out := capture(t, blobs, func(c *Connection) {
		c.writeFetchItems("(UID RFC822.SIZE BODYSTRUCTURE BODY.PEEK[1] BODY.PEEK[HEADER])", msg, newRawView(c, msg), true)
	})
	if strings.HasSuffix(out, " ") {
		t.Errorf("trailing space after last item: %q", out[max(0, len(out)-40):])
	}
	if !strings.Contains(out, ") BODY[1] {") || !strings.Contains(out, " BODY[HEADER] {") {
		t.Errorf("items not separated by one space: %q", out)
	}
}

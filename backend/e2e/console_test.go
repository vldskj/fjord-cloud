//go:build e2e

package e2e

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The exit status comes in pieces, after the echo of a line that may wrap inside the marker. It is read whole,
// and never as 0 because it was not there yet. This needs no cluster.
func TestConsoleReadsTheWholeStatus(t *testing.T) {
	for name, pieces := range map[string][]string{
		"in one piece":             {"$ x; echo \"__RC\"\"=$?__\"\r\n", "said\r\n__RC=1__\r\n$ "},
		"in two":                   {"said\r\n__RC=", "1__\r\n$ "},
		"after a wrapped echo":     {"$ x; echo \"__RC\"\"=$?__\r\r\n\"\r\nsaid\r\n__RC=", "1__\r\n$ "},
		"after a wrap in the mark": {"$ x; echo \"__\r\r\nRC\"\"=$?__\"\r\nsaid\r\n__RC=", "1__\r\n$ "},
		"behind what was before":   {"0__\r\n$ ", "said\r\n__RC=", "1__\r\n$ "},
		"with two digits":          {"said\r\n__RC=1", "27__\r\n$ "},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				for _, piece := range pieces {
					_ = conn.WriteMessage(websocket.BinaryMessage, []byte(piece))
					time.Sleep(50 * time.Millisecond)
				}
				_, _, _ = conn.ReadMessage() // until the test ends
			}))
			defer server.Close()
			c := (&env{api: server.URL, session: &http.Cookie{Name: "a", Value: "b"}}).openStream(t, "")
			defer c.conn.Close()
			want := 1
			if name == "with two digits" {
				want = 127
			}
			if rc, out := c.run("x", 5*time.Second); rc != want || !strings.Contains(out, "said") {
				t.Errorf("status %d, output %q", rc, out)
			}
		})
	}
}

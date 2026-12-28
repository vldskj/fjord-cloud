package imageprobe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// What is logged of a failure is the host that was asked and the reason, none of the rest of the URL.
func TestWhyLeavesOutTheURL(t *testing.T) {
	raw := func(answer string) string { // a server that sends answer as it is
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				_, _ = conn.Read(make([]byte, 4096))
				_, _ = conn.Write([]byte(answer))
				conn.Close()
			}
		}()
		return listener.Addr().String()
	}
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://user:opensesame@127.0.0.1:1/b.img?key=opensesame", http.StatusFound)
	}))
	defer away.Close()
	moved := strings.TrimPrefix(away.URL, "http://")
	lost := raw("HTTP/1.1 302 Found\r\nLocation: http://user:opensesame@ho st/b.img\r\nContent-Length: 0\r\n\r\n")
	rude := raw("HTTP/1.1 404 No\rsuch\x1b[2K thing\r\nContent-Length: 0\r\n\r\n")
	long := raw("HTTP/1.1 404 " + strings.Repeat("x", 5000) + "\r\nContent-Length: 0\r\n\r\n")

	for name, c := range map[string]struct {
		url, host, reason string
		err               error
		blocked           bool
	}{
		"query":             {url: "http://127.0.0.1:1/a.img?key=opensesame", host: "127.0.0.1:1", reason: "refused", err: ErrUnreachable},
		"query with spaces": {url: `http://127.0.0.1:1/a.img?key=a "opensesame`, host: "127.0.0.1:1", reason: "refused", err: ErrUnreachable},
		"fragment":          {url: "http://127.0.0.1:1/a.img#opensesame", host: "127.0.0.1:1", reason: "refused", err: ErrUnreachable},
		"token as user":     {url: "http://opensesame@127.0.0.1:1/a.img", host: "127.0.0.1:1", reason: "refused", err: ErrUnreachable},
		"redirect":          {url: away.URL + "/a.img", host: moved, reason: "refused", err: ErrUnreachable},
		"broken redirect":   {url: "http://" + lost + "/a.img", host: lost, reason: "redirect", err: ErrUnreachable},
		"status":            {url: "http://" + rude + "/a.img?key=opensesame", host: rude, reason: "404 No", err: ErrUnreachable},
		"long status":       {url: "http://" + long + "/a.img", host: long, reason: "404 xxx", err: ErrUnreachable},
		"blocked":           {url: "http://opensesame@127.0.0.1:1/a.img?key=opensesame", host: "127.0.0.1:1", reason: "internal address: 127.0.0.1", err: ErrBlocked, blocked: true},
		"not a url":         {url: "http://user:opensesame/x@127.0.0.1/a.img", reason: "cannot be read"},
	} {
		allowed := loopback
		if c.blocked {
			allowed = nil
		}
		_, err := New(nil, allowed).VirtualSize(context.Background(), c.url)
		if err == nil || c.err != nil && !errors.Is(err, c.err) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		why := Why(c.url, err)
		if !strings.Contains(why, c.host) || !strings.Contains(why, c.reason) || strings.Contains(why, "opensesame") || strings.ContainsAny(why, "\r\n\x1b") || len(why) > 600 {
			t.Errorf("%s: %q", name, why)
		}
	}
}

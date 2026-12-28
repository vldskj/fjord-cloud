package kubevirt

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// testShells is an API server that runs a command in any pod: a shell that prints what is typed, with a terminal, and
// else one that hangs up the others. A deaf shell reads nothing.
func testShells(t *testing.T, deaf bool) *rest.Config {
	t.Helper()
	hungUp := make(chan struct{}, 100)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		terminal := r.URL.Query().Get("tty") == "true"
		if websocket.IsWebSocketUpgrade(r) {
			t.Error("a console over WebSocket leaves a goroutine behind when it closes a minute after the last key")
		}
		if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
			t.Error(err)
			return
		}
		streams := make(chan httpstream.Stream, 4)
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, _ <-chan struct{}) error {
			streams <- s
			return nil
		})
		if conn == nil {
			return
		}
		defer conn.Close()
		byType := map[string]httpstream.Stream{}
		want := 2 // error and stdout
		if terminal {
			want = 4 // stdin and resize too
		}
		for len(byType) < want {
			select {
			case s := <-streams:
				byType[s.Headers().Get(corev1.StreamType)] = s
			case <-conn.CloseChan():
				return
			}
		}
		if terminal && deaf {
			<-hungUp
			return
		}
		if terminal {
			go func() { _, _ = io.Copy(byType[corev1.StreamTypeStdout], byType[corev1.StreamTypeStdin]) }()
		} else {
			_, _ = byType[corev1.StreamTypeError].Write([]byte(`{"status":"Success"}`))
			_ = byType[corev1.StreamTypeError].Close()
			_ = byType[corev1.StreamTypeStdout].Close()
			hungUp <- struct{}{}
		}
		<-conn.CloseChan()
	}))
	t.Cleanup(server.Close)
	return &rest.Config{Host: server.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
}

// testConsoles serves the consoles of such shells. done gets one for each that has ended.
func testConsoles(t *testing.T, deaf bool) (url string, done chan struct{}) {
	t.Helper()
	cfg := testShells(t, deaf)
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cluster := &ContainerCluster{exec: clusterExec(cfg, client, "fjord-containers")}
	done = make(chan struct{}, 1)
	consoles := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = cluster.StreamConsole(w, r, "ctr-1")
		done <- struct{}{}
	}))
	t.Cleanup(consoles.Close)
	return strings.Replace(consoles.URL, "http", "ws", 1), done
}

// A console leaves nothing behind, however it ends.
func TestConsolesLeaveNoGoroutines(t *testing.T) {
	url, done := testConsoles(t, false)
	before := runtime.NumGoroutine()
	for i := range 60 {
		conn, _, err := websocket.DefaultDialer.DialContext(context.Background(), url, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The deadline only bounds a slow answer, as on a busy CI runner; when it passes, every goroutine's stack says
		// where the answer was.
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"cols":100,"rows":30}`))
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("ls\n"))
		if _, message, err := conn.ReadMessage(); err != nil || string(message) != "ls\n" {
			stacks := make([]byte, 1<<20)
			t.Fatalf("console %d: %q, %v\n%s", i, message, err, stacks[:runtime.Stack(stacks, true)])
		}
		if i%2 == 0 { // or as when a laptop is shut
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		}
		if i%3 == 0 {
			_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, 1<<16)) // still on its way when the console ends
		}
		_ = conn.Close()
		<-done
	}
	wantGoroutines(t, before)
}

func TestConsoleEndsWhileNothingReadsWhatWasTyped(t *testing.T) {
	consolePingEvery = 100 * time.Millisecond
	defer func() { consolePingEvery = consolePingInterval }()
	url, done := testConsoles(t, true)
	before := runtime.NumGoroutine()
	conn, _, err := websocket.DefaultDialer.DialContext(context.Background(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for sent := 0; ; sent++ {
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, make([]byte, 1<<16)); err != nil {
			break
		}
		if sent > 1<<10 {
			t.Fatal("the shell reads after all")
		}
	}
	_ = conn.Close()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the console goes on without a browser")
	}
	wantGoroutines(t, before)
}

// wantGoroutines waits until there are no more goroutines than before.
func wantGoroutines(t *testing.T, before int) {
	t.Helper()
	// client-go looks every five seconds whether a connection is still there.
	for deadline := time.Now().Add(12 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		now := runtime.NumGoroutine()
		if now <= before+2 { // connections of the test's own servers may still be closing
			return
		}
		if time.Now().After(deadline) {
			stacks := make([]byte, 1<<20)
			t.Fatalf("%d goroutines before, %d after:\n%s", before, now, stacks[:runtime.Stack(stacks, true)])
		}
	}
}

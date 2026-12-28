package kubevirt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/exec"
)

// hungUp is whether the last test console hung its shell up.
var hungUp atomic.Bool

func openTestConsole(t *testing.T, run execFunc) (*websocket.Conn, chan struct{}) {
	t.Helper()
	hungUp.Store(false)
	done := make(chan struct{})
	var session string
	cluster := &ContainerCluster{exec: func(ctx context.Context, id string, command []string, streams remotecommand.StreamOptions) error {
		if streams.Tty {
			session = command[3]
			return run(ctx, id, command, streams)
		}
		if !slices.Equal(command, hangUp(session)) || ctx.Err() != nil {
			t.Errorf("after the shell: %q, %v", command, ctx.Err())
		}
		hungUp.Store(true)
		return nil
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		if err := cluster.StreamConsole(w, r, "ctr-1"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial(strings.Replace(server.URL, "http", "ws", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return conn, done
}

func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the console goes on")
	}
}

func TestContainerConsole(t *testing.T) {
	sizes := make(chan remotecommand.TerminalSize, 1)
	conn, done := openTestConsole(t, func(_ context.Context, id string, _ []string, s remotecommand.StreamOptions) error {
		if id != "ctr-1" || !s.Tty {
			t.Errorf("id %s, tty %v", id, s.Tty)
		}
		sizes <- *s.TerminalSizeQueue.Next()
		line := make([]byte, 4)
		if _, err := io.ReadFull(s.Stdin, line); err != nil {
			return err
		}
		_, err := s.Stdout.Write(append([]byte("got "), line...))
		return errors.Join(err, exec.CodeExitError{Err: errors.New("exit"), Code: 1}) // "exit 1" in a shell is no failure
	})
	for _, message := range []string{`nonsense`, `{"cols":0,"rows":5}`, `{"cols":70000,"rows":5}`, `{"cols":101,"rows":33}`} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	if size := <-sizes; size.Width != 101 || size.Height != 33 {
		t.Errorf("size %+v", size)
	}
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte("ls\n\x03"))
	if kind, message, err := conn.ReadMessage(); err != nil || kind != websocket.BinaryMessage || string(message) != "got ls\n\x03" {
		t.Errorf("output %d %q %v", kind, message, err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Errorf("close %v", err)
	}
	waitDone(t, done)
}

func TestContainerConsoleFailures(t *testing.T) {
	for _, test := range []struct {
		err  error
		code int
	}{
		{errors.New(`exec: "/bin/sh": stat /bin/sh: no such file or directory`), ConsoleNoShellCloseCode},
		{exec.CodeExitError{Err: errors.New("exit"), Code: 127}, ConsoleNoShellCloseCode},
		{errors.New(`failed to start exec "aa50": Others("failed\n\nCaused by:\n    4: rpc status: Status { code: INTERNAL, message: \"the file /bin/sh was not found\\n\\nStack`), ConsoleNoShellCloseCode},
		{errors.New("connection refused"), websocket.CloseInternalServerErr},
		{nil, websocket.CloseNormalClosure},
	} {
		conn, done := openTestConsole(t, func(context.Context, string, []string, remotecommand.StreamOptions) error { return test.err })
		if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, test.code) {
			t.Errorf("%v: closed with %v", test.err, err)
		}
		waitDone(t, done)
	}
}

func TestContainerConsoleEndsWithTheBrowser(t *testing.T) {
	conn, done := openTestConsole(t, func(ctx context.Context, _ string, _ []string, _ remotecommand.StreamOptions) error {
		<-ctx.Done()
		return ctx.Err()
	})
	_ = conn.Close() // without a close message, as when a laptop is shut
	waitDone(t, done)
	if !hungUp.Load() {
		t.Error("the shell goes on")
	}
}

func TestContainerConsoleEndsWithTheBrowserWhileTheShellTakesNoInput(t *testing.T) {
	consolePingEvery = 20 * time.Millisecond
	defer func() { consolePingEvery = consolePingInterval }()
	conn, done := openTestConsole(t, func(ctx context.Context, _ string, _ []string, _ remotecommand.StreamOptions) error {
		<-ctx.Done() // never reads what is typed
		return ctx.Err()
	})
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // until the server waits for the shell to take it
	_ = conn.Close()
	waitDone(t, done)
}

// A proxy in between may take the pings for a browser that is gone without a word.
func TestContainerConsoleEndsWhenTheShellTakesNoInput(t *testing.T) {
	consoleStuckAfter = 200 * time.Millisecond
	defer func() { consoleStuckAfter = consoleSilence }()
	slow := bytes.Repeat([]byte("pasted\n"), 100_000) // in one message
	conn, done := openTestConsole(t, func(ctx context.Context, _ string, _ []string, s remotecommand.StreamOptions) error {
		time.Sleep(2 * consoleStuckAfter) // no input to take is no reason to end
		some := make([]byte, 32<<10)      // as client-go
		for left := len(slow); left > 0; {
			n, err := s.Stdin.Read(some)
			if err != nil || ctx.Err() != nil {
				t.Errorf("ended while a slow shell read, %d bytes before the end: %v", left, err)
				return err
			}
			left -= n
			time.Sleep(consoleStuckAfter / 20)
		}
		_, _ = s.Stdout.Write([]byte("read"))
		<-ctx.Done() // reads no more
		return ctx.Err()
	})
	time.Sleep(3 * consoleStuckAfter / 2)
	if err := conn.WriteMessage(websocket.BinaryMessage, slow); err != nil {
		t.Fatal(err)
	}
	if _, message, err := conn.ReadMessage(); string(message) != "read" {
		t.Fatalf("%q %v", message, err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, ConsoleStuckCloseCode) {
		t.Errorf("close %v", err)
	}
	waitDone(t, done)
	if !hungUp.Load() {
		t.Error("the shell goes on")
	}
}

func TestContainerConsoleEndsWhenOutputCannotBeSent(t *testing.T) {
	conn, done := openTestConsole(t, func(ctx context.Context, _ string, _ []string, s remotecommand.StreamOptions) error {
		_, _ = s.Stdin.Read(make([]byte, 1)) // until the browser is gone
		for ctx.Err() == nil {
			_, _ = s.Stdout.Write(make([]byte, 1<<10))
		}
		return ctx.Err()
	})
	_ = conn.Close()
	waitDone(t, done)
}

// client-go writes a shell's output and asks for the terminal's size in goroutines of its own.
func TestAPanicInAConsoleEndsTheConsole(t *testing.T) {
	ended := false
	if _, err := (&socketWriter{end: func() { ended = true }}).Write([]byte("x")); err == nil || !ended {
		t.Errorf("Write: %v, ended %v", err, ended)
	}
	if size := (terminalSizes{}).Next(); size != nil {
		t.Errorf("Next: %v", size)
	}
}

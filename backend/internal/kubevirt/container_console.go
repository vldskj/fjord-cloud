package kubevirt

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/exec"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
)

// ConsoleNoShellCloseCode closes the console of a container whose image has no shell.
const ConsoleNoShellCloseCode = 4404

// ConsoleStuckCloseCode closes the console of a container whose shell has long not taken what was typed.
const ConsoleStuckCloseCode = 4408

const (
	consolePingInterval = 20 * time.Second
	// consoleSilence is how long a browser may leave pings unanswered.
	consoleSilence      = 50 * time.Second
	consoleWriteTimeout = 10 * time.Second
	consoleReadLimit    = 1 << 20
	maxConsoleSize      = 1000
	// consolePiece is how much input is handed on at a time. client-go takes that much at once, so while even a slow
	// shell reads, no piece waits for long.
	consolePiece = 16 << 10
)

// consolePingEvery is consolePingInterval, but for tests.
var consolePingEvery = consolePingInterval

// consoleStuckAfter is how long the shell may leave input untaken. All the buffers on the way are full by then.
var consoleStuckAfter = consoleSilence

const shellPath = "/bin/sh"

// consoleShell runs bash when the image has it and sh otherwise. The sh around it owns the terminal, and session
// is on its command line for hangUp to find it.
func consoleShell(session string) []string {
	return []string{shellPath, "-c", "export TERM=xterm-256color; if command -v bash >/dev/null 2>&1; then bash; else sh; fi; exit $?", session}
}

// hangUp ends the shells of a session and what runs in its foreground. What was left to run in the background goes on.
// Without it all would go on when the browser is gone, as the container runtime only stops passing on what they print.
//
// Once the session's owner is dead the kernel sends SIGHUP to the foreground, but not to the shell that waits for it,
// nor does that shell see its terminal end: the runtime may keep the other side open. So it is killed, as are those between
// it and the foreground when a shell was started in the shell: bash would end its background jobs upon SIGHUP. A bash that
// was started in the shell and waits at its prompt is the foreground itself, gets SIGHUP and does end them.
//
// It has nothing but the shell to work with. In /proc/N/stat there follow on the name, which is in brackets and may have
// brackets and line breaks in it: the state, the parent, the group, the session, the terminal and the group in its
// foreground.
func hangUp(session string) []string {
	return []string{shellPath, "-c", `stat() {
  line=
  while read -r more || [ -n "$more" ]; do line="$line $more"; done 2>/dev/null <"/proc/$1/stat"
  if [ -z "$line" ]; then return 1; fi
  set -f
  set -- ${line##*) }
  set +f
  parent=$2 group=$3 session=$4 front=$6
}
for f in /proc/[0-9]*/cmdline; do
  owner=${f#/proc/}; owner=${owner%/cmdline}
  if [ "$owner" = $$ ] || ! grep -qs "$0" "$f"; then continue; fi
  stat "$owner" || continue
  if [ "$session" != "$owner" ]; then continue; fi
  shown=$front shells=
  for f in /proc/[0-9]*/stat; do
    p=${f#/proc/}; p=${p%/stat}
    stat "$p" || continue
    if [ "$session" != "$owner" ] || [ "$p" = "$owner" ]; then continue; fi
    if [ "$parent" = "$owner" ]; then shells="$shells $p"; fi
    if [ "$group" != "$shown" ]; then continue; fi
    while [ "$parent" != "$owner" ] && [ "$parent" -gt 1 ]; do
      p=$parent
      stat "$p" || break
      if [ "$session" != "$owner" ]; then break; fi
      if [ "$group" != "$shown" ]; then shells="$shells $p"; fi
    done
  done
  kill -9 $shells "$owner" 2>/dev/null
done
:`, session}
}

const hangUpTimeout = 15 * time.Second

// hangUpAfter is how long a shell may take to be let go of before it is hung up all the same.
const hangUpAfter = 3 * time.Second

// execFunc runs a command in a container until it ends or ctx does.
type execFunc func(ctx context.Context, id string, command []string, streams remotecommand.StreamOptions) error

func clusterExec(cfg *rest.Config, client kubernetes.Interface, namespace string) execFunc {
	return func(ctx context.Context, id string, command []string, streams remotecommand.StreamOptions) error {
		url := client.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").Name(containerPodName(id)).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{Container: userContainer, Command: command, Stdin: streams.Stdin != nil, Stdout: true, TTY: streams.Tty}, scheme.ParameterCodec).URL()
		// Not over WebSocket: client-go goes on pinging for ever, in a goroutine of its own, once a write has timed out.
		// That happens whenever a console closes more than a minute after the last key, as the message that ends the
		// input is written with the deadline of the last one.
		executor, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, url)
		if err != nil {
			return err
		}
		return executor.StreamWithContext(ctx, streams)
	}
}

// The router has checked the origin.
var consoleUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// terminalSizes hands the browser's window sizes on, only ever the latest one. client-go asks for them in a goroutine
// of its own.
type terminalSizes struct {
	ctx  context.Context
	next chan remotecommand.TerminalSize
}

func (s terminalSizes) Next() *remotecommand.TerminalSize {
	defer crash.Log("read the size of a console")
	select {
	case size := <-s.next:
		return &size
	case <-s.ctx.Done():
		return nil
	}
}

func (s terminalSizes) set(size remotecommand.TerminalSize) {
	for {
		select {
		case s.next <- size:
			return
		default:
		}
		select {
		case <-s.next:
		default:
		}
	}
}

// socketWriter sends the shell's output as binary messages. When the browser takes no more it ends the console:
// the shell would go on without one. client-go writes to it in a goroutine of its own.
type socketWriter struct {
	end   context.CancelFunc
	conn  *websocket.Conn
	wrote bool
}

func (w *socketWriter) Write(p []byte) (n int, err error) {
	defer func() {
		if err != nil {
			w.end()
		}
	}()
	defer crash.Into(&err, "write to a console")
	w.wrote = true
	_ = w.conn.SetWriteDeadline(time.Now().Add(consoleWriteTimeout))
	if err := w.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// StreamConsole opens a shell in a container for a browser. Binary messages are what is typed and what the shell
// prints; a text message {"cols":80,"rows":24} sets the size of the terminal. Every browser gets its own shell.
func (c *ContainerCluster) StreamConsole(w http.ResponseWriter, r *http.Request, id string) error {
	conn, err := consoleUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return nil // Upgrade has answered
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	sizes := terminalSizes{ctx: ctx, next: make(chan remotecommand.TerminalSize, 1)}
	var stuck atomic.Bool
	typed, input := io.Pipe()
	defer typed.Close() // lets the reader below go when the shell is gone
	go func() {
		defer crash.Log("read the console of container " + id)
		defer cancel()
		defer input.Close()
		readConsole(conn, input, sizes, func() {
			stuck.Store(true)
			cancel()
		})
	}()
	every := consolePingEvery
	go func() {
		defer crash.Log("ping the console of container " + id)
		defer cancel()
		pingConsole(ctx, cancel, conn, every)
	}()

	output := &socketWriter{end: cancel, conn: conn}
	session := "fjord-console-" + rand.Text()
	// In a goroutine of its own, as it may not end with ctx: client-go waits for what is typed to be sent, and that waits
	// for as long as nothing in the container reads it. Hanging up ends that too.
	ended := make(chan error, 1)
	go func() {
		ended <- crash.Call("run the console of container "+id, func() error {
			return c.exec(ctx, id, consoleShell(session), remotecommand.StreamOptions{Stdin: typed, Stdout: output, Tty: true, TerminalSizeQueue: sizes})
		})
	}()
	select {
	case err = <-ended:
	case <-ctx.Done():
		if stuck.Load() {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(ConsoleStuckCloseCode, "what was typed is not read"), time.Now().Add(time.Second))
		}
		select {
		case <-ended:
		case <-time.After(hangUpAfter):
		}
	}
	if ctx.Err() != nil { // the browser went first, or the shell is stuck
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hangUpTimeout)
		defer cancel()
		if err := c.exec(ctx, id, hangUp(session), remotecommand.StreamOptions{Stdout: io.Discard}); err != nil {
			log.Printf("hang up the console of container %s: %v", id, err)
		}
		return nil
	}
	code, reason := websocket.CloseNormalClosure, ""
	var exited exec.ExitError
	switch {
	case err == nil:
	case !output.wrote && noShell(err):
		code, reason = ConsoleNoShellCloseCode, "the image has no shell"
	case errors.As(err, &exited):
	default:
		log.Printf("console of container %s: %v", id, err)
		code, reason = websocket.CloseInternalServerErr, "the shell could not be opened"
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	return nil
}

// noShell says whether running the shell failed because it is not there. Runtimes report that in their own words,
// or as the exit codes a shell uses for it.
func noShell(err error) bool {
	var exited exec.ExitError
	if errors.As(err, &exited) && (exited.ExitStatus() == 126 || exited.ExitStatus() == 127 || exited.ExitStatus() == 128) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, shellPath+" was not found") || strings.Contains(text, "no such file") || strings.Contains(text, "not found in $path") || strings.Contains(text, "enoent")
}

// readConsole passes on what the browser sends until it is gone. While the shell takes no input it cannot see that, and
// nor may pingConsole when a proxy goes on taking the pings, so it does not wait for the shell without end.
func readConsole(conn *websocket.Conn, input io.Writer, sizes terminalSizes, giveUp func()) {
	stuckAfter := consoleStuckAfter
	conn.SetReadLimit(consoleReadLimit)
	alive := func(string) error { return conn.SetReadDeadline(time.Now().Add(consoleSilence)) }
	conn.SetPongHandler(alive)
	for {
		_ = alive("")
		kind, message, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind == websocket.TextMessage {
			var size struct{ Cols, Rows int }
			if json.Unmarshal(message, &size) == nil && size.Cols > 0 && size.Rows > 0 && size.Cols <= maxConsoleSize && size.Rows <= maxConsoleSize {
				sizes.set(remotecommand.TerminalSize{Width: uint16(size.Cols), Height: uint16(size.Rows)})
			}
			continue
		}
		for piece := range slices.Chunk(message, consolePiece) {
			stuck := time.AfterFunc(stuckAfter, giveUp)
			_, err := input.Write(piece)
			stuck.Stop()
			if err != nil {
				return
			}
		}
	}
}

// pingConsole ends the console when the browser is gone. readConsole does not see that while the shell takes no input.
func pingConsole(ctx context.Context, end context.CancelFunc, conn *websocket.Conn, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(consoleWriteTimeout)) != nil {
				end()
				return
			}
		}
	}
}

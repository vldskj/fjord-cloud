package kubevirt

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// processes are the command lines of a session's processes that have not ended.
func processes(t *testing.T, session int) []string {
	t.Helper()
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	var found []string
	for _, path := range stats {
		stat, _ := os.ReadFile(path)
		command, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "cmdline"))
		fields := strings.Fields(string(stat[strings.LastIndex(string(stat), ")")+1:]))
		if len(fields) > 3 && fields[0] != "Z" && fields[3] == fmt.Sprint(session) {
			found = append(found, strings.TrimSpace(strings.ReplaceAll(string(command), "\x00", " ")))
		}
	}
	slices.Sort(found)
	return found
}

// sleeper has this test binary do nothing, as a process of another name.
const sleeper = "FJORD_TEST_SLEEP"

func init() {
	if name, ok := os.LookupEnv(sleeper); ok {
		_ = os.WriteFile("/proc/self/comm", []byte(name), 0)
		time.Sleep(time.Hour)
	}
}

// named is a process whose name, in /proc/N/stat, is this.
func named(t *testing.T, name string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = []string{sleeper + "=" + name}
	return cmd
}

func zombie(pid int) bool {
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return strings.HasPrefix(string(stat[strings.LastIndex(string(stat), ")")+1:]), " Z")
}

// TestHangUp runs consoles on real terminals, with the shells there are. The other side of the terminal stays open, as a
// container runtime may leave it.
func TestHangUp(t *testing.T) {
	bin := t.TempDir() // where there is no bash
	for _, name := range []string{"sh", "sleep", "nohup", "grep"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	paths := map[string]string{"sh": bin}
	if _, err := exec.LookPath("bash"); err == nil {
		paths["bash"] = os.Getenv("PATH")
	}
	const background = "sleep 1001 &\nnohup sleep 1002 >/dev/null 2>&1 &\n"
	left := []string{"sleep 1001", "sleep 1002"}
	for shell, path := range paths {
		for name, c := range map[string]struct {
			typed string
			front string // is running once all that was typed is
		}{
			"at the prompt":              {background + "sleep 0.01\n", ""},
			"a program runs":             {background + "sleep 1003\n", "sleep 1003"},
			"in a shell in the shell":    {shell + "\n" + background + "sleep 1003\n", "sleep 1003"},
			"with input nobody has read": {background + "sleep 1003\n" + strings.Repeat("sleep 1004\n", 200), "sleep 1003"},
		} {
			t.Run(shell+" "+name, func(t *testing.T) {
				terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
				if err != nil {
					t.Skip(err)
				}
				defer terminal.Close()
				var number, unlocked int32
				for request, value := range map[uintptr]*int32{syscall.TIOCGPTN: &number, syscall.TIOCSPTLCK: &unlocked} {
					if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, terminal.Fd(), request, uintptr(unsafe.Pointer(value))); errno != 0 {
						t.Fatal(errno)
					}
				}
				side, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
				if err != nil {
					t.Fatal(err)
				}
				go func() { _, _ = io.Copy(io.Discard, terminal) }()
				run := func(command []string) *exec.Cmd {
					cmd := exec.Command(command[0], command[1:]...)
					cmd.Env = []string{"PATH=" + path, "HOME=/nonexistent"}
					return cmd
				}
				session := "fjord-console-" + strings.ReplaceAll(t.Name(), "/", "-")
				console := run(consoleShell(session))
				console.Stdin, console.Stdout, console.Stderr = side, side, side
				console.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
				if err := console.Start(); err != nil {
					t.Fatal(err)
				}
				side.Close()
				owner := console.Process.Pid
				defer func() {
					for _, path := range func() []string { all, _ := filepath.Glob("/proc/[0-9]*/stat"); return all }() {
						var pid int
						_, _ = fmt.Sscanf(path, "/proc/%d/stat", &pid)
						if of, _, _ := syscall.Syscall(syscall.SYS_GETSID, uintptr(pid), 0, 0); int(of) == owner {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					}
				}()
				until := func(what string, ok func([]string) bool) {
					t.Helper()
					var now []string
					for range 100 {
						if now = processes(t, owner); ok(now) {
							return
						}
						time.Sleep(50 * time.Millisecond)
					}
					t.Fatalf("%s: %q", what, now)
				}
				if _, err := terminal.WriteString(c.typed); err != nil {
					t.Fatal(err)
				}
				// What the container itself runs, and processes with names that are hard to read. They are in the test's session.
				var others []*exec.Cmd
				like := fmt.Sprintf(") S %d 1 %d", owner, owner)
				for i, name := range []string{"sleep", "a b", "*) *", "\n", "a\nb", "a\n) S 1 1\n", like, like[:min(len(like), 14)] + "\n"} {
					other := exec.Command(filepath.Join(bin, "sleep"), "1005")
					if i > 0 {
						other = named(t, name)
					}
					if err := other.Start(); err != nil {
						t.Fatal(err)
					}
					others = append(others, other)
					for i > 0 {
						if now, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", other.Process.Pid)); string(now) == name[:min(len(name), 15)]+"\n" {
							break
						}
						time.Sleep(time.Millisecond)
					}
				}
				defer func() {
					for _, other := range others {
						_ = other.Process.Kill()
						_ = other.Wait()
					}
				}()
				until("not all runs", func(now []string) bool {
					return slices.Contains(now, left[0]) && slices.Contains(now, left[1]) && (c.front == "" || slices.Contains(now, c.front))
				})
				time.Sleep(100 * time.Millisecond)
				go func() { _ = console.Wait() }()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				hang := run(hangUp(session))
				if err := hang.Start(); err != nil {
					t.Fatal(err)
				}
				ended := make(chan error, 1)
				go func() { ended <- hang.Wait() }()
				select {
				case err := <-ended:
					if err != nil {
						t.Errorf("hang up: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("hanging up does not end")
				}
				until("not only the background is left", func(now []string) bool { return slices.Equal(now, left) })
				time.Sleep(200 * time.Millisecond)
				if now := processes(t, owner); !slices.Equal(now, left) {
					t.Errorf("then there is %q", now)
				}
				for i, other := range others {
					if err := syscall.Kill(other.Process.Pid, 0); err != nil || zombie(other.Process.Pid) {
						t.Errorf("process %d that is not of the console has ended: %v", i, err)
					}
				}
			})
		}
	}
}

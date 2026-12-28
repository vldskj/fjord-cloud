package kubevirt

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// scriptKubectl stands for kubectl in the scripts: a function that asks this process. They call it some thousand times,
// and to start a program each time took most of the tests' time.
const scriptKubectl = `test_kubectl() {
  local input= out err code
  case " $* " in *" -f - "*) IFS= read -r -d '' input || true ;; esac
  {
    printf '%s\0' "$#" "$@" "$input" >&9
    IFS= read -r -d '' out <&9
    IFS= read -r -d '' err <&9
    IFS= read -r -d '' code <&9
  } 9<>"/dev/tcp/127.0.0.1/$TEST_KUBECTL_PORT"
  printf %s "$out"
  printf %s "$err" >&2
  return "$code"
}
`

// scriptsAtOnce keeps the tests from filling the computer with processes. More at once are hardly faster.
var scriptsAtOnce = make(chan struct{}, 4)

// runKamajiScript runs a script of deploy/dev/kamaji and returns what it printed. kubectl gets each call without "-n
// fjord-kubernetes", one at a time, and none after the script has ended.
func runKamajiScript(t *testing.T, kubectl func(args []string, input string) (string, error), answer, name string, args ...string) (string, error) {
	t.Helper()
	scriptsAtOnce <- struct{}{}
	defer func() { <-scriptsAtOnce }()
	functions := filepath.Join(t.TempDir(), "kubectl.sh")
	if err := os.WriteFile(functions, []byte(scriptKubectl), 0o644); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			if err := answerKubectl(connection, kubectl); err != nil {
				t.Errorf("%s: kubectl: %v", name, err)
			}
			_ = connection.Close()
		}
	}()
	command := exec.Command("bash", append([]string{"../../../deploy/dev/kamaji/" + name}, args...)...)
	command.Env = append(os.Environ(), "BASH_ENV="+functions, "TEST_KUBECTL_PORT="+strconv.Itoa(listener.Addr().(*net.TCPAddr).Port),
		"FJORD_KUBECTL=test_kubectl", "POLLS=1", "PAUSE=0")
	command.Stdin = strings.NewReader(answer + "\n")
	out, err := command.CombinedOutput()
	_ = listener.Close()
	<-done
	return string(out), err
}

func answerKubectl(connection net.Conn, kubectl func([]string, string) (string, error)) error {
	in := bufio.NewReader(connection)
	next := func() (string, error) {
		text, err := in.ReadString(0)
		return strings.TrimSuffix(text, "\x00"), err
	}
	first, err := next()
	if err != nil {
		return err
	}
	count, err := strconv.Atoi(first)
	if err != nil {
		return err
	}
	texts := make([]string, count+1) // the input comes last
	for i := range texts {
		if texts[i], err = next(); err != nil {
			return err
		}
	}
	if count < 3 || texts[0] != "-n" || texts[1] != "fjord-kubernetes" {
		return fmt.Errorf("called with %q", texts[:count])
	}
	out, err := kubectl(texts[2:count], texts[count])
	failure, code := "", 0
	if err != nil {
		failure, code = err.Error()+"\n", 1
	}
	_, err = fmt.Fprintf(connection, "%s\x00%s\x00%d\x00", out, failure, code)
	return err
}

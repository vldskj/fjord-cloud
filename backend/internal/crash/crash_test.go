package crash

import (
	"bytes"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
)

func TestCall(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	wrong := errors.New("wrong")
	if err := Call("a", func() error { return wrong }); err != wrong || out.Len() != 0 {
		t.Errorf("an error: %v, logged %q", err, &out)
	}
	for range 3 {
		var panicked *Error
		if err := Call("a", func() error { panic("broken") }); !errors.As(err, &panicked) || err.Error() != "panic: broken" {
			t.Errorf("a panic: %v", err)
		}
	}
	if text := out.String(); strings.Count(text, "a: panic: broken") != 1 || !strings.Contains(text, "crash_test.go") {
		t.Errorf("one stack is logged: %s", text)
	}
	func() { defer Log("b"); panic("other") }()
	if !strings.Contains(out.String(), "b: panic: other") {
		t.Errorf("logged %s", &out)
	}
}

// A panic in what a request does beside itself comes up in the request, once the others are done.
func TestGroupPanicsInWait(t *testing.T) {
	var g Group
	other := false
	g.Go(func() { panic("broken") })
	g.Go(func() { other = true })
	defer func() {
		if value, _ := recover().(string); !strings.HasPrefix(value, "broken\n") || !strings.Contains(value, "crash_test.go") || !other {
			t.Errorf("Wait: %v, other %v", value, other)
		}
	}()
	g.Wait()
}

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Whatever tells the read-only list how it went is waited for: one left out would be missing from a complete list.
func TestTheReadOnlyListWaitsForEveryRound(t *testing.T) {
	round := regexp.MustCompile(`readonly\.(?:Round|Failures)\("([^"]+)"`)
	waitedFor := readOnlyLoops(true, true)
	found := 0
	for _, dir := range []string{".", "../../internal"} {
		err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			source, err := os.ReadFile(path)
			for _, match := range round.FindAllStringSubmatch(string(source), -1) {
				found++
				if !slices.Contains(waitedFor, match[1]) {
					t.Errorf("%s: the list does not wait for %q", path, match[1])
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found < 6 {
		t.Errorf("found only %d rounds", found)
	}
}

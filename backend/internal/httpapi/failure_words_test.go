package httpapi

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// The sentences a backup or a restore fails with are domain's Fail words, which store reads reason codes from. A new
// sentence written as a literal where they are written would have no code: it fails here, and is to be made one of
// domain's words with a rule in store's reason.go (and a phrase in the screens), or, if it is not stored as why
// something failed, added below.
func TestFailuresAreDomainWords(t *testing.T) {
	notFailures := []string{
		"root disk (disk 0)", // a disk's name, in a VM's failures
		"volume %s (disk %d)",
		"only a virtual machine held after its restore can be kept as it is", // an error
		"the line cannot tell whether VMs are stopped",                       // an error, read again next round
		"the store's mark could not be read",                                 // a check's, not shown
		"the virtual machine is not being made from its backup now",          // an answer's
		" before it found the disk blank",                                    // after FailCopyStalled
		"%d disks of %d",                                                     // after FailCopiedSome
		"the backup store's mark is not known",                               // an error of starting a Job
		"the claim %s has no UID",                                            // ditto
		"the check's result could not be read: %v",                           // a check's, not shown
		"the check's list was cut short: %d of %d backups read",              // ditto
		"the disks' storage class is not named",                              // the store's storage, not a failure
		"the disks' storage class cannot be read: ",                          // ditto
		"the disks' storage class is not NFS",                                // ditto
		"the store's NFS server is not known: ",                              // ditto
		"the cluster did not answer in time",                                 // ditto
		"its claim is not bound to a volume",                                 // ditto
		"its volume is not on NFS",                                           // ditto
		"it is not there",                                                    // ditto
		"the API may not read it",                                            // ditto
		"the read failed",                                                    // ditto
	}
	var found []string
	for _, file := range []string{"backup_line.go", "vm_restore_routes.go", "../kubevirt/backup_jobs.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "listWork" {
				return false // what the line would do, in read-only mode
			}
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "writeError" {
					return false // an answer's, not stored
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "log" || x.Name == "errors" || x.Name == "readonly" ||
						x.Name == "fmt" && sel.Sel.Name == "Errorf") {
						return false // a log line, an error or what would be done, not stored
					}
				}
			}
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, _ := strconv.Unquote(lit.Value)
			if sentence(s) && !slices.Contains(notFailures, s) {
				found = append(found, file+": "+strconv.Quote(s))
			}
			return true
		})
	}
	if len(found) > 0 {
		t.Errorf("sentences that are not domain's Fail words:\n%s", strings.Join(found, "\n"))
	}
}

// sentence is a literal of words in English that begins small, as the failures do.
func sentence(s string) bool {
	trimmed := strings.TrimLeft(s, " ;,")
	return strings.Count(s, " ") >= 2 && trimmed != "" && unicode.IsLower(rune(trimmed[0])) && !strings.ContainsAny(s, "{}=")
}

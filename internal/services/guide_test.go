package services

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/atlassian-labs/jsm-ops-migrator/docs"
)

// codeShape is how a message code is written: lowercase words joined by
// underscores.
var codeShape = regexp.MustCompile(`^[a-z]+(_[a-z]+)+$`)

// codeShaped are the texts in the step's source that are written as a
// message code is, whatever they are used for. A code can reach a message
// through a constant, a variable or a helper, and no scan of the calls
// follows all of those, so the test takes every such text and names the
// ones that are something else.
func codeShaped(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && codeShape.MatchString(s) {
					found[s] = true
				}
			}
			return true
		})
	}
	texts := make([]string, 0, len(found))
	for text := range found {
		texts = append(texts, text)
	}
	slices.Sort(texts)
	return texts
}

// notCodes are the texts of that shape that are no message codes:
// PagerDuty's names for a service's settings, for the kinds of its urgency
// rule and for what a read asks it to add, and the kinds and marks of what
// the step keeps in a snapshot.
var notCodes = []string{
	lowUrgency, severityUrgency, supportHoursUrgency, unknownUrgency, ackTimeout, autoResolve,
	scheduledActions, alertGrouping, autoPause, responsePlay,
	"severity_based", "use_support_hours", "escalation_policies", "auto_pause_notifications_parameters",
	kindFields, kindFieldsUnread, kindFieldsNote, kindOpsTeam, kindNotRead, statedFree, notInPlan,
}

// engineCodes are the engine's own messages about a services item or read
// that ask something of the operator.
var engineCodes = []string{
	"services_jsm_read", "services_pagerduty_read", "jsm_read_older_than_skip",
	"call_failed", "declined", "outcome_unknown", "create_unresolved", "create_skipped", "create_skipped_unattributed",
}

// The guide is where an operator looks a message up, so a message the step
// raises and the guide does not name sends them to the source.
func TestTheGuideNamesEveryMessageOfTheStep(t *testing.T) {
	texts := codeShaped(t)
	// The scan must find the codes at all, however they reach a message: an
	// empty list would pass.
	for _, known := range []string{"matched_by_name", fieldsNotMigrated, "rolled_back", ownerChoiceRequired, "name_withheld"} {
		if !slices.Contains(texts, known) {
			t.Fatalf("the scan of the step's source did not find %s among %v", known, texts)
		}
	}
	for _, text := range texts {
		if !slices.Contains(notCodes, text) && !strings.Contains(docs.Services, "`"+text+"`") {
			t.Errorf("the step's source holds %q, which is written as a message code is, and the guide does not name it; a text that is no message code belongs in notCodes", text)
		}
	}
	for _, text := range notCodes {
		if !slices.Contains(texts, text) {
			t.Errorf("notCodes holds %q, which the step's source no longer does", text)
		}
	}
	for _, code := range engineCodes {
		if !strings.Contains(docs.Services, "`"+code+"`") {
			t.Errorf("the guide does not name %s", code)
		}
	}
}

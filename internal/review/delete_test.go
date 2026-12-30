package review

import "testing"

func TestDeleteIsAReviewedCall(t *testing.T) {
	it := Item{Key: "team_defaults/T1/escalation", Action: Delete}
	if !Delete.Calls() || !Delete.Known() || len(it.check(0, map[string]bool{})) == 0 {
		t.Fatal("delete must require an explicit target")
	}
	it.JSM = &Ref{Type: "escalation", ID: "e1"}
	if errs := it.check(0, map[string]bool{}); len(errs) != 0 {
		t.Fatal(errs)
	}
	summary := Summarize(Plan{Items: []Item{it}})
	if summary.Calls != 1 || summary.Steps[0].Of(Delete) != 1 {
		t.Fatal(summary)
	}
}

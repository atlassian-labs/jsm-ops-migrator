package cli

import (
	"context"
	"io"
	"strings"
	"testing"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

func TestChooseDefaultRequiresTwoDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, choose, confirm, want string
		single                      bool
	}{
		{"keep", "keep", "", "", false},
		{"cancel first", "cancel", "", "", false},
		{"cancel second", "1", "cancel", "", false},
		{"decline sole option", "1", "no", "", true},
		{"confirm sole option", "1", "yes", "EP1", true},
		{"decline suggestion", "1", "no", "", false},
		{"choose another", "2", "yes", "EP2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := engine.DefaultReview{Team: "Payments", Current: "original", Schedule: "schedule-id", Options: []engine.DefaultOption{
				{Policy: "EP1", Label: "Primary, 8 services", Recommended: true}, {Policy: "EP2", Label: "Database, 3 services"},
			}}
			if tc.single {
				r.Options = r.Options[:1]
			}
			calls := 0
			e := Env{Interactive: true, choose: func(_ context.Context, _ io.Reader, _ io.Writer, _ bool, title, _ string, opts []tui.Option, selected string) (string, error) {
				calls++
				answer := tc.choose
				if calls == 1 {
					if selected != "keep" || opts[0].Key != selected || !strings.Contains(opts[1].Label, "Recommended") || !strings.Contains(title, r.Team) || !strings.Contains(title, r.Current) {
						t.Fatalf("unsafe selection: %q %q %+v", title, selected, opts)
					}
				} else {
					answer = tc.confirm
					target := r.Options[0]
					if tc.choose == "2" {
						target = r.Options[1]
					}
					if selected != "no" || opts[0].Key != selected || !strings.Contains(title, target.Label) || !strings.Contains(title, r.Schedule) || !strings.Contains(title, r.Current) || !strings.Contains(title, r.Team) {
						t.Fatalf("unsafe confirmation: %q %q %+v", title, selected, opts)
					}
				}
				if answer == "cancel" {
					return "", tui.ErrCanceled
				}
				return answer, nil
			}}
			got, err := e.chooseDefault(t.Context(), r)
			wantCalls := 1
			if tc.confirm != "" {
				wantCalls++
			}
			if err != nil || got != tc.want || calls != wantCalls {
				t.Fatalf("choice=%q, prompts=%d, err=%v", got, calls, err)
			}
		})
	}
}

func TestReviewDefaultsNeedsFullInteractivePlan(t *testing.T) {
	for _, tc := range []struct {
		env   *Env
		flags PlanFlags
	}{
		{&Env{Output: OutputText}, PlanFlags{}},
		{&Env{Interactive: true, Output: OutputJSON}, PlanFlags{}},
		{&Env{Interactive: true, Output: OutputText}, PlanFlags{Only: "jsm"}},
		{&Env{Interactive: true, Output: OutputText}, PlanFlags{Contacts: true}},
	} {
		tc.flags.ReviewDefaults = true
		if err := runPlan(t.Context(), tc.env, tc.flags); err == nil || !strings.Contains(err.Error(), "--review-defaults") {
			t.Fatalf("invalid review flags got %v", err)
		}
	}
}

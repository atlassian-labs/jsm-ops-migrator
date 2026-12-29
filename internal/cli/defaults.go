package cli

import (
	"context"
	"errors"
	"fmt"

	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/tui"
)

func (e *Env) chooseDefault(ctx context.Context, r engine.DefaultReview) (string, error) {
	const keep = "keep"
	options := []tui.Option{{Key: keep, Label: "Keep JSM defaults"}}
	for i, o := range r.Options {
		label := o.Label
		if o.Recommended {
			label += "  Recommended"
		}
		options = append(options, tui.Option{Key: fmt.Sprint(i + 1), Label: label})
	}
	title := fmt.Sprintf("Team %s uses %s. Choose its default escalation.", r.Team, r.Current)
	choice, err := e.Choose(ctx, title, "", options, keep)
	if errors.Is(err, tui.ErrCanceled) || choice == keep && err == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for i, o := range r.Options {
		if options[i+1].Key != choice {
			continue
		}
		// In the accessible prompt only the title and options are shown.
		question := fmt.Sprintf("Route default alerts for %s to %s and remove the unchanged, unused escalation %s and schedule %s?", r.Team, o.Label, r.Current, r.Schedule)
		answer, err := e.Choose(ctx, question, "", []tui.Option{{Key: "no", Label: "No, keep JSM defaults"}, {Key: "yes", Label: "Yes, include these changes in this plan"}}, "no")
		if errors.Is(err, tui.ErrCanceled) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if answer == "yes" {
			return o.Policy, nil
		}
		return "", nil
	}
	return "", errors.New("unknown default escalation choice")
}

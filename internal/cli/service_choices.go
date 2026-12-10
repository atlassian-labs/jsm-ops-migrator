package cli

import (
	"os"
	"slices"
	"strings"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
	engine "github.com/atlassian-labs/jsm-ops-migrator/internal/run"
	"github.com/atlassian-labs/jsm-ops-migrator/internal/store"
)

// serviceChoices are the operator's choices about services as c has them,
// which is what a plan records it was made with. Each is kept as it was
// given: only the services step knows how an entry reads, so a form it is
// put in here could make another choice of it in the plan that repeats it.
func serviceChoices(c Config) *engine.ServiceChoices {
	return &engine.ServiceChoices{Owners: c.ServiceOwners, Exclude: c.ExcludeServices, Defer: c.DeferServices, Create: c.CreateServices}
}

// choiceSetting is one choice about services, under the key of the setting
// that holds it.
type choiceSetting struct {
	key   string
	value *string
}

// choiceSettings are the four choices of c, in the order the guide lists
// their flags in.
func choiceSettings(c *engine.ServiceChoices) []choiceSetting {
	return []choiceSetting{
		{"service_owners", &c.Owners}, {"exclude_services", &c.Exclude},
		{"defer_services", &c.Defer}, {"create_services", &c.Create},
	}
}

// flag is the flag that sets the choice. It is read from configKeys, so a
// flag that is renamed there is not given to plan under its old name.
func (c choiceSetting) flag() string {
	for _, k := range configKeys {
		if k.key == c.key {
			return "--" + k.flag
		}
	}
	return ""
}

// workspaceChoices are the choices as config.yaml and the environment set
// them, without the flags of this run: what a plan that is typed without
// one is made with. The settings this run resolved do not say it where a
// flag sets the choice, and the plan a review asks for is given every
// choice as a flag, so the review that plan ends in has them all flagged.
func workspaceChoices(ws *store.Workspace) (*engine.ServiceChoices, error) {
	saved, err := LoadConfigFile(ws)
	if err != nil {
		return nil, err
	}
	c := serviceChoices(saved)
	for _, s := range choiceSettings(c) {
		// An empty variable counts as unset, as it does in loadConfig.
		if v := os.Getenv(envPrefix + "_" + strings.ToUpper(s.key)); v != "" {
			*s.value = v
		}
	}
	return c, nil
}

// repeatedChoices are the choices a plan asked for from the review is made
// with: the ones the plan on screen recorded, except where flagged says
// that a flag of this run sets the choice. That one is as resolved has it,
// which is what this run resolved from config.yaml, the environment and
// its flags. The environment and config.yaml say nothing of the plan on
// screen, as for the settings the form holds. elsewhere are the keys of
// the choices that are repeated although workspace, which is what the two
// set by now, has something else: an operator who changed one there to
// clear a blocker has to be told that this plan does not follow it. A
// choice that a flag of this run changes is not among them: it is what
// the operator says now, and the form names it.
func repeatedChoices(recorded engine.ServiceChoices, resolved, workspace *engine.ServiceChoices, flagged map[string]bool) (repeated *engine.ServiceChoices, elsewhere []string) {
	run, set := choiceSettings(resolved), choiceSettings(workspace)
	for i, c := range choiceSettings(&recorded) {
		made := *c.value
		if flagged[c.key] {
			*c.value = *run[i].value
		}
		if now := *set[i].value; len(choiceEntries(now)) > 0 && sameEntries(*c.value, made) && !sameEntries(now, made) {
			elsewhere = append(elsewhere, c.key)
		}
	}
	return &recorded, elsewhere
}

// choiceEntries are the entries of a choice: the parts between its commas,
// without the spaces around them and the empty ones, which is how the
// services step separates them.
func choiceEntries(list string) []string {
	var entries []string
	for _, e := range strings.Split(list, ",") {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// sameEntries reports whether two choices hold the same entries: the order
// they are typed in, the spaces between them and an entry that is typed
// twice change nothing in the plan.
func sameEntries(a, b string) bool {
	return slices.Equal(entrySet(a), entrySet(b))
}

// entrySet are the entries of a choice, each one once, in an order of their
// own. A pair is written without the spaces around its "=", as the services
// step takes both of its sides: SERVICE=TEAM in the owners, and ID=NAME
// among the services to create. So "PSVC4 = Reports EU" in config.yaml is
// the choice a plan recorded as "PSVC4=Reports EU". What is inside a name
// stays as it is: its case and the spaces within it are part of the name
// the service is created under.
func entrySet(list string) []string {
	entries := choiceEntries(list)
	for i, e := range entries {
		if left, right, pair := strings.Cut(e, "="); pair {
			entries[i] = strings.TrimSpace(left) + "=" + strings.TrimSpace(right)
		}
	}
	slices.Sort(entries)
	return slices.Compact(entries)
}

// choiceFlags are the choices of c as flags of plan, the empty ones too: a
// flag wins over the environment and config.yaml, so an empty one is what
// keeps a choice the plan on screen did not have out of the new plan.
func choiceFlags(c *engine.ServiceChoices) []string {
	var flags []string
	for _, s := range choiceSettings(c) {
		flags = append(flags, s.flag()+"="+*s.value)
	}
	return flags
}

// withheldChoice stands where the entries of a choice would, for one that is
// named without them.
const withheldChoice = "(given to this command, and not repeated here: its settings cannot be read)"

// shownChoices names the choices of c that have an entry, each as the flag
// that sets it and its entries, on one line of a terminal. It is empty
// where c is nil or holds no choice. withheld are the keys of the choices
// that are named by their flag alone.
func shownChoices(c *engine.ServiceChoices, withheld map[string]bool) string {
	if c == nil {
		return ""
	}
	var set []string
	for _, s := range choiceSettings(c) {
		entries := messages.OneLine(strings.Join(choiceEntries(*s.value), ","))
		switch {
		case entries == "":
		case withheld[s.key]:
			set = append(set, s.flag()+" "+withheldChoice)
		default:
			set = append(set, s.flag()+"="+entries)
		}
	}
	return strings.Join(set, " ")
}

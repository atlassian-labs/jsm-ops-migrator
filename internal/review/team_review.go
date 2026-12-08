package review

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// The choices for a PagerDuty team that name no Atlassian team.
const (
	TeamCreate = "create"
	TeamSkip   = "skip"
)

// TeamUndecided is the code of the warning a plan raises for a PagerDuty
// team that is left out until the operator chooses its Atlassian team.
const TeamUndecided = "team_match_undecided"

// UndecidedTeams counts the PagerDuty teams of p that wait for the
// operator's choice.
func (p Plan) UndecidedTeams() int {
	n := 0
	for _, m := range p.Messages {
		if m.Code == TeamUndecided {
			n++
		}
	}
	return n
}

// TeamSubject is one PagerDuty team as the team review shows it: what the
// plan proposes for it, and the Atlassian teams it can be linked to instead.
type TeamSubject struct {
	// ID and Name are the PagerDuty team's. Name is empty for a name the
	// workspace does not keep.
	ID, Name string
	Members  int
	// Proposed is the plan's proposal in a word, and Reason the plan's own
	// sentence about it.
	Proposed, Reason string
	// Create says a new Atlassian team can be created for the team.
	Create bool
	// NameTaken says an Atlassian team has the team's name already, so
	// nothing is done for it until the operator chooses.
	NameTaken bool
	// Linked is the Atlassian team an earlier run linked the team to, and
	// LinkedName that team's name. Such a team can only be skipped.
	Linked, LinkedName string
	// Choice is what the operator chose before: TeamCreate, TeamSkip, an
	// Atlassian team's ID, or nothing.
	Choice string
	// Options are the Atlassian teams the team can be linked to, those with
	// its name first.
	Options []TeamOption
}

// TeamOption is an Atlassian team a PagerDuty team can be linked to.
type TeamOption struct {
	// Name is empty for a name the workspace does not keep.
	ID, Name string
	// Membership says in words who adds members to the team, and so what a
	// migration can add to it. It is empty where that is not known.
	Membership string
	Operations bool
	SameName   bool
	// Problem says why the team cannot be chosen. It is empty for one that
	// can.
	Problem string
}

// TeamDecision is the operator's choice for one PagerDuty team.
type TeamDecision struct {
	// Team is the PagerDuty team's ID, and Choice TeamCreate, TeamSkip or an
	// Atlassian team's ID.
	Team, Choice string
}

// Decide turns a choice for s into the decision to keep, and false for a
// choice that is what the plan does anyway: creating a team whose name is
// free, or keeping an earlier run's link. Keeping those would only make the
// setting longer and go stale.
func (s TeamSubject) Decide(choice string) (TeamDecision, bool) {
	switch {
	case choice == "", choice == s.Linked:
		return TeamDecision{}, false
	case choice == TeamCreate && !s.NameTaken:
		return TeamDecision{}, false
	}
	return TeamDecision{Team: s.ID, Choice: choice}, true
}

// CheckTeamChoice says why choice cannot be made for s, or nil.
func (s TeamSubject) CheckTeamChoice(choice string) error {
	switch choice {
	case "", TeamSkip, s.Linked:
		return nil
	case TeamCreate:
		if !s.Create {
			return fmt.Errorf("team %s cannot be created: %s", Quote(s.ID), s.Reason)
		}
		return nil
	}
	if s.Linked != "" {
		return fmt.Errorf("team %s is linked to Atlassian team %s by an earlier run, and can only be skipped", Quote(s.ID), Quote(s.Linked))
	}
	i := slices.IndexFunc(s.Options, func(o TeamOption) bool { return o.ID == choice })
	switch {
	case i < 0:
		return fmt.Errorf("team %s: %s is not create, skip or the ID of an active Atlassian team of the organization", Quote(s.ID), Quote(choice))
	case s.Options[i].Problem != "":
		return fmt.Errorf("team %s: Atlassian team %s cannot be chosen: %s", Quote(s.ID), Quote(choice), s.Options[i].Problem)
	}
	return nil
}

// FormatTeamDecisions writes decisions as the team-decisions setting takes
// them, in the order of the PagerDuty IDs, so the same choices always read
// the same.
func FormatTeamDecisions(decisions []TeamDecision) string {
	sorted := slices.Clone(decisions)
	slices.SortFunc(sorted, func(a, b TeamDecision) int { return strings.Compare(a.Team, b.Team) })
	parts := make([]string, len(sorted))
	for i, d := range sorted {
		parts[i] = d.Team + "=" + d.Choice
	}
	return strings.Join(parts, ",")
}

// LinkedOnce drops the links that name one Atlassian team for more than one
// PagerDuty team, because an Atlassian team takes the place of one. It
// returns the decisions that stay, and the PagerDuty teams of each dropped
// link by the Atlassian team they named.
func LinkedOnce(decisions []TeamDecision) (kept []TeamDecision, clashes map[string][]string) {
	named := map[string][]string{}
	for _, d := range decisions {
		if d.Choice != TeamCreate && d.Choice != TeamSkip {
			named[d.Choice] = append(named[d.Choice], d.Team)
		}
	}
	for _, d := range decisions {
		if teams := named[d.Choice]; len(teams) > 1 {
			if clashes == nil {
				clashes = map[string][]string{}
			}
			clashes[d.Choice] = teams
			continue
		}
		kept = append(kept, d)
	}
	return kept, clashes
}

// teamColumns are the columns of the team review's CSV. Only the last one is
// read back: the others say what the choice is about.
var teamColumns = []string{"pd_team_id", "pd_team_name", "members", "proposed", "same_name_atlassian_teams", "decision"}

// WriteTeamChoices exports the subjects for review in a spreadsheet. The
// decision column starts as the operator's earlier choice, or else as create
// for a team whose name is free, and is empty for a team that needs a choice.
func WriteTeamChoices(w io.Writer, subjects []TeamSubject) error {
	out := csv.NewWriter(w)
	if err := out.Write(teamColumns); err != nil {
		return err
	}
	for _, s := range subjects {
		var same []string
		for _, o := range s.Options {
			if o.SameName {
				same = append(same, o.ID)
			}
		}
		decision := s.Choice
		switch {
		case decision != "":
		case s.Linked != "":
			decision = s.Linked
		case s.Create && !s.NameTaken:
			decision = TeamCreate
		}
		row := []string{s.ID, spreadsheetText(s.Name), strconv.Itoa(s.Members), s.Proposed, strings.Join(same, " "), decision}
		if err := out.Write(row); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}

// spreadsheetText keeps a spreadsheet from taking a name for a formula.
func spreadsheetText(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// ReadTeamChoices imports a reviewed CSV: for each PagerDuty team create,
// skip, the ID of an Atlassian team, or nothing to leave the team as the
// plan has it. Every team of subjects has to be there once, so a file from
// another plan is refused instead of half applied.
func ReadTeamChoices(r io.Reader, subjects []TeamSubject) ([]TeamDecision, error) {
	in := csv.NewReader(r)
	in.FieldsPerRecord = -1
	rows, err := in.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("reading the team choices: %w", err)
	}
	if len(rows) == 0 {
		return nil, errors.New("the team choices file is empty")
	}
	id, decision := slices.Index(rows[0], teamColumns[0]), slices.Index(rows[0], teamColumns[len(teamColumns)-1])
	if id < 0 || decision < 0 {
		return nil, fmt.Errorf("the team choices file needs the columns %s and %s", teamColumns[0], teamColumns[len(teamColumns)-1])
	}
	byID := map[string]TeamSubject{}
	for _, s := range subjects {
		byID[s.ID] = s
	}
	seen := map[string]bool{}
	var out []TeamDecision
	for n, row := range rows[1:] {
		if len(row) <= max(id, decision) {
			return nil, fmt.Errorf("line %d of the team choices file has too few columns", n+2)
		}
		team, choice := strings.TrimSpace(row[id]), strings.TrimSpace(row[decision])
		s, known := byID[team]
		switch {
		case !known:
			return nil, fmt.Errorf("line %d: %s is not a PagerDuty team of the latest plan; export the choices again", n+2, Quote(team))
		case seen[team]:
			return nil, fmt.Errorf("line %d: team %s is in the file twice", n+2, Quote(team))
		}
		seen[team] = true
		if err := s.CheckTeamChoice(choice); err != nil {
			return nil, fmt.Errorf("line %d: %w", n+2, err)
		}
		if d, keep := s.Decide(choice); keep {
			out = append(out, d)
		}
	}
	if len(seen) != len(subjects) {
		return nil, fmt.Errorf("the team choices file has %d of the latest plan's %d PagerDuty teams; export the choices again", len(seen), len(subjects))
	}
	if _, clashes := LinkedOnce(out); len(clashes) > 0 {
		var lines []string
		for target, teams := range clashes {
			lines = append(lines, fmt.Sprintf("Atlassian team %s is the decision for PagerDuty teams %s", Quote(target), strings.Join(teams, ", ")))
		}
		slices.Sort(lines)
		return nil, fmt.Errorf("%s; an Atlassian team takes the place of one PagerDuty team", strings.Join(lines, "; "))
	}
	return out, nil
}

package review

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// subjects are a team whose name is free, one whose name is taken, one an
// earlier run linked, and one that cannot be created.
func teamSubjects() []TeamSubject {
	options := []TeamOption{
		{ID: "uuid-db", Name: "Database", SameName: true},
		{ID: "uuid-web", Name: "Web"},
		{ID: "uuid-taken", Name: "Taken", Problem: "An earlier run linked it to PagerDuty team \"T9\"."},
	}
	return []TeamSubject{
		{ID: "T1", Name: "Platform", Members: 3, Proposed: "create", Create: true, Options: options[1:]},
		{ID: "T2", Name: "Database", Members: 1, Proposed: "manual", Create: true, NameTaken: true, Options: options},
		{ID: "T3", Name: "Linked", Proposed: "map", Linked: "uuid-linked", LinkedName: "Linked"},
		{ID: "T4", Proposed: "manual", Reason: "The team's name is empty.", Options: options[1:]},
	}
}

// Only a choice that changes what the plan does is kept: the setting names
// the teams the operator decided, not every team.
func TestOnlyAChoiceThatChangesThePlanIsKept(t *testing.T) {
	s := teamSubjects()
	for _, c := range []struct {
		subject TeamSubject
		choice  string
		want    string
	}{
		{s[0], TeamCreate, ""}, {s[0], "", ""}, {s[0], TeamSkip, "T1=skip"}, {s[0], "uuid-web", "T1=uuid-web"},
		{s[1], TeamCreate, "T2=create"}, {s[1], "uuid-db", "T2=uuid-db"}, {s[1], "", ""},
		{s[2], "uuid-linked", ""}, {s[2], TeamSkip, "T3=skip"},
	} {
		if err := c.subject.CheckTeamChoice(c.choice); err != nil {
			t.Errorf("%s=%s: %v", c.subject.ID, c.choice, err)
		}
		var got []TeamDecision
		if d, keep := c.subject.Decide(c.choice); keep {
			got = append(got, d)
		}
		if FormatTeamDecisions(got) != c.want {
			t.Errorf("%s=%s is kept as %q, want %q", c.subject.ID, c.choice, FormatTeamDecisions(got), c.want)
		}
	}
}

func TestAChoiceThatCannotBeMadeIsRefused(t *testing.T) {
	s := teamSubjects()
	for _, c := range []struct {
		subject TeamSubject
		choice  string
		want    string
	}{
		{s[0], "uuid-unknown", "is not create, skip or the ID of an active Atlassian team"},
		{s[1], "uuid-taken", "cannot be chosen: An earlier run linked it"},
		{s[2], "uuid-web", "can only be skipped"},
		{s[2], TeamCreate, "cannot be created"},
		{s[3], TeamCreate, "cannot be created: The team's name is empty."},
	} {
		if err := c.subject.CheckTeamChoice(c.choice); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s=%s: %v, want %q", c.subject.ID, c.choice, err, c.want)
		}
	}
}

func TestTeamDecisionsAreWrittenInOneOrder(t *testing.T) {
	got := FormatTeamDecisions([]TeamDecision{{"T2", "uuid-db"}, {"T1", TeamSkip}})
	if got != "T1=skip,T2=uuid-db" {
		t.Errorf("got %q", got)
	}
	if FormatTeamDecisions(nil) != "" {
		t.Error("no decisions are not an empty setting")
	}
}

// The export starts every team on what the plan does, so a file that is
// read back as it was written decides nothing. Only the decision column is
// read, and what it holds is checked like a choice on the screen.
func TestTheTeamChoicesGoThroughACSV(t *testing.T) {
	s := teamSubjects()
	s[0].Name = "=cmd()"
	var file bytes.Buffer
	if err := WriteTeamChoices(&file, s); err != nil {
		t.Fatal(err)
	}
	want := "pd_team_id,pd_team_name,members,proposed,same_name_atlassian_teams,decision\n" +
		"T1,'=cmd(),3,create,,create\n" +
		"T2,Database,1,manual,uuid-db,\n" +
		"T3,Linked,0,map,,uuid-linked\n" +
		"T4,,0,manual,,\n"
	if file.String() != want {
		t.Fatalf("the export:\n%s", file.String())
	}
	if got, err := ReadTeamChoices(strings.NewReader(want), s); err != nil || len(got) != 0 {
		t.Errorf("read back as written: %v, %v", got, err)
	}

	edited := strings.NewReplacer("uuid-db,\n", "uuid-db, uuid-db \n", ",create\n", ",skip\n", "T4,,0,manual,,\n", "T4,,0,manual,,uuid-web\n").Replace(want)
	got, err := ReadTeamChoices(strings.NewReader(edited), s)
	if err != nil || FormatTeamDecisions(got) != "T1=skip,T2=uuid-db,T4=uuid-web" {
		t.Errorf("the edited file: %q, %v", FormatTeamDecisions(got), err)
	}

	// An earlier choice is what the export starts on.
	s[1].Choice, s[0].Choice = TeamCreate, TeamSkip
	file.Reset()
	if err := WriteTeamChoices(&file, s); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadTeamChoices(&file, s); err != nil || FormatTeamDecisions(got) != "T1=skip,T2=create" {
		t.Errorf("the earlier choices: %q, %v", FormatTeamDecisions(got), err)
	}
}

func TestATeamChoicesFileThatDoesNotFitIsRefused(t *testing.T) {
	s := teamSubjects()
	header := "pd_team_id,decision\n"
	for name, c := range map[string]struct{ file, want string }{
		"empty":         {"", "is empty"},
		"other columns": {"team,choice\nT1,skip\n", "needs the columns pd_team_id and decision"},
		"short line":    {header + "T1\n", "line 2 of the team choices file has too few columns"},
		"unknown team":  {header + "T1,\nT2,\nT3,\nT4,\nT5,skip\n", `line 6: "T5" is not a PagerDuty team of the latest plan`},
		"twice":         {header + "T1,\nT1,skip\n", `line 3: team "T1" is in the file twice`},
		"missing team":  {header + "T1,\nT2,\nT3,\n", "has 3 of the latest plan's 4 PagerDuty teams"},
		"bad choice":    {header + "T1,maybe\nT2,\nT3,\nT4,\n", `line 2: team "T1": "maybe" is not create, skip or the ID`},
		"one for two":   {header + "T1,uuid-web\nT2,\nT3,\nT4,uuid-web\n", `Atlassian team "uuid-web" is the decision for PagerDuty teams T1, T4`},
	} {
		if _, err := ReadTeamChoices(strings.NewReader(c.file), s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// Two teams sent to one Atlassian team lose that choice, both of them, and
// everything else is kept.
func TestAnAtlassianTeamIsLinkedOnce(t *testing.T) {
	kept, clashes := LinkedOnce([]TeamDecision{{"T1", "uuid-web"}, {"T2", TeamCreate}, {"T3", TeamSkip}, {"T4", "uuid-web"}, {"T5", TeamSkip}, {"T6", "uuid-db"}})
	if FormatTeamDecisions(kept) != "T2=create,T3=skip,T5=skip,T6=uuid-db" || len(clashes) != 1 || !slices.Equal(clashes["uuid-web"], []string{"T1", "T4"}) {
		t.Errorf("kept %q, clashes %v", FormatTeamDecisions(kept), clashes)
	}
	if kept, clashes := LinkedOnce(nil); kept != nil || clashes != nil {
		t.Errorf("of nothing: %v, %v", kept, clashes)
	}
}

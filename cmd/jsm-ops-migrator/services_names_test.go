package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A name in --create-services that cannot be read stops the command as a
// setting that fails its check does, before a read or a plan is made, so
// nothing of it is stored. The output never repeats a name, or what a comma
// left of one, that looks like it holds a phone number. A script cannot show
// this: it tells no exit code from another, and a phone number must not
// stand in the test data.
func TestACreateNameThatCannotBeReadStopsTheCommandBeforeAnythingIsStored(t *testing.T) {
	c := newCommands(t, map[string]string{
		"JSM_OPS_MIGRATOR_JSM_PLAN": "premium", "JSM_OPS_MIGRATOR_DEFER_SERVICES": "PSVC5", servicesEnv: "1",
	})
	c.ok("login", "--site", "acme", "--org-id", "org-1")
	// A number of the range North America keeps for fiction, in national
	// format, as the fixtures of the phone script have it.
	number := "(415) 555-0142"
	for _, tc := range []struct {
		name, setting, want string
		// never is what the output must not hold.
		never string
	}{
		{"an empty name", "PSVC4=", `--create-services gives service "PSVC4" an empty name`, ""},
		{"a name that is too long", "PSVC4=" + strings.Repeat("n", 256), `--create-services gives service "PSVC4" a name that is longer than the 255 characters a JSM service's name can have`, "nnnn"},
		{"a name with a comma", "PSVC4=Reports, EU West", `a name without a comma, which separates the entries, not "EU West" as the ID`, ""},
		{"one service twice", "PSVC4=Reports EU,PSVC4=Reports US", `--create-services lists service "PSVC4" twice, and not the same way`, "Reports"},
		{"one service with and without a name", "PSVC4,PSVC4=Reports EU", `--create-services lists service "PSVC4" twice, and not the same way`, "Reports"},
		{"a name with a phone number", "PSVC4=Hotline " + number, `--create-services gives service "PSVC4" a name that looks like it holds a phone number or a credential, which the workspace never stores`, "555"},
		{"a phone number after a comma", "PSVC4=Hotline, " + number, "not an entry that is not repeated here (it looks like it holds a phone number or a credential) as the ID", "555"},
		// Written with hyphens alone, or as a run of digits, what follows the
		// comma can be an ID, and the plan would repeat an ID that is no
		// service's.
		{"a phone number after a comma that can be an ID", "PSVC4=Hotline, 415-555-0142", "not an entry that is not repeated here (it looks like it holds a phone number or a credential) as the ID", "555"},
		{"digits after a comma that are a phone number with the name", "PSVC4=Hotline, 4155550142", `--create-services holds, after the name of service "PSVC4", an entry that is not repeated here: read with the name, it looks like it holds a phone number or a credential`, "555"},
	} {
		for how, run := range map[string]func() (int, string){
			"as a flag": func() (int, string) { return c.run("plan", "--create-services", tc.setting) },
			"from the environment": func() (int, string) {
				t.Setenv("JSM_OPS_MIGRATOR_CREATE_SERVICES", tc.setting)
				defer t.Setenv("JSM_OPS_MIGRATOR_CREATE_SERVICES", "")
				return c.run("plan")
			},
		} {
			code, out := run()
			if code != 5 {
				// The output is not printed: it could hold the number.
				t.Errorf("%s, %s: exit code %d, want 5", tc.name, how, code)
				continue
			}
			if !strings.Contains(out, tc.want) || strings.Contains(out, "Read PagerDuty") || strings.Contains(out, "Plan v") {
				t.Errorf("%s, %s: the output lacks %q, or the command went on", tc.name, how, tc.want)
			}
			if tc.never != "" && strings.Contains(out, tc.never) {
				t.Errorf("%s, %s: the output repeats what the setting holds", tc.name, how)
			}
		}
	}
	// A name typed into a list that takes none is no ID there, and is not
	// repeated either. Nor is a number written with hyphens alone, which
	// can be an ID: the plan would repeat it in its review files, as an ID
	// that is no service's.
	for _, list := range []string{"--service-owners", "--exclude-services", "--defer-services"} {
		for _, typed := range []string{"PSVC4=Hotline " + number, "PSVC4=415-555-0142", "415-555-0142"} {
			if code, out := c.run("plan", list, typed); code != 5 || !strings.Contains(out, list+": ") || strings.Contains(out, "555") {
				t.Errorf("a phone number in %s: exit code %d, or the output lacks the setting or repeats what it holds", list, code)
			}
		}
	}
	if _, err := os.Stat(c.path("artifacts", "plans")); !os.IsNotExist(err) {
		t.Errorf("a plan was made: %v", err)
	}
	// Nothing in the test's folder holds the number or the long name: not
	// the workspace, and not the site, which got no create.
	err := filepath.WalkDir(c.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "555-01") || strings.Contains(string(data), "4155550142") || strings.Contains(string(data), "Hotline") || strings.Contains(string(data), "nnnn") {
			t.Errorf("%s holds a name the command refused", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The settings are read by every command that builds the steps, so one
	// that cannot be read stops apply too.
	c.ok("plan")
	c.approve("v1")
	if code, out := c.run("apply", "--version", "1", "--create-services", "PSVC4="); code != 5 || !strings.Contains(out, "an empty name") {
		t.Errorf("apply with a name that cannot be read: exit code %d\n%s", code, out)
	}
}

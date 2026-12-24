package runs

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	c := func(states ...string) []Check {
		var out []Check
		for _, s := range states {
			out = append(out, Check{Name: s, State: s})
		}
		return out
	}
	tests := []struct {
		checks []Check
		want   string
	}{
		{nil, CINone},
		{c("SUCCESS", "SKIPPED", "NEUTRAL"), CIPass},
		{c("success"), CIPass},
		{c("SUCCESS", "FAILURE"), CIFail},
		{c("ERROR"), CIFail},
		{c("CANCELLED"), CIFail},
		{c("TIMED_OUT"), CIFail},
		{c("ACTION_REQUIRED"), CIFail},
		{c("SUCCESS", "IN_PROGRESS"), CIPending},
		// Pending wins over a failure, so one fix sees every failure.
		{c("FAILURE", "QUEUED"), CIPending},
		{c("PENDING"), CIPending},
		{c(""), CIPending},
	}
	for _, tt := range tests {
		if got := Classify(tt.checks); got != tt.want {
			t.Errorf("Classify(%v) = %q, want %q", tt.checks, got, tt.want)
		}
	}
	if f := Failed(c("SUCCESS", "FAILURE", "ERROR")); len(f) != 2 {
		t.Errorf("Failed = %v", f)
	}
}

func TestRunID(t *testing.T) {
	for link, want := range map[string]string{
		"https://github.com/kyle/x/actions/runs/36764225332/job/110054192360": "36764225332",
		"https://github.com/kyle/x/actions/runs/42":                           "42",
		"https://ci.example.com/build/7":                                      "",
		"":                                                                    "",
	} {
		if got := RunID(link); got != want {
			t.Errorf("RunID(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestInfraFailed(t *testing.T) {
	for _, c := range []Check{
		{Name: "gate (macos-latest)", State: "CANCELLED"},
		{Name: "gate", State: "cancelled"},
		{Name: "gate", State: "STARTUP_FAILURE"},
	} {
		if !infraFailed(c) {
			t.Errorf("infraFailed(%+v) = false", c)
		}
	}
	for _, c := range []Check{
		{Name: "gate", State: "FAILURE"},
		{Name: "gate", State: "TIMED_OUT"},
		{Name: "gate", State: "SUCCESS"},
		{Name: "gate", State: "QUEUED"},
		{Name: "gate", State: ""},
	} {
		if infraFailed(c) {
			t.Errorf("infraFailed(%+v) = true", c)
		}
	}
	// A cancelled check still counts as failed for Classify: the infra
	// decision is the runner's, made with the logs in hand.
	if got := Classify([]Check{{Name: "gate", State: "CANCELLED"}}); got != CIFail {
		t.Errorf("Classify = %q, want %q", got, CIFail)
	}
}

func TestFingerprint(t *testing.T) {
	a := Check{Name: "lint", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/42/job/1"}
	b := Check{Name: "build", State: "FAILURE", Link: "https://github.com/kyle/x/actions/runs/43/job/2"}
	// Order does not matter, and the state's case does not.
	same := checkFingerprint([]Check{b, Check{Name: "lint", State: "failure", Link: a.Link}})
	if checkFingerprint([]Check{a, b}) != same {
		t.Errorf("fingerprint is not a set: %q vs %q", checkFingerprint([]Check{a, b}), same)
	}
	// A rerun or a new run changes the link, so the fingerprint changes.
	rerun := Check{Name: a.Name, State: a.State, Link: "https://github.com/kyle/x/actions/runs/42/job/9"}
	if checkFingerprint([]Check{a}) == checkFingerprint([]Check{rerun}) {
		t.Errorf("a rerun has the same fingerprint as the run it reran")
	}
	// A check that changed state changes the fingerprint.
	if checkFingerprint([]Check{a}) == checkFingerprint([]Check{{Name: a.Name, State: "SUCCESS", Link: a.Link}}) {
		t.Errorf("a changed state has the same fingerprint")
	}
	if checkFingerprint(nil) != "" {
		t.Errorf("checkFingerprint(nil) = %q", checkFingerprint(nil))
	}
}

func TestPRChecksDecodesBothKinds(t *testing.T) {
	out := `{"state":"OPEN","headRefOid":"abc123","statusCheckRollup":[
		{"__typename":"CheckRun","name":"gate (ubuntu)","status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/k/x/actions/runs/9/job/1"},
		{"__typename":"CheckRun","name":"gate (windows)","status":"IN_PROGRESS","conclusion":"","detailsUrl":"u2"},
		{"__typename":"StatusContext","context":"ci/legacy","state":"SUCCESS","targetUrl":"u3"}]}`
	run, calls := recorder(out)
	state, head, checks, err := GHCLI{run}.PRChecks(context.Background(), "C:/w", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := []Check{
		{Name: "gate (ubuntu)", State: "FAILURE", Link: "https://github.com/k/x/actions/runs/9/job/1"},
		{Name: "gate (windows)", State: "IN_PROGRESS", Link: "u2"},
		{Name: "ci/legacy", State: "SUCCESS", Link: "u3"},
	}
	if state != "OPEN" || head != "abc123" || !reflect.DeepEqual(checks, want) {
		t.Errorf("PRChecks = %q, head %q, %+v", state, head, checks)
	}
	if got := (*calls)[0]; !reflect.DeepEqual(got.args, []string{"gh", "pr", "view", "7", "--json", "state,headRefOid,statusCheckRollup"}) || got.dir != "C:/w" {
		t.Errorf("call = %+v", got)
	}
}

func TestFailedLog(t *testing.T) {
	run, calls := recorder(strings.Repeat("x", maxCheckOutput+500) + "THE END")
	log, err := GHCLI{run}.FailedLog(context.Background(), "C:/w", "42")
	if err != nil || !strings.HasSuffix(log, "THE END") || !strings.HasPrefix(log, "(earlier log cut)") {
		t.Errorf("log = %d bytes, %v", len(log), err)
	}
	if got := (*calls)[0].args; !reflect.DeepEqual(got, []string{"gh", "run", "view", "42", "--log-failed"}) {
		t.Errorf("args = %q", got)
	}
}

// A check whose job never got a runner is rerun by id, failed jobs only.
func TestRerun(t *testing.T) {
	run, calls := recorder("")
	if err := (GHCLI{run}).Rerun(context.Background(), "C:/w", "42"); err != nil {
		t.Fatal(err)
	}
	if got := (*calls)[0]; !reflect.DeepEqual(got.args, []string{"gh", "run", "rerun", "42", "--failed"}) || got.dir != "C:/w" {
		t.Errorf("call = %+v", got)
	}
}

func TestCIFixPrompt(t *testing.T) {
	r := Run{Slug: "x-1234"}
	p, goal := CIFixPrompt(r, "### lint\n\ngofmt -l found stats.go")
	for _, s := range []string{"### lint", "gofmt -l found stats.go", "CI may check things", "not the work's fault", "the runner pushes it"} {
		if !strings.Contains(p, s) {
			t.Errorf("prompt lacks %q", s)
		}
	}
	if !strings.Contains(goal, "CI failures") || !strings.Contains(goal, "build and tests pass") {
		t.Errorf("goal = %q", goal)
	}
}

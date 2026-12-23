package runs

import (
	"regexp"
	"sort"
	"strings"
)

// What a poll of the PR's checks found.
const (
	CIPass    = "pass"
	CIPending = "pending"
	CIFail    = "fail"
	CINone    = "none"
	CIMerged  = "merged"
	CIClosed  = "closed"
	// CIStarved is what a run's CI ends at when a check whose job never got
	// a runner never starts, however often it was rerun: an infrastructure
	// failure, not the code's, and not worth a ci-fix session.
	CIStarved = "starved"
)

// Check is one of a PR's checks: a check run or a commit status.
type Check struct {
	Name string
	// State is a check run's conclusion once it has completed, else its
	// status; or a commit status's state. Upper case, as GitHub writes them.
	State string
	Link  string
}

// The states that mean a check has not finished, and those that mean it
// failed. Anything else that finished passed: SUCCESS, SKIPPED, NEUTRAL.
var (
	pendingStates = []string{"QUEUED", "IN_PROGRESS", "PENDING", "EXPECTED", "WAITING", "REQUESTED", ""}
	failedStates  = []string{"FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE"}
)

// Classify is what a PR's checks add up to. Pending wins over failed, so one
// ci-fix prompt shows every failure at once rather than the first to finish.
func Classify(checks []Check) string {
	if len(checks) == 0 {
		return CINone
	}
	failed := false
	for _, c := range checks {
		state := strings.ToUpper(c.State)
		for _, p := range pendingStates {
			if state == p {
				return CIPending
			}
		}
		for _, f := range failedStates {
			if state == f {
				failed = true
			}
		}
	}
	if failed {
		return CIFail
	}
	return CIPass
}

// Failed is the checks that failed.
func Failed(checks []Check) []Check {
	var out []Check
	for _, c := range checks {
		state := strings.ToUpper(c.State)
		for _, f := range failedStates {
			if state == f {
				out = append(out, c)
			}
		}
	}
	return out
}

// infraStates are conclusions where the job may never have got a runner:
// cancelled before it started, or failing to start at all. A check in one of
// these with no log content is an infrastructure failure, not the code's,
// and must not spend a ci-fix session (run 01MAGF48X…, PR #209).
var infraStates = []string{"CANCELLED", "STARTUP_FAILURE"}

// infraFailed reports whether a check's conclusion says its job may never
// have started. Whether it did is the log's to say, not this.
func infraFailed(c Check) bool {
	state := strings.ToUpper(c.State)
	for _, s := range infraStates {
		if state == s {
			return true
		}
	}
	return false
}

// checkFingerprint identifies a set of failed checks: name, state and link of
// each, sorted. Two polls with the same fingerprint saw the same checks —
// a rerun or a new run changes one — so with the head sha unchanged they
// are checks already judged, not new ones.
func checkFingerprint(checks []Check) string {
	parts := make([]string, 0, len(checks))
	for _, c := range checks {
		parts = append(parts, c.Name+"|"+strings.ToUpper(c.State)+"|"+c.Link)
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

var actionsRun = regexp.MustCompile(`/actions/runs/(\d+)`)

// RunID is the Actions run a check's link points into, or "" for a check
// that is not an Actions run.
func RunID(link string) string {
	if m := actionsRun.FindStringSubmatch(link); m != nil {
		return m[1]
	}
	return ""
}

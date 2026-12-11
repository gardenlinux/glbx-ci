package gha

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/gardenlinux/glbx-ci/internal/sched"
)

// JobResult is one entry of `toJSON(needs)`.
type JobResult struct {
	Result string `json:"result"` // success, failure, cancelled, skipped
}

// ReportInput is what the final reporting job knows.
type ReportInput struct {
	Title  string
	UILink string
	// Result is the scheduler's complete result (nil when missing).
	Result *sched.Result
	// Needs maps upstream job IDs to their results.
	Needs map[string]JobResult
	// Workers lists the job IDs that are worker matrices (whose failure is an
	// infrastructure failure of a worker process, not necessarily of a target).
	Workers map[string]bool
	// MaxRows bounds the target table (GitHub's 1 MiB summary limit).
	MaxRows int
}

// ReportOutcome is the verdict of the final check.
type ReportOutcome struct {
	Success  bool
	Problems []string
	Markdown string
}

var statusLabel = map[string]string{
	"CACHED": "Cached", "SUCCESS": "Success", "FAILED": "Failed", "BLOCKED": "Blocked",
	"ERROR": "Infrastructure error", "PENDING": "Pending", "ASSIGNED": "Running", "RUNNING": "Running",
}

var statusRank = map[string]int{"FAILED": 0, "ERROR": 1, "BLOCKED": 2, "PENDING": 3, "ASSIGNED": 3, "RUNNING": 3, "SUCCESS": 4, "CACHED": 5}

// LoadResult reads a scheduler result file; a missing file yields nil.
func LoadResult(path string) (*sched.Result, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r sched.Result
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// Report decides the final check and renders the step summary. A missing result
// is never success.
func Report(in ReportInput) ReportOutcome {
	var o ReportOutcome
	if in.Title == "" {
		in.Title = "Garden Linux build results"
	}
	if in.MaxRows <= 0 {
		in.MaxRows = 2000
	}
	ids := make([]string, 0, len(in.Needs))
	for id := range in.Needs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		switch r := in.Needs[id].Result; {
		case r == "success":
		case r == "skipped" && in.Workers[id]:
			// Zero-sized worker matrices are skipped.
		case in.Workers[id]:
			o.Problems = append(o.Problems, fmt.Sprintf("worker job %s: %s", id, r))
		default:
			o.Problems = append(o.Problems, fmt.Sprintf("job %s: %s", id, r))
		}
	}
	r := in.Result
	switch {
	case r == nil:
		o.Problems = append(o.Problems, "the scheduler produced no result")
	case !r.Success:
		o.Problems = append(o.Problems, fmt.Sprintf("%d failed, %d infrastructure errors, %d blocked", r.Counts.Failed, r.Counts.InfraError, r.Counts.Blocked))
	}
	if r != nil && r.Counts.Pending+r.Counts.Running > 0 {
		o.Problems = append(o.Problems, fmt.Sprintf("%d targets did not finish", r.Counts.Pending+r.Counts.Running))
	}
	o.Success = len(o.Problems) == 0

	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\n", mdEscape(in.Title))
	if r != nil {
		c := r.Counts
		b.WriteString("| Cached | Successful | Failed | Blocked | Infrastructure errors |\n| ---: | ---: | ---: | ---: | ---: |\n")
		fmt.Fprintf(&b, "| %d | %d | %d | %d | %d |\n\n", c.Cached, c.Successful, c.Failed, c.Blocked, c.InfraError)
	} else {
		b.WriteString("**No result is available: the scheduler did not complete.**\n\n")
	}
	var jobProblems []string
	for _, p := range o.Problems {
		if strings.HasPrefix(p, "worker job") || strings.HasPrefix(p, "job ") {
			jobProblems = append(jobProblems, p)
		}
	}
	if len(jobProblems) > 0 {
		b.WriteString("**Infrastructure problems**\n\n")
		for _, p := range jobProblems {
			fmt.Fprintf(&b, "- %s\n", mdEscape(p))
		}
		b.WriteString("\n")
	}
	if r != nil {
		rows := make([]sched.TargetResult, 0, len(r.Targets))
		cached := 0
		for _, t := range r.Targets {
			if t.Status == "CACHED" {
				cached++
				continue
			}
			rows = append(rows, t)
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if a, b := statusRank[rows[i].Status], statusRank[rows[j].Status]; a != b {
				return a < b
			}
			return rows[i].Key < rows[j].Key
		})
		if len(rows) > 0 {
			b.WriteString("\n| Target | Status | Details |\n| --- | --- | --- |\n")
			for i, t := range rows {
				if i == in.MaxRows {
					fmt.Fprintf(&b, "| … | %d more | |\n", len(rows)-in.MaxRows)
					break
				}
				detail := t.Reason
				if t.Status == "BLOCKED" && t.BlockedBy != "" {
					detail = "blocked by `" + mdEscape(t.BlockedBy) + "`"
				} else {
					detail = mdEscape(detail)
				}
				fmt.Fprintf(&b, "| `%s` | %s | %s |\n", mdEscape(t.Key), statusLabel[t.Status], detail)
			}
		}
		if cached > 0 {
			fmt.Fprintf(&b, "\n%d cached targets are not listed.\n", cached)
		}
		if len(r.Warnings) > 0 {
			b.WriteString("\n**Warnings**\n\n")
			for _, w := range r.Warnings {
				fmt.Fprintf(&b, "- %s\n", mdEscape(w))
			}
		}
	}
	if in.UILink != "" {
		fmt.Fprintf(&b, "\n[Full graph and logs](%s)\n", in.UILink)
	}
	o.Markdown = b.String()
	return o
}

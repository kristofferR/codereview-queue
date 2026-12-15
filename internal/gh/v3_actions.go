package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type ActionsJob struct {
	ID          int64  `json:"id"`
	RunID       int64  `json:"run_id"`
	RunAttempt  int    `json:"run_attempt"`
	HeadSHA     string `json:"head_sha"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	CheckRunURL string `json:"check_run_url"`
}

type ActionsRun struct {
	ID           int64  `json:"id"`
	RunAttempt   int    `json:"run_attempt"`
	HeadSHA      string `json:"head_sha"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	CheckSuiteID int64  `json:"check_suite_id"`
	Repository   struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type reportCheck struct {
	CheckRun
	NodeID string             `json:"node_id"`
	Suite  struct{ ID int64 } `json:"check_suite"`
}

var errActionWitness = errors.New("no unique matching GitHub Actions job and run attempt")

func (g *GitHub) GetActionsRun(ctx context.Context, repo string, runID int64) (ActionsRun, error) {
	var run ActionsRun
	if !validReportRepo(repo) || runID <= 0 {
		return run, errActionWitness
	}
	path := fmt.Sprintf("/repos/%s/actions/runs/%d", repoPath(repo), runID)
	if err := g.request(ctx, http.MethodGet, path, nil, &run); err != nil {
		return ActionsRun{}, err
	}
	if run.ID != runID || run.RunAttempt < 1 || !strings.EqualFold(run.Repository.FullName, repo) || !reportHead.MatchString(run.HeadSHA) {
		return ActionsRun{}, errActionWitness
	}
	return run, nil
}

// FindAttemptJob refuses a missing or ambiguous job name. Rerunning a
// sibling can also increase the run attempt without rerunning this job.
func (g *GitHub) FindAttemptJob(ctx context.Context, repo, head string, runID int64, attempt int, name string) (ActionsJob, error) {
	var found ActionsJob
	if !validReportRepo(repo) || !reportHead.MatchString(head) || runID <= 0 || attempt <= 0 || strings.TrimSpace(name) == "" {
		return found, errActionWitness
	}
	seen := make(map[int64]bool)
	total := 0
	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/repos/%s/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", repoPath(repo), runID, attempt, page)
		var data struct {
			Total int          `json:"total_count"`
			Jobs  []ActionsJob `json:"jobs"`
		}
		if err := g.request(ctx, http.MethodGet, path, nil, &data); err != nil {
			return ActionsJob{}, err
		}
		if page == 1 {
			total = data.Total
		}
		if total <= 0 || total != data.Total || len(data.Jobs) != min(100, total-len(seen)) {
			return ActionsJob{}, errActionWitness
		}
		for _, job := range data.Jobs {
			if job.ID <= 0 || seen[job.ID] || job.RunID != runID || job.HeadSHA != head || job.RunAttempt != 0 && job.RunAttempt != attempt {
				return ActionsJob{}, errActionWitness
			}
			seen[job.ID] = true
			if job.Name == name {
				if found.ID != 0 {
					return ActionsJob{}, errActionWitness
				}
				found = job
				found.RunAttempt = attempt // the attempt-specific endpoint is authoritative
			}
		}
		if len(seen) == total {
			if found.ID == 0 {
				break
			}
			return found, nil
		}
	}
	return ActionsJob{}, errActionWitness
}

func failedAction(status, conclusion string) bool {
	return status == "completed" && (conclusion == "failure" || conclusion == "timed_out")
}

// ResolveReportCheck joins an exact GraphQL node to its check suite, run,
// and current attempt. No URL in the check or job is used as a request target.
func (g *GitHub) ResolveReportCheck(ctx context.Context, repo, head, checkID, checkName string) (ActionsJob, ActionsRun, error) {
	if !validReportRepo(repo) || !reportHead.MatchString(head) || !validReportCheck(checkID, checkName) {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	var latest struct {
		Total  int           `json:"total_count"`
		Checks []reportCheck `json:"check_runs"`
	}
	path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?check_name=%s&filter=latest&per_page=100", repoPath(repo), head, url.QueryEscape(checkName))
	if err := g.request(ctx, http.MethodGet, path, nil, &latest); err != nil {
		return ActionsJob{}, ActionsRun{}, err
	}
	// The name filter spans all apps. Only another Actions check makes
	// the selection ambiguous. Never infer uniqueness from a partial page.
	if latest.Total != len(latest.Checks) {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	var check *reportCheck
	for i, c := range latest.Checks {
		if c.App.Slug == "" || c.Name != checkName || c.HeadSHA != head {
			return ActionsJob{}, ActionsRun{}, errActionWitness
		}
		if c.App.Slug == "github-actions" {
			if check != nil {
				return ActionsJob{}, ActionsRun{}, errActionWitness
			}
			check = &latest.Checks[i]
		}
	}
	if check == nil || check.ID <= 0 || check.NodeID != checkID ||
		check.Suite.ID <= 0 || !failedAction(check.Status, check.Conclusion) {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	var runs struct {
		Total int          `json:"total_count"`
		Runs  []ActionsRun `json:"workflow_runs"`
	}
	path = fmt.Sprintf("/repos/%s/actions/runs?check_suite_id=%d&head_sha=%s&per_page=2", repoPath(repo), check.Suite.ID, head)
	if err := g.request(ctx, http.MethodGet, path, nil, &runs); err != nil {
		return ActionsJob{}, ActionsRun{}, err
	}
	if runs.Total != 1 || len(runs.Runs) != 1 {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	run := runs.Runs[0]
	if run.ID <= 0 || run.RunAttempt <= 0 || run.HeadSHA != head || run.CheckSuiteID != check.Suite.ID ||
		!strings.EqualFold(run.Repository.FullName, repo) || !failedAction(run.Status, run.Conclusion) {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	job, err := g.FindAttemptJob(ctx, repo, head, run.ID, run.RunAttempt, checkName)
	if err != nil {
		return ActionsJob{}, ActionsRun{}, err
	}
	wantURL := fmt.Sprintf("https://api.github.com/repos/%s/check-runs/%d", repo, check.ID)
	if !failedAction(job.Status, job.Conclusion) || !strings.EqualFold(job.CheckRunURL, wantURL) {
		return ActionsJob{}, ActionsRun{}, errActionWitness
	}
	return job, run, nil
}

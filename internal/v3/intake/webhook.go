package intake

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const (
	maxBody       = 2 << 20
	maxDeliveries = 1024
)

type pullRef struct {
	Number int `json:"number"`
}

type check struct {
	Pulls []pullRef `json:"pull_requests"`
}

// Parse only the repository and PR numbers. Even a signed delivery can
// describe a superseded head, and comments contain user-controlled text.
type payload struct {
	Repository struct {
		Name string `json:"full_name"`
	} `json:"repository"`
	Number int     `json:"number"`
	Pull   pullRef `json:"pull_request"`
	Issue  struct {
		Number int       `json:"number"`
		Pull   *struct{} `json:"pull_request"`
	} `json:"issue"`
	Run   check `json:"check_run"`
	Suite check `json:"check_suite"`
}

func (p payload) targets(event string) []pullRef {
	switch event {
	case "pull_request":
		return []pullRef{{p.Number}}
	case "pull_request_review", "pull_request_review_comment", "pull_request_review_thread":
		return []pullRef{p.Pull}
	case "issue_comment":
		if p.Issue.Pull != nil {
			return []pullRef{{p.Issue.Number}}
		}
	case "check_run":
		return p.Run.Pulls
	case "check_suite":
		return p.Suite.Pulls
	}
	return nil
}

// Webhook authenticates the raw payload before decoding or scheduling
// anything. It never calls GitHub on the delivery connection.
func (s *Scheduler) Webhook() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.config.Secret) == 0 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(body) > maxBody {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		sig, ok := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
		got, err := hex.DecodeString(sig)
		mac := hmac.New(sha256.New, s.config.Secret)
		mac.Write(body)
		if !ok || err != nil || !hmac.Equal(got, mac.Sum(nil)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var p payload
		if json.Unmarshal(body, &p) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		repo := strings.ToLower(p.Repository.Name)
		refs := p.targets(r.Header.Get("X-GitHub-Event"))
		if !s.allowed[repo] || len(refs) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Unsigned delivery headers can change on replay. Remember the
		// authenticated digest so that retransmissions cannot spend a read.
		if !s.delivery(string(got), repo, refs) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
}

func (s *Scheduler) delivery(id, repo string, refs []pullRef) bool {
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	if s.deliveries[id] {
		return true
	}
	seen := make(map[int]bool)
	var prs []int
	for _, ref := range refs {
		if ref.Number > 0 && !seen[ref.Number] {
			seen[ref.Number] = true
			prs = append(prs, ref.Number)
		}
	}
	s.mu.Lock()
	if read := s.reading; read != nil && read.repo == repo && seen[read.pr] {
		read.superseded.Store(true)
	}
	s.mu.Unlock()
	// The writer can itself call Hint or Status while holding its state
	// lock. Never hold the queue lock while waiting on the journal.
	if invalidate := s.config.Invalidate; invalidate != nil && invalidate(repo, prs) != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// At capacity a retry or the safety sweep can refresh these jobs.
	// Their previous verdicts must stay suspended in the meantime.
	available := maxPending - len(s.hooks.pending)
	for _, pr := range prs {
		if s.hooks.pending[target{repo, pr}] == nil {
			available--
			if available < 0 {
				return false
			}
		}
	}
	for _, pr := range prs {
		s.enqueue(target{repo, pr}, true)
	}
	if len(s.order) == maxDeliveries {
		delete(s.deliveries, s.order[0])
		s.order = s.order[1:]
	}
	s.deliveries[id] = true
	s.order = append(s.order, id)
	return true
}

package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// threadGitHub remembers what was sent to it, and one thread is somebody else's.
type threadGitHub struct{ sent []string }

func (g *threadGitHub) GraphQL(_ context.Context, query string, vars map[string]any, out any) error {
	id, _ := vars["id"].(string)
	reply := `{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}`
	switch {
	case strings.Contains(query, "addPullRequestReviewThreadReply"):
		g.sent = append(g.sent, "reply "+vars["threadId"].(string)+": "+vars["body"].(string))
		reply = `{"addPullRequestReviewThreadReply":{"comment":{"url":"https://github.com/o/r/pull/1#r2"}}}`
	case strings.Contains(query, "resolveReviewThread"):
		g.sent = append(g.sent, "resolve "+id)
		reply = `{"resolveReviewThread":{"thread":{"id":"` + id + `","isResolved":true}}}`
	case id == "elsewhere":
		reply = `{"node":{"repository":{"nameWithOwner":"p/q","viewerCanAdminister":false}}}`
	}
	return json.Unmarshal([]byte(reply), out)
}

// oneThread is GitHub with one review thread, which can lose an answer.
type oneThread struct {
	mu       sync.Mutex
	comments []string
	lose     string // how the answer to the next reply is lost
	hidden   int    // looks that do not show the newest comment yet
	posts    int
}

func (g *oneThread) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var in struct {
		Query     string
		Variables map[string]string
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(in.Query, "addPullRequestReviewThreadReply") {
		g.posts++
		how := g.lose
		if g.lose = ""; how != "unsaved" && how != "refused" {
			g.comments = append(g.comments, strings.ReplaceAll(strings.ReplaceAll(in.Variables["body"], "\r\n", "\n"), "\n", "\r\n"))
		}
		switch how {
		case "saved", "unsaved":
			panic(http.ErrAbortHandler)
		case "502":
			w.WriteHeader(http.StatusBadGateway)
		case "redirect":
			w.Header().Set("Location", r.URL.Path)
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "edge":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "<html>Unicorn</html>")
			return
		case "part":
			fmt.Fprint(w, `{"data":{"addPull`)
			return
		case "nameless":
			fmt.Fprint(w, `{"data":{"addPullRequestReviewThreadReply":{"comment":null}}}`)
			return
		case "nonsense":
			fmt.Fprint(w, `{"message":"Bad Gateway"}`)
			return
		case "edge limit":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, "<html>Unicorn</html>")
			return
		case "limit after all":
			fmt.Fprintf(w, `{"data":{"addPullRequestReviewThreadReply":{"comment":{"url":"u%d"}}},"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`, len(g.comments))
			g.hidden = 9 // so only this answer can tell
			return
		case "limit":
			fmt.Fprint(w, `{"data":{"addPullRequestReviewThreadReply":{"comment":null}},"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`)
			return
		case "trouble":
			fmt.Fprint(w, `{"data":null,"errors":[{"message":"Something went wrong while executing your query."}]}`)
			return
		case "refused":
			fmt.Fprint(w, `{"data":null,"errors":[{"type":"FORBIDDEN","message":"Resource not accessible"}]}`)
			return
		}
		fmt.Fprintf(w, `{"data":{"addPullRequestReviewThreadReply":{"comment":{"url":"u%d"}}}}`, len(g.comments))
		return
	}
	reply := map[string]string{"id": "c0"}
	nodes := []map[string]any{{"author": map[string]string{"login": "alex"}, "body": "intended\ntwice", "url": "root", "replyTo": nil},
		{"author": map[string]string{"login": "bot"}, "body": "intended\ntwice", "url": "bot", "replyTo": reply}}
	for i, c := range g.comments {
		if i == len(g.comments)-1 && g.hidden > 0 {
			g.hidden--
			break
		}
		nodes = append(nodes, map[string]any{"author": map[string]string{"login": "Alex"}, "body": c, "url": fmt.Sprint("u", i+1), "replyTo": reply})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]string{"login": "alex"},
		"node": map[string]any{"repository": map[string]any{"nameWithOwner": "o/r", "viewerCanAdminister": true}, "comments": map[string]any{"nodes": nodes}}}})
}

// GitHub may have saved a reply whose answer never came. It is looked for, and
// never sent again before that.
func TestAReplyIsPostedOnce(t *testing.T) {
	defer func(d time.Duration) { replyLook = d }(replyLook)
	replyLook = time.Millisecond
	for name, tc := range map[string]struct {
		github *oneThread
		fails  bool // the first time
		sure   bool // that it was not posted
	}{
		"nothing lost":                        {github: new(oneThread)},
		"saved, answer lost":                  {github: &oneThread{lose: "saved"}},
		"saved, shown later":                  {github: &oneThread{lose: "saved", hidden: 2}},
		"saved, a proxy gave up":              {github: &oneThread{lose: "502"}},
		"saved, sent elsewhere":               {github: &oneThread{lose: "redirect"}},
		"saved, an error page":                {github: &oneThread{lose: "edge"}},
		"saved, answer in part":               {github: &oneThread{lose: "part"}},
		"saved, nonsense":                     {github: &oneThread{lose: "nonsense"}},
		"saved, an error page about a limit":  {github: &oneThread{lose: "edge limit"}},
		"saved, limit reached, address known": {github: &oneThread{lose: "limit after all"}},
		"saved, no address":                   {github: &oneThread{lose: "nameless"}},
		"saved, limit reached":                {github: &oneThread{lose: "limit"}},
		"saved, GitHub in trouble":            {github: &oneThread{lose: "trouble"}},
		"refused":                             {github: &oneThread{lose: "refused"}, fails: true, sure: true},
		"never got there":                     {github: &oneThread{lose: "unsaved"}, fails: true},
		"saved, shown much later":             {github: &oneThread{lose: "saved", hidden: 3}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(tc.github)
			defer upstream.Close()
			client := NewTestClient(upstream.URL, upstream.Client())
			decline := func() ([]DeclinedThread, error) {
				return DeclineThreads(t.Context(), client, []string{"a"}, "intended\r\ntwice", false)
			}
			done, err := decline()
			if tc.fails != (err != nil) || tc.fails && tc.sure == errors.Is(err, ErrUnconfirmed) || !tc.fails && (len(done) != 1 || done[0].URL != "u1") {
				t.Fatal(done, err)
			}
			if tc.github.posts != 1 {
				t.Fatal("posted", tc.github.posts, "times")
			}
			// The same command again finds out, or does it after all.
			if done, err = decline(); err != nil || len(done) != 1 || done[0].URL != "u1" || len(tc.github.comments) != 1 {
				t.Fatal(done, err, tc.github.comments)
			}
		})
	}
}

// A double click is two requests at the same time, and GitHub does not show the
// first one's reply yet.
func TestTwoDeclinesAtOnce(t *testing.T) {
	github := &oneThread{hidden: 9}
	upstream := httptest.NewServer(github)
	defer upstream.Close()
	client := NewTestClient(upstream.URL, upstream.Client())
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			if done, err := DeclineThreads(t.Context(), client, []string{"a"}, "intended", false); err != nil || done[0].URL != "u1" {
				t.Error(done, err)
			}
		})
	}
	both.Wait()
	if github.posts != 1 {
		t.Fatal("posted", github.posts, "times")
	}
}

// What a gateway's client has is the gateway's token, which GitHub must not see.
func TestAReplyThroughAGatewayStaysThere(t *testing.T) {
	var replies atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reply := `{"data":{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}}`
		if strings.Contains(string(body), "addPullRequestReviewThreadReply") {
			replies.Add(1)
			reply = `{"data":{"addPullRequestReviewThreadReply":{"comment":{"url":"u"}}}}`
		}
		w.Header().Set("X-CRQ-Gateway", "1")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(reply))
	}))
	defer server.Close()
	client, err := NewGitHubViaServer(server.URL, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient = &http.Client{Transport: onlyHost(strings.TrimPrefix(server.URL, "http://"))}
	if _, err := DeclineThreads(t.Context(), client, []string{"a"}, "intended", false); err != nil || replies.Load() != 1 {
		t.Fatalf("%v, %d replies through the gateway", err, replies.Load())
	}
}

type onlyHost string

func (host onlyHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != string(host) {
		return nil, errors.New("would have gone to " + r.URL.Host)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestReadThread(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "gone") {
			fmt.Fprint(w, `{"data":{"node":null},"errors":[{"type":"NOT_FOUND","path":["node"],"message":"Could not resolve to a node with the global id of 'gone'."}]}`)
			return
		}
		if strings.Contains(string(body), "part") {
			fmt.Fprint(w, `{"data":{"node":{"isResolved":false,"pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["node","pullRequest"],"message":"Could not resolve"}]}`)
			return
		}
		if strings.Contains(string(body), "trouble") {
			fmt.Fprint(w, `{"data":{"node":null},"errors":[{"type":"INTERNAL","path":["node"],"message":"Something went wrong while executing your query."}]}`)
			return
		}
		fmt.Fprint(w, `{"data":{"node":{"isResolved":true,"pullRequest":{"number":7,"headRefOid":"abc","closed":true},"repository":{"nameWithOwner":"O/r"},
			"comments":{"totalCount":101,"nodes":[{"author":{"login":"audit","__typename":"Bot"},"viewerDidAuthor":false,"body":"A leak"},
			{"author":null,"viewerDidAuthor":false,"body":"who?"},{"author":{"login":"alex","__typename":"User"},"viewerDidAuthor":true,"body":"Fixed"}]}}}}`)
	}))
	defer server.Close()
	client := NewTestClient(server.URL, server.Client())
	got, err := ReadThread(t.Context(), client, "a")
	want := Thread{Repo: "O/r", PR: 7, Head: "abc", Closed: true, Resolved: true, Total: 101,
		Comments: []ThreadComment{{"audit", true, false, "A leak"}, {"", false, false, "who?"}, {"alex", false, true, "Fixed"}}}
	if err != nil || !reflect.DeepEqual(got, want) || !got.Is("o/R", 7) || got.Is("o/r", 8) || got.Is("o/x", 7) {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := ReadThread(t.Context(), client, "gone"); !errors.Is(err, ErrNoThread) {
		t.Fatal(err)
	}
	for _, id := range []string{"trouble", "part"} {
		if _, err := ReadThread(t.Context(), client, id); err == nil || errors.Is(err, ErrNoThread) {
			t.Fatal("no answer is not an answer", id, err)
		}
	}
}

func TestDeclineAnswersThenCloses(t *testing.T) {
	g := new(threadGitHub)
	done, err := DeclineThreads(t.Context(), g, []string{" a", "", "elsewhere", "b"}, " it is intended ", true)
	if !errors.Is(err, ErrNotAdministered) || len(done) != 1 || !done[0].Resolved || done[0].URL == "" {
		t.Fatalf("%+v, %v", done, err)
	}
	if got := strings.Join(g.sent, ", "); got != "reply a: it is intended, resolve a" {
		t.Fatalf("sent %s", got)
	}
	g.sent = nil
	if done, err = DeclineThreads(t.Context(), g, []string{"a"}, "open question", false); err != nil || done[0].Resolved || len(g.sent) != 1 {
		t.Fatalf("%+v, %v, sent %v", done, err, g.sent)
	}
	if _, err = DeclineThreads(t.Context(), g, []string{"a"}, " ", true); err == nil {
		t.Fatal("declined without a reason")
	}
}

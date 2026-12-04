package scm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func noSleep(context.Context, time.Duration) error { return nil }

func testRetrier() *retrier {
	return &retrier{log: io.Discard, client: http.DefaultClient, sleep: noSleep}
}

// fakeGitLab keeps branches and counts requests; failFirst makes the
// first branch creation answer 502 after it took effect.
type fakeGitLab struct {
	mu        sync.Mutex
	branches  map[string]gitlabCommit
	posts     map[string]int
	failFirst bool
	commits   []map[string]any
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("PRIVATE-TOKEN") != "t" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/projects/42")
	if r.Method == http.MethodPost {
		f.posts[r.URL.Path]++
	}
	switch {
	case r.Method == http.MethodGet && p == "/repository/commits/main":
		_ = json.NewEncoder(w).Encode(gitlabCommit{ID: "base"})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/repository/branches/"):
		name := strings.ReplaceAll(strings.TrimPrefix(p, "/repository/branches/"), "%2F", "/")
		c, ok := f.branches[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": c})
	case r.Method == http.MethodPost && p == "/repository/branches":
		name := r.URL.Query().Get("branch")
		if _, ok := f.branches[name]; ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.branches[name] = gitlabCommit{ID: r.URL.Query().Get("ref")}
		if f.failFirst {
			f.failFirst = false
			w.WriteHeader(http.StatusBadGateway)
		}
	case r.Method == http.MethodPost && p == "/repository/commits":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.commits = append(f.commits, body)
		title, _, _ := strings.Cut(body["commit_message"].(string), "\n")
		f.branches[body["branch"].(string)] = gitlabCommit{ID: "c1", Title: title, ParentIDs: []string{"base"}}
	case r.Method == http.MethodPost && p == "/merge_requests":
		_ = json.NewEncoder(w).Encode(map[string]string{"web_url": "https://gitlab.example.com/mr/1"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestGitLabAmbiguousBranchCreateIsNotResent(t *testing.T) {
	f := &fakeGitLab{branches: map[string]gitlabCommit{}, posts: map[string]int{}, failFirst: true}
	srv := httptest.NewServer(f)
	defer srv.Close()
	g := &GitLab{API: srv.URL, Project: "42", Token: "t", r: testRetrier()}
	ctx := context.Background()
	sha, err := g.CreateBranch(ctx, "onboard/4711-shop", "main")
	if err != nil || sha != "base" {
		t.Fatalf("CreateBranch = %q, %v", sha, err)
	}
	if n := f.posts["/projects/42/repository/branches"]; n != 1 {
		t.Errorf("branch creation sent %d times, want 1", n)
	}
	err = g.CreateCommit(ctx, "onboard/4711-shop", sha, "Onboard Shop (4711)", []Action{{Action: "create", FilePath: "a.yaml", Content: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.commits) != 1 || f.commits[0]["actions"].([]any)[0].(map[string]any)["file_path"] != "a.yaml" {
		t.Errorf("commits %v", f.commits)
	}
	url, err := g.CreateMergeRequest(ctx, MergeRequest{SourceBranch: "onboard/4711-shop", TargetBranch: "main", Title: "x"})
	if err != nil || url != "https://gitlab.example.com/mr/1" {
		t.Errorf("CreateMergeRequest = %q, %v", url, err)
	}
}

func TestWriteGivesUpWhenUnverifiable(t *testing.T) {
	r := testRetrier()
	calls := 0
	err := r.write(context.Background(), "GitLab", gitlabConflicts,
		func() error { calls++; return retryable{io.ErrUnexpectedEOF} },
		func() (bool, error) { return false, retryable{io.ErrUnexpectedEOF} })
	if err == nil || !strings.Contains(err.Error(), "could not be verified") || calls != 1 {
		t.Errorf("err=%v calls=%d", err, calls)
	}
}

func TestWriteRetriesWhenNothingHappened(t *testing.T) {
	r := testRetrier()
	calls := 0
	err := r.write(context.Background(), "GitHub", githubConflicts,
		func() error {
			calls++
			if calls < 3 {
				return retryable{io.ErrUnexpectedEOF}
			}
			return nil
		},
		func() (bool, error) { return false, nil })
	if err != nil || calls != 3 {
		t.Errorf("err=%v calls=%d", err, calls)
	}
}

func TestTreeEntryDeletion(t *testing.T) {
	data, err := json.Marshal([]treeEntry{{Path: "a", Mode: "100644", Type: "blob", deleted: true}})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `[{"path":"a","mode":"100644","type":"blob","sha":null}]` {
		t.Errorf("got %s", data)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_TOKEN", "")
	if _, err := FromEnv(io.Discard); err == nil {
		t.Error("GitHub without token accepted")
	}
	t.Setenv("GITHUB_TOKEN", "x")
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	if c, err := FromEnv(io.Discard); err != nil {
		t.Error(err)
	} else if _, ok := c.(*GitHub); !ok {
		t.Errorf("got %T", c)
	}
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITLAB_API_TOKEN", "x")
	if c, err := FromEnv(io.Discard); err != nil {
		t.Error(err)
	} else if _, ok := c.(*GitLab); !ok {
		t.Errorf("got %T", c)
	}
}

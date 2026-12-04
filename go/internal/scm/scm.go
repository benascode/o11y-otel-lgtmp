// Package scm creates branches, commits and pull/merge requests through
// the GitHub or GitLab API, for the self-service requests.
//
// Retries are safe for non-idempotent calls: after every retryable
// failure the client checks whether the call took effect anyway (a
// gateway timeout does not mean nothing happened - gitlab.com was seen
// creating a branch after not answering within 30 s) and only resends if
// it did not. If that check cannot be answered either, it stops instead
// of risking a duplicate.
package scm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Action is one file change of a commit (GitLab commit action format).
type Action struct {
	Action   string `json:"action"` // create, update, delete
	FilePath string `json:"file_path"`
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty"` // "base64" or empty (text)
}

// MergeRequest describes the pull/merge request to open.
type MergeRequest struct {
	SourceBranch string
	TargetBranch string
	Title        string
	Description  string
}

// Client is a source code hosting platform.
type Client interface {
	// CreateBranch creates branch name at ref and returns the commit SHA.
	CreateBranch(ctx context.Context, name, ref string) (string, error)
	// CreateCommit commits actions onto branch, currently at parent.
	CreateCommit(ctx context.Context, branch, parent, message string, actions []Action) error
	// CreateMergeRequest opens the request and returns its web URL.
	CreateMergeRequest(ctx context.Context, mr MergeRequest) (string, error)
}

// FromEnv returns the client of the CI platform the process runs in:
// GitHub Actions (GITHUB_ACTIONS=true, GITHUB_TOKEN) or GitLab CI
// (GITLAB_API_TOKEN).
func FromEnv(log io.Writer) (Client, error) {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		if os.Getenv("GITHUB_TOKEN") == "" {
			return nil, errors.New("this command only runs inside CI (GitHub Actions needs GITHUB_TOKEN - see docs/self-service.md#onboarding-process)")
		}
		api := os.Getenv("GITHUB_API_URL")
		if api == "" {
			api = "https://api.github.com"
		}
		return &GitHub{API: api, Repo: os.Getenv("GITHUB_REPOSITORY"), Token: os.Getenv("GITHUB_TOKEN"), r: newRetrier(log)}, nil
	}
	if os.Getenv("GITLAB_API_TOKEN") == "" {
		return nil, errors.New("this command only runs inside CI (GitLab CI needs GITLAB_API_TOKEN - see docs/self-service.md#onboarding-process)")
	}
	return &GitLab{API: os.Getenv("CI_API_V4_URL"), Project: os.Getenv("CI_PROJECT_ID"), Token: os.Getenv("GITLAB_API_TOKEN"), r: newRetrier(log)}, nil
}

// Retry settings.
const (
	attempts = 3
	timeout  = 30 * time.Second
)

// backoff between attempts; a variable for tests.
var backoff = 10 * time.Second

// retryable marks timeouts, connection errors and 5xx responses.
type retryable struct{ err error }

func (e retryable) Error() string { return e.err.Error() }
func (e retryable) Unwrap() error { return e.err }

// HTTPError is a 4xx response.
type HTTPError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("API error (%d) on %s %s: %s", e.Status, e.Method, e.Path, e.Body)
}

type retrier struct {
	log    io.Writer
	client *http.Client
	sleep  func(context.Context, time.Duration) error
}

func newRetrier(log io.Writer) *retrier {
	return &retrier{log: log, client: &http.Client{Timeout: timeout}, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do performs one API call and decodes a JSON response into out.
func (r *retrier) do(ctx context.Context, method, url, path string, header http.Header, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	req.Header = header.Clone()
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return retryable{fmt.Errorf("%s %s: %w", method, path, err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return retryable{fmt.Errorf("%s %s: %w", method, path, err)}
	}
	if resp.StatusCode >= 500 {
		return retryable{fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)}
	}
	if resp.StatusCode >= 300 {
		return &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Body: string(data)}
	}
	if out != nil {
		// An answer we cannot read is never taken as "nothing there".
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: unreadable response: %w", method, path, err)
		}
	}
	return nil
}

// read retries an idempotent call.
func (r *retrier) read(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		var re retryable
		if !errors.As(err, &re) {
			return err
		}
		fmt.Fprintf(r.log, "Lookup attempt %d/%d failed: %v\n", attempt, attempts, err)
		if attempt == attempts {
			return err
		}
		if err := r.sleep(ctx, backoff); err != nil {
			return err
		}
	}
}

// write runs a non-idempotent action. After every retryable failure it
// asks done() whether the action took effect anyway (true: stop, it did);
// a conflict status after such an ambiguous attempt is checked the same
// way.
func (r *retrier) write(ctx context.Context, platform string, conflicts []int, action func() error, done func() (bool, error)) error {
	ambiguous := false
	for attempt := 1; attempt <= attempts; attempt++ {
		err := action()
		if err == nil {
			return nil
		}
		var he *HTTPError
		if errors.As(err, &he) {
			if ambiguous && contains(conflicts, he.Status) {
				var ok bool
				if lerr := r.read(ctx, func() (e error) { ok, e = done(); return e }); lerr == nil && ok {
					fmt.Fprintln(r.log, "...an earlier attempt had succeeded after all - continuing.")
					return nil
				}
			}
			return err
		}
		var re retryable
		if !errors.As(err, &re) {
			return err
		}
		ambiguous = true
		fmt.Fprintf(r.log, "Attempt %d/%d failed: %v\n", attempt, attempts, err)
		if err := r.sleep(ctx, backoff); err != nil {
			return err
		}
		var ok bool
		if lerr := r.read(ctx, func() (e error) { ok, e = done(); return e }); lerr != nil {
			return fmt.Errorf("%s did not answer, and whether the request took effect could not be verified either - "+
				"check the branches and pull/merge requests before running this again: %w", platform, lerr)
		}
		if ok {
			fmt.Fprintln(r.log, "...but it had succeeded server-side - continuing.")
			return nil
		}
		if attempt == attempts {
			return fmt.Errorf("%s request failed %d times, nothing was created: %w", platform, attempts, err)
		}
	}
	return errors.New("unreachable")
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func isNotFound(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status == http.StatusNotFound
}

package scm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// GitLab talks to the GitLab REST API (v4) of one project.
type GitLab struct {
	API     string // CI_API_V4_URL
	Project string // CI_PROJECT_ID
	Token   string
	r       *retrier
}

func (g *GitLab) call(ctx context.Context, method, path string, body, out any) error {
	h := http.Header{}
	h.Set("PRIVATE-TOKEN", g.Token)
	return g.r.do(ctx, method, g.API+"/projects/"+url.PathEscape(g.Project)+path, path, h, body, out)
}

var gitlabConflicts = []int{http.StatusBadRequest, http.StatusConflict}

type gitlabCommit struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	ParentIDs []string `json:"parent_ids"`
}

func (g *GitLab) branch(ctx context.Context, name string) (*gitlabCommit, error) {
	var b struct {
		Commit gitlabCommit `json:"commit"`
	}
	err := g.call(ctx, http.MethodGet, "/repository/branches/"+url.PathEscape(name), nil, &b)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b.Commit, nil
}

// CreateBranch implements Client.
func (g *GitLab) CreateBranch(ctx context.Context, name, ref string) (string, error) {
	var c gitlabCommit
	if err := g.r.read(ctx, func() error {
		return g.call(ctx, http.MethodGet, "/repository/commits/"+url.PathEscape(ref), nil, &c)
	}); err != nil {
		return "", err
	}
	if c.ID == "" {
		return "", fmt.Errorf("GitLab: no commit ID for %q", ref)
	}
	err := g.r.write(ctx, "GitLab", gitlabConflicts,
		func() error {
			q := url.Values{"branch": {name}, "ref": {c.ID}}
			return g.call(ctx, http.MethodPost, "/repository/branches?"+q.Encode(), nil, nil)
		},
		func() (bool, error) {
			b, err := g.branch(ctx, name)
			return b != nil && b.ID == c.ID, err
		})
	return c.ID, err
}

// CreateCommit implements Client.
func (g *GitLab) CreateCommit(ctx context.Context, branch, parent, message string, actions []Action) error {
	title, _, _ := strings.Cut(message, "\n")
	return g.r.write(ctx, "GitLab", gitlabConflicts,
		func() error {
			return g.call(ctx, http.MethodPost, "/repository/commits", map[string]any{
				"branch": branch, "commit_message": message, "actions": actions,
			}, nil)
		},
		func() (bool, error) {
			b, err := g.branch(ctx, branch)
			if err != nil || b == nil {
				return false, err
			}
			return b.Title == title && slices.Equal(b.ParentIDs, []string{parent}), nil
		})
}

// CreateMergeRequest implements Client.
func (g *GitLab) CreateMergeRequest(ctx context.Context, mr MergeRequest) (string, error) {
	var webURL string
	err := g.r.write(ctx, "GitLab", gitlabConflicts,
		func() error {
			var res struct {
				WebURL string `json:"web_url"`
			}
			err := g.call(ctx, http.MethodPost, "/merge_requests", map[string]any{
				"source_branch": mr.SourceBranch, "target_branch": mr.TargetBranch,
				"title": mr.Title, "description": mr.Description, "remove_source_branch": true,
			}, &res)
			if err == nil && res.WebURL == "" {
				err = errors.New("GitLab: merge request created without web_url")
			}
			webURL = res.WebURL
			return err
		},
		func() (bool, error) {
			var existing []struct {
				WebURL string `json:"web_url"`
			}
			q := url.Values{"source_branch": {mr.SourceBranch}, "state": {"opened"}}
			if err := g.call(ctx, http.MethodGet, "/merge_requests?"+q.Encode(), nil, &existing); err != nil {
				return false, err
			}
			if existing == nil || len(existing) > 0 && existing[0].WebURL == "" {
				return false, errors.New("GitLab: unexpected merge request listing")
			}
			if len(existing) > 0 {
				webURL = existing[0].WebURL
				return true, nil
			}
			return false, nil
		})
	return webURL, err
}

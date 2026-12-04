package scm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// GitHub talks to the GitHub REST API of one repository.
type GitHub struct {
	API   string // e.g. https://api.github.com
	Repo  string // owner/name
	Token string
	r     *retrier
}

func (g *GitHub) call(ctx context.Context, method, path string, body, out any) error {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+g.Token)
	h.Set("Accept", "application/vnd.github+json")
	h.Set("X-GitHub-Api-Version", "2022-11-28")
	return g.r.do(ctx, method, g.API+"/repos/"+g.Repo+path, path, h, body, out)
}

func escapeRef(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

var githubConflicts = []int{http.StatusConflict, http.StatusUnprocessableEntity}

func (g *GitHub) branchSHA(ctx context.Context, name string) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := g.call(ctx, http.MethodGet, "/git/ref/heads/"+escapeRef(name), nil, &ref)
	if isNotFound(err) {
		return "", nil
	}
	return ref.Object.SHA, err
}

// CreateBranch implements Client.
func (g *GitHub) CreateBranch(ctx context.Context, name, ref string) (string, error) {
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := g.r.read(ctx, func() error {
		return g.call(ctx, http.MethodGet, "/commits/"+url.PathEscape(ref), nil, &commit)
	}); err != nil {
		return "", err
	}
	if commit.SHA == "" {
		return "", fmt.Errorf("GitHub: no commit SHA for %q", ref)
	}
	err := g.r.write(ctx, "GitHub", githubConflicts,
		func() error {
			return g.call(ctx, http.MethodPost, "/git/refs", map[string]string{"ref": "refs/heads/" + name, "sha": commit.SHA}, nil)
		},
		func() (bool, error) {
			sha, err := g.branchSHA(ctx, name)
			return sha == commit.SHA, err
		})
	return commit.SHA, err
}

type treeEntry struct {
	Path    string  `json:"path"`
	Mode    string  `json:"mode"`
	Type    string  `json:"type"`
	SHA     *string `json:"sha,omitempty"`
	Content *string `json:"content,omitempty"`
	// deleted marks sha: null (delete the path).
	deleted bool
}

// MarshalJSON writes "sha": null for deletions.
func (e treeEntry) MarshalJSON() ([]byte, error) {
	type plain treeEntry
	if !e.deleted {
		return jsonMarshal(plain(e))
	}
	return jsonMarshal(struct {
		Path string  `json:"path"`
		Mode string  `json:"mode"`
		Type string  `json:"type"`
		SHA  *string `json:"sha"`
	}{e.Path, e.Mode, e.Type, nil})
}

// CreateCommit implements Client, with the Git Data API (blobs, tree,
// commit, then moving the branch).
func (g *GitHub) CreateCommit(ctx context.Context, branch, parent, message string, actions []Action) error {
	var base struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := g.r.read(ctx, func() error { return g.call(ctx, http.MethodGet, "/git/commits/"+parent, nil, &base) }); err != nil {
		return err
	}
	entries := make([]treeEntry, 0, len(actions))
	for _, a := range actions {
		e := treeEntry{Path: a.FilePath, Mode: "100644", Type: "blob"}
		switch a.Action {
		case "delete":
			e.deleted = true
		case "create", "update":
			if a.Encoding == "base64" {
				var blob struct {
					SHA string `json:"sha"`
				}
				if err := g.r.read(ctx, func() error {
					return g.call(ctx, http.MethodPost, "/git/blobs", map[string]string{"content": a.Content, "encoding": "base64"}, &blob)
				}); err != nil {
					return err
				}
				e.SHA = &blob.SHA
			} else {
				content := a.Content
				e.Content = &content
			}
		default:
			return &HTTPError{Method: "commit", Path: a.FilePath, Body: "unsupported action " + a.Action}
		}
		entries = append(entries, e)
	}
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	if err := g.r.read(ctx, func() error {
		return g.call(ctx, http.MethodPost, "/git/trees", map[string]any{"base_tree": base.Tree.SHA, "tree": entries}, &tree)
	}); err != nil {
		return err
	}
	if err := g.r.read(ctx, func() error {
		return g.call(ctx, http.MethodPost, "/git/commits", map[string]any{"message": message, "tree": tree.SHA, "parents": []string{parent}}, &commit)
	}); err != nil {
		return err
	}
	if tree.SHA == "" || commit.SHA == "" {
		return errors.New("GitHub: tree or commit created without a SHA")
	}
	return g.r.write(ctx, "GitHub", githubConflicts,
		func() error {
			return g.call(ctx, http.MethodPatch, "/git/refs/heads/"+escapeRef(branch), map[string]any{"sha": commit.SHA, "force": false}, nil)
		},
		func() (bool, error) {
			sha, err := g.branchSHA(ctx, branch)
			return sha == commit.SHA, err
		})
}

// CreateMergeRequest implements Client (a pull request).
func (g *GitHub) CreateMergeRequest(ctx context.Context, mr MergeRequest) (string, error) {
	owner, _, _ := strings.Cut(g.Repo, "/")
	var webURL string
	err := g.r.write(ctx, "GitHub", githubConflicts,
		func() error {
			var pr struct {
				HTMLURL string `json:"html_url"`
			}
			err := g.call(ctx, http.MethodPost, "/pulls", map[string]any{
				"title": mr.Title, "head": mr.SourceBranch, "base": mr.TargetBranch,
				"body": mr.Description, "maintainer_can_modify": true,
			}, &pr)
			if err == nil && pr.HTMLURL == "" {
				err = errors.New("GitHub: pull request created without html_url")
			}
			webURL = pr.HTMLURL
			return err
		},
		func() (bool, error) {
			var existing []struct {
				HTMLURL string `json:"html_url"`
			}
			q := url.Values{"head": {owner + ":" + mr.SourceBranch}, "state": {"open"}}
			if err := g.call(ctx, http.MethodGet, "/pulls?"+q.Encode(), nil, &existing); err != nil {
				return false, err
			}
			if existing == nil || len(existing) > 0 && existing[0].HTMLURL == "" {
				return false, errors.New("GitHub: unexpected pull request listing")
			}
			if len(existing) > 0 {
				webURL = existing[0].HTMLURL
				return true, nil
			}
			return false, nil
		})
	return webURL, err
}

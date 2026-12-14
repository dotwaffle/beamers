package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
)

// defaultMaxBody bounds the size of one response page.
const defaultMaxBody = 32 << 20

// httpGitHub reads the GitHub REST API with net/http. It sends the token
// only to the API host. It never follows a redirect, so a 3xx answer is an
// error. It builds every URL from the API base URL, and it numbers the pages
// itself, so it ignores the Link header.
//
// Every decoder checks the shape of the response. A required field that is
// missing or null, and a collection that is missing or null, are errors. An
// explicit empty collection is valid. Fields that the gate does not read are
// ignored. This keeps an incomplete answer from reaching the gate as if it
// held no evidence.
type httpGitHub struct {
	base       *url.URL
	repository string
	token      string
	client     *http.Client
	maxBody    int64
	pagesLimit int
}

func newHTTPGitHub(base, repository, token string, client *http.Client) (*httpGitHub, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid GitHub API URL %q", base)
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &httpGitHub{base: u, repository: repository, token: token, client: &noRedirect, maxBody: defaultMaxBody, pagesLimit: pagesLimit}, nil
}

func (c *httpGitHub) repoURL(path string, query url.Values) string {
	u := *c.base
	u.Path = "/repos/" + c.repository + path
	u.RawQuery = query.Encode()
	return u.String()
}

// pageSize is the number of items that each request asks for. GitHub allows
// at most 100.
const pageSize = 100

// pagesLimit bounds the number of pages of one list. Reaching it is an error,
// so a list is never cut short without notice.
const pagesLimit = 100

// workflowRunPages is the number of full pages after which GitHub stops
// returning results of a filtered workflow run search: it returns at most
// 1,000 results and may answer a later page with an empty list. After this
// many full pages the gate cannot tell a complete list from a cut one, so it
// stops with an error.
const workflowRunPages = 10

// get requests one URL. Any status other than 200 is an error.
func (c *httpGitHub) get(ctx context.Context, target string) (body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %s", target, resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", target, err)
	}
	if int64(len(body)) > c.maxBody {
		return nil, fmt.Errorf("GET %s: response is too large", target)
	}
	return body, nil
}

// pages requests page 1, 2, and so on of a list, with pageSize items each.
// It stops at the first page that holds fewer items than a full page. The
// Link header plays no part. decode returns the number of items of a page.
// Reaching the page limit is an error.
func (c *httpGitHub) pages(ctx context.Context, path string, query url.Values, limit int, decode func(body []byte) (int, error)) error {
	for page := 1; page <= limit; page++ {
		q := url.Values{}
		maps.Copy(q, query)
		q.Set("per_page", strconv.Itoa(pageSize))
		q.Set("page", strconv.Itoa(page))
		target := c.repoURL(path, q)
		body, err := c.get(ctx, target)
		if err != nil {
			return err
		}
		count, err := decode(body)
		if err != nil {
			return fmt.Errorf("decode %s: %w", target, err)
		}
		if count < pageSize {
			return nil
		}
	}
	if limit == workflowRunPages {
		return fmt.Errorf("workflow run search reached the GitHub 1000-result cap: %s", path)
	}
	return fmt.Errorf("%s has more than %d pages", path, limit)
}

// wire types: pointers mark the fields that must be present and not null.

type wireIssue struct {
	State *string `json:"state"`
}

type wireComment struct {
	Body              *string `json:"body"`
	AuthorAssociation *string `json:"author_association"`
}

type wireRun struct {
	ID         *int64  `json:"id"`
	HeadSHA    *string `json:"head_sha"`
	Event      *string `json:"event"`
	Conclusion *string `json:"conclusion"`
}

type wireArtifact struct {
	Name    *string `json:"name"`
	Expired *bool   `json:"expired"`
}

func (c *httpGitHub) IssueState(ctx context.Context, issue int) (string, error) {
	target := c.repoURL("/issues/"+strconv.Itoa(issue), nil)
	body, err := c.get(ctx, target)
	if err != nil {
		return "", err
	}
	var decoded wireIssue
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "", fmt.Errorf("decode %s: %w", target, err)
	}
	if decoded.State == nil {
		return "", fmt.Errorf("decode %s: the issue has no state", target)
	}
	return *decoded.State, nil
}

func (c *httpGitHub) IssueComments(ctx context.Context, issue int) ([]Comment, error) {
	var all []Comment
	err := c.pages(ctx, "/issues/"+strconv.Itoa(issue)+"/comments", nil, c.pagesLimit, func(body []byte) (int, error) {
		var page []wireComment
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		if page == nil {
			return 0, errors.New("the page of comments is null")
		}
		for i, comment := range page {
			if comment.Body == nil || comment.AuthorAssociation == nil {
				return 0, fmt.Errorf("comment %d lacks body or author_association", i)
			}
			all = append(all, Comment{Body: *comment.Body, AuthorAssociation: *comment.AuthorAssociation})
		}
		return len(page), nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

func (c *httpGitHub) WorkflowRuns(ctx context.Context, workflow, headSHA, event string) ([]WorkflowRun, error) {
	var all []WorkflowRun
	query := url.Values{
		"head_sha": {headSHA},
		"status":   {"success"},
		"event":    {event},
	}
	err := c.pages(ctx, "/actions/workflows/"+url.PathEscape(workflow)+"/runs", query, min(c.pagesLimit, workflowRunPages), func(body []byte) (int, error) {
		var page struct {
			WorkflowRuns *[]wireRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		if page.WorkflowRuns == nil || *page.WorkflowRuns == nil {
			return 0, errors.New("workflow_runs is missing or null")
		}
		for i, run := range *page.WorkflowRuns {
			if run.ID == nil || run.HeadSHA == nil || run.Event == nil || run.Conclusion == nil {
				return 0, fmt.Errorf("run %d lacks id, head_sha, event, or conclusion", i)
			}
			all = append(all, WorkflowRun{ID: *run.ID, HeadSHA: *run.HeadSHA, Event: *run.Event, Conclusion: *run.Conclusion})
		}
		return len(*page.WorkflowRuns), nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

func (c *httpGitHub) RunArtifacts(ctx context.Context, runID int64) ([]Artifact, error) {
	var all []Artifact
	err := c.pages(ctx, "/actions/runs/"+strconv.FormatInt(runID, 10)+"/artifacts", nil, c.pagesLimit, func(body []byte) (int, error) {
		var page struct {
			Artifacts *[]wireArtifact `json:"artifacts"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return 0, err
		}
		if page.Artifacts == nil || *page.Artifacts == nil {
			return 0, errors.New("artifacts is missing or null")
		}
		for i, artifact := range *page.Artifacts {
			if artifact.Name == nil || artifact.Expired == nil {
				return 0, fmt.Errorf("artifact %d lacks name or expired", i)
			}
			all = append(all, Artifact{Name: *artifact.Name, Expired: *artifact.Expired})
		}
		return len(*page.Artifacts), nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

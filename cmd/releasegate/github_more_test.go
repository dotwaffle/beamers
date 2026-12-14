package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// api is a fake GitHub API with evidence for one certified commit. The first
// run of each workflow is configurable and the second is complete, so a gate
// that fell back after a bad answer for the first run would accept.
type api struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	routes map[string]string // Path to body. Status 200.
	hits   map[string]int
	custom map[string]http.HandlerFunc
}

const apiRepo = "/repos/dotwaffle/beamers"

func artifactsBody(runID int, names []string) string {
	var items []string
	for _, name := range names {
		items = append(items, fmt.Sprintf(`{"name":%q,"expired":false,"size_in_bytes":1}`, fmt.Sprintf("%s-%d", name, runID)))
	}
	return `{"total_count":1,"artifacts":[` + strings.Join(items, ",") + `]}`
}

func newAPI(t *testing.T, certified string) *api {
	t.Helper()
	a := &api{t: t, routes: map[string]string{}, hits: map[string]int{}, custom: map[string]http.HandlerFunc{}}
	run := func(id int, event string) string {
		return fmt.Sprintf(`{"id":%d,"head_sha":%q,"event":%q,"conclusion":"success","name":"x"}`, id, certified, event)
	}
	a.routes[apiRepo+"/issues/51"] = `{"state":"closed","title":"x"}`
	a.routes[apiRepo+"/issues/51/comments"] = fmt.Sprintf(`[{"body":"Certified commit: %s","author_association":"OWNER","id":1}]`, certified)
	a.routes[apiRepo+"/actions/workflows/browsers.yml/runs"] = `{"workflow_runs":[` + run(100, "push") + `,` + run(101, "push") + `]}`
	a.routes[apiRepo+"/actions/workflows/capacity.yml/runs"] = `{"workflow_runs":[` + run(200, "workflow_dispatch") + `,` + run(202, "workflow_dispatch") + `]}`
	a.routes[apiRepo+"/actions/runs/100/artifacts"] = artifactsBody(100, wantBrowserArtifacts)
	a.routes[apiRepo+"/actions/runs/101/artifacts"] = artifactsBody(101, wantBrowserArtifacts)
	a.routes[apiRepo+"/actions/runs/200/artifacts"] = artifactsBody(200, wantCapacityArtifacts)
	a.routes[apiRepo+"/actions/runs/202/artifacts"] = artifactsBody(202, wantCapacityArtifacts)
	a.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.hits[r.URL.Path]++
		a.mu.Unlock()
		if h, ok := a.custom[r.URL.Path]; ok {
			h(w, r)
			return
		}
		body, ok := a.routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		reply(w, body)
	}))
	t.Cleanup(a.server.Close)
	return a
}

func (a *api) client() *httpGitHub {
	a.t.Helper()
	c, err := newHTTPGitHub(a.server.URL, "dotwaffle/beamers", "secret", a.server.Client())
	if err != nil {
		a.t.Fatal(err)
	}
	return c
}

func (a *api) hitCount(path string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hits[path]
}

// The unmodified API fixture is accepted.
func TestAPIFixtureIsAccepted(t *testing.T) {
	r := newRepo(t)
	a := newAPI(t, r.head())
	result := accept(t, r, a.client())
	if result.BrowserRun != 100 || result.CapacityRun != 200 {
		t.Fatalf("runs = %d and %d", result.BrowserRun, result.CapacityRun)
	}
}

// A malformed answer must stop the gate. In each case the next run, or the
// next comment, is acceptable, so a gate that treated the bad answer as "no
// evidence" would accept.
func TestMalformedAnswersStopTheGate(t *testing.T) {
	browser100 := apiRepo + "/actions/runs/100/artifacts"
	capacity200 := apiRepo + "/actions/runs/200/artifacts"
	browserRuns := apiRepo + "/actions/workflows/browsers.yml/runs"
	comments := apiRepo + "/issues/51/comments"
	tests := []struct {
		name string
		path string
		body string
		want string
	}{
		{"artifacts object is empty", browser100, `{}`, "artifacts is missing or null"},
		{"artifacts is null", browser100, `{"artifacts":null}`, "artifacts is missing or null"},
		{"artifacts is not an array", browser100, `{"artifacts":{}}`, "decode"},
		{"expired is missing", browser100, `{"artifacts":[{"name":"browser-chromium-current-100"}]}`, "lacks name or expired"},
		{"expired is null", browser100, `{"artifacts":[{"name":"browser-chromium-current-100","expired":null}]}`, "lacks name or expired"},
		{"expired is a string", browser100, `{"artifacts":[{"name":"x","expired":"false"}]}`, "decode"},
		{"name is missing", browser100, `{"artifacts":[{"expired":false}]}`, "lacks name or expired"},
		{"name is null", browser100, `{"artifacts":[{"name":null,"expired":false}]}`, "lacks name or expired"},
		{"capacity expired is missing", capacity200, `{"artifacts":[{"name":"capacity-rated-200"}]}`, "lacks name or expired"},
		{"runs object is empty", browserRuns, `{}`, "workflow_runs is missing or null"},
		{"runs is null", browserRuns, `{"workflow_runs":null}`, "workflow_runs is missing or null"},
		{"run lacks id", browserRuns, `{"workflow_runs":[{"head_sha":"a","event":"push","conclusion":"success"}]}`, "lacks id"},
		{"run lacks conclusion", browserRuns, `{"workflow_runs":[{"id":1,"head_sha":"a","event":"push"}]}`, "lacks id"},
		{"run conclusion is null", browserRuns, `{"workflow_runs":[{"id":1,"head_sha":"a","event":"push","conclusion":null}]}`, "lacks id"},
		{"comments page is null", comments, `null`, "page of comments is null"},
		{"comments page is an object", comments, `{}`, "decode"},
		{"comment lacks association", comments, `[{"body":"Certified commit: x"}]`, "lacks body or author_association"},
		{"comment lacks body", comments, `[{"author_association":"OWNER"}]`, "lacks body or author_association"},
		{"comment body is null", comments, `[{"body":null,"author_association":"OWNER"}]`, "lacks body or author_association"},
		{"issue lacks state", apiRepo + "/issues/51", `{"title":"x"}`, "has no state"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			sha := r.head()
			a := newAPI(t, sha)
			a.routes[tc.path] = tc.body
			if tc.path == comments {
				// A valid certification follows the malformed comment.
				a.routes[tc.path] = strings.Replace(tc.body, "]", fmt.Sprintf(`,{"body":"Certified commit: %s","author_association":"OWNER"}]`, sha), 1)
				if tc.body == "null" || tc.body == "{}" {
					a.routes[tc.path] = tc.body
				}
			}
			refuse(t, r, a.client(), tc.want)
		})
	}
}

// An explicit empty array is valid, unknown fields are accepted, and the
// gate moves on to the next run.
func TestEmptyArtifactListMovesToTheNextRun(t *testing.T) {
	r := newRepo(t)
	a := newAPI(t, r.head())
	a.routes[apiRepo+"/actions/runs/100/artifacts"] = `{"total_count":0,"artifacts":[],"extra":{"a":1}}`
	if got := accept(t, r, a.client()).BrowserRun; got != 101 {
		t.Fatalf("browser run = %d", got)
	}
}

func TestExpiredArtifactMovesToTheNextRun(t *testing.T) {
	r := newRepo(t)
	a := newAPI(t, r.head())
	var items []string
	for i, name := range wantBrowserArtifacts {
		items = append(items, fmt.Sprintf(`{"name":"%s-100","expired":%v}`, name, i == 0))
	}
	a.routes[apiRepo+"/actions/runs/100/artifacts"] = `{"artifacts":[` + strings.Join(items, ",") + `]}`
	if got := accept(t, r, a.client()).BrowserRun; got != 101 {
		t.Fatalf("browser run = %d", got)
	}
}

// A redirect is an error, and the destination gets no request.
func TestRedirectsAreRefused(t *testing.T) {
	foreign := newAPI(t, strings.Repeat("a", 40))
	for _, tc := range []struct {
		name   string
		target func(a *api) string
		hits   func(a *api) int
	}{
		{"same host", func(a *api) string { return a.server.URL + apiRepo + "/issues/51-moved" }, func(a *api) int { return a.hitCount(apiRepo + "/issues/51-moved") }},
		{"foreign host", func(*api) string { return foreign.server.URL + apiRepo + "/issues/51" }, func(*api) int { return foreign.hitCount(apiRepo + "/issues/51") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			a := newAPI(t, r.head())
			a.routes[apiRepo+"/issues/51-moved"] = `{"state":"closed"}`
			a.custom[apiRepo+"/issues/51"] = func(w http.ResponseWriter, req *http.Request) {
				http.Redirect(w, req, tc.target(a), http.StatusFound)
			}
			refuse(t, r, a.client(), "status 302")
			if got := tc.hits(a); got != 0 {
				t.Fatalf("the redirect destination got %d requests", got)
			}
		})
	}
}

// pageServer serves lists in pages. sizes[n-1] is the number of items on page
// n; a later page is empty. A page in failing answers 502. It counts the
// requests and records the page numbers.
type pageServer struct {
	sizes   []int
	failing map[int]bool
	always  int // When positive, every page holds this many items.
	link    string
	bad     map[int]bool // Pages that answer malformed JSON.
	pages   []string
	// requests records the host, path and query without the page number.
	requests []string
	// seen counts the items served so far, to give each one an identity.
	seen   int
	server *httptest.Server
}

func newPageServer(t *testing.T) *pageServer {
	t.Helper()
	p := &pageServer{failing: map[int]bool{}, bad: map[int]bool{}}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("per_page") != "100" {
			t.Errorf("per_page = %q", q.Get("per_page"))
		}
		page, err := strconv.Atoi(q.Get("page"))
		if err != nil {
			t.Errorf("page = %q", q.Get("page"))
		}
		p.pages = append(p.pages, q.Get("page"))
		q.Del("page")
		p.requests = append(p.requests, r.Host+r.URL.Path+"?"+q.Encode())
		if p.bad[page] {
			reply(w, `[{"body":`)
			return
		}
		if p.failing[page] {
			w.WriteHeader(http.StatusBadGateway)
			reply(w, `[]`)
			return
		}
		n := p.always
		if n == 0 && page <= len(p.sizes) {
			n = p.sizes[page-1]
		}
		if p.link != "" {
			w.Header().Add("Link", p.link)
		}
		// Each item has its own identity, numbered in the order served.
		items := func(item string) string {
			var list []string
			for range n {
				p.seen++
				list = append(list, fmt.Sprintf(item, p.seen))
			}
			return strings.Join(list, ",")
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			reply(w, "["+items(`{"body":"item-%d","author_association":"OWNER"}`)+"]")
		case strings.HasSuffix(r.URL.Path, "/runs"):
			reply(w, `{"workflow_runs":[`+items(`{"id":%d,"head_sha":"a","event":"push","conclusion":"success"}`)+`]}`)
		default:
			reply(w, `{"artifacts":[`+items(`{"name":"item-%d","expired":false}`)+`]}`)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *pageServer) client(t *testing.T) *httpGitHub {
	t.Helper()
	c, err := newHTTPGitHub(p.server.URL, "dotwaffle/beamers", "secret", p.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// lists names the three paged calls. Each returns the number of items.
var lists = map[string]func(c *httpGitHub) (int, error){
	"comments": func(c *httpGitHub) (int, error) {
		items, err := c.IssueComments(context.Background(), 51)
		return len(items), err
	},
	"runs": func(c *httpGitHub) (int, error) {
		items, err := c.WorkflowRuns(context.Background(), "browsers.yml", "a", "push")
		return len(items), err
	},
	"artifacts": func(c *httpGitHub) (int, error) {
		items, err := c.RunArtifacts(context.Background(), 7)
		return len(items), err
	},
}

// listIDs names the three paged calls. Each returns the identity of every
// item, in order.
var listIDs = map[string]func(c *httpGitHub) ([]string, error){
	"comments": func(c *httpGitHub) ([]string, error) {
		items, err := c.IssueComments(context.Background(), 51)
		var ids []string
		for _, item := range items {
			ids = append(ids, item.Body)
		}
		return ids, err
	},
	"runs": func(c *httpGitHub) ([]string, error) {
		items, err := c.WorkflowRuns(context.Background(), "browsers.yml", "a", "push")
		var ids []string
		for _, item := range items {
			ids = append(ids, "item-"+strconv.FormatInt(item.ID, 10))
		}
		return ids, err
	},
	"artifacts": func(c *httpGitHub) ([]string, error) {
		items, err := c.RunArtifacts(context.Background(), 7)
		var ids []string
		for _, item := range items {
			ids = append(ids, item.Name)
		}
		return ids, err
	},
}

// The gate numbers the pages itself and stops at the first page that is not
// full.
func TestPaging(t *testing.T) {
	for name, list := range lists {
		for _, tc := range []struct {
			sizes []int
			want  int
			pages []string
		}{
			{[]int{0}, 0, []string{"1"}},
			{[]int{99}, 99, []string{"1"}},
			{[]int{100}, 100, []string{"1", "2"}}, // A full page, then an empty one.
			{[]int{100, 1}, 101, []string{"1", "2"}},
			{[]int{100, 100, 5}, 205, []string{"1", "2", "3"}},
		} {
			t.Run(fmt.Sprintf("%s %v", name, tc.sizes), func(t *testing.T) {
				p := newPageServer(t)
				p.sizes = tc.sizes
				got, err := list(p.client(t))
				if err != nil || got != tc.want {
					t.Fatalf("items = %d, %v", got, err)
				}
				if !slices.Equal(p.pages, tc.pages) {
					t.Fatalf("pages = %q, want %q", p.pages, tc.pages)
				}
			})
		}
	}
}

// A failure on page 2 after a valid page 1 is an error. The gate asked for
// page 2.
func TestSecondPageFailure(t *testing.T) {
	for name, list := range lists {
		t.Run(name, func(t *testing.T) {
			p := newPageServer(t)
			p.sizes = []int{100, 3}
			p.failing[2] = true
			_, err := list(p.client(t))
			if err == nil || !strings.Contains(err.Error(), "502") {
				t.Fatalf("err = %v", err)
			}
			if !slices.Equal(p.pages, []string{"1", "2"}) {
				t.Fatalf("pages = %q", p.pages)
			}
		})
	}
}

// Reaching the page limit is an error, not a short list.
func TestPageLimit(t *testing.T) {
	for name, list := range lists {
		t.Run(name, func(t *testing.T) {
			p := newPageServer(t)
			p.always = pageSize
			c := p.client(t)
			c.pagesLimit = 3
			_, err := list(c)
			if err == nil || !strings.Contains(err.Error(), "more than 3 pages") {
				t.Fatalf("err = %v", err)
			}
			if len(p.pages) != 3 {
				t.Fatalf("pages = %q", p.pages)
			}
		})
	}
	if pagesLimit != 100 {
		t.Fatalf("pagesLimit = %d", pagesLimit)
	}
}

// The Link header plays no part, whatever it says.
func TestLinkHeaderIsIgnored(t *testing.T) {
	for _, link := range []string{
		`<https://elsewhere.example/x?page=2>; rel="next"`,
		`</other?page=2>; rel="next"; anchor="/other"`,
		`<?page=2>; rel`,
		`junk`,
	} {
		t.Run(link, func(t *testing.T) {
			p := newPageServer(t)
			p.sizes = []int{2}
			p.link = link
			got, err := lists["comments"](p.client(t))
			if err != nil || got != 2 || len(p.pages) != 1 {
				t.Fatalf("items = %d, %v, pages = %q", got, err, p.pages)
			}
		})
	}
}

// The gate copies the client that the caller gives. It keeps the timeout and
// the transport, and it leaves the caller's own client as it was.
func TestCallerClientIsPreserved(t *testing.T) {
	called := false
	original := &http.Client{
		Timeout: 7 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			called = true
			return nil
		},
	}
	c, err := newHTTPGitHub("https://api.example", "o/r", "t", original)
	if err != nil {
		t.Fatal(err)
	}
	if c.client.Timeout != 7*time.Second {
		t.Fatalf("timeout = %v", c.client.Timeout)
	}
	if original.CheckRedirect == nil {
		t.Fatal("the caller's client lost its CheckRedirect")
	}
	if err := original.CheckRedirect(nil, nil); err != nil || !called {
		t.Fatalf("the caller's CheckRedirect changed: %v", err)
	}
	if err := c.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("redirect policy = %v", err)
	}
}

type failingCloseBody struct{ io.Reader }

func (failingCloseBody) Close() error { return errors.New("close failed") }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBodyCloseErrorIsAnError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       failingCloseBody{strings.NewReader(`{"state":"closed"}`)},
		}, nil
	})}
	c, err := newHTTPGitHub("https://api.example", "o/r", "t", client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.IssueState(context.Background(), 51); err == nil || !strings.Contains(err.Error(), "close failed") {
		t.Fatalf("err = %v", err)
	}
}

func TestBodySizeLimit(t *testing.T) {
	a := newAPI(t, strings.Repeat("a", 40))
	c := a.client()
	c.maxBody = int64(len(a.routes[apiRepo+"/issues/51"]))
	if _, err := c.IssueState(context.Background(), 51); err != nil {
		t.Fatalf("a body of exactly the limit failed: %v", err)
	}
	c.maxBody--
	if _, err := c.IssueState(context.Background(), 51); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}

func TestOnlyTheAPIHostGetsTheToken(t *testing.T) {
	a := newAPI(t, strings.Repeat("a", 40))
	var got string
	a.custom[apiRepo+"/issues/51"] = func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		reply(w, `{"state":"closed"}`)
	}
	if _, err := a.client().IssueState(context.Background(), 51); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer secret" {
		t.Fatalf("Authorization = %q", got)
	}
}

// A full first page with a misleading Link header: the gate asks for page 2
// at the same host, path and filters, and returns the items of both pages in
// the order served.
func TestFullPageWithMisleadingLink(t *testing.T) {
	for name, list := range listIDs {
		t.Run(name, func(t *testing.T) {
			p := newPageServer(t)
			p.sizes = []int{100, 3}
			p.link = `<https://elsewhere.example/other?page=9>; rel="last"`
			ids, err := list(p.client(t))
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != 103 {
				t.Fatalf("got %d items", len(ids))
			}
			for i, id := range ids {
				if want := "item-" + strconv.Itoa(i+1); id != want {
					t.Fatalf("item %d = %q, want %q", i, id, want)
				}
			}
			if len(p.requests) != 2 || p.requests[0] != p.requests[1] {
				t.Fatalf("requests = %q", p.requests)
			}
			if !strings.HasPrefix(p.requests[1], strings.TrimPrefix(p.server.URL, "http://")+"/repos/dotwaffle/beamers/") {
				t.Fatalf("request = %q", p.requests[1])
			}
			if name == "runs" && !strings.Contains(p.requests[1], "head_sha=a") {
				t.Fatalf("the filters were dropped: %q", p.requests[1])
			}
		})
	}
}

// Malformed JSON on page 2, after a valid full page 1, is an error.
func TestMalformedSecondPage(t *testing.T) {
	for name, list := range lists {
		t.Run(name, func(t *testing.T) {
			p := newPageServer(t)
			p.sizes = []int{100, 3}
			p.bad[2] = true
			if _, err := list(p.client(t)); err == nil || !strings.Contains(err.Error(), "decode") {
				t.Fatalf("err = %v", err)
			}
			if !slices.Equal(p.pages, []string{"1", "2"}) {
				t.Fatalf("pages = %q", p.pages)
			}
		})
	}
}

// GitHub returns at most 1000 results of a filtered workflow run search. Ten
// full pages are an error, and nine full pages and a short one are not.
func TestWorkflowRunSearchCap(t *testing.T) {
	runs := lists["runs"]
	t.Run("ten full pages", func(t *testing.T) {
		p := newPageServer(t)
		p.sizes = slices.Repeat([]int{100}, 10)
		_, err := runs(p.client(t))
		if err == nil || !strings.Contains(err.Error(), "1000-result cap") {
			t.Fatalf("err = %v", err)
		}
		if len(p.pages) != 10 {
			t.Fatalf("pages = %q", p.pages)
		}
	})
	t.Run("nine full pages and a short one", func(t *testing.T) {
		p := newPageServer(t)
		p.sizes = append(slices.Repeat([]int{100}, 9), 40)
		got, err := runs(p.client(t))
		if err != nil || got != 940 {
			t.Fatalf("items = %d, %v", got, err)
		}
	})
	t.Run("other lists have no such cap", func(t *testing.T) {
		p := newPageServer(t)
		p.sizes = append(slices.Repeat([]int{100}, 10), 1)
		got, err := lists["comments"](p.client(t))
		if err != nil || got != 1001 {
			t.Fatalf("items = %d, %v", got, err)
		}
	})
}

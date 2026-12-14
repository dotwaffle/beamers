package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *httpGitHub {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := newHTTPGitHub(server.URL, "dotwaffle/beamers", "secret", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestHTTPFailuresAreErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"status 500", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			reply(w, `[]`) // A valid body does not excuse the status.
		}},
		{"status 404", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			reply(w, `[]`)
		}},
		{"not JSON", func(w http.ResponseWriter, _ *http.Request) { reply(w, "<html>") }},
		{"wrong shape", func(w http.ResponseWriter, _ *http.Request) { reply(w, `{"message":"x"}`) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, tc.handler)
			if _, err := client.IssueComments(context.Background(), 51); err == nil {
				t.Fatal("comments call passed")
			}
		})
	}
}

func TestHTTPIssueRunsAndArtifacts(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/dotwaffle/beamers/issues/51":
			reply(w, `{"state":"closed"}`)
		case strings.HasSuffix(r.URL.Path, "/workflows/browsers.yml/runs"):
			q := r.URL.Query()
			if q.Get("head_sha") != "abc" || q.Get("status") != "success" || q.Get("event") != "push" {
				t.Errorf("query = %v", q)
			}
			reply(w, `{"workflow_runs":[{"id":7,"head_sha":"abc","event":"push","conclusion":"success"}]}`)
		case strings.HasSuffix(r.URL.Path, "/runs/7/artifacts"):
			reply(w, `{"artifacts":[{"name":"a-7","expired":true},{"name":"b-7","expired":false}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	if state, err := client.IssueState(ctx, 51); err != nil || state != "closed" {
		t.Fatalf("state = %q, %v", state, err)
	}
	runs, err := client.WorkflowRuns(ctx, "browsers.yml", "abc", "push")
	if err != nil || len(runs) != 1 || runs[0].ID != 7 || runs[0].Conclusion != "success" {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	artifacts, err := client.RunArtifacts(ctx, 7)
	if err != nil || len(artifacts) != 2 || !artifacts[0].Expired || artifacts[1].Expired {
		t.Fatalf("artifacts = %+v, %v", artifacts, err)
	}
}

func TestNewHTTPGitHubRejectsBadURL(t *testing.T) {
	if _, err := newHTTPGitHub("not a url", "r", "t", http.DefaultClient); err == nil {
		t.Fatal("bad URL accepted")
	}
}

// reply writes a response body. A failed write shows up as a client error.
func reply(w http.ResponseWriter, body string) {
	_, _ = io.WriteString(w, body)
}

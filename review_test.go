package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReviewCLI(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	repoGit(t, repo, "init", "-q")
	path := "logic code \u03bb.go"
	writeSource := func(expression string) {
		t.Helper()
		code := "package fixture\n\nfunc first(values []int) int {\n\treturn " + expression + "\n}\n"
		if err := os.WriteFile(filepath.Join(repo, path), []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
		repoGit(t, repo, "add", "--", path)
	}
	writeSource("len(values)")
	repoGit(t, repo, "commit", "-qm", "baseline")
	writeSource("values[0]")
	repoGit(t, repo, "commit", "-qm", "change")
	writeSource("55")

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := requests.Add(1)
		var req struct {
			Model    string           `json:"model"`
			Messages []message        `json:"messages"`
			Tools    []toolDefinition `json:"tools"`
		}
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/gateway/v1/chat/completions?version=1" || r.Header.Get("Authorization") != "" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "test-model" {
			t.Error("invalid completion request")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var calls []toolCall
		switch step {
		case 1:
			if len(req.Tools) != 4 || !strings.Contains(req.Messages[1].Content, path) || !strings.Contains(req.Messages[1].Content, "values[0]") {
				t.Error("agent did not receive the target commit diff and reviewable file")
			}
			calls = []toolCall{
				testCall(t, "find", "file_find", findArgs{Query: "logic"}),
				testCall(t, "read", "file_read", readArgs{Path: path, Start: 1, End: 5}),
			}
		case 2:
			find, read := req.Messages[3], req.Messages[4]
			if find.ToolCallID != "find" || !strings.Contains(find.Content, path) || read.ToolCallID != "read" ||
				!strings.Contains(read.Content, "4 | \treturn values[0]") {
				t.Errorf("unexpected context tool results: %+v %+v", find, read)
			}
			bug := finding{path, 4, "medium", "Empty input panics", "Indexing values[0] panics when values is empty."}
			falseAlarm := finding{path, 4, "low", "Function always returns zero", "Nonempty input allegedly returns zero for every value."}
			wrongLine := bug
			wrongLine.Line = 3
			calls = []toolCall{
				testCall(t, "wrong", "code_comment", wrongLine),
				testCall(t, "good", "code_comment", bug),
				testCall(t, "bad", "code_comment", falseAlarm),
			}
		case 3:
			if !strings.HasPrefix(req.Messages[6].Content, "Error:") || req.Messages[7].Content != "Finding recorded." || req.Messages[8].Content != "Finding recorded." {
				t.Error("finding validation did not reject only the invalid anchor")
			}
			calls = []toolCall{testCall(t, "done", "task_done", struct{}{})}
		case 4:
			if len(req.Messages) != 2 || len(req.Tools) != 1 || req.Tools[0].Function.Name != "filter_findings" ||
				!strings.Contains(req.Messages[1].Content, `"id":2`) || !strings.Contains(req.Messages[1].Content, "Function always returns zero") {
				t.Error("filter did not receive an independent request with indexed candidates")
			}
			calls = []toolCall{testCall(t, "filter", "filter_findings", map[string]any{"remove_ids": []int{2}})}
		default:
			t.Errorf("unexpected request %d", step)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		response := map[string]any{"choices": []map[string]any{{"finish_reason": "tool_calls", "message": message{Role: "assistant", ToolCalls: calls}}}}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	env := map[string]string{"LLM_BASE_URL": server.URL + "/gateway/v1/?version=1", "LLM_MODEL": "test-model"}
	if err := run(ctx, []string{"--repo", repo, "--base", "HEAD~1", "--head", "HEAD"}, &stdout, &stderr, func(key string) string { return env[key] }); err != nil {
		t.Fatal(err)
	}
	var result report
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 4 || stderr.Len() != 0 || len(result.ReviewedFiles) != 1 || result.ReviewedFiles[0] != path ||
		len(result.Findings) != 1 || result.Findings[0].Title != "Empty input panics" || result.FilteredCount != 1 || len(result.Warnings) != 0 {
		t.Fatalf("unexpected report: %s, stderr: %s", &stdout, &stderr)
	}
	workspace, err := collectContext(ctx, repo, "HEAD", "")
	if err != nil || !strings.Contains(workspace.patch, "+\treturn 55") {
		t.Fatalf("working tree diff missing staged change: %v, %v", workspace, err)
	}
	text, err := workspace.readFile(ctx, readArgs{Path: path, Start: 4, End: 4})
	if err != nil || text != "4 | \treturn 55\n" {
		t.Fatalf("working tree read got %q, %v", text, err)
	}
	if _, err := workspace.readFile(ctx, readArgs{Path: "../outside.go", Start: 1, End: 1}); err == nil {
		t.Fatal("outside path was allowed")
	}
}

func TestRemovalOnlyHunkHasSurvivingAnchors(t *testing.T) {
	patch := "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -8,3 +8,2 @@\n before\n-removed\n after\n"
	files, anchors := diffAnchors(patch, map[string]bool{"a": true})
	if len(files) != 1 || len(anchors["a"]) != 2 || !anchors["a"][8] || !anchors["a"][9] {
		t.Fatalf("unexpected removal anchors: %v", anchors)
	}
}

func TestFilterKeepsCandidatesWhenDecisionIsInvalid(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected completion path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing bearer token")
		}
		turn := message{Role: "assistant", ToolCalls: []toolCall{testCall(t, "filter", "filter_findings", map[string]any{"remove_ids": []int{1, 999}})}}
		if err := json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": turn}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := newChatClient(server.URL, "test-key", "test-model")
	if err != nil {
		t.Fatal(err)
	}
	result, err := filterReview(context.Background(), client, "patch", report{Findings: []finding{{Title: "Bug"}}})
	if err != nil || len(result.Findings) != 1 || result.FilteredCount != 0 || len(result.Warnings) != 1 {
		t.Fatalf("candidate was not retained with a warning: %+v, %v", result, err)
	}
}

func testCall(t *testing.T, id, name string, args any) toolCall {
	t.Helper()
	call := toolCall{ID: id, Type: "function"}
	call.Function.Name = name
	encoded, err := jsonContent(args)
	if err != nil {
		t.Error(err)
	}
	call.Function.Arguments = encoded
	return call
}

func repoGit(t *testing.T, repo string, args ...string) {
	t.Helper()
	options := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=.git/no-hooks", "-c", "core.autocrlf=false"}
	cmd := exec.Command("git", append(options, args...)...)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

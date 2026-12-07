package remotehelper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testImportRef = "refs/mediawiki/origin/master"

func reconcileGitFixture(t *testing.T, remoteURL string) (string, func(...string) string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "master")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	run("remote", "add", "origin", "mediawiki::"+remoteURL)
	run("config", "remote.origin.mwLogin", "test-reader")
	run("config", "remote.origin.mwPassword", "fake-password")
	run("config", "remote.origin.namespaces", "(Main) Project")
	for path, content := range map[string]string{
		"Moved.mw": "old move", "Removed.mw": "old deletion", "Present.mw": "known",
		"Other:Redirect.mw": "#REDIRECT [[Present]]", "local.txt": "keep",
		"sub/Other.mw": "keep nested",
	} {
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", ".")
	run("commit", "-m", "Import baseline")
	base := run("rev-parse", "HEAD")
	run("update-ref", testImportRef, base)
	run("update-ref", "refs/remotes/origin/master", base)
	run("notes", "--ref=origin/mediawiki", "add", "-m", "mediawiki_revision: 42", base)

	old := gitExecWithStdin
	gitExecWithStdin = func(input string, args ...string) (string, string, error) {
		return gitExecWithStdinImpl(input, append([]string{"-C", dir}, args...)...)
	}
	t.Cleanup(func() { gitExecWithStdin = old })
	return dir, run
}

func reconcileWikiFixture(t *testing.T, failure string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == "POST" && r.FormValue("action") == "login" {
			if r.FormValue("lgtoken") != "fake-token" || r.FormValue("lgname") != "test-reader" {
				t.Errorf("unexpected login fields")
			}
			http.SetCookie(w, &http.Cookie{Name: "test-session", Value: "yes", Path: "/"})
			fmt.Fprint(w, `{"login":{"result":"Success"}}`)
			return
		}
		if r.Method != "GET" || q.Get("action") != "query" {
			t.Errorf("unexpected Wiki request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if q.Get("meta") == "tokens" {
			fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"fake-token"}}}`)
			return
		}
		if _, err := r.Cookie("test-session"); err != nil {
			t.Error("missing authenticated Wiki session")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case q.Get("meta") == "siteinfo":
			fmt.Fprint(w, `{"query":{"namespaces":{"4":{"id":4,"name":"Project","canonical":"Project"}}}}`)
		case q.Get("list") == "allpages":
			switch q.Get("apnamespace") {
			case "0":
				if q.Get("apcontinue") == "" {
					fmt.Fprint(w, `{"continue":{"continue":"-||","apcontinue":"next"},"query":{"allpages":[{"pageid":7,"title":"Present"}]}}`)
				} else {
					if q.Get("continue") != "-||" {
						t.Error("missing generic continuation")
					}
					if failure == "inventory" {
						fmt.Fprint(w, `{"error":{"code":"readapidenied"}}`)
						return
					}
					fmt.Fprint(w, `{"batchcomplete":true,"query":{"allpages":[{"pageid":8,"title":"移動先/Page"}]}}`)
				}
			case "4":
				fmt.Fprint(w, `{"query":{"allpages":[{"pageid":11,"title":"Project:Empty"}]}}`)
			case "6":
				fmt.Fprint(w, `{"query":{"allpages":[]}}`)
			default:
				t.Errorf("unexpected namespace: %s", q.Get("apnamespace"))
				w.WriteHeader(http.StatusBadRequest)
			}
		case q.Get("prop") == "revisions":
			if failure == "content" {
				fmt.Fprint(w, `{"query":{"pages":[{"title":"移動先/Page","missing":true}]}}`)
				return
			}
			fmt.Fprint(w, `{"query":{"pages":[{"title":"移動先/Page","pageid":8,"revisions":[{"slots":{"main":{"content":"moved content"}}}]},{"title":"Project:Empty","pageid":11,"revisions":[{"slots":{"main":{"content":""}}}]}]}}`)
		case q.Get("prop") == "info":
			if q.Has("redirects") {
				t.Error("redirect following would make absence checks unsafe")
			}
			pages := make([]map[string]interface{}, 0)
			for _, title := range strings.Split(q.Get("titles"), "|") {
				switch title {
				case "Moved", "Removed":
					if failure == "absence" && title == "Moved" {
						continue
					}
					pages = append(pages, map[string]interface{}{"title": title, "missing": true})
				case "Other:Redirect":
					pages = append(pages, map[string]interface{}{"title": title, "pageid": 10, "redirect": true})
				default:
					t.Errorf("unexpected title lookup: %s", title)
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]interface{}{"query": map[string]interface{}{"pages": pages}}); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected query: %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestReconcileDryRunApplyAndResume(t *testing.T) {
	server := reconcileWikiFixture(t, "")
	dir, git := reconcileGitFixture(t, server.URL)
	base := git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "local.txt"), []byte("dirty"), 0644); err != nil {
		t.Fatal(err)
	}
	worktree := git("status", "--porcelain")
	var out bytes.Buffer
	if err := reconcileWiki(&out, io.Discard, "origin", false); err != nil {
		t.Fatal(err)
	}
	want := "A Project:Empty.mw\nA 移動先%2FPage.mw\nD Moved.mw\nD Removed.mw\n2 additions, 2 removals\n"
	if !strings.HasPrefix(out.String(), want) || !strings.Contains(out.String(), "Dry run") {
		t.Fatalf("unexpected plan:\n%s", out.String())
	}
	if got := git("rev-parse", testImportRef); got != base {
		t.Fatalf("dry-run changed ref to %s", got)
	}
	out.Reset()
	if err := reconcileWiki(&out, io.Discard, "origin", true); err != nil {
		t.Fatal(err)
	}
	tip := git("rev-parse", testImportRef)
	if tip == base || git("rev-parse", tip+"^") != base || git("rev-parse", reconcileRef("origin")) != tip {
		t.Fatal("expected one reconcile commit on import ref and marker")
	}
	if git("rev-parse", "HEAD") != base || git("rev-parse", "refs/remotes/origin/master") != base ||
		git("status", "--porcelain") != worktree {
		t.Fatal("reconcile changed the user branch, remote-tracking ref or worktree")
	}
	diff := git("-c", "core.quotepath=false", "diff-tree", "--no-commit-id", "--name-status", "--no-renames", "-r", base, tip)
	if diff != "D\tMoved.mw\nA\tProject:Empty.mw\nD\tRemoved.mw\nA\t移動先%2FPage.mw" {
		t.Fatalf("unexpected tree changes:\n%s", diff)
	}
	if git("show", tip+":移動先%2FPage.mw") != "moved content" ||
		git("show", tip+":Project:Empty.mw") != "" {
		t.Fatal("reconcile committed incorrect new page content")
	}
	if rev, err := getLastLocalRevision("origin"); err != nil || rev != 42 {
		t.Fatalf("checkpoint = %d, %v; want 42", rev, err)
	}
	oldRemoteRev, oldCollect, oldImport := getLastGlobalRemoteRevFunc, collectTrackedPagesFunc, importRevidsFunc
	t.Cleanup(func() {
		getLastGlobalRemoteRevFunc, collectTrackedPagesFunc, importRevidsFunc = oldRemoteRev, oldCollect, oldImport
	})
	getLastGlobalRemoteRevFunc = func(*http.Client, string) (int, error) { return 43, nil }
	collectTrackedPagesFunc = func(*http.Client, string, []string, []string, []string) (map[string]bool, error) {
		return map[string]bool{"Present": true}, nil
	}
	var imported bool
	importRevidsFunc = func(w, ew io.Writer, remote, api string, hc *http.Client, revisions []int, tracked map[string]bool, from int) error {
		imported = true
		if from != 43 || len(revisions) != 1 || revisions[0] != 43 {
			t.Fatalf("unexpected next fetch range: %d, %v", from, revisions)
		}
		return nil
	}
	if err := doImport(io.Discard, io.Discard, "origin", server.URL+"/api.php", server.URL, nil); err != nil || !imported {
		t.Fatalf("next fetch did not resume incrementally: %v", err)
	}

	out.Reset()
	if err := reconcileWiki(&out, io.Discard, "origin", true); err != nil ||
		!strings.Contains(out.String(), "0 additions, 0 removals") || git("rev-parse", testImportRef) != tip {
		t.Fatalf("reapply was not a no-op: %v; %s", err, out.String())
	}
	out.Reset()
	if err := doPush(&out, io.Discard, "origin", server.URL+"/api.php", server.URL, []string{"refs/heads/master:refs/heads/master"}); err != nil ||
		!strings.Contains(out.String(), "error refs/heads/master fetch and integrate") {
		t.Fatalf("stale push was not rejected: %v; %s", err, out.String())
	}
	if err := checkReconciledPushBase("origin", tip, tip); err != nil {
		t.Fatalf("reconciled tip was rejected: %v", err)
	}
}

func TestReconcileAPIErrorLeavesRefsUnchanged(t *testing.T) {
	for _, failure := range []string{"inventory", "content", "absence"} {
		t.Run(failure, func(t *testing.T) {
			server := reconcileWikiFixture(t, failure)
			_, git := reconcileGitFixture(t, server.URL)
			before := git("show-ref")
			var out bytes.Buffer
			if err := reconcileWiki(&out, io.Discard, "origin", true); err == nil {
				t.Fatalf("expected error for incomplete %s response", failure)
			}
			if after := git("show-ref"); after != before || out.Len() != 0 {
				t.Fatalf("incomplete response changed refs or emitted a plan: %s", out.String())
			}
		})
	}
}

func TestReconcileRefUpdateRequiresUnchangedBase(t *testing.T) {
	_, git := reconcileGitFixture(t, "http://localhost")
	base := git("rev-parse", testImportRef)
	entries, err := readWikiTree(base)
	if err != nil {
		t.Fatal(err)
	}
	git("commit", "--allow-empty", "-m", "Concurrent update")
	other := git("rev-parse", "HEAD")
	git("update-ref", testImportRef, other)
	if _, err := applyReconcile(base, testImportRef, reconcileRef("origin"), "", 42, entries, reconcilePlan{Remove: []string{"Moved.mw"}}); err == nil {
		t.Fatal("stale plan unexpectedly applied")
	}
	if git("rev-parse", testImportRef) != other || git("for-each-ref", reconcileRef("origin")) != "" {
		t.Fatal("failed transaction changed refs")
	}
}

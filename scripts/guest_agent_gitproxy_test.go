package scripts_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A FETCH OF github.com REACHES THE NODE PAST THE JOB'S PROXY (#2686), which would read the
// cache token and the GitHub credential it carries. Real git runs on the configuration the
// agent writes, with the proxy named as a job may name it; and a fetch from anywhere else
// proves that git does take it.
func TestAGitHubFetchReachesTheNodePastTheJobsProxy(t *testing.T) {
	t.Parallel()

	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed on this build host")
	}

	for name, named := range map[string]func(proxy string) []string{
		"by the environment": func(proxy string) []string { return []string{"http_proxy=" + proxy} },
		"by every protocol":  func(proxy string) []string { return []string{"ALL_PROXY=" + proxy} },
		"by git's own setting": func(proxy string) []string {
			return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.proxy", "GIT_CONFIG_VALUE_0=" + proxy}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu             sync.Mutex
				proxied, asked []string
			)

			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				proxied = append(proxied, r.Host+r.URL.Path)

				http.NotFound(w, r)
			}))
			defer proxy.Close()

			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				user, password, given := r.BasicAuth()
				asked = append(asked, r.URL.Path+" "+user+" "+password)

				if !given {
					w.Header().Set("WWW-Authenticate", `Basic realm="node"`)
					http.Error(w, "who asks", http.StatusUnauthorized)

					return
				}

				http.NotFound(w, r)
			}))
			defer node.Close()

			// ANOTHER PORT OF THE SAME HOST, which git reaches only through the proxy.
			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("git asked %s%s with no proxy", r.Host, r.URL.Path)
				http.NotFound(w, r)
			}))
			defer elsewhere.Close()

			dir := t.TempDir()

			billet := filepath.Join(dir, "billet")
			if err := forkSafeWriteFile(billet,
				[]byte("#!/bin/sh\n[ \"$3\" = get ] || exit 0\nprintf 'username=cache\\npassword=github\\n'\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			gitconfig := filepath.Join(dir, "gitconfig")
			script := strings.Join([]string{
				"set -euo pipefail",
				"cache_endpoint=" + shellQuote(node.URL),
				"cache_token=token",
				"guest_caches=git",
				"GUEST_BILLET=" + shellQuote(billet),
				"JOB_BILLET=" + shellQuote(billet),
				"BAZELRC_FILE=" + shellQuote(filepath.Join(dir, "bazelrc")),
				"GITCONFIG_FILE=" + shellQuote(gitconfig),
				"runner_env=()",
				agentBlock(t, "BILLET_GUEST_CACHES"),
			}, "\n")
			if out, err := exec.CommandContext(t.Context(), "bash", "-c", script).CombinedOutput(); err != nil {
				t.Fatalf("the build-cache block failed: %v\n%s", err, out)
			}

			env := append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
				key, _, _ := strings.Cut(strings.ToUpper(kv), "=")

				return strings.HasPrefix(key, "GIT_") || strings.HasSuffix(key, "_PROXY")
				// HTTPS GOES TO THE PROXY IN EVERY CASE, so a fetch the rewrite missed is refused
				// there and never leaves this host.
			}), append(named(proxy.URL), "https_proxy="+proxy.URL, "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+gitconfig,
				"GIT_TERMINAL_PROMPT=0")...)

			// NEITHER REPOSITORY IS THERE, so each fails, and what was asked is the answer.
			for _, repository := range []string{"https://github.com/o/r", elsewhere.URL + "/control"} {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				cmd := exec.CommandContext(ctx, git, "ls-remote", repository)
				cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
				out, err := cmd.CombinedOutput()

				cancel()

				if err == nil {
					t.Fatalf("ls-remote %s found a repository: %s", repository, out)
				}
			}

			mu.Lock()
			defer mu.Unlock()

			if !slices.Equal(proxied, []string{elsewhere.Listener.Addr().String() + "/control/info/refs"}) {
				t.Errorf("the proxy was asked for %q, want the control fetch alone", proxied)
			}

			const refs = "/v1/git/github.com/o/r/info/refs"
			if want := []string{refs + "  ", refs + " cache github"}; !slices.Equal(asked, want) {
				t.Errorf("the node was asked %q, want %q", asked, want)
			}
		})
	}
}

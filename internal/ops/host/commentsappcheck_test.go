package host

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// withCommentsApp adds a comments App (id 999) to the fixture's github block, its key written unless
// missing is set.
func withCommentsApp(t *testing.T, cfgPath string, missing bool) string {
	t.Helper()

	keyPath := filepath.Join(filepath.Dir(cfgPath), "comments-app-private-key.pem")
	if !missing {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(body), "tiers:\n", "  comments_app:\n    app_id: 999\n"+
		"    installation_id: 1000\n    private_key_path: "+keyPath+"\ntiers:\n", 1)
	if edited == string(body) {
		t.Fatal("the fixture has no tiers block to add the comments App before")
	}
	if err := os.WriteFile(cfgPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfgPath
}

// THE CHECK PROVES A TARGET'S COMMENTS APP (#519) with the three answers a workspaces App's has, and the
// runner App's verdict stays its own.
func TestTheCheckProvesEachTargetsCommentsApp(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")

	for _, tc := range []struct {
		name       string
		missingKey bool
		comments   http.HandlerFunc
		want       string
		fails      bool
	}{
		{name: "an exact installation is verified", want: "comments    verified: installation 1000",
			comments: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"id": 1000, "permissions": {"metadata": "read", "pull_requests": "write"}}`)
			}},
		{name: "contents fails the check", want: "comments    FAILED", fails: true,
			comments: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"id": 1000, "permissions": {"metadata": "read", "pull_requests": "write",
					"contents": "read"}}`)
			}},
		{name: "an unreachable GitHub is said and decides nothing", want: "comments    UNVERIFIED",
			comments: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }},
		{name: "a missing key is said and stops no runner", missingKey: true, want: "comments    key missing at",
			comments: func(w http.ResponseWriter, _ *http.Request) {
				t.Error("GitHub was asked about a comments App whose key is missing")
				w.WriteHeader(http.StatusInternalServerError)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := withCommentsApp(t, checkConfigFixture(t), tc.missingKey)
			pointGitHubAt(t, func(w http.ResponseWriter, r *http.Request) {
				if issuer(r) == "999" {
					tc.comments(w, r)

					return
				}
				exactInstallation(w, r)
			})

			var (
				report checkReport
				err    error
			)

			out := capture(t, func() {
				report, err = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
			})
			if (err != nil) != tc.fails {
				t.Fatalf("the check returned %v, want failure %v:\n%s", err, tc.fails, out)
			}
			if tc.fails && !strings.Contains(err.Error(), "comments App") {
				t.Errorf("the check's error does not name the comments App: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the check does not say %q:\n%s", tc.want, out)
			}
			if report.github != githubVerified {
				t.Errorf("the runner App's verdict is %s, want verified:\n%s", report.github, out)
			}
		})
	}
}

// A COMMENTS APP'S KEY THAT IS THE RUNNER APP'S FILE THROUGH A LINK FAILS THE CHECK (#2015), naming both fields.
func TestTheCheckFailsTwoAppsSharingAKeyFileThroughALink(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := withCommentsApp(t, checkConfigFixture(t), true)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := cfg.GitHubTarget(config.DefaultTargetName)
	comments, _ := cfg.CommentsAppOf(config.DefaultTargetName)
	if err := os.Symlink(runner.PrivateKeyPath, comments.PrivateKeyPath); err != nil {
		t.Fatal(err)
	}

	var checkErr error
	out := capture(t, func() {
		_, checkErr = runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath})
	})
	if checkErr == nil || !strings.Contains(checkErr.Error(), "github.private_key_path and github.comments_app.private_key_path are one file") ||
		!strings.Contains(out, "key files   FAILED") {
		t.Errorf("a key shared through a link: %v\n%s", checkErr, out)
	}
}

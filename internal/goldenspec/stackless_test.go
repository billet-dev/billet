package goldenspec

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// theApplicationEncoded is theApplication's canonical encoding as every billet before #1588
// wrote it: what a golden built from it records, and what its guest and its workspaces read
// back. A declaration of commands alone changes no field, so this stays byte for byte.
const theApplicationEncoded = `{"version":1,"compose":{"files":["docker-compose.yml","docker-compose.dev-db.yml"],` +
	`"project":"app","profiles":["dev"],"env_file":".env.workspace"},"build":{"warm_up":["bin/golden-warm-up",` +
	`"--seed"],"timeout":1800000000000,"egress":["registry.npmjs.org","proxy.golang.org"]},"start":{"argv":` +
	`["bin/stack","up"],"timeout":900000000000},"services":{"api":{"class":"checkout","health":{"kind":"http",` +
	`"url":"http://localhost:3000/healthz"}},"aws":{"class":"warm","health":{"kind":"http",` +
	`"url":"http://127.0.0.1:4566/_localstack/health"}},"migrate":{"class":"checkout","health":{"kind":"exited"}},` +
	`"postgres":{"class":"warm","health":{"kind":"compose"}},"valkey":{"class":"warm","health":{"kind":"tcp",` +
	`"port":6379},"keep_process":true},"worker":{"class":"checkout","health":{"kind":"none"}}},"network":` +
	`{"egress":["registry.npmjs.org"],"preview_ports":[3000,3001,3002]}}`

// AN EXISTING DECLARATION ENCODES AS IT ALWAYS DID, and a golden's recorded encoding reads
// back as those exact bytes (#1588 changes no field).
func TestAnExistingDeclarationEncodesByteForByte(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	if string(enc) != theApplicationEncoded {
		t.Fatalf("the encoding moved:\n got %s\nwant %s", enc, theApplicationEncoded)
	}

	back, err := Decode([]byte(theApplicationEncoded))
	if err != nil {
		t.Fatalf("a recorded golden's encoding does not read back: %v", err)
	}

	if back.Stackless() {
		t.Fatal("a declaration with a stack reads back as stackless")
	}
}

// theCommands is a declaration of commands alone (#1588): no stack, a warm-up and a start.
const theCommands = `version: 1
build:
  warm_up: [npm, ci]
  timeout: 10m
start:
  argv: [npm, run, dev]
`

// A DECLARATION OF COMMANDS ALONE IS VALID, reads as written, and its encoding reads back as
// itself.
func TestADeclarationOfCommandsAloneReads(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(theCommands))
	if err != nil {
		t.Fatalf("a declaration of commands alone is refused: %v", err)
	}

	if !s.Stackless() {
		t.Fatal("a declaration naming no compose file and no service is not stackless")
	}

	if !slices.Equal(s.Build.WarmUp, []string{"npm", "ci"}) || s.Build.Timeout != 10*time.Minute ||
		!slices.Equal(s.Start.Argv, []string{"npm", "run", "dev"}) {
		t.Fatalf("read %+v %+v", s.Build, s.Start)
	}

	enc, err := s.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	back, err := Decode(enc)
	if err != nil {
		t.Fatalf("its encoding does not read back: %v", err)
	}

	again, err := back.Encode()
	if err != nil || !bytes.Equal(again, enc) {
		t.Fatalf("its encoding is not canonical: %s against %s (%v)", again, enc, err)
	}

	if !back.Stackless() {
		t.Fatal("read back, it names a stack")
	}
}

// A STACK IS WHOLE OR ABSENT: compose files with no service classed, a service classed with no
// compose file, or a project, a profile or an env file with no compose file, each refused by
// its rule.
func TestAHalfStackIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ declaration, words string }{
		"services and no compose file": {theCommands + "services:\n  db: {class: warm, health: compose}\n",
			"names no compose file, and services classes 1"},
		"compose files and no service": {theCommands + "compose:\n  files: [docker-compose.yml]\n  project: app\n",
			"classes no service"},
		"a project and no compose file": {theCommands + "compose:\n  project: app\n",
			"describe a stack, and compose.files names none"},
		"an env file and no compose file": {theCommands + "compose:\n  env_file: .env\n",
			"describe a stack, and compose.files names none"},
		"a profile and no compose file": {theCommands + "compose:\n  profiles: [dev]\n",
			"describe a stack, and compose.files names none"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tc.declaration))
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.words) {
				t.Fatalf("got %v, want a refusal saying %q", err, tc.words)
			}
		})
	}
}

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// TestRequireNonRoot pins the guard itself.
func TestRequireNonRoot(t *testing.T) {
	restore := currentUID
	defer func() { currentUID = restore }()

	currentUID = func() int { return 1000 }
	if err := requireNonRoot(); err != nil {
		t.Fatalf("a normal user was refused: %v", err)
	}

	currentUID = func() int { return 0 }
	if err := requireNonRoot(); err == nil {
		t.Fatal("root was allowed to run a state-mutating command")
	}
}

// TestRootCheckDoesNotBlockReadOnlyCommands is the L12 regression: the check
// used to run in main() before cobra, so `sudo mcwsd version` exited 1 and
// `sudo mcwsd token` could not be used to mint a token for the daemon's user.
func TestRootCheckDoesNotBlockReadOnlyCommands(t *testing.T) {
	restore := currentUID
	defer func() { currentUID = restore }()
	currentUID = func() int { return 0 }

	version := newVersionCmd()
	if version.RunE != nil {
		t.Fatal("the version command grew a RunE; re-check that it does not call requireNonRoot")
	}
	// Run must not fail (or call os.Exit) as root.
	version.Run(version, nil)

	token := newTokenCmd()
	var out bytes.Buffer
	token.SetOut(&out)
	if err := token.RunE(token, nil); err != nil {
		t.Fatalf("token refused to run as root: %v", err)
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Fatal("token printed nothing")
	}
}

// TestStateMutatingCommandsRefuseRoot checks the guard is actually wired into
// the commands that create or destroy workspaces.
func TestStateMutatingCommandsRefuseRoot(t *testing.T) {
	restore := currentUID
	defer func() { currentUID = restore }()
	currentUID = func() int { return 0 }

	cleanup := newCleanupCmd()
	if err := cleanup.RunE(cleanup, nil); err == nil {
		t.Fatal("cleanup ran as root")
	}
	daemon := newDaemonCmd()
	if err := daemon.RunE(daemon, nil); err == nil {
		t.Fatal("the daemon ran as root")
	}
}

// TestGeneratedTokenIsAnnouncedNotLogged is the L5 regression. The generated
// loopback token used to be written to the log with UnsanitizedInfo, which
// deliberately bypasses redaction: it landed in a rotated, retained, often
// shipped-off-host file. It is now printed once to the operator's stream.
func TestGeneratedTokenIsAnnouncedNotLogged(t *testing.T) {
	const token = "tok-abc123"
	var out bytes.Buffer
	announceGeneratedToken(&out, token)

	banner := out.String()
	if !strings.Contains(banner, token) {
		t.Fatalf("the banner does not contain the token: %q", banner)
	}
	if !strings.Contains(banner, "MCWSD_TOKEN") {
		t.Fatalf("the banner does not say how to set a stable token: %q", banner)
	}

	// The old sink's event name must not come back.
	body, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if strings.Contains(string(body), "generated_token") {
		t.Fatal("the generated token is being logged again (found the generated_token log event)")
	}
}

// TestCacheFlagsAreDocumentedAsReserved covers L8: dependency caching is not
// implemented, so the flags are accepted (removing them would break existing
// service units) but must say so rather than look functional.
func TestCacheFlagsAreDocumentedAsReserved(t *testing.T) {
	daemon := newDaemonCmd()
	for _, name := range []string{"cache-dir", "max-cache-gb"} {
		flag := daemon.Flags().Lookup(name)
		if flag == nil {
			t.Fatalf("--%s was removed; existing service units pass it", name)
		}
		if !strings.Contains(flag.Usage, "Reserved") {
			t.Fatalf("--%s usage %q does not mark it as reserved", name, flag.Usage)
		}
	}
}

// TestRootCheckIsNotInMain guards the actual L12 bug, which was positional:
// `if isRoot() { os.Exit(1) }` sat in main() before root.Execute(), so no
// subcommand — not even `version` — could run as root. A unit test cannot call
// main(), so this pins the shape of the fix instead: the only caller of isRoot
// is requireNonRoot, which the state-mutating commands call from their RunE.
func TestRootCheckIsNotInMain(t *testing.T) {
	body, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	mainBody := funcBody(t, string(body), "func main() {")
	if strings.Contains(mainBody, "isRoot") {
		t.Fatal("main() consults isRoot(); the guard belongs in the RunE of the commands that touch state, or `mcwsd version` cannot run as root")
	}
}

// funcBody returns the source of one top-level function.
func funcBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	if start < 0 {
		t.Fatalf("%q not found", signature)
	}
	rest := src[start+len(signature):]
	if end := strings.Index(rest, "\nfunc "); end >= 0 {
		return rest[:end]
	}
	return rest
}

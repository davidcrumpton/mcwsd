package script

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestZonesWriteFileLandsOnTheRequestedPath drives core's real WriteFile and
// ReadFile through the deployed zones.js and a fake zlogin(1), and asserts the
// command the plugin builds for the host.
//
// zlogin re-parses its argv through the zone's shell, so the plugin cannot pass
// core's write command (a temp-file-and-rename script whose last argument is the
// file mode) straight through; it streams the content through tee(1) instead.
// That made the destination path the one piece of information the plugin could
// not read off the argv, and taking it from "the last argv element" wrote every
// file to a file literally named "0" in the zone's home directory — while the
// API happily answered 204 and a read-back then failed with ENOENT. This test
// pins the destination to opts.path so that cannot regress silently again.
func TestZonesWriteFileLandsOnTheRequestedPath(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "zlogin.record")
	// Record argv and stdin in one file, one "ARG:" line per argument followed
	// by the stdin payload, so the test can assert on both.
	writeScript(t, filepath.Join(bin, "zlogin"), "#!/bin/sh\n{ for a in \"$@\"; do printf 'ARG:%s\\n' \"$a\"; done; printf -- '---\\n'; cat; } > "+record+"\nexit 0\n")
	writeScript(t, filepath.Join(bin, "mkdir"), "#!/bin/sh\nexit 0\n")
	writeScript(t, filepath.Join(bin, "tee"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := deployedPlugin(t, "zones")
	if err := r.bindTransportOptions(map[string]interface{}{"zones-escalation": ""}); err != nil {
		t.Fatalf("bind options: %v", err)
	}
	tr := r.newTransport("wsd-ac-1", map[string]interface{}{"native_id": "wsd-ac-1"})

	target := "/workspace/repo/roundtrip.txt"
	if err := tr.WriteFile(t.Context(), target, []byte("status: draft\n"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read zlogin record: %v", err)
	}
	got := string(raw)
	wantArgv := "ARG:wsd-ac-1\nARG:tee\nARG:" + target + "\n"
	if !strings.HasPrefix(got, wantArgv) {
		t.Fatalf("zlogin argv = %q, want prefix %q", got, wantArgv)
	}
	if !strings.HasSuffix(got, "---\nstatus: draft\n") {
		t.Fatalf("stdin payload = %q, want the file content", got)
	}

	// The read side goes through `sh -s`, where the path is a quoted positional
	// argument, so it must name the same file.
	if _, err := tr.ReadFile(t.Context(), target); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw, err = os.ReadFile(record)
	if err != nil {
		t.Fatalf("read zlogin record: %v", err)
	}
	got = string(raw)
	wantReadArgv := "ARG:wsd-ac-1\nARG:sh\nARG:-s\n"
	if !strings.HasPrefix(got, wantReadArgv) {
		t.Fatalf("zlogin argv = %q, want prefix %q", got, wantReadArgv)
	}
	if !strings.Contains(got, `"$1"`) || !strings.Contains(got, " "+target) {
		t.Fatalf("read payload = %q, want a read of %q through $1", got, target)
	}
}

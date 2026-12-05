package script

import (
	"strings"
	"testing"
)

// The extraction argv must stay free of long options. OpenBSD's base tar has
// none at all: `tar -xf - --no-same-owner -C dir` answers "tar: unknown option
// -- -" and exits 1, so the whole copy fails and a blank workspace cannot be
// provisioned at all (observed on openwsd, OpenBSD 7.9, 2026-12-05). Its -o
// means "V7 directory headers" on create while bsdtar's -o means
// --no-same-owner, so there is no short spelling that is portable either.
func TestCopyInExtractArgvHasNoLongOptions(t *testing.T) {
	for _, arg := range copyInExtractArgv {
		if strings.HasPrefix(arg, "--") {
			t.Fatalf("copyInExtractArgv contains the long option %q; OpenBSD's tar rejects every one of them: %v",
				arg, copyInExtractArgv)
		}
	}
	want := []string{"tar", "-xf", "-", "-C"}
	if len(copyInExtractArgv) != len(want) {
		t.Fatalf("copyInExtractArgv = %v, want %v", copyInExtractArgv, want)
	}
	for i := range want {
		if copyInExtractArgv[i] != want[i] {
			t.Fatalf("copyInExtractArgv[%d] = %q, want %q", i, copyInExtractArgv[i], want[i])
		}
	}
}

// The ownership rule that the tar flag used to carry is now ours: after the
// extraction, hand the tree to the user that will run git in it.
func TestCopyInChownArgv(t *testing.T) {
	cases := []struct {
		name    string
		handle  map[string]interface{}
		needed  bool
		wantArg []string
	}{
		{"jail/vm user", map[string]interface{}{"username": "wsd"}, true,
			[]string{"chown", "-R", "wsd", "/workspace/repo"}},
		{"account user", map[string]interface{}{"username": "_wsd"}, true,
			[]string{"chown", "-R", "_wsd", "/workspace/repo"}},
		{"container root", map[string]interface{}{"username": "root"}, false, nil},
		{"no username", map[string]interface{}{}, false, nil},
		{"blank username", map[string]interface{}{"username": "   "}, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv, needed := copyInChownArgv(tc.handle, "/workspace/repo")
			if needed != tc.needed {
				t.Fatalf("needed = %v, want %v", needed, tc.needed)
			}
			if !needed {
				if argv != nil {
					t.Fatalf("argv = %v, want nil when no chown is needed", argv)
				}
				return
			}
			if len(argv) != len(tc.wantArg) {
				t.Fatalf("argv = %v, want %v", argv, tc.wantArg)
			}
			for i := range tc.wantArg {
				if argv[i] != tc.wantArg[i] {
					t.Fatalf("argv[%d] = %q, want %q", i, argv[i], tc.wantArg[i])
				}
			}
		})
	}
}

// The chown must reach the runtime as a root operation: the extraction created
// root-owned files, and an unprivileged chown could not give them away.
func TestCopyInChownReachesThePluginAsRoot(t *testing.T) {
	r := deployedPlugin(t, "openbsd-vmd")
	// The transport VM's host only exposes options; bind the SSH port so the
	// plugin can resolve it the way it does at run time.
	if err := r.bindTransportOptions(map[string]interface{}{
		"openbsd-ssh-port": int64(22),
	}); err != nil {
		t.Fatal(err)
	}
	tr := r.newTransport("wsd-ac-abc123", map[string]interface{}{
		"native_id":  "wsd-ac-abc123",
		"work_dir":   "/workspace/repo",
		"username":   "wsd",
		"ip":         "100.64.6.3",
		"port":       22,
		"key_path":   "/var/wsd/agent_ed25519",
		"escalation": "sudo",
	})
	argv, needed := copyInChownArgv(tr.handle, "/workspace/repo")
	if !needed {
		t.Fatal("no chown argv for a non-root handle")
	}
	mapped, stdin, err := tr.execArgsOp(execOp{kind: opCopyIn, path: "/workspace/repo", root: true}, argv, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if stdin != nil {
		t.Fatalf("chown produced an unexpected stdin payload: %q", *stdin)
	}
	joined := strings.Join(mapped, " ")
	if mapped[0] != "ssh" {
		t.Fatalf("chown argv = %v, want it routed through ssh for the vm runtime", mapped)
	}
	for _, want := range []string{"sudo sh -c", "chown -R wsd /workspace/repo"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("mapped chown argv %q is missing %q", joined, want)
		}
	}
}

package script

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal/runtime"
	"github.com/spf13/pflag"
)

// fakeDockerRunning writes a fake docker binary whose `inspect -f` prints the
// given state, so IsRunning can be exercised without a real daemon.
func fakeDockerRunning(t *testing.T, running string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *inspect*) printf '" + running + "\\n' ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func dockerProvisioner(t *testing.T) *Provisioner {
	t.Helper()
	r := deployedPlugin(t, "docker")
	fs := pflag.NewFlagSet("d", pflag.ContinueOnError)
	vals, err := BindFlags(fs, r.Options)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.NewProvisioner(vals)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A container that is still running reports true, a stopped one reports false,
// and a probe failure is an error (unknown), never a false "dead".
func TestDockerIsRunning(t *testing.T) {
	handle := &runtime.RuntimeHandle{NativeID: "wsd-ac-1", WorkDir: "/w"}

	t.Run("running", func(t *testing.T) {
		fakeDockerRunning(t, "true")
		p := dockerProvisioner(t)
		running, err := p.IsRunning(context.Background(), handle)
		if err != nil {
			t.Fatalf("IsRunning: %v", err)
		}
		if !running {
			t.Fatal("IsRunning = false for a running container")
		}
	})

	t.Run("stopped", func(t *testing.T) {
		fakeDockerRunning(t, "false")
		p := dockerProvisioner(t)
		running, err := p.IsRunning(context.Background(), handle)
		if err != nil {
			t.Fatalf("IsRunning: %v", err)
		}
		if running {
			t.Fatal("IsRunning = true for a stopped container")
		}
	})
}

// A plugin that does not define isRunning leaves liveness undeterminable; the
// Go side must report that as an error so the backend treats it as unknown
// rather than dead.
func TestIsRunningUnsupportedPlugin(t *testing.T) {
	r := deployedPlugin(t, "freebsd-jail")
	fs := pflag.NewFlagSet("d", pflag.ContinueOnError)
	vals, err := BindFlags(fs, r.Options)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.NewProvisioner(vals)
	if err != nil {
		t.Fatal(err)
	}

	_, err = p.IsRunning(context.Background(), &runtime.RuntimeHandle{NativeID: "jail-1", WorkDir: "/w"})
	if err == nil {
		t.Fatal("IsRunning succeeded for a plugin with no isRunning hook")
	}
	if !strings.Contains(err.Error(), "isRunning") {
		t.Fatalf("error = %q, want it to name the missing hook", err)
	}
}

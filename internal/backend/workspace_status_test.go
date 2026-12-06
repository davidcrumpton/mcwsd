package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// livenessStub wraps provisionStub with a controllable IsRunning answer, so
// WorkspaceStatus's probe integration can be tested without a real runtime.
type livenessStub struct {
	*provisionStub
	running bool
	err     error
}

func (l *livenessStub) IsRunning(context.Context, *runtime.RuntimeHandle) (bool, error) {
	return l.running, l.err
}

func backendWithLiveWorkspace(t *testing.T, prov runtime.Provisioner, wsID string) *Backend {
	t.Helper()
	b := newProvisionTestBackend(t)
	b.provisioner = prov
	b.workspaces[wsID] = &workspaceState{
		workspace: &internal.Workspace{ID: wsID},
		handle:    &runtime.RuntimeHandle{NativeID: "stub-" + wsID, WorkDir: "/w"},
		secrets:   make(map[string]int),
	}
	return b
}

// A live workspace whose runtime the provisioner reports as stopped must come
// back as Known+Live with Running=false, so the status endpoint can say
// "stopped" instead of "alive".
func TestWorkspaceStatusProbesRuntime(t *testing.T) {
	prov := &livenessStub{provisionStub: &provisionStub{root: t.TempDir()}, running: false}
	b := backendWithLiveWorkspace(t, prov, "ws-1")

	st := b.WorkspaceStatus(context.Background(), "ws-1")
	if !st.Known || !st.Live {
		t.Fatalf("status = %+v, want Known and Live", st)
	}
	if st.Running == nil || *st.Running {
		t.Fatalf("Running = %v, want false", st.Running)
	}
}

// A probe failure means liveness is unknown: Running must stay nil so the
// caller does not declare a workspace dead on a transient error.
func TestWorkspaceStatusProbeErrorIsUnknown(t *testing.T) {
	prov := &livenessStub{
		provisionStub: &provisionStub{root: t.TempDir()},
		err:           errors.New("docker daemon unreachable"),
	}
	b := backendWithLiveWorkspace(t, prov, "ws-1")

	st := b.WorkspaceStatus(context.Background(), "ws-1")
	if !st.Known || !st.Live {
		t.Fatalf("status = %+v, want Known and Live", st)
	}
	if st.Running != nil {
		t.Fatalf("Running = %v, want nil (unknown) on probe error", *st.Running)
	}
}

// A provisioner with no liveness probe leaves Running nil — unknown, not dead.
func TestWorkspaceStatusNoProbeIsUnknown(t *testing.T) {
	b := backendWithLiveWorkspace(t, &provisionStub{root: t.TempDir()}, "ws-1")

	st := b.WorkspaceStatus(context.Background(), "ws-1")
	if !st.Known || !st.Live {
		t.Fatalf("status = %+v, want Known and Live", st)
	}
	if st.Running != nil {
		t.Fatalf("Running = %v, want nil (no probe)", *st.Running)
	}
}

// A workspace this daemon does not know is not known at all.
func TestWorkspaceStatusUnknownWorkspace(t *testing.T) {
	b := newProvisionTestBackend(t)
	st := b.WorkspaceStatus(context.Background(), "absent")
	if st.Known || st.Live || st.Running != nil {
		t.Fatalf("status = %+v, want zero value", st)
	}
}

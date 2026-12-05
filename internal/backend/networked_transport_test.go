package backend

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/runtime"
)

// fakeNetTransport records the order of network toggles and transport
// operations, which is the whole contract under test: a runtime reached over
// the network must be attached for the duration of each operation and detached
// again afterwards, never the other way round.
type fakeNetTransport struct {
	events []string
	fail   error
}

func (f *fakeNetTransport) record(e string) {
	f.events = append(f.events, e)
}

func (f *fakeNetTransport) Exec(ctx context.Context, cmd []string, workDir string, env []string) (*internal.ExecResult, error) {
	f.record("exec")
	return &internal.ExecResult{}, f.fail
}

func (f *fakeNetTransport) SetNetwork(ctx context.Context, enabled bool) error {
	f.record(fmt.Sprintf("net=%v", enabled))
	return f.fail
}

func (f *fakeNetTransport) CopyDirIn(ctx context.Context, hostSrcDir string, destPath string) error {
	f.record("copy")
	return f.fail
}

func (f *fakeNetTransport) ReadFile(ctx context.Context, path string) ([]byte, error) {
	f.record("read")
	return []byte("x"), f.fail
}

func (f *fakeNetTransport) WriteFile(ctx context.Context, path string, content []byte, mode int64) error {
	f.record("write")
	return f.fail
}

func (f *fakeNetTransport) trail() string { return strings.Join(f.events, ",") }

// networkedState returns a workspace state whose handle declares a transport
// that reaches the runtime over the network, already wrapped.
func networkedState(needsNetwork bool) (*workspaceState, *fakeNetTransport) {
	inner := &fakeNetTransport{}
	ws := &workspaceState{handle: &runtime.RuntimeHandle{
		NativeID:              "wsd-vm",
		WorkDir:               "/workspace/repo",
		Transport:             inner,
		TransportNeedsNetwork: needsNetwork,
	}}
	ws.handle.Transport = wrapTransportForNetwork(ws, "ws-1")
	return ws, inner
}

// TestNetworkedTransportBracketsEveryOperation is the point of the wrapper: on
// openbsd-vmd the daemon's own channel is ssh(1) over the network it isolates,
// so a workspace left detached cannot be read, written or executed in. Each
// operation attaches, runs, and detaches again.
func TestNetworkedTransportBracketsEveryOperation(t *testing.T) {
	ctx := context.Background()
	ws, inner := networkedState(true)
	tr := ws.handle.Transport

	if _, err := tr.Exec(ctx, []string{"true"}, "/workspace/repo", nil); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if _, err := tr.ReadFile(ctx, "/workspace/repo/a"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := tr.WriteFile(ctx, "/workspace/repo/a", []byte("x"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := tr.CopyDirIn(ctx, "/tmp/src", "/workspace/repo"); err != nil {
		t.Fatalf("CopyDirIn: %v", err)
	}

	want := "net=true,exec,net=false,net=true,read,net=false,net=true,write,net=false,net=true,copy,net=false"
	if got := inner.trail(); got != want {
		t.Fatalf("operation bracketing:\n got %s\nwant %s", got, want)
	}
}

// TestNetworkedTransportKeepsAnOuterReference is the concurrent case: a caller
// that deliberately holds the network open (an exec with allow_network, a
// background job) must not have it cut by an unrelated file read finishing.
func TestNetworkedTransportKeepsAnOuterReference(t *testing.T) {
	ctx := context.Background()
	ws, inner := networkedState(true)

	if err := ws.acquireNetwork(ctx, inner, "ws-1"); err != nil {
		t.Fatalf("acquireNetwork: %v", err)
	}
	if _, err := ws.handle.Transport.ReadFile(ctx, "/workspace/repo/a"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := inner.trail(), "net=true,read"; got != want {
		t.Fatalf("a held reference was cut or re-attached:\n got %s\nwant %s", got, want)
	}
	ws.releaseNetwork(ctx, inner, "ws-1")
	if got, want := inner.trail(), "net=true,read,net=false"; got != want {
		t.Fatalf("release:\n got %s\nwant %s", got, want)
	}
}

// TestNetworkedTransportPassesSetNetworkThrough guards the recursion the
// wrapper would cause if it attached around SetNetwork too: acquireNetwork and
// releaseNetwork call exactly this method.
func TestNetworkedTransportPassesSetNetworkThrough(t *testing.T) {
	ctx := context.Background()
	ws, inner := networkedState(true)

	if err := ws.handle.Transport.SetNetwork(ctx, false); err != nil {
		t.Fatalf("SetNetwork: %v", err)
	}
	if got, want := inner.trail(), "net=false"; got != want {
		t.Fatalf("SetNetwork was not a plain pass-through:\n got %s\nwant %s", got, want)
	}
}

// TestTransportWrapperIsSkippedForLocalRuntimes keeps docker/jexec behaviour
// unchanged: their transport does not travel over the workspace network, so
// there is nothing to attach and the handle keeps the transport it had.
func TestTransportWrapperIsSkippedForLocalRuntimes(t *testing.T) {
	ws, inner := networkedState(false)

	if ws.handle.Transport != runtime.ExecTransport(inner) {
		t.Fatal("a local transport was wrapped; detaching its network costs nothing and must stay unwrapped")
	}
}

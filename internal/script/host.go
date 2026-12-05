package script

import (
	"context"
	"fmt"
	"io"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/davidcrumpton/mcwsd/internal"
	"github.com/davidcrumpton/mcwsd/internal/ipam"
	"github.com/dop251/goja"
)

// callState is the per-call mutable state behind one lifecycle invocation.
// It is what makes each provision/destroy call independent: its own undo
// stack, its own scratch root, its own context. The host object is rebuilt
// around it for every call.
type callState struct {
	ctx      context.Context
	options  map[string]interface{}
	binaries map[string]bool
	ipam     *ipam.IPAM
	vm       *goja.Runtime

	// http is the plugin's resolved network policy. It is nil when the plugin
	// declares no http_domains, which makes every host.http call fail closed.
	http *httpAllow

	// net is the plugin's resolved destination policy for host.net.tcpProbe.
	// It is nil when the plugin declares no net_allow, which leaves only the
	// unconditional denials in force.
	net *netAllow

	// scratchRoot is a per-call temporary directory handed to the plugin as
	// its confined fs root. It is removed when the call finishes.
	scratchRoot string

	// undo holds argv slices the plugin registered with host.onFail. On a
	// failed provision, core replays them in reverse order (best-effort).
	undo [][]string
}

func (c *callState) cleanup() {
	if c.scratchRoot != "" {
		_ = os.RemoveAll(c.scratchRoot)
	}
}

// makeHostObject builds the constrained host API for one call.
func makeHostObject(c *callState) map[string]interface{} {
	return map[string]interface{}{
		"options": c.options,
		"ipam": map[string]interface{}{
			"allocate": func(workspaceID string) (string, error) { return c.requireIPAM().Allocate(workspaceID) },
			"release":  func(workspaceID string) { c.releaseIPAM(workspaceID) },
			"reserve":  func(workspaceID, addr string) error { return c.requireIPAM().Reserve(workspaceID, addr) },
			"gateway": func() string {
				gw := c.requireIPAM().Gateway()
				if gw == nil {
					return ""
				}
				return gw.String()
			},
			"network": func() string {
				if c.ipam == nil {
					return ""
				}
				return c.ipam.Network()
			},
		},
		"run": func(argv []string, opts map[string]interface{}) (map[string]interface{}, error) {
			return c.run(argv, opts)
		},
		"sleep": func(ms int) error { return c.sleep(ms) },
		"log": func(level int, msg string) {
			c.log(level, msg)
		},
		"env": func(name string) string { return os.Getenv(name) },
		"onFail": func(argv []string) {
			if len(argv) > 0 {
				c.undo = append(c.undo, append([]string(nil), argv...))
			}
		},
		"fetch": func(url string, opts map[string]interface{}) (string, error) {
			return c.fetch(url, opts)
		},
		// host.http talks to an API in-process instead of shelling out to
		// curl(1). Every entry point funnels through callState.httpDo, which
		// applies the plugin's http_domains/http_methods gate to the
		// requested URL and to every redirect hop.
		"http": c.httpNamespace(),
		// host.net is a reachability probe: connect, close, exchange nothing.
		// It replaces the nc(1) invocations that waited for a guest's SSH port,
		// whose flags and exit codes differ between netcat implementations.
		"net": c.netNamespace(),
		// Pure helpers: no I/O, so no allow-list.
		"url":    urlNamespace(),
		"path":   pathNamespace(),
		"crypto": cryptoNamespace(),
		"fs": map[string]interface{}{
			"write": func(path string, content string) error { return c.fsWrite(path, content) },
			"read":  func(path string) (string, error) { return c.fsRead(path) },
		},
	}
}

func (c *callState) requireIPAM() *ipam.IPAM {
	return c.ipam
}

func (c *callState) releaseIPAM(workspaceID string) {
	if c.ipam != nil {
		c.ipam.Release(workspaceID)
	}
}

func (c *callState) log(level int, msg string) {
	// Levels mirror mcphe: 1=warn, 2=info, 3=error, 4=debug.
	switch {
	case level <= 1:
		internal.Log.Warn(msg)
	case level >= 3:
		internal.Log.Error(msg)
	default:
		internal.Log.Info(msg)
	}
}

func (c *callState) sleep(ms int) error {
	if ms <= 0 {
		return nil
	}
	select {
	case <-c.ctx.Done():
		return c.ctx.Err()
	case <-time.After(time.Duration(ms) * time.Millisecond):
		return nil
	}
}

// run executes argv on the host, enforcing the plugin's allowed-binary list.
// A non-zero exit is returned in the result, not as an error; only a local
// failure (binary not allowed, not found, or context cancelled) is an error.
func (c *callState) run(argv []string, opts map[string]interface{}) (map[string]interface{}, error) {
	var stdin io.Reader
	if opts != nil {
		if s, ok := opts["stdin"].(string); ok {
			stdin = strings.NewReader(s)
		}
		if stdin == nil {
			if s, ok := opts["input"].(string); ok {
				stdin = strings.NewReader(s)
			}
		}
	}
	res, err := runHostCommand(c.ctx, argv, stdin, c.binaries)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		// Not an error: the command ran, but the plugin is looking at a
		// partial stream and should be able to tell.
		c.log(2, "host.run: output truncated at "+strconv.Itoa(hostMaxOutputBytes)+
			" bytes for "+argv[0])
	}
	return map[string]interface{}{
		"stdout":    res.Stdout,
		"stderr":    res.Stderr,
		"exit_code": res.ExitCode,
		"truncated": res.Truncated,
	}, nil
}

func (c *callState) fsWrite(rel string, content string) error {
	root, err := os.OpenRoot(c.scratchRoot)
	if err != nil {
		return fmt.Errorf("host.fs.write: open scratch root: %w", err)
	}
	defer root.Close()
	rel = filepath.ToSlash(rel)
	if strings.HasPrefix(rel, "/") {
		rel = strings.TrimLeft(rel, "/")
	}
	if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil && !os.IsExist(err) {
		return fmt.Errorf("host.fs.write: mkdir: %w", err)
	}
	return root.WriteFile(rel, []byte(content), 0o644)
}

func (c *callState) fsRead(rel string) (string, error) {
	root, err := os.OpenRoot(c.scratchRoot)
	if err != nil {
		return "", fmt.Errorf("host.fs.read: open scratch root: %w", err)
	}
	defer root.Close()
	rel = filepath.ToSlash(rel)
	rel = strings.TrimLeft(rel, "/")
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", fmt.Errorf("host.fs.read: %w", err)
	}
	return string(data), nil
}

func (c *callState) fetch(url string, opts map[string]interface{}) (string, error) {
	// Fetch is used by jail/zone templates. It downloads to the scratch root
	// and returns an absolute path the plugin can hand to host.run (e.g. tar).
	// Optional opts carry Basic/header authentication (referenced by env-var
	// name), a sha256 digest, and an OpenPGP public key whose presence enables
	// detached-signature verification of url+".sig".
	fo := parseFetchOpts(opts)

	// host.fetch is the second egress path in this package, and it consults the
	// same allow-list host.http does. Without that, a plugin declaring
	// http_domains: ["pve.example"] could still fetch from a cloud metadata
	// endpoint or the daemon's own loopback API, which is exactly the drift the
	// http_domains declaration exists to prevent.
	allow := c.http
	if !allow.enabled() {
		return "", fmt.Errorf(
			"host.fetch is not enabled for this plugin: declare http_domains in the plugin manifest " +
				"(a \"$flag\" entry resolves to the host of that option's value)",
		)
	}
	parsed, err := neturl.Parse(url)
	if err != nil {
		// The parse error quotes the input, which may carry a credential.
		c.log(1, "host.fetch: invalid URL")
		return "", fmt.Errorf("host.fetch: invalid URL")
	}
	if err := allow.checkURL(parsed); err != nil {
		c.log(1, "host.fetch: blocked "+parsed.Host+": "+err.Error())
		return "", fmt.Errorf("host.fetch: %w", err)
	}

	dest, err := os.CreateTemp(c.scratchRoot, "fetch-*")
	if err != nil {
		return "", err
	}
	name := dest.Name()
	defer dest.Close()

	reqCtx := c.ctx
	var cancel context.CancelFunc
	if v, ok := opts["timeout_seconds"].(int64); ok && v > 0 {
		reqCtx, cancel = context.WithTimeout(c.ctx, time.Duration(v)*time.Second)
		defer cancel()
	}

	if err := download(reqCtx, url, name, fo, fetchMaxBytes, allow); err != nil {
		return "", err
	}
	if fo.sha256 != "" {
		if err := verifySHA256(name, fo.sha256); err != nil {
			return "", err
		}
	}
	if fo.publicKey != "" {
		sig, err := os.CreateTemp(c.scratchRoot, "fetch-sig-*")
		if err != nil {
			return "", err
		}
		sigName := sig.Name()
		sig.Close()
		if err := download(reqCtx, url+".sig", sigName, fo, 1<<20, allow); err != nil {
			return "", err
		}
		if err := verifyTemplate(name, sigName, fo.publicKey); err != nil {
			return "", err
		}
	}
	return name, nil
}

// redactCommand renders argv for an error message without leaking values.
func redactCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = quoteArg(a)
	}
	return strings.Join(parts, " ")
}

func quoteArg(arg string) string {
	if arg == "" {
		return "''"
	}
	if !strings.ContainsAny(arg, " \t\n\"'\\$&|;<>()*?[]{}!#~`") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}
